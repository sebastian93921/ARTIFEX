package server

import (
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sebastian93921/artifex/locale"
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

// browserEngine owns the stealth (Patchright) sidecar process lifecycle.
type browserEngine struct {
	ensureMu sync.Mutex
	mu       sync.Mutex
	cmd      *exec.Cmd
	done     chan struct{}
	log      *os.File
	stop     chan struct{}
	once     sync.Once
	lastErr  error
	lastFail time.Time
}

// browserEngineRetryCooldown rate-limits sidecar restarts so a broken install
// does not respawn Python on every MCP connect.
const browserEngineRetryCooldown = time.Minute

func newBrowserEngine() *browserEngine { return &browserEngine{stop: make(chan struct{})} }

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

// SetBrowserEngine validates and persists the engine, reconciles the browser MCP
// launch args, and starts/stops the sidecar. Callers rebuild agents afterwards so
// the MCP respawns with the new args.
func (m *Manager) SetBrowserEngine(engine string) error {
	normalized, err := normalizeBrowserEngine(engine)
	if err != nil {
		return err
	}
	if err := m.pg.SetSetting(settingBrowserEngine, normalized); err != nil {
		return err
	}
	m.syncBrowserMCPProxy()
	if normalized != browserEnginePatchright {
		m.stopBrowserEngine()
		log.Print(locale.Text(locale.ServerDefault(), "[browser-engine] Disabled; the browser MCP launches its own Chromium"))
		return nil
	}
	go func() {
		if err := m.EnsureBrowserEngine(); err != nil {
			log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Start failed: %v"), err)
		}
	}()
	return nil
}

// EnsureBrowserEngine starts the sidecar when patchright is selected and its CDP
// endpoint is not answering. No-op for the chromium engine.
func (m *Manager) EnsureBrowserEngine() error {
	if m.BrowserEngine() != browserEnginePatchright {
		return nil
	}
	// Serialize callers (parallel MCP connects, the watcher, settings save) so
	// only one start attempt runs and the rest observe its result.
	if m.engine != nil {
		m.engine.ensureMu.Lock()
		defer m.engine.ensureMu.Unlock()
	}
	if browserEngineHealthy() {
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
		if browserEngineHealthy() {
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
// directory log. It reports false when a process is already running (adopted,
// not duplicated).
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

// stopBrowserEngine terminates the sidecar process; the watcher keeps running.
func (m *Manager) stopBrowserEngine() {
	if m.engine == nil {
		return
	}
	m.engine.mu.Lock()
	cmd, done := m.engine.cmd, m.engine.done
	m.engine.cmd, m.engine.done = nil, nil
	m.engine.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(os.Interrupt)
	go func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
		}
	}()
	log.Print(locale.Text(locale.ServerDefault(), "[browser-engine] Stopped"))
}

// shutdownBrowserEngine stops the sidecar and the watcher; safe to call twice.
func (m *Manager) shutdownBrowserEngine() {
	if m.engine == nil {
		return
	}
	m.engine.once.Do(func() { close(m.engine.stop) })
	m.stopBrowserEngine()
}

// watchBrowserEngine restarts the sidecar after a crash while patchright is selected.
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
			if m.BrowserEngine() != browserEnginePatchright || browserEngineHealthy() {
				continue
			}
			if err := m.EnsureBrowserEngine(); err != nil {
				log.Printf(locale.Text(locale.ServerDefault(), "[browser-engine] Restart failed: %v"), err)
			}
		}
	}
}
