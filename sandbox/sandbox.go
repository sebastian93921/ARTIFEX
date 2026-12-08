// Package sandbox executes agent tool commands in a per-intent container with
// scoped egress, no host secrets, a read-only root and resource caps.
package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	ModeHost   = "host"
	ModeDocker = "docker" // container sandbox via the configured CLI (podman by default)
)

type Config struct {
	Mode         string
	CLI          string
	Image        string
	BrowserImage string
	EgressBin    string
	CACert       string
	Upstream     string
	ExtraAllow   []string
	Memory       string
	CPUs         string
	Pids         string
	CapAdd       []string
	// MTU caps the egress proxy's upstream interface. Containers on the sandbox
	// bridge default to a 1500-byte MTU; when the host's real egress path is
	// smaller (WireGuard/Tailscale tunnels are 1280), TCP advertises an MSS the
	// path cannot carry and TLS handshakes stall after CONNECT. Empty keeps the
	// container runtime's default.
	MTU string
}

func ConfigFromEnv() Config {
	mode := envMode()
	if on, ok := effectiveOverride(); ok {
		mode = ModeHost
		if on {
			mode = ModeDocker
		}
	}
	c := Config{
		Mode:         mode,
		CLI:          envOr("ARTIFEX_SANDBOX_CLI", "podman"),
		Image:        envOr("ARTIFEX_SANDBOX_IMAGE", "python:3.12-slim-bookworm"),
		BrowserImage: envOr("ARTIFEX_SANDBOX_BROWSER_IMAGE", envOr("ARTIFEX_SANDBOX_IMAGE", "python:3.12-slim-bookworm")),
		EgressBin:    strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_EGRESS_BIN")),
		CACert:       strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_CA")),
		Upstream:     strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_UPSTREAM_PROXY")),
		Memory:       envOr("ARTIFEX_SANDBOX_MEMORY", "2g"),
		CPUs:         envOr("ARTIFEX_SANDBOX_CPUS", "1"),
		Pids:         envOr("ARTIFEX_SANDBOX_PIDS", "256"),
		CapAdd:       splitCSV(os.Getenv("ARTIFEX_SANDBOX_CAP_ADD")),
		MTU:          strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_MTU")),
	}
	if raw := os.Getenv("ARTIFEX_SANDBOX_ALLOW"); raw != "" {
		for _, e := range strings.Split(raw, ",") {
			if e = strings.TrimSpace(e); e != "" {
				c.ExtraAllow = append(c.ExtraAllow, e)
			}
		}
	}
	return c
}

func envMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_EXEC"))) {
	case ModeHost, "off", "false", "0", "disabled", "none":
		return ModeHost
	case ModeDocker, "podman", "container":
		return ModeDocker
	default:
		return ModeDocker
	}
}

var (
	overrideMu  sync.RWMutex
	overrideFn  func() (enabled, ok bool)
	overrideSeq uint64
)

// SetEnabledOverride installs the source of the effective execution mode, used by
// the server to apply a persisted setting. ok=false defers to ARTIFEX_SANDBOX_EXEC.
// The returned restore only clears the hook while no later install replaced it.
func SetEnabledOverride(fn func() (enabled, ok bool)) func() {
	overrideMu.Lock()
	overrideSeq++
	seq := overrideSeq
	overrideFn = fn
	overrideMu.Unlock()
	return func() {
		overrideMu.Lock()
		if overrideSeq == seq {
			overrideFn = nil
			overrideSeq++
		}
		overrideMu.Unlock()
	}
}

