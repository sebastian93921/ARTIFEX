package sandbox

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// BrowserOptions configures the sandboxed browser sidecar.
type BrowserOptions struct {
	Key        string
	Image      string
	Port       int
	Mode       string // sidecar | chromium | auto
	CACert     string
	ExtraAllow []string
}

type Browser struct {
	infra *infra
	name  string
	relay *exec.Cmd
	port  int
}

func (b *Browser) CDP() string { return fmt.Sprintf("http://127.0.0.1:%d", b.port) }

func (b *Browser) Close(ctx context.Context) error {
	if b == nil || b.infra == nil {
		return nil
	}
	if b.relay != nil && b.relay.Process != nil {
		_ = b.relay.Process.Kill()
		_ = b.relay.Wait()
	}
	_, _ = cli(ctx, b.infra.cfg, "rm", "-f", b.name)
	b.infra.close(ctx)
	return nil
}

// browserCleanupTimeout bounds teardown of a failed start. Cleanup always runs on
// a fresh background context: the caller's context is frequently already
// cancelled (a superseded or abandoned start), and the containers and network
// this attempt created must still be removed.
const browserCleanupTimeout = 30 * time.Second

// cleanupBrowser removes a partially created browser and its infrastructure on a
// fresh bounded context.
func cleanupBrowser(b *Browser) {
	if b == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), browserCleanupTimeout)
	defer cancel()
	_ = b.Close(ctx)
}

