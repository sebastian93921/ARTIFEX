// Package foothold implements the active side of the Foothold Registry:
// low-noise liveness probes, ssh -D egress tunnels, idempotent purge execution
// and the background heartbeat sweeper.
//
// Design constraints (see docs/foothold-registry.md):
//   - probes never install anything; the default probe is a single ssh command
//     (or a banner/TCP/HTTP touch) and carries no payload;
//   - every network operation is bounded by a context timeout, so a dead host
//     can never stall the sweeper;
//   - purge execution is driven by the script recorded at registration time and
//     refuses to run when the platform marker token is absent from that script,
//     so a bad script cannot delete unrelated files.
package foothold

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/sebastian93921/artifex/db"
)

// DefaultProbeTimeout bounds one probe. Kept short: a heartbeat is a liveness
// check, not a full session.
const DefaultProbeTimeout = 8 * time.Second

// Target is the minimal view of a registry row a probe needs.
type Target struct {
	ID           int64
	Label        string
	Host         string
	IP           string
	Port         int
	AccessKind   string
	AccessUser   string
	AuthRef      string
	BeatProtocol string
	BeaconKind   string
	Identity     map[string]any
}

// TargetFromFoothold adapts a stored row to a probe target.
func TargetFromFoothold(f db.Foothold) Target {
	return Target{
		ID:           f.ID,
		Label:        f.Label,
		Host:         f.Host,
		IP:           f.IP,
		Port:         f.Port,
		AccessKind:   f.AccessKind,
		AccessUser:   f.AccessUser,
		AuthRef:      f.AuthRef,
		BeatProtocol: f.BeatProtocol,
		BeaconKind:   f.BeaconKind,
		Identity:     f.Identity,
	}
}

// Result is one probe observation.
type Result struct {
	OK        bool
	LatencyMS int
	Detail    string
}

func (t Target) host() string {
	if strings.TrimSpace(t.Host) != "" {
		return strings.TrimSpace(t.Host)
	}
	return strings.TrimSpace(t.IP)
}

func (t Target) port(def int) int {
	if t.Port > 0 {
		return t.Port
	}
	return def
}

func (t Target) addr(def int) string {
	return net.JoinHostPort(t.host(), strconv.Itoa(t.port(def)))
}

// probeURL returns the optional callback URL recorded in identity.probe_url.
// Beacon rows use it as a reachability check when no live callback receiver is
// wired; HTTP rows use it to probe a specific path instead of the host root.
func (t Target) probeURL() string {
	if t.Identity == nil {
		return ""
	}
	v, _ := t.Identity["probe_url"].(string)
	return strings.TrimSpace(v)
}

// Prober runs one liveness check per protocol. BeaconCheck is injected by the
// server: it looks up a live callback session for this foothold (only used by
// beacon_kind=beacon rows, where the target calls back instead of being dialed).
type Prober struct {
	Timeout     time.Duration
	BeaconCheck func(ctx context.Context, t Target) (bool, string)
	// DialTimeout is separated for tests; zero falls back to Timeout.
	DialTimeout time.Duration
}

// NewProber returns a prober with production defaults.
func NewProber() *Prober {
	return &Prober{Timeout: DefaultProbeTimeout, DialTimeout: DefaultProbeTimeout}
}

func (p *Prober) timeout() time.Duration {
	if p.Timeout > 0 {
		return p.Timeout
	}
	return DefaultProbeTimeout
}

// Probe dispatches on the configured heartbeat protocol.
func (p *Prober) Probe(ctx context.Context, t Target) Result {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, p.timeout())
	defer cancel()

	proto := strings.ToLower(strings.TrimSpace(t.BeatProtocol))
	if proto == "" {
		proto = strings.ToLower(strings.TrimSpace(t.AccessKind))
	}
	var ok bool
	var detail string
	switch proto {
	case "beacon":
		if t.probeURL() != "" {
			// The target calls back to a known URL; a bounded GET is the best
			// liveness signal available without a live callback receiver.
			ok, detail = p.probeHTTP(ctx, t, "http")
		} else if p.BeaconCheck != nil {
			ok, detail = p.BeaconCheck(ctx, t)
		} else {
			ok, detail = false, "beacon check unavailable; set identity.probe_url to a reachable callback URL"
		}
	case "ssh":
		ok, detail = p.probeSSH(ctx, t)
	case "http", "https", "web_shell":
		ok, detail = p.probeHTTP(ctx, t, proto)
	case "tcp", "smb", "winrm":
		ok, detail = p.probeTCP(ctx, t)
	default:
		ok, detail = p.probeTCP(ctx, t)
	}
	return Result{OK: ok, LatencyMS: int(time.Since(start).Milliseconds()), Detail: detail}
}