func effectiveOverride() (bool, bool) {
	overrideMu.RLock()
	fn := overrideFn
	overrideMu.RUnlock()
	if fn == nil {
		return false, false
	}
	return fn()
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func (c Config) Docker() bool { return c.Mode == ModeDocker }

type Spec struct {
	Command string
	Workdir string
	Env     []string
	Stdin   []byte
	Timeout time.Duration
	Detach  bool
}

type Result struct {
	Output   string
	ExitCode int
	TimedOut bool
	LogPath  string
}

type Runner interface {
	Run(ctx context.Context, spec Spec) (Result, error)
	Close(ctx context.Context) error
}

// ErrSpawn marks a failure to bring the sandbox up; callers fall back to host
// execution for that intent.
var ErrSpawn = errors.New("sandbox spawn failed")

// ErrSessionClosed is returned by Run once the session has been closed. A closed
// session never silently degrades to host execution — the caller must acquire a
// fresh one.
var ErrSessionClosed = errors.New("sandbox session is closed")

// Intent resolves the per-intent sandbox key and its allowed target hosts.
var Intent func(ctx context.Context) (key string, allow []string, ok bool)

// Manager keeps one live, reference-counted sandbox session per intent. Two
// owners can share a key (a task and an intent, a retest and its parent run);
// the sandbox is closed only when the last owner releases it.
type Manager struct {
	mu       sync.Mutex
	sessions map[string]*Session
}

var Default = &Manager{sessions: map[string]*Session{}}

func intentFor(ctx context.Context) (string, []string) {
	if Intent == nil {
		return "", nil
	}
	key, allow, _ := Intent(ctx)
	return key, allow
}

func (m *Manager) resolve(ctx context.Context, workdir string) (string, []string) {
	key, allow := intentFor(ctx)
	if key == "" {
		key = workdir
	}
	return key, allow
}

// open returns the key's session, creating it when absent or already closed.
func (m *Manager) open(ctx context.Context, workdir string, acquire bool) *Session {
	key, allow := m.resolve(ctx, workdir)
	if key == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions == nil {
		m.sessions = map[string]*Session{}
	}
	s, ok := m.sessions[key]
	if !ok || s.isClosed() {
		s = &Session{key: key, cfg: ConfigFromEnv(), allow: allow}
		m.sessions[key] = s
	}
	if acquire {
		s.refs++
	}
	return s
}

// Session returns the key's live session, creating it on first use. The returned
// session is NOT reference-counted: it is owned by the Manager until Close. Use
// Acquire when the caller needs to release its own reference.
func (m *Manager) Session(ctx context.Context, workdir string) *Session {
	return m.open(ctx, workdir, false)
}

// Acquire returns the key's session and takes one reference on it. Every
// Acquire must be paired with exactly one Release; the sandbox is torn down when
// the reference count reaches zero, so two owners sharing a key never close each
// other's sandbox.
func (m *Manager) Acquire(ctx context.Context, workdir string) *Session {
	return m.open(ctx, workdir, true)
}

// Release drops one reference taken by Acquire. It returns true when this was the
// last owner, so the caller may wait on the (already finished) container teardown.
// Releasing a session nobody acquired is a no-op: an unrefcounted Session belongs
// to the Manager and is only torn down by Close or CloseAll.
func (m *Manager) Release(ctx context.Context, s *Session) bool {
	return m.release(ctx, s, false)
}

func (m *Manager) release(ctx context.Context, s *Session, force bool) bool {
	if s == nil {
		return false
	}
	m.mu.Lock()
	s.mu.Lock()
	if s.refs == 0 && !force {
		s.mu.Unlock()
		m.mu.Unlock()
		return false
	}
	if !force {
		s.refs--
	}
	last := force || s.refs == 0
	if last {
		s.refs = 0
		if m.sessions[s.key] == s {
			delete(m.sessions, s.key)
		}
	}
	s.mu.Unlock()
	m.mu.Unlock()
	if last {
		s.Close(ctx)
	}
	return last
}

// ReleaseOwner releases one acquired session. When s is nil — containment was off
// when the caller's tools were built — it falls back to tearing down the
// intent's sandbox, but only if no owner holds it: a lazily created session must
// not outlive the run, and an owned one belongs to its owners' Release.
func (m *Manager) ReleaseOwner(ctx context.Context, s *Session) {
	if s != nil {
		m.Release(ctx, s)
		return
	}
	key, _ := m.resolve(ctx, "")
	if key == "" {
		return
	}
	m.mu.Lock()
	unowned := m.sessions[key]
	m.mu.Unlock()
	if unowned == nil {
		return
	}
	unowned.mu.Lock()
	owned := unowned.refs > 0
	unowned.mu.Unlock()
	if !owned {
		m.release(ctx, unowned, true)
	}
}

func (m *Manager) releaseKey(ctx context.Context, key string) {
	if key == "" {
		return
	}
	m.mu.Lock()
	s := m.sessions[key]
	m.mu.Unlock()
	m.release(ctx, s, true)
}

// Close tears down the current intent's sandbox. It is the end-of-intent signal,
// so it closes even when another owner still holds a reference.
func (m *Manager) Close(ctx context.Context) {
	key, _ := m.resolve(ctx, "")
	m.releaseKey(ctx, key)
}

// CloseWorkdir tears down the session that Run would use for a command running in
// workdir under ctx — the intent key when one exists, otherwise workdir itself.
// Callers that allocate a throwaway run dir use it to tear that sandbox down
// deterministically, without depending on run context being present.
func (m *Manager) CloseWorkdir(ctx context.Context, workdir string) {
	key, _ := m.resolve(ctx, workdir)
	m.releaseKey(ctx, key)
}

// CloseAll tears down every live session. It runs on server shutdown so no
// per-intent container or network outlives the process.
func (m *Manager) CloseAll(ctx context.Context) {
	m.mu.Lock()
	all := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.sessions = map[string]*Session{}
	m.mu.Unlock()
	for _, s := range all {
		s.mu.Lock()
		s.refs = 0
		s.mu.Unlock()
		s.Close(ctx)
	}
}

// Live reports how many sandbox sessions the manager is tracking. It is used by
// shutdown checks and tests to prove no session (and so no container) is leaked.
func (m *Manager) Live() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// Session is one intent's sandbox. It creates its container lazily on the first
// command and falls back to host execution if the sandbox cannot start. Values
// are not copyable; the embedded mutex is held through every state transition.
type Session struct {
	key   string
	cfg   Config
	allow []string

	mu     sync.Mutex
	runner Runner
	tried  bool
	host   bool // a spawn failed; this run legitimately degrades to host execution
	closed bool // explicitly closed; Run must never execute again
	refs   int  // owners holding this session via Manager.Acquire
}

func (s *Session) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Run executes one command in the sandbox for this session's intent.
func (s *Session) Run(ctx context.Context, spec Spec) (Result, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Result{}, ErrSessionClosed
	}
	if !s.tried && !s.host {
		s.tried = true
		if s.cfg.Docker() {
			s.runner = newDockerRunner(s.cfg, s.key, s.allow)
		}
	}
	r := s.runner
	s.mu.Unlock()
	if r == nil {
		return hostRun(ctx, spec)
	}
	res, err := r.Run(ctx, spec)
	if err != nil && errors.Is(err, ErrSpawn) {
		log.Printf("[sandbox] %s: %v; falling back to host execution (no containment for this run)", s.key, err)
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = r.Close(context.Background())
			return Result{}, ErrSessionClosed
		}
		s.host = true
		s.runner = nil
		s.mu.Unlock()
		_ = r.Close(context.Background())
		return hostRun(ctx, spec)
	}
	return res, err
}

