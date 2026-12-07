package server

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sebastian93921/artifex/locale"
	"github.com/sebastian93921/artifex/sandbox"
)

// Browser-engine values for the browser MCP (settings.browser_engine).
const (
	browserEngineChromium = "chromium"
	// browserEnginePatchright is the stealth engine's setting value; the name is
	// historical.
	browserEnginePatchright = "patchright"
	// browserCDPEndpoint is where the stealth sidecar exposes CDP.
	browserCDPEndpoint = "http://127.0.0.1:9222"
	browserEnginePort  = 9222
	// browserEngineScript is the sidecar entry point relative to the app directory.
	browserEngineScript  = "browser_engine/engine.py"
	browserEngineLogName = "browser_engine.log"

	browserEngineStartTimeout  = 45 * time.Second
	browserEnginePollInterval  = 500 * time.Millisecond
	browserEngineWatchInterval = 20 * time.Second

	// browserEngineRetryCooldown rate-limits host-sidecar restarts so a broken
	// install does not respawn Python on every MCP connect.
	browserEngineRetryCooldown = time.Minute

	// browserSandboxStartTimeout bounds one nested-browser start (image pull,
	// egress proxy and CDP relay are all inside it).
	browserSandboxStartTimeout = 2 * time.Minute
	// browserSandboxCloseTimeout bounds sandbox teardown. Teardown always runs on
	// a fresh background context so a cancelled caller cannot skip cleanup and
	// leak containers/networks.
	browserSandboxCloseTimeout = 30 * time.Second
	// browserEngineStopTimeout is how long a stop waits for a graceful host exit
	// before escalating to SIGKILL.
	browserEngineStopTimeout = 5 * time.Second
	// browserEngineKillTimeout bounds the wait after SIGKILL escalation.
	browserEngineKillTimeout = 3 * time.Second
	// browserEnginePortReleaseTimeout bounds the wait for :9222 to be released so
	// a replacement sidecar can bind it.
	browserEnginePortReleaseTimeout = 5 * time.Second
)

// browserEngineEnsure is installed by the manager so an MCP connect can bring the
// sidecar up on demand. Defaults to a no-op (engine disabled).
var browserEngineEnsure = func() error { return nil }

// normalizeBrowserEngine validates a browser_engine setting value. Empty selects
// patchright (the stealth default); every other value must name a supported engine.
func normalizeBrowserEngine(v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return browserEnginePatchright, nil
	case browserEngineChromium:
		return browserEngineChromium, nil
	case browserEnginePatchright:
		return browserEnginePatchright, nil
	}
	return "", locale.Errorf("browser engine must be %q or %q", browserEngineChromium, browserEnginePatchright)
}

// browserMCPLaunchArgs derives the browser MCP launch arguments for engine.
// Engine-owned flags are stripped first so switching engines never leaves stale
// flags behind. patchright attaches the MCP to the sidecar's CDP endpoint and
// ignores HTTPS errors there (the sidecar owns the capture-proxy egress);
// chromium launches its own browser and routes it through proxy when set.
func browserMCPLaunchArgs(base []string, engine, proxy string) []string {
	args := stripProxyArgs(stripBrowserEngineArgs(base))
	if sandbox.Enabled() {
		return append(args, "--cdp-endpoint", browserCDPEndpoint, "--ignore-https-errors")
	}
	if engine == browserEnginePatchright {
		return append(args, "--cdp-endpoint", browserCDPEndpoint, "--ignore-https-errors")
	}
	if proxy != "" {
		args = append(args, "--proxy-server", proxy)
	}
	return args
}

// stripBrowserEngineArgs removes --cdp-endpoint/--ignore-https-errors in both
// "--flag value" and "--flag=value" forms.
func stripBrowserEngineArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--cdp-endpoint":
			i++ // skip the endpoint value too
		case a == "--ignore-https-errors", strings.HasPrefix(a, "--cdp-endpoint="):
		default:
			out = append(out, a)
		}
	}
	return out
}