// StartBrowser runs the browser sidecar inside the same containment model as the
// tool sandbox: internal network, scoped proxy, no secrets, read-only root.
//
// Every failure path tears down whatever this attempt created (browser container,
// CDP relay, egress proxy container and network) using a fresh bounded context,
// so a cancelled or superseded start never leaves orphans behind.
func StartBrowser(ctx context.Context, cfg Config, opts BrowserOptions) (b *Browser, err error) {
	if !cfg.Docker() {
		return nil, fmt.Errorf("browser sandbox requires ARTIFEX_SANDBOX_EXEC=docker")
	}
	image := opts.Image
	if image == "" {
		image = cfg.BrowserImage
	}
	port := opts.Port
	if port == 0 {
		port = 9222
	}
	if opts.CACert != "" {
		cfg.CACert = opts.CACert
	}
	inf := newInfra(cfg, "browser-"+opts.Key)
	inf.cfg.ExtraAllow = dedupe(append(append([]string{}, cfg.ExtraAllow...), opts.ExtraAllow...))
	name := inf.slug + "-browser"
	b = &Browser{infra: inf, name: name, port: port}
	defer func() {
		if err != nil {
			cleanupBrowser(b)
		}
	}()
	if err := inf.ensureProxy(ctx); err != nil {
		return nil, err
	}
	_, _ = cli(ctx, inf.cfg, "rm", "-f", name)

	mode := opts.Mode
	if mode == "" || mode == "auto" {
		mode = detectBrowserMode(ctx, inf.cfg, image)
	}
	base := []string{
		"run", "-d", "--name", name,
		"--label", sandboxLabel + "=1",
		"--network", inf.netName,
		"--read-only",
		"--tmpfs", "/tmp:rw,exec,size=1g",
		"--tmpfs", "/dev/shm:rw,exec,size=512m",
		"--network-alias", "browser",
		"--ip", browserIP(inf.subnet),
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
	}
	base = append(base, resourceArgs(cfg, "512", "3g", "2")...)
	base = append(base, capAddArgs(cfg)...)
	base = append(base,
		"-e", "HOME=/tmp",
		"-e", "XDG_CONFIG_HOME=/tmp/config",
		"-e", "XDG_CACHE_HOME=/tmp/cache",
		"-e", "TMPDIR=/tmp",
		"-e", "HTTP_PROXY=http://"+inf.proxyIP+":"+proxyPort,
		"-e", "HTTPS_PROXY=http://"+inf.proxyIP+":"+proxyPort,
		"-e", "ALL_PROXY=http://"+inf.proxyIP+":"+proxyPort,
		"-e", "NO_PROXY=127.0.0.1,localhost",
		"-e", "ARTIFEX_BROWSER_NO_SANDBOX=1",
	)
	caArgs, err := caEnvArgs(inf.cfg, inf.tmp)
	if err != nil {
		return nil, err
	}
	base = append(base, caArgs...)
	base = append(base, hostToolsetArgs()...)
	if _, err := os.Stat("/root/.cache/ms-playwright"); err == nil {
		base = append(base, "-v", "/root/.cache/ms-playwright:/tmp/cache/ms-playwright:ro")
	}

	bin, err := egressBinary(ctx, inf.cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: egress binary: %v", ErrSpawn, err)
	}
	base = append(base, "-v", bin+":/egress:ro")
	inner := port + 1
	enginePort := inner + 1
	relay := fmt.Sprintf("/egress -relay-listen 0.0.0.0:%d -relay-target 127.0.0.1:%d & ", inner, enginePort)
	var run string
	switch mode {
	case "chromium":
		chrome := chromiumBinary(ctx, inf.cfg, image)
		if chrome == "" {
			return nil, fmt.Errorf("no chromium binary in image %s", image)
		}
		run = fmt.Sprintf(`%s exec %s --headless=new --no-sandbox --disable-dev-shm-usage --remote-debugging-port=%d --remote-debugging-address=127.0.0.1 --proxy-server=http://%s:%s --ignore-certificate-errors --user-data-dir=/tmp/profile about:blank`,
			relay, chrome, enginePort, inf.proxyIP, proxyPort)
	default:
		run = fmt.Sprintf(`%s exec python3 /app/browser_engine/engine.py --port %d --proxy http://%s:%s --retry 5`,
			relay, enginePort, inf.proxyIP, proxyPort)
	}
	args := append(base, "--entrypoint", "/bin/sh", image, "-c", run)
	if out, err := cli(ctx, inf.cfg, args...); err != nil {
		return nil, fmt.Errorf("%w: browser container: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	var relayLogs bytes.Buffer
	if err := b.startCDPRelay(ctx, bin, inner, &relayLogs); err != nil {
		return nil, err
	}
	if err := waitCDP(ctx, port, 60*time.Second); err != nil {
		logs, _ := cli(ctx, inf.cfg, "logs", "--tail", "40", name)
		return nil, fmt.Errorf("%w: CDP not ready: %v (browser: %s; relay: %s)", ErrSpawn, err, strings.TrimSpace(logs), strings.TrimSpace(relayLogs.String()))
	}
	return b, nil
}

// startCDPRelay listens directly on host loopback, so CDP needs no published
// container port or NAT rules. The browser remains on the internal network.
func (b *Browser) startCDPRelay(ctx context.Context, bin string, inner int, logs *bytes.Buffer) error {
	upstreamIP, err := proxyUpstreamIP(ctx, b.infra.cfg, b.infra.proxyName, b.infra.upstreamNetwork())
	if err != nil {
		return err
	}
	relayAddr := fmt.Sprintf("%s:%d", upstreamIP, inner)
	if out, err := cli(ctx, b.infra.cfg, "exec", "-d", b.infra.proxyName, "/egress",
		"-relay-listen", relayAddr,
		"-relay-target", browserCDPTarget(b.infra.subnet, inner),
	); err != nil {
		return fmt.Errorf("%w: CDP relay hop: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	cmd := exec.Command(bin,
		"-relay-listen", fmt.Sprintf("127.0.0.1:%d", b.port),
		"-relay-target", relayAddr,
	)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: CDP relay: %v", ErrSpawn, err)
	}
	b.relay = cmd
	return nil
}

func proxyUpstreamIP(ctx context.Context, cfg Config, name, network string) (string, error) {
	out, err := cli(ctx, cfg, "inspect", "-f", fmt.Sprintf(`{{with index .NetworkSettings.Networks %q}}{{.IPAddress}}{{end}}`, network), name)
	if err != nil {
		return "", fmt.Errorf("%w: proxy upstream address: %v", ErrSpawn, err)
	}
	ip := strings.TrimSpace(out)
	if ip == "" {
		return "", fmt.Errorf("%w: proxy has no %s network address", ErrSpawn, network)
	}
	return ip, nil
}

func browserCDPTarget(subnet string, inner int) string {
	return fmt.Sprintf("%s:%d", browserIP(subnet), inner)
}

func browserIP(subnet string) string {
	base := strings.TrimSuffix(subnet, ".0/24")
	return base + ".3"
}

func waitCDP(ctx context.Context, port int, timeout time.Duration) error {
	client := &http.Client{Timeout: 2 * time.Second}
	deadline := time.Now().Add(timeout)
	url := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	var last error
	for time.Now().Before(deadline) {
		resp, err := client.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			last = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return last
}

func detectBrowserMode(ctx context.Context, cfg Config, image string) string {
	args := []string{"run", "--rm"}
	args = append(args, hostToolsetArgs()...)
	args = append(args, "--entrypoint", "sh", image, "-c",
		"test -f /app/browser_engine/engine.py && python3 -c 'import patchright' 2>/dev/null && echo sidecar || true")
	out, err := cli(ctx, cfg, args...)
	if err == nil && strings.Contains(out, "sidecar") {
		return "sidecar"
	}
	return "chromium"
}

func chromiumBinary(ctx context.Context, cfg Config, image string) string {
	args := []string{"run", "--rm"}
	args = append(args, hostToolsetArgs()...)
	args = append(args, "--entrypoint", "sh", image, "-c",
		`for p in /root/.cache/ms-playwright/chromium-*/chrome-linux/chrome /usr/bin/chromium /usr/bin/chromium-browser; do [ -x "$p" ] && { echo "$p"; exit 0; }; done`)
	out, err := cli(ctx, cfg, args...)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), "/chrome") || strings.HasSuffix(strings.TrimSpace(line), "chromium") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}