// ContainerName returns the intent's container name once it exists.
func (s *Session) ContainerName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dr, ok := s.runner.(*dockerRunner); ok {
		return dr.name
	}
	return ""
}

// Close tears down the sandbox and marks the session closed. It is idempotent,
// and a closed session never executes again — not even on the host.
func (s *Session) Close(ctx context.Context) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	r := s.runner
	s.runner = nil
	s.closed = true
	s.mu.Unlock()
	if r != nil {
		// Teardown must not be cancelled by a caller context that is already
		// done (the common case: the request ended).
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_ = r.Close(killCtx)
	}
}

// Run executes one command in the sandbox for ctx's intent; it is the entry point
// for tool implementations that do not carry the wrapped tool list.
func Run(ctx context.Context, spec Spec) (Result, error) {
	s := Default.Session(ctx, spec.Workdir)
	if s == nil {
		return hostRun(ctx, spec)
	}
	return s.Run(ctx, spec)
}

func CloseIntent(ctx context.Context) { Default.Close(ctx) }

// CloseAll tears down every live sandbox. Call it once on shutdown.
func CloseAll(ctx context.Context) { Default.CloseAll(ctx) }

// Enabled reports the effective execution mode: a saved podman_containment
// override when installed, otherwise ARTIFEX_SANDBOX_EXEC.
func Enabled() bool { return ConfigFromEnv().Docker() }

// hostEnvKeys are the host variables a fallback command may inherit. Everything
// else (tokens, API keys, DSNs) stays out: host execution is a containment
// regression, not an invitation to hand the command the server's secrets.
var hostEnvKeys = []string{
	"PATH", "HOME", "TMPDIR", "TMP", "TEMP",
	"LANG", "LC_ALL", "LC_CTYPE", "TZ", "USER", "LOGNAME", "SHELL", "TERM",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE",
	"NODE_EXTRA_CA_CERTS", "GIT_SSL_CAINFO",
}

// HostEnv builds the process environment for host execution: an allowlist of
// well-known runtime variables plus the caller's own spec.Env. Host secrets are
// never forwarded wholesale.
func HostEnv(spec []string) []string {
	env := make([]string, 0, len(hostEnvKeys)+len(spec))
	seen := make(map[string]bool, len(hostEnvKeys)+len(spec))
	for _, k := range hostEnvKeys {
		v, ok := os.LookupEnv(k)
		if !ok {
			continue
		}
		env = append(env, k+"="+v)
		seen[k] = true
	}
	for _, e := range spec {
		k, _, ok := strings.Cut(e, "=")
		if !ok || k == "" {
			continue
		}
		// A caller-supplied value wins over the inherited one.
		if seen[k] {
			for i, cur := range env {
				if ck, _, _ := strings.Cut(cur, "="); ck == k {
					env[i] = e
					break
				}
			}
			continue
		}
		seen[k] = true
		env = append(env, e)
	}
	if !seen["PATH"] {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")
	}
	return env
}

func hostRun(ctx context.Context, spec Spec) (Result, error) {
	sh := "bash"
	if _, err := exec.LookPath(sh); err != nil {
		sh = "sh"
	}
	args := []string{"-lc", spec.Command}
	if spec.Detach {
		return Result{}, fmt.Errorf("background execution requires the sandbox")
	}
	cctx := ctx
	var cancel context.CancelFunc
	if spec.Timeout > 0 {
		cctx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(cctx, sh, args...)
	if spec.Workdir != "" {
		cmd.Dir = spec.Workdir
	}
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	cmd.Env = HostEnv(spec.Env)
	out, err := cmd.CombinedOutput()
	res := Result{Output: string(out)}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitCode()
		} else {
			res.ExitCode = -1
		}
		if cctx.Err() == context.DeadlineExceeded {
			res.TimedOut = true
		}
	}
	return res, nil
}