// browserEngineDaemonArgs renders the sidecar CLI arguments.
func browserEngineDaemonArgs(port int, proxy string) []string {
	args := []string{"--port", strconv.Itoa(port)}
	if proxy == "" {
		return append(args, "--no-proxy")
	}
	return append(args, "--proxy", proxy)
}

// sandboxBrowser is the part of *sandbox.Browser the manager drives. It is an
// interface so lifecycle tests can substitute a fake without Podman, a browser
// image, or a real CDP endpoint.
type sandboxBrowser interface {
	CDP() string
	Close(context.Context) error
}

// browserEngine owns the browser sidecar lifecycle for both modes: a host process
// (patchright) or a nested sandbox browser. Every start is stamped with a
// generation; a stop or a settings change bumps that generation and cancels the
// in-flight start, so a superseded start is closed immediately instead of being
// installed as the current artifact.
type browserEngine struct {
	// ensureMu serializes mode selection and reconciliation, so parallel MCP
	// connects, the watcher and settings saves cannot race a mode switch. Lock
	// order is ensureMu -> mu, never the reverse.
	ensureMu sync.Mutex
	// mu guards the owned artifacts (sandbox/cmd) and the generation/cancel pair.
	mu      sync.Mutex
	sandbox sandboxBrowser
	cmd     *exec.Cmd
	done    chan struct{}
	log     *os.File
	gen     uint64
	cancel  context.CancelFunc

	stop     chan struct{}
	once     sync.Once
	lastErr  error
	lastFail time.Time

	// seams are injectable side effects; a nil field selects the real
	// implementation. Tests assign them before use.
	probe        func() bool
	startSandbox func(context.Context, sandbox.Config, sandbox.BrowserOptions) (sandboxBrowser, error)
	waitPort     func(time.Duration) bool
	stopTimeout  time.Duration
}

func newBrowserEngine() *browserEngine { return &browserEngine{stop: make(chan struct{})} }

// cdpHealthy probes the shared CDP endpoint. It reports endpoint health only; a
// caller must also require that it owns the artifact answering there.
func (e *browserEngine) cdpHealthy() bool {
	if e.probe != nil {
		return e.probe()
	}
	return browserEngineHealthy()
}

// sandboxBrowserReady reports CDP health only when this manager owns a sandbox
// browser: a stray process answering on 9222 is not the sandbox engine's artifact.
func (e *browserEngine) sandboxBrowserReady() bool {
	e.mu.Lock()
	owned := e.sandbox != nil
	e.mu.Unlock()
	return owned && e.cdpHealthy()
}

// hostBrowserReady requires the host sidecar process this manager spawned. A
// sandbox browser publishing 9222 must never be adopted as the host engine.
func (e *browserEngine) hostBrowserReady() bool {
	e.mu.Lock()
	owned := e.cmd != nil
	e.mu.Unlock()
	return owned && e.cdpHealthy()
}

// ownsSandboxBrowser reports whether a sandbox browser is installed.
func (e *browserEngine) ownsSandboxBrowser() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sandbox != nil
}

// ownsHostProcess reports whether a host sidecar process is installed.
func (e *browserEngine) ownsHostProcess() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cmd != nil
}

// ownsAnyArtifact reports whether either mode's artifact is installed.
func (e *browserEngine) ownsAnyArtifact() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sandbox != nil || e.cmd != nil
}