// probeSSH does a banner check, then (when a key reference exists) authenticates
// and runs one trivial command. A banner-only success still proves the daemon is
// alive; an authenticated success proves the access path survived.
func (p *Prober) probeSSH(ctx context.Context, t Target) (bool, string) {
	addr := t.addr(22)
	dialer := net.Dialer{Timeout: p.timeout()}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false, "dial " + addr + ": " + err.Error()
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(p.timeout()))
	buf := make([]byte, 255)
	n, err := conn.Read(buf)
	if err != nil {
		return false, "ssh banner read: " + err.Error()
	}
	banner := strings.TrimSpace(string(buf[:n]))
	if !strings.HasPrefix(banner, "SSH-") {
		return false, "unexpected banner: " + truncate(banner, 80)
	}
	if strings.TrimSpace(t.AuthRef) == "" || strings.TrimSpace(t.AccessUser) == "" {
		return true, "banner ok (" + shortBanner(banner) + "), no credential reference for auth"
	}
	key, err := os.ReadFile(t.AuthRef)
	if err != nil {
		return true, "banner ok (" + shortBanner(banner) + "), key unreadable: " + err.Error()
	}
	signer, err := ssh.ParsePrivateKey(key)
	if err != nil {
		return true, "banner ok (" + shortBanner(banner) + "), key parse failed: " + err.Error()
	}
	cfg := &ssh.ClientConfig{
		User:            t.AccessUser,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         p.timeout(),
	}
	client, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return false, "auth " + t.AccessUser + "@" + addr + ": " + err.Error()
	}
	defer client.Close()
	sess, err := client.NewSession()
	if err != nil {
		return true, "authenticated, session failed: " + err.Error()
	}
	defer sess.Close()
	out, err := sess.CombinedOutput("id -un 2>/dev/null || whoami")
	if err != nil {
		return true, "authenticated, command failed: " + err.Error()
	}
	return true, "authenticated as " + strings.TrimSpace(string(out))
}

func (p *Prober) probeHTTP(ctx context.Context, t Target, proto string) (bool, string) {
	scheme := "http"
	if proto == "https" {
		scheme = "https"
	}
	url := t.probeURL()
	if url == "" {
		port := t.port(80)
		if scheme == "https" && t.Port == 0 {
			port = 443
		}
		host := t.host()
		if strings.Contains(host, ":") {
			url = scheme + "://[" + host + "]"
			if !(scheme == "http" && port == 80) && !(scheme == "https" && port == 443) {
				url += ":" + strconv.Itoa(port)
			}
		} else {
			url = scheme + "://" + host
			if !(scheme == "http" && port == 80) && !(scheme == "https" && port == 443) {
				url += ":" + strconv.Itoa(port)
			}
		}
		url += "/"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, "request: " + err.Error()
	}
	if t.Identity != nil {
		if ua, ok := t.Identity["ua"].(string); ok && ua != "" {
			req.Header.Set("User-Agent", ua)
		}
	}
	client := &http.Client{
		Timeout: p.timeout(),
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // evidence probe against an operator-owned host
			DialContext:     (&net.Dialer{Timeout: p.timeout()}).DialContext,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, "http " + url + ": " + err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 500 {
		return true, fmt.Sprintf("http %d %s", resp.StatusCode, url)
	}
	return false, fmt.Sprintf("http %d %s", resp.StatusCode, url)
}

func (p *Prober) probeTCP(ctx context.Context, t Target) (bool, string) {
	def := 22
	if strings.EqualFold(t.AccessKind, "smb") {
		def = 445
	} else if strings.EqualFold(t.AccessKind, "winrm") {
		def = 5985
	}
	addr := t.addr(def)
	d := net.Dialer{Timeout: p.timeout()}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false, "dial " + addr + ": " + err.Error()
	}
	defer conn.Close()
	return true, "tcp connect ok " + addr
}

func shortBanner(b string) string {
	fields := strings.Fields(b)
	if len(fields) == 0 {
		return truncate(b, 40)
	}
	return truncate(fields[0], 40)
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n]
}
