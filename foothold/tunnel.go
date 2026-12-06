package foothold

// ssh -D egress tunnels. A foothold used as an exit node changes the source IP
// and network geography of everything the agent sends, which is the point of the
// registry: later tasks borrow a compromised host's vantage point instead of
// exposing new infrastructure. The tunnel is deliberately local-only
// (127.0.0.1) and short-lived; Tunnels keeps at most one per task and reaps
// exited processes.

import (
	"context"
	"fmt"
	"log"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tunnel is one live socks5 listener backed by `ssh -D`.
type Tunnel struct {
	TaskID     int64
	FootholdID int64
	Addr       string // 127.0.0.1:port
	ProxyURL   string // socks5://127.0.0.1:port
	StartedAt  time.Time

	cmd    *exec.Cmd
	cancel context.CancelFunc
}

// Tunnels owns per-task egress tunnels.
type Tunnels struct {
	mu     sync.Mutex
	byTask map[int64]*Tunnel
}

// NewTunnels returns an empty manager.
func NewTunnels() *Tunnels { return &Tunnels{byTask: map[int64]*Tunnel{}} }

// PickFreePort asks the kernel for an unused loopback port.
func PickFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// Start opens (or replaces) the task's egress tunnel through one foothold.
// SSH access with a key reference is required: password-only rows cannot be
// tunneled non-interactively and are rejected with a clear message.
func (tm *Tunnels) Start(ctx context.Context, taskID, footholdID int64, t Target) (*Tunnel, error) {
	if taskID <= 0 {
		return nil, fmt.Errorf("tunnel requires a task id")
	}
	if !strings.EqualFold(strings.TrimSpace(t.AccessKind), "ssh") && !strings.EqualFold(strings.TrimSpace(t.BeatProtocol), "ssh") {
		return nil, fmt.Errorf("foothold %d is %s, not ssh; only ssh footholds can serve as socks egress", footholdID, t.AccessKind)
	}
	if strings.TrimSpace(t.AuthRef) == "" {
		return nil, fmt.Errorf("foothold %d has no ssh key reference; password-only access cannot be tunneled non-interactively", footholdID)
	}
	if strings.TrimSpace(t.AccessUser) == "" {
		return nil, fmt.Errorf("foothold %d has no ssh user recorded", footholdID)
	}
	port, err := PickFreePort()
	if err != nil {
		return nil, fmt.Errorf("allocate local port: %w", err)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))

	// The tunnel must outlive the request/tool call that started it; only Stop()
	// cancels it. WithoutCancel keeps context values (logging/tracing) but drops
	// the caller's cancellation, which otherwise kills ssh as soon as an HTTP
	// handler returns.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	args := []string{
		"-N",
		"-D", addr,
		"-p", strconv.Itoa(t.port(22)),
		"-i", t.AuthRef,
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ConnectTimeout=8",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		"-o", "LogLevel=ERROR",
		t.AccessUser + "@" + t.host(),
	}
	cmd := exec.CommandContext(runCtx, "ssh", args...)
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start ssh -D: %w", err)
	}
	tun := &Tunnel{
		TaskID: taskID, FootholdID: footholdID, Addr: addr,
		ProxyURL: "socks5://" + addr, StartedAt: time.Now(),
		cmd: cmd, cancel: cancel,
	}
	// Wait for the socks listener (or early exit) within a bounded window.
	if !waitSocksReady(runCtx, addr, cmd, 8*time.Second) {
		cancel()
		_ = cmd.Wait()
		return nil, fmt.Errorf("ssh -D did not open %s within 8s", addr)
	}

	tm.mu.Lock()
	old := tm.byTask[taskID]
	tm.byTask[taskID] = tun
	tm.mu.Unlock()
	if old != nil {
		old.Stop()
	}
	go func() {
		err := cmd.Wait()
		if err != nil && runCtx.Err() == nil {
			log.Printf("[foothold] tunnel for task %d via foothold %d exited: %v", taskID, footholdID, err)
		}
		tm.mu.Lock()
		if tm.byTask[taskID] == tun {
			delete(tm.byTask, taskID)
		}
		tm.mu.Unlock()
	}()
	return tun, nil
}

// waitSocksReady polls the local port until it accepts or the process dies.
func waitSocksReady(ctx context.Context, addr string, cmd *exec.Cmd, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return false
		}
		conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
		time.Sleep(150 * time.Millisecond)
	}
	return false
}

// ProxyFor returns the socks5 URL for a task, or "" when it has no tunnel.
func (tm *Tunnels) ProxyFor(taskID int64) string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	if t, ok := tm.byTask[taskID]; ok {
		return t.ProxyURL
	}
	return ""
}

// Get returns the tunnel view for a task.
func (tm *Tunnels) Get(taskID int64) *Tunnel {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return tm.byTask[taskID]
}

// Stop tears down one task's tunnel. Returns whether one was running.
func (tm *Tunnels) Stop(taskID int64) bool {
	tm.mu.Lock()
	t := tm.byTask[taskID]
	delete(tm.byTask, taskID)
	tm.mu.Unlock()
	if t == nil {
		return false
	}
	t.Stop()
	return true
}

// StopFoothold tears down every tunnel that goes through one foothold.
func (tm *Tunnels) StopFoothold(footholdID int64) int {
	tm.mu.Lock()
	var hit []*Tunnel
	for taskID, t := range tm.byTask {
		if t.FootholdID == footholdID {
			hit = append(hit, t)
			delete(tm.byTask, taskID)
		}
	}
	tm.mu.Unlock()
	for _, t := range hit {
		t.Stop()
	}
	return len(hit)
}

// StopAll tears down every tunnel (server shutdown / engagement end).
func (tm *Tunnels) StopAll() int {
	tm.mu.Lock()
	all := tm.byTask
	tm.byTask = map[int64]*Tunnel{}
	tm.mu.Unlock()
	for _, t := range all {
		t.Stop()
	}
	return len(all)
}

// Stop cancels the tunnel process.
func (t *Tunnel) Stop() {
	if t == nil {
		return
	}
	if t.cancel != nil {
		t.cancel()
	}
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
}

// View is the JSON shape the API/UI needs.
type View struct {
	TaskID     int64     `json:"task_id"`
	FootholdID int64     `json:"foothold_id"`
	Addr       string    `json:"addr"`
	ProxyURL   string    `json:"proxy_url"`
	StartedAt  time.Time `json:"started_at"`
}

// Snapshot lists live tunnels.
func (tm *Tunnels) Snapshot() []View {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	out := make([]View, 0, len(tm.byTask))
	for _, t := range tm.byTask {
		out = append(out, View{TaskID: t.TaskID, FootholdID: t.FootholdID, Addr: t.Addr, ProxyURL: t.ProxyURL, StartedAt: t.StartedAt})
	}
	return out
}