// invalidate advances the generation so any in-flight start is superseded, and
// cancels it so it stops allocating containers promptly.
func (e *browserEngine) invalidate() {
	e.mu.Lock()
	e.gen++
	cancel := e.cancel
	e.cancel = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// beginSandboxStart captures the current generation and derives a cancelable
// start context. A concurrent invalidate/stop cancels it.
func (e *browserEngine) beginSandboxStart(parent context.Context) (uint64, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	e.mu.Lock()
	gen := e.gen
	e.cancel = cancel
	e.mu.Unlock()
	return gen, ctx, cancel
}

// endSandboxStart releases the start's cancel hook when it is still current.
func (e *browserEngine) endSandboxStart(gen uint64, cancel context.CancelFunc) {
	cancel()
	e.mu.Lock()
	if e.gen == gen {
		e.cancel = nil
	}
	e.mu.Unlock()
}

// superseded reports whether a stop or settings change advanced the generation
// past gen, i.e. whether this start's result no longer belongs to the manager.
func (e *browserEngine) superseded(gen uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.gen != gen
}

// installSandboxBrowser publishes a finished start only if no stop or settings
// change superseded it. A superseded result is closed immediately and never
// installed.
func (e *browserEngine) installSandboxBrowser(gen uint64, b sandboxBrowser) bool {
	e.mu.Lock()
	if e.gen != gen {
		e.mu.Unlock()
		closeSandboxBrowser(b)
		return false
	}
	old := e.sandbox
	e.sandbox = b
	e.mu.Unlock()
	if old != nil {
		closeSandboxBrowser(old)
	}
	return true
}

// startBrowserSandbox runs one nested browser start through the injectable seam.
func (e *browserEngine) startBrowserSandbox(ctx context.Context, cfg sandbox.Config, opts sandbox.BrowserOptions) (sandboxBrowser, error) {
	if e.startSandbox != nil {
		return e.startSandbox(ctx, cfg, opts)
	}
	b, err := sandbox.StartBrowser(ctx, cfg, opts)
	if err != nil || b == nil {
		return nil, err
	}
	return b, nil
}

// closeSandboxBrowser tears down a sandbox browser on a fresh background context:
// caller contexts are frequently already cancelled when cleanup runs.
func closeSandboxBrowser(b sandboxBrowser) {
	if b == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), browserSandboxCloseTimeout)
	defer cancel()
	if err := b.Close(ctx); err != nil {
		log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Sandbox teardown failed: %v"), err)
	}
}

// stopWait returns how long a stop waits for a graceful host exit.
func (e *browserEngine) stopWait() time.Duration {
	if e.stopTimeout > 0 {
		return e.stopTimeout
	}
	return browserEngineStopTimeout
}

// waitPortRelease waits for the CDP port to be bindable again so a replacement
// sidecar does not fail to listen. Tests substitute a recorder.
func (e *browserEngine) waitPortRelease(timeout time.Duration) bool {
	if e.waitPort != nil {
		return e.waitPort(timeout)
	}
	return waitBrowserPortRelease(timeout)
}

// BrowserEngine returns the selected browser engine (default patchright).
func (m *Manager) BrowserEngine() string {
	if m.pg == nil {
		return browserEngineChromium
	}
	v, _, _ := m.pg.GetSetting(settingBrowserEngine)
	engine, err := normalizeBrowserEngine(v)
	if err != nil {
		return browserEngineChromium
	}
	return engine
}

// SetBrowserRuntime persists the browser engine and/or containment overrides and
// reconciles the sidecar once. Both settings select the same artifact (host
// sidecar vs nested sandbox browser), so a combined PUT must not launch two
// competing reconciliations: one invalidate + one generation-guarded ensure run
// here, in order.
func (m *Manager) SetBrowserRuntime(engine *string, containment *bool) error {
	if engine != nil {
		normalized, err := normalizeBrowserEngine(*engine)
		if err != nil {
			return err
		}
		if err := m.pg.SetSetting(settingBrowserEngine, normalized); err != nil {
			return err
		}
	}
	if containment != nil {
		if err := m.pg.SetBool(settingPodmanContainment, *containment); err != nil {
			return err
		}
	}
	m.syncBrowserMCPProxy()
	// Invalidate synchronously, before the async pass, so a start that is already
	// running for the previous settings is cancelled and can never be installed.
	if m.engine != nil {
		m.engine.invalidate()
	}
	m.clearBrowserEngineFailure()
	go func() {
		if err := m.EnsureBrowserEngine(); err != nil {
			log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Start failed: %v"), err)
		}
	}()
	return nil
}

