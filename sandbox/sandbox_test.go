package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type intentCtxKey struct{}

// withIntent installs a test intent resolver and returns a context carrying key.
func withIntent(t *testing.T, key string) context.Context {
	t.Helper()
	prev := Intent
	Intent = func(ctx context.Context) (string, []string, bool) {
		k, _ := ctx.Value(intentCtxKey{}).(string)
		return k, nil, k != ""
	}
	t.Cleanup(func() { Intent = prev })
	return context.WithValue(context.Background(), intentCtxKey{}, key)
}

// TestHostRunDoesNotForwardHostSecrets covers the containment-regression path:
// when the sandbox cannot start, the command runs on the host, and it must not
// inherit the server's environment. Only the spec's own variables are added.
func TestHostRunDoesNotForwardHostSecrets(t *testing.T) {
	t.Setenv("ARTIFEX_TEST_HOST_SECRET", "sk-live-should-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-should-not-leak")
	t.Setenv("PGPASSWORD", "db-should-not-leak")

	res, err := hostRun(context.Background(), Spec{
		Command: `printf '%s|%s|%s|%s|%s' "${ARTIFEX_TEST_HOST_SECRET-absent}" "${AWS_SECRET_ACCESS_KEY-absent}" "${PGPASSWORD-absent}" "${TOOL_TARGET-absent}" "${PATH:+path}"`,
		Workdir: t.TempDir(),
		Env:     []string{"TOOL_TARGET=example.com"},
	})
	if err != nil {
		t.Fatalf("hostRun: %v", err)
	}
	if got, want := strings.TrimSpace(res.Output), "absent|absent|absent|example.com|path"; got != want {
		t.Fatalf("host env = %q, want %q", got, want)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit code %d: %s", res.ExitCode, res.Output)
	}
}

// Intentional host mode (containment disabled) must be as tight as the fallback.
func TestHostModeSessionDoesNotForwardHostSecrets(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	t.Setenv("ARTIFEX_TEST_HOST_SECRET", "sk-live-should-not-leak")

	s := &Session{key: "host-mode", cfg: Config{Mode: ModeHost}}
	res, err := s.Run(context.Background(), Spec{
		Command: `printf '%s|%s' "${ARTIFEX_TEST_HOST_SECRET-absent}" "${SPEC_ONLY-absent}"`,
		Workdir: t.TempDir(),
		Env:     []string{"SPEC_ONLY=yes"},
	})
	if err != nil {
		t.Fatalf("host-mode run: %v", err)
	}
	if got, want := strings.TrimSpace(res.Output), "absent|yes"; got != want {
		t.Fatalf("host mode env = %q, want %q", got, want)
	}
}

// A closed session must not execute anything — least of all on the host.
func TestSessionRunAfterCloseNeverExecutes(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	s := &Session{key: "closed", cfg: Config{Mode: ModeHost}}
	s.Close(context.Background())

	_, err := s.Run(context.Background(), Spec{Command: "touch " + marker, Workdir: dir})
	if !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Run after Close error = %v, want %v", err, ErrSessionClosed)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("a closed session executed the command on the host")
	}
	// Close stays idempotent.
	s.Close(context.Background())
}

// A spawn failure records the fallback; Close must still win for later calls.
func TestSessionRunAfterCloseNeverFallsBackToHost(t *testing.T) {
	cfg := Config{Mode: ModeDocker, CLI: filepath.Join(t.TempDir(), "no-such-podman")}
	s := &Session{key: "fallback-then-close", cfg: cfg}

	res, err := s.Run(context.Background(), Spec{Command: "echo first-run", Workdir: t.TempDir()})
	if err != nil {
		t.Fatalf("fallback run: %v", err)
	}
	if !strings.Contains(res.Output, "first-run") || !s.host {
		t.Fatalf("expected a host fallback, got %+v (host=%v)", res, s.host)
	}
	s.Close(context.Background())
	if _, err := s.Run(context.Background(), Spec{Command: "echo second-run", Workdir: t.TempDir()}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Run after Close = %v, want %v", err, ErrSessionClosed)
	}
}

type closeOnSpawnErrorRunner struct{ s *Session }

func (r closeOnSpawnErrorRunner) Run(context.Context, Spec) (Result, error) {
	r.s.Close(context.Background())
	return Result{}, ErrSpawn
}
func (r closeOnSpawnErrorRunner) Close(context.Context) error { return nil }

func TestSessionCloseConcurrentWithSpawnErrorDoesNotRunHost(t *testing.T) {
	s := &Session{key: "close-during-spawn-error", cfg: Config{Mode: ModeDocker}}
	s.tried = true
	s.runner = closeOnSpawnErrorRunner{s: s}
	if _, err := s.Run(context.Background(), Spec{Command: "touch should-not-run"}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Run with Close concurrent with ErrSpawn = %v, want %v", err, ErrSessionClosed)
	}
}

