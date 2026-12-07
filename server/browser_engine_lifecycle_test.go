package server

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sebastian93921/artifex/sandbox"
)

// fakeSandboxBrowser stands in for *sandbox.Browser so lifecycle tests need no
// Podman, browser image or real CDP endpoint.
type fakeSandboxBrowser struct {
	mu     sync.Mutex
	closes int
	// closeCtxErr records whether Close was handed a live context, and whether it
	// carried a deadline: teardown must never inherit a cancelled caller context.
	closeCtxErr      error
	closeHadDeadline bool
}

func (f *fakeSandboxBrowser) CDP() string { return browserCDPEndpoint }

func (f *fakeSandboxBrowser) Close(ctx context.Context) error {
	_, hasDeadline := ctx.Deadline()
	f.mu.Lock()
	f.closes++
	f.closeCtxErr = ctx.Err()
	f.closeHadDeadline = hasDeadline
	f.mu.Unlock()
	return nil
}

func (f *fakeSandboxBrowser) state() (closes int, ctxErr error, deadline bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes, f.closeCtxErr, f.closeHadDeadline
}

// sandboxTestManager returns a Manager whose engine uses fake seams and whose
// effective mode is the container sandbox.
func sandboxTestManager(t *testing.T, probe func() bool) (*Manager, *browserEngine) {
	t.Helper()
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "docker")
	restore := sandbox.SetEnabledOverride(nil) // neutralize a persisted setting
	t.Cleanup(restore)

	m := &Manager{engine: newBrowserEngine()}
	m.engine.probe = probe
	m.engine.waitPort = func(time.Duration) bool { return true }
	m.engine.stopTimeout = 250 * time.Millisecond
	return m, m.engine
}

// A healthy endpoint is not enough: sandbox mode only short-circuits when this
// manager owns the sandbox browser answering there.
func TestEnsureSandboxBrowserRequiresOwnedArtifact(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return true })
	var starts atomic.Int32
	e.startSandbox = func(ctx context.Context, _ sandbox.Config, _ sandbox.BrowserOptions) (sandboxBrowser, error) {
		starts.Add(1)
		return &fakeSandboxBrowser{}, nil
	}

	if e.sandboxBrowserReady() {
		t.Fatal("sandboxBrowserReady() = true with a healthy endpoint but no owned sandbox browser")
	}
	if err := m.EnsureBrowserEngine(); err != nil {
		t.Fatalf("EnsureBrowserEngine: %v", err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("start count = %d, want 1 (a foreign endpoint must not be adopted)", got)
	}
	if !e.ownsSandboxBrowser() {
		t.Fatal("sandbox browser was not installed")
	}
	// Now that the artifact is owned and healthy, a second ensure is a no-op.
	if err := m.EnsureBrowserEngine(); err != nil {
		t.Fatalf("second EnsureBrowserEngine: %v", err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("start count after second ensure = %d, want 1", got)
	}
}

// A settings change or shutdown invalidates the generation while a start is in
// flight: the finished result is closed immediately and never installed.
func TestEnsureSandboxBrowserDiscardsSupersededStart(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return false })
	started := make(chan struct{})
	release := make(chan struct{})
	var (
		startedOnce sync.Once
		superseded  atomic.Bool
		fake        = &fakeSandboxBrowser{}
		startErr    error
	)
	e.startSandbox = func(ctx context.Context, _ sandbox.Config, _ sandbox.BrowserOptions) (sandboxBrowser, error) {
		startedOnce.Do(func() { close(started) })
		<-release
		// A cancelled start still cleans up its own partials; here it returns a
		// handle so the install path is exercised too.
		select {
		case <-ctx.Done():
			superseded.Store(true)
		default:
		}
		if startErr != nil {
			return nil, startErr
		}
		return fake, nil
	}

	done := make(chan error, 1)
	go func() { done <- m.EnsureBrowserEngine() }()
	<-started
	// Toggle-off/Close path: invalidate, then let the start finish successfully.
	e.invalidate()
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("EnsureBrowserEngine after invalidation: %v", err)
	}
	if e.ownsSandboxBrowser() {
		t.Fatal("superseded sandbox browser was installed; it must be discarded")
	}
	closes, ctxErr, deadline := fake.state()
	if closes != 1 {
		t.Fatalf("superseded browser Close calls = %d, want 1", closes)
	}
	if ctxErr != nil {
		t.Fatalf("Close got a cancelled context: %v", ctxErr)
	}
	if !deadline {
		t.Fatal("Close got a context without a deadline; teardown must be bounded")
	}
	if !superseded.Load() {
		t.Fatal("invalidate did not cancel the in-flight start context")
	}
}

// installSandboxBrowser is the single ownership gate: a stale generation is
// closed, a current one is published.
func TestInstallSandboxBrowserGenerationGate(t *testing.T) {
	_, e := sandboxTestManager(t, func() bool { return false })

	stale := &fakeSandboxBrowser{}
	gen := e.gen
	e.invalidate()
	if e.installSandboxBrowser(gen, stale) {
		t.Fatal("installSandboxBrowser accepted a superseded generation")
	}
	if e.ownsSandboxBrowser() {
		t.Fatal("superseded browser was installed")
	}
	if closes, _, _ := stale.state(); closes != 1 {
		t.Fatalf("superseded browser Close calls = %d, want 1", closes)
	}

	current := &fakeSandboxBrowser{}
	if !e.installSandboxBrowser(e.gen, current) {
		t.Fatal("installSandboxBrowser rejected the current generation")
	}
	if !e.ownsSandboxBrowser() {
		t.Fatal("current browser was not installed")
	}
}