// SetBrowserEngine validates and persists the engine, reconciles the browser MCP
// launch args, and starts/stops the sidecar. Callers rebuild agents afterwards so
// the MCP respawns with the new args.
func (m *Manager) SetBrowserEngine(engine string) error {
	return m.SetBrowserRuntime(&engine, nil)
}

// EnsureBrowserEngine reconciles the sidecar with the persisted settings. Mode
// selection happens under ensureMu so the stop/start decision is made once and
// parallel callers observe its outcome instead of racing a mode switch.
func (m *Manager) EnsureBrowserEngine() error {
	e := m.engine
	if e == nil {
		return locale.NewError("browser engine is not initialized")
	}
	e.ensureMu.Lock()
	defer e.ensureMu.Unlock()
	if sandbox.Enabled() {
		return m.ensureSandboxBrowser()
	}
	return m.ensureHostBrowser()
}

// browserEngineReady is the cheap readiness pre-check the watcher uses: it counts
// only the artifact the selected mode owns.
func (m *Manager) browserEngineReady() bool {
	e := m.engine
	if e == nil {
		return true
	}
	if sandbox.Enabled() {
		return e.sandboxBrowserReady()
	}
	if m.BrowserEngine() != browserEnginePatchright {
		return true // nothing to run in host mode with the stock engine
	}
	return e.hostBrowserReady()
}

// ensureHostBrowser runs the sidecar on the host. The caller holds ensureMu.
func (m *Manager) ensureHostBrowser() error {
	e := m.engine
	// A sandbox browser installed by the previous mode is not the host engine's
	// artifact (and publishes the same CDP port): release it first.
	if e.ownsSandboxBrowser() {
		m.stopBrowserEngine()
	}
	if m.BrowserEngine() != browserEnginePatchright {
		if e.ownsHostProcess() {
			m.stopBrowserEngine()
		}
		m.clearBrowserEngineFailure()
		return nil
	}
	if e.hostBrowserReady() {
		m.clearBrowserEngineFailure()
		return nil
	}
	if err := m.browserEngineCooldown(); err != nil {
		return err
	}
	script := browserEngineScriptPath()
	if script == "" {
		err := locale.Errorf("browser engine script %s not found", browserEngineScript)
		m.noteBrowserEngineFailure(err)
		return err
	}
	python := m.browserEnginePython()
	if python == "" {
		err := locale.NewError("no Python interpreter found for the browser engine")
		m.noteBrowserEngineFailure(err)
		return err
	}
	started, err := m.spawnBrowserEngine(python, script, m.browserEngineProxy())
	if err != nil {
		m.noteBrowserEngineFailure(err)
		return err
	}
	if !started {
		// A sidecar is already running (and retrying) but has not opened CDP yet;
		// fail fast instead of stalling every MCP connect on a broken license.
		return locale.NewError("browser engine sidecar is running but its CDP endpoint is not ready; see browser_engine.log")
	}
	deadline := time.Now().Add(browserEngineStartTimeout)
	for time.Now().Before(deadline) {
		if e.hostBrowserReady() {
			m.clearBrowserEngineFailure()
			return nil
		}
		if !m.browserEngineRunning() {
			err := locale.Errorf("browser engine sidecar exited during startup; see %s", filepath.Join(m.dir, browserEngineLogName))
			m.noteBrowserEngineFailure(err)
			return err
		}
		time.Sleep(browserEnginePollInterval)
	}
	err = locale.Errorf("browser engine did not answer on %s", browserCDPEndpoint)
	m.noteBrowserEngineFailure(err)
	return err
}