// Two owners sharing a task/intent key must not tear down each other's sandbox:
// the first release is a no-op, the last one closes it.
func TestSharedOwnershipClosesOnLastRelease(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	ctx := withIntent(t, "task7")
	m := &Manager{}

	first := m.Acquire(ctx, "")
	second := m.Acquire(ctx, "")
	if first == nil || second == nil {
		t.Fatal("Acquire returned nil for a live intent")
	}
	if first != second {
		t.Fatal("two owners of the same key got different sessions")
	}
	if m.Release(ctx, first) {
		t.Fatal("first release reported a teardown of a shared sandbox")
	}
	if first.isClosed() {
		t.Fatal("first release closed a sandbox another owner still holds")
	}
	if _, err := second.Run(ctx, Spec{Command: "true", Workdir: t.TempDir()}); err != nil {
		t.Fatalf("shared session unusable after a peer release: %v", err)
	}
	if last := m.Release(ctx, second); !last {
		t.Fatal("last release did not report the teardown")
	}
	if !second.isClosed() {
		t.Fatal("last release did not close the sandbox")
	}
	if _, err := second.Run(ctx, Spec{Command: "true", Workdir: t.TempDir()}); !errors.Is(err, ErrSessionClosed) {
		t.Fatalf("Run after last release = %v, want %v", err, ErrSessionClosed)
	}
	if n := m.Live(); n != 0 {
		t.Fatalf("Live() = %d after last release, want 0", n)
	}
	// A later acquire starts from a clean session rather than the closed one.
	fresh := m.Acquire(ctx, "")
	if fresh == nil || fresh.isClosed() {
		t.Fatal("Acquire after teardown did not produce a fresh session")
	}
	m.Release(ctx, fresh)
}

// Releasing a session nobody acquired is a no-op: an unrefcounted Session is
// owned by the Manager and only Close/CloseAll tear it down.
func TestReleaseWithoutAcquireIsNoop(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	ctx := withIntent(t, "task8")
	m := &Manager{}
	s := m.Session(ctx, "")
	if s == nil {
		t.Fatal("Session returned nil")
	}
	if m.Release(ctx, s) {
		t.Fatal("Release closed a session that was never acquired")
	}
	if s.isClosed() {
		t.Fatal("Release closed an unrefcounted session")
	}
	m.Close(ctx)
	if !s.isClosed() {
		t.Fatal("Close did not tear down the intent's session")
	}
	if m.Live() != 0 {
		t.Fatalf("Live() = %d after Close, want 0", m.Live())
	}
}

func TestCloseAllTearsDownEverySession(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	m := &Manager{}
	a := m.Acquire(withIntent(t, "taskA"), "")
	b := m.Acquire(withIntent(t, "taskB"), "")
	if a == nil || b == nil {
		t.Fatal("Acquire returned nil")
	}
	if n := m.Live(); n != 2 {
		t.Fatalf("Live() = %d, want 2", n)
	}
	m.CloseAll(context.Background())
	if !a.isClosed() || !b.isClosed() {
		t.Fatal("CloseAll left a session open")
	}
	if n := m.Live(); n != 0 {
		t.Fatalf("Live() = %d after CloseAll, want 0", n)
	}
}

// TestWorkdirScratchDirsAreCreated covers the happy path of the run-dir scratch
// layout the sandbox mounts.
func TestWorkdirScratchDirsAreCreated(t *testing.T) {
	work := t.TempDir()
	if err := ensureWorkdir(work); err != nil {
		t.Fatalf("ensureWorkdir: %v", err)
	}
	for _, sub := range sandboxSubdirs {
		info, err := os.Stat(filepath.Join(work, sub))
		if err != nil || !info.IsDir() {
			t.Fatalf("%s was not created: %v", sub, err)
		}
	}
}

// A symlinked scratch dir must fail closed instead of creating anything outside
// the run dir.
func TestEnsureWorkdirRejectsSymlinkedScratchDir(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	work := filepath.Join(base, "work")
	for _, d := range []string{outside, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(work, ".tools")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := ensureWorkdir(work); err == nil {
		t.Fatal("ensureWorkdir followed a symlinked .tools out of the run dir")
	}
	ents, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Fatalf("wrote %d entries outside the run dir", len(ents))
	}
}