// startHelperSidecar launches a SIGINT-ignoring shell helper. It does not use
// the test binary itself: the package TestMain takes a PostgreSQL advisory lock,
// which a child would otherwise block on before printing its readiness line.
func startHelperSidecar(t *testing.T) *exec.Cmd {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pr.Close()
	cmd := exec.Command("sh", "-c", "trap '' INT; echo ready; exec sleep 30")
	cmd.Stdout = pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		t.Fatalf("start helper process: %v", err)
	}
	pw.Close()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "ready" {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		t.Fatalf("helper process not ready: %q %v", line, err)
	}
	return cmd
}

// stopBrowserEngine must wait for the host sidecar, escalate to SIGKILL when it
// ignores SIGINT, and then wait for the CDP port before a replacement starts.
func TestStopBrowserEngineEscalatesAndWaitsForPort(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return true })
	var portWaits atomic.Int32
	e.waitPort = func(time.Duration) bool {
		portWaits.Add(1)
		return true
	}
	e.stopTimeout = 150 * time.Millisecond

	cmd := startHelperSidecar(t)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	e.mu.Lock()
	e.cmd, e.done = cmd, done
	e.mu.Unlock()

	stopStart := time.Now()
	m.stopBrowserEngine()
	elapsed := time.Since(stopStart)

	if e.ownsHostProcess() {
		t.Fatal("host sidecar still installed after stop")
	}
	select {
	case <-done:
	default:
		t.Fatal("stopBrowserEngine returned before the host sidecar exited")
	}
	if cmd.ProcessState == nil || cmd.ProcessState.Success() {
		t.Fatalf("host sidecar was not reaped by SIGKILL escalation: %v", cmd.ProcessState)
	}
	if portWaits.Load() == 0 {
		t.Fatal("stopBrowserEngine did not wait for the CDP port to be released")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("stop took %s; escalation is not bounded", elapsed)
	}
}

// With nothing owned there is nothing to kill and no reason to wait on the port.
func TestStopBrowserEngineNoopWithoutArtifacts(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return true })
	var portWaits atomic.Int32
	e.waitPort = func(time.Duration) bool {
		portWaits.Add(1)
		return true
	}
	gen := e.gen
	m.stopBrowserEngine()
	if e.gen == gen {
		t.Fatal("stopBrowserEngine did not advance the generation")
	}
	if portWaits.Load() != 0 {
		t.Fatal("stopBrowserEngine waited on the CDP port with nothing owned")
	}
}

// Switching from host to sandbox mode must release the host artifact (waiting for
// the port) before the sandbox start runs on the same CDP port.
func TestEnsureSandboxBrowserStopsHostArtifactFirst(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return true })
	var order []string
	var orderMu sync.Mutex
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}
	e.waitPort = func(time.Duration) bool {
		record("port-release")
		return true
	}
	e.startSandbox = func(context.Context, sandbox.Config, sandbox.BrowserOptions) (sandboxBrowser, error) {
		record("start")
		return &fakeSandboxBrowser{}, nil
	}

	cmd := exec.Command("sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	e.mu.Lock()
	e.cmd, e.done = cmd, done
	e.mu.Unlock()

	if err := m.EnsureBrowserEngine(); err != nil {
		t.Fatalf("EnsureBrowserEngine: %v", err)
	}
	orderMu.Lock()
	got := append([]string(nil), order...)
	orderMu.Unlock()
	if len(got) != 2 || got[0] != "port-release" || got[1] != "start" {
		t.Fatalf("reconcile order = %v, want [port-release start]", got)
	}
	if e.ownsHostProcess() {
		t.Fatal("host sidecar survived the switch to sandbox mode")
	}
	if !e.ownsSandboxBrowser() {
		t.Fatal("sandbox browser was not installed after the switch")
	}
}

// A start error on a live context is reported, and no browser is installed.
func TestEnsureSandboxBrowserReportsStartFailure(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return false })
	boom := errors.New("podman unavailable")
	e.startSandbox = func(context.Context, sandbox.Config, sandbox.BrowserOptions) (sandboxBrowser, error) {
		return nil, boom
	}
	if err := m.EnsureBrowserEngine(); err == nil {
		t.Fatal("EnsureBrowserEngine succeeded despite a start failure")
	}
	if e.ownsSandboxBrowser() {
		t.Fatal("failed start installed a browser")
	}
}

// browserEngineReady counts only the owned artifact for the selected mode.
func TestBrowserEngineReadyRequiresOwnership(t *testing.T) {
	m, e := sandboxTestManager(t, func() bool { return true })
	if m.browserEngineReady() {
		t.Fatal("browserEngineReady() = true with a healthy endpoint but no owned artifact")
	}
	if !e.installSandboxBrowser(e.gen, &fakeSandboxBrowser{}) {
		t.Fatal("could not install the fake browser")
	}
	if !m.browserEngineReady() {
		t.Fatal("browserEngineReady() = false with an owned, healthy sandbox browser")
	}
	e.probe = func() bool { return false }
	if m.browserEngineReady() {
		t.Fatal("browserEngineReady() = true with an owned but unhealthy sandbox browser")
	}
}