// ensureSandboxBrowser runs the browser inside a nested sandbox container and
// exposes only its CDP port to the MCP client on loopback. The caller holds
// ensureMu.
func (m *Manager) ensureSandboxBrowser() error {
	e := m.engine
	if e.sandboxBrowserReady() {
		m.clearBrowserEngineFailure()
		return nil
	}
	// The host sidecar (or a sandbox browser that is no longer healthy) is not
	// this mode's artifact: release it, waiting for the port, before starting a
	// replacement on the same CDP port.
	if e.ownsAnyArtifact() {
		m.stopBrowserEngine()
	}
	cfg := sandbox.ConfigFromEnv()
	hosts := m.sandboxBrowserHosts()
	startCtx, cancelStart := context.WithTimeout(context.Background(), browserSandboxStartTimeout)
	defer cancelStart()
	gen, ctx, cancel := e.beginSandboxStart(startCtx)
	b, err := e.startBrowserSandbox(ctx, cfg, sandbox.BrowserOptions{
		Key: "mcp", Port: browserEnginePort, CACert: cfg.CACert, ExtraAllow: hosts,
	})
	e.endSandboxStart(gen, cancel)
	if err != nil {
		if e.superseded(gen) {
			// Cancelled by a mode switch or shutdown: a newer reconciliation owns
			// the state, and the failed start already cleaned up its own partials.
			return nil
		}
		return locale.Errorf("start sandboxed browser: %v", err)
	}
	if !e.installSandboxBrowser(gen, b) {
		// Superseded while starting: installSandboxBrowser closed the result.
		log.Print(locale.Text(locale.ServerDefault(), "[browser-engine] Discarded superseded sandbox browser"))
		return nil
	}
	m.clearBrowserEngineFailure()
	log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Started sandboxed browser at %s"), b.CDP())
	return nil
}

// sandboxBrowserHosts is the shared browser's egress scope: every registered
// target asset and task scope entry, plus the LLM gateway.
func (m *Manager) sandboxBrowserHosts() []string {
	if m.pg == nil {
		return nil
	}
	hosts, err := m.pg.SandboxAllHosts()
	if err != nil {
		log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] scope lookup failed: %v"), err)
	}
	return append(hosts, m.pg.LLMGatewayHosts()...)
}

// browserEngineRunning reports whether the sidecar process is alive.
func (m *Manager) browserEngineRunning() bool {
	if m.engine == nil {
		return false
	}
	m.engine.mu.Lock()
	defer m.engine.mu.Unlock()
	return m.engine.cmd != nil
}

func (m *Manager) browserEngineCooldown() error {
	if m.engine == nil {
		return nil
	}
	m.engine.mu.Lock()
	defer m.engine.mu.Unlock()
	if m.engine.lastErr != nil && time.Since(m.engine.lastFail) < browserEngineRetryCooldown {
		return m.engine.lastErr
	}
	return nil
}

func (m *Manager) noteBrowserEngineFailure(err error) {
	if m.engine == nil {
		return
	}
	m.engine.mu.Lock()
	m.engine.lastErr, m.engine.lastFail = err, time.Now()
	m.engine.mu.Unlock()
}

func (m *Manager) clearBrowserEngineFailure() {
	if m.engine == nil {
		return
	}
	m.engine.mu.Lock()
	m.engine.lastErr, m.engine.lastFail = nil, time.Time{}
	m.engine.mu.Unlock()
}