// TestParallelFirstUseStartsOneSandbox proves first-use bring-up is serialized:
// two tools starting on the same turn must create the network, proxy and
// container exactly once (no name-collision fallback, no double rm/start).
func TestParallelFirstUseStartsOneSandbox(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "cli.log")
	cliPath := filepath.Join(dir, "fake-cli.sh")
	script := `#!/bin/sh
echo "$*" >> "` + logPath + `"
case "$1" in
  info) echo arm64 ;;
  inspect) echo true ;;
  logs) echo "egress proxy listening" ;;
esac
exit 0
`
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	s := &Session{key: "parallel-first-use", cfg: Config{
		Mode:      ModeDocker,
		CLI:       cliPath,
		Image:     "test-image",
		EgressBin: "/bin/sh",
		Memory:    "2g",
		CPUs:      "1",
		Pids:      "256",
	}}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.Run(context.Background(), Spec{Command: "echo hi", Workdir: work, Timeout: 10 * time.Second})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent run %d: %v", i, err)
		}
	}
	if s.host {
		t.Fatal("concurrent first use fell back to host execution")
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var creates, starts, networks int
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		switch {
		case strings.HasPrefix(line, "create "):
			creates++
		case strings.HasPrefix(line, "start "):
			starts++
		case strings.HasPrefix(line, "network create --internal"):
			networks++
		}
	}
	if creates != 1 || starts != 1 || networks != 1 {
		t.Fatalf("first use was not serialized: creates=%d starts=%d networks=%d\n%s", creates, starts, networks, raw)
	}
}

// Containment can be toggled on after the tools were built, so the run's cleanup
// must still tear down a lazily created session — but never one another owner
// holds.
func TestReleaseOwnerClosesOnlyUnownedSessions(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	ctx := withIntent(t, "task9")
	m := &Manager{}

	m.ReleaseOwner(ctx, nil) // nothing created yet: a no-op
	if n := m.Live(); n != 0 {
		t.Fatalf("Live() = %d with no session, want 0", n)
	}

	lazy := m.Session(ctx, "")
	if lazy == nil {
		t.Fatal("Session returned nil")
	}
	m.ReleaseOwner(ctx, nil)
	if !lazy.isClosed() {
		t.Fatal("cleanup left a lazily created session open")
	}

	first := m.Acquire(ctx, "")
	second := m.Acquire(ctx, "")
	if first == nil || second == nil {
		t.Fatal("Acquire returned nil")
	}
	m.ReleaseOwner(ctx, nil)
	if first.isClosed() {
		t.Fatal("cleanup closed a sandbox an owner still holds")
	}
	m.ReleaseOwner(ctx, first)
	if first.isClosed() {
		t.Fatal("first owner's release closed a shared sandbox")
	}
	m.ReleaseOwner(ctx, second)
	if !second.isClosed() {
		t.Fatal("last owner's release did not close the sandbox")
	}
}

// TestMTUUpstreamNetwork pins the MTU escape hatch: with ARTIFEX_SANDBOX_MTU set
// the egress proxy joins a per-sandbox network created at that MTU instead of the
// shared "podman" network, and the network is removed with the sandbox.
func TestMTUUpstreamNetwork(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "cli.log")
	cliPath := filepath.Join(dir, "fake-cli.sh")
	script := `#!/bin/sh
echo "$*" >> "` + logPath + `"
case "$1" in
  info) echo arm64 ;;
  inspect) echo true ;;
  logs) echo "egress proxy listening" ;;
esac
exit 0
`
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := &Session{key: "mtu-upstream", cfg: Config{
		Mode:      ModeDocker,
		CLI:       cliPath,
		Image:     "test-image",
		EgressBin: "/bin/sh",
		MTU:       "1280",
	}}
	if _, err := s.Run(ctx, Spec{Command: "echo hi", Workdir: t.TempDir(), Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("run: %v", err)
	}
	s.Close(ctx)

	sum := sha256.Sum256([]byte("mtu-upstream"))
	slug := "artifex-sbx-" + hex.EncodeToString(sum[:6])
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logs := string(raw)
	for _, want := range []string{
		"network create --opt mtu=1280 " + slug + "-up",
		"network connect " + slug + "-up " + slug + "-egress",
		"network rm " + slug + "-up",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing %q in cli log:\n%s", want, logs)
		}
	}
	if strings.Contains(logs, "network connect podman ") {
		t.Fatalf("MTU sandbox joined the shared podman network:\n%s", logs)
	}
}

// Without an MTU cap the proxy keeps the historical shared upstream network.
func TestDefaultUpstreamNetwork(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "cli.log")
	cliPath := filepath.Join(dir, "fake-cli.sh")
	script := `#!/bin/sh
echo "$*" >> "` + logPath + `"
case "$1" in
  info) echo arm64 ;;
  inspect) echo true ;;
  logs) echo "egress proxy listening" ;;
esac
exit 0
`
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := &Session{key: "default-upstream", cfg: Config{
		Mode:      ModeDocker,
		CLI:       cliPath,
		Image:     "test-image",
		EgressBin: "/bin/sh",
	}}
	if _, err := s.Run(ctx, Spec{Command: "echo hi", Workdir: t.TempDir(), Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("run: %v", err)
	}
	s.Close(ctx)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "network connect podman artifex-sbx-") {
		t.Fatalf("default sandbox did not join the shared podman network:\n%s", raw)
	}
	if strings.Contains(string(raw), "--opt mtu=") {
		t.Fatalf("default sandbox created an MTU-capped network:\n%s", raw)
	}
}