// browserEngineHealthy reports whether the sidecar answers on its CDP endpoint.
func browserEngineHealthy() bool {
	client := http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get(browserCDPEndpoint + "/json/version")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// waitBrowserPortRelease reports whether the CDP port became bindable within
// timeout. A replacement sidecar binds it immediately after teardown, so this
// prevents an "address already in use" start on a mode switch.
func waitBrowserPortRelease(timeout time.Duration) bool {
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(browserEnginePort))
	deadline := time.Now().Add(timeout)
	for {
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			_ = ln.Close()
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// browserEngineProxy returns the sidecar's egress proxy: the recording proxy when
// the traffic proxy is up (so capture keeps working), else the global proxy.
func (m *Manager) browserEngineProxy() string {
	if m.traffic != nil {
		return m.traffic.ProxyAddr()
	}
	return m.GlobalProxy()
}

// browserEnginePython resolves the interpreter that has patchright installed.
func (m *Manager) browserEnginePython() string {
	if m.pg != nil {
		if v, ok, _ := m.pg.GetSetting(settingPythonInterp); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return detectPython()
}

// browserEngineScriptPath locates the sidecar, preferring an explicit override,
// then the executable's directory (container layout), then the working directory.
func browserEngineScriptPath() string {
	if p := strings.TrimSpace(os.Getenv("ARTIFEX_BROWSER_ENGINE_SCRIPT")); p != "" {
		return p
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), browserEngineScript))
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, browserEngineScript))
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// spawnBrowserEngine starts the sidecar once, appending its output to the data
// directory log. It reports false when a process is already running (adopted, not
// duplicated).
func (m *Manager) spawnBrowserEngine(python, script, proxy string) (bool, error) {
	if m.engine == nil {
		return false, locale.NewError("browser engine is not initialized")
	}
	m.engine.mu.Lock()
	defer m.engine.mu.Unlock()
	if m.engine.cmd != nil {
		return false, nil
	}
	logPath := filepath.Join(m.dir, browserEngineLogName)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false, locale.Errorf("open browser engine log: %w", err)
	}
	args := append([]string{script}, browserEngineDaemonArgs(browserEnginePort, proxy)...)
	cmd := exec.Command(python, args...)
	cmd.Dir = filepath.Dir(filepath.Dir(script))
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return false, locale.Errorf("start browser engine: %w", err)
	}
	done := make(chan struct{})
	m.engine.cmd, m.engine.log, m.engine.done = cmd, logFile, done
	go func() {
		_ = cmd.Wait()
		m.engine.mu.Lock()
		if m.engine.cmd == cmd {
			m.engine.cmd, m.engine.log, m.engine.done = nil, nil, nil
		}
		m.engine.mu.Unlock()
		logFile.Close()
		close(done)
	}()
	log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Started %s (log %s)"), script, logPath)
	return true, nil
}

// waitForExit waits for done to close, returning false on timeout.
func waitForExit(done <-chan struct{}, timeout time.Duration) bool {
	if done == nil {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// stopBrowserEngine releases both artifacts and leaves the manager without an
// owned browser. It first invalidates any in-flight start (cancelling it), closes
// a sandbox browser on a fresh background context, then terminates the host
// sidecar: SIGINT, a bounded wait, escalation to SIGKILL, and finally a bounded
// wait for the CDP port so a replacement can bind it. The watcher keeps running.
func (m *Manager) stopBrowserEngine() {
	e := m.engine
	if e == nil {
		return
	}
	e.invalidate()
	e.mu.Lock()
	sb := e.sandbox
	e.sandbox = nil
	cmd, done := e.cmd, e.done
	e.cmd, e.done = nil, nil
	e.mu.Unlock()

	owned := sb != nil || (cmd != nil && cmd.Process != nil)
	if sb != nil {
		closeSandboxBrowser(sb)
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
		if !waitForExit(done, e.stopWait()) {
			_ = cmd.Process.Kill()
			if !waitForExit(done, browserEngineKillTimeout) {
				log.Print(locale.Text(locale.ServerDefault(), "[browser-engine] Sidecar did not exit after SIGKILL"))
			}
		}
	}
	if owned && !e.waitPortRelease(browserEnginePortReleaseTimeout) {
		log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] CDP port %d still busy after teardown"), browserEnginePort)
	}
	if owned {
		log.Print(locale.Text(locale.ServerDefault(), "[browser-engine] Stopped"))
	}
}

// shutdownBrowserEngine stops the sidecar and the watcher; safe to call twice.
func (m *Manager) shutdownBrowserEngine() {
	if m.engine == nil {
		return
	}
	m.engine.once.Do(func() { close(m.engine.stop) })
	m.stopBrowserEngine()
}

// watchBrowserEngine restarts the sidecar after a crash while the selected mode
// expects one.
func (m *Manager) watchBrowserEngine() {
	if m.engine == nil {
		return
	}
	ticker := time.NewTicker(browserEngineWatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.engine.stop:
			return
		case <-ticker.C:
			if m.browserEngineReady() {
				continue
			}
			if err := m.EnsureBrowserEngine(); err != nil {
				log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Restart failed: %v"), err)
			}
		}
	}
}
