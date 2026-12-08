package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	sandboxLabel  = "artifex.sandbox"
	proxyPort     = "3128"
	outputCharCap = 400_000

	// sandboxLogDir is where background task logs land inside the sandbox. The
	// run dir is mounted at /work (and at its host path), so the model must be
	// handed a path that is meaningful from inside the sandbox.
	sandboxLogDir = "/work/.sandbox"
)

// sandboxSubdirs are the run-dir scratch directories the sandbox expects to
// exist: tool scripts, background logs, container HOME and caches.
var sandboxSubdirs = []string{".tools", ".sandbox", ".home", ".cache"}

// ensureWorkdir creates the run dir and its scratch subdirectories through
// os.Root, which refuses to traverse a symlink out of the run dir. A hostile or
// buggy run dir containing `.tools -> /etc` must not let tool scripts be
// written outside it.
func ensureWorkdir(workdir string) error {
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(workdir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range sandboxSubdirs {
		if err := root.MkdirAll(name, 0o777); err != nil {
			return err
		}
	}
	return nil
}

// sandboxDir creates only the background-log directory, still without following
// a symlink out of the run dir.
func sandboxDir(workdir string) error {
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(workdir)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.MkdirAll(".sandbox", 0o777)
}

type infra struct {
	cfg       Config
	slug      string
	netName   string
	upName    string
	proxyName string
	subnet    string
	proxyIP   string
	tmp       string

	// mu serializes bring-up. Two tools can start at the same time on the first
	// turn of an intent; without it both would create the network/proxy and one
	// would fail on the name collision or delete the other's container.
	mu    sync.Mutex
	ready bool
}

func newInfra(cfg Config, key string) *infra {
	sum := sha256.Sum256([]byte(key))
	slug := "artifex-sbx-" + hex.EncodeToString(sum[:6])
	return &infra{cfg: cfg, slug: slug, netName: slug + "-net", upName: slug + "-up", proxyName: slug + "-egress"}
}

func (i *infra) createNetwork(ctx context.Context) error {
	for attempt := 0; attempt < 8; attempt++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s-%d", i.slug, attempt)))
		host := int(sum[0])
		if host < 2 {
			host += 2
		}
		subnet := fmt.Sprintf("10.99.%d.0/24", host)
		proxyIP := fmt.Sprintf("10.99.%d.2", host)
		if out, err := cli(ctx, i.cfg, "network", "create", "--internal", "--subnet", subnet, i.netName); err != nil {
			if strings.Contains(strings.ToLower(out), "exists") {
				i.subnet, i.proxyIP = subnet, proxyIP
				return i.createUpstreamNetwork(ctx)
			}
			continue
		}
		i.subnet, i.proxyIP = subnet, proxyIP
		return i.createUpstreamNetwork(ctx)
	}
	return fmt.Errorf("%w: could not create the sandbox network", ErrSpawn)
}

// createUpstreamNetwork builds the proxy's internet-facing network. Without an
// explicit MTU the proxy joins podman's shared "podman" network (the historical
// behaviour); with ARTIFEX_SANDBOX_MTU set it gets a per-sandbox network capped
// at that MTU so TCP never advertises an MSS the host path cannot carry.
func (i *infra) createUpstreamNetwork(ctx context.Context) error {
	if i.cfg.MTU == "" {
		return nil
	}
	args := []string{"network", "create", "--opt", "mtu=" + i.cfg.MTU, i.upName}
	if out, err := cli(ctx, i.cfg, args...); err != nil {
		if strings.Contains(strings.ToLower(out), "exists") {
			return nil
		}
		return fmt.Errorf("%w: upstream network: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	return nil
}

// upstreamNetwork is the proxy's internet-facing network: a per-sandbox network
// when an MTU cap is configured, podman's shared network otherwise.
func (i *infra) upstreamNetwork() string {
	if i.cfg.MTU != "" {
		return i.upName
	}
	return "podman"
}

func (i *infra) ensureProxy(ctx context.Context) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.ready {
		return nil
	}
	bin, err := egressBinary(ctx, i.cfg)
	if err != nil {
		return fmt.Errorf("%w: egress proxy binary: %v", ErrSpawn, err)
	}
	if i.tmp == "" {
		tmp, err := os.MkdirTemp("", "artifex-sandbox-")
		if err != nil {
			return fmt.Errorf("%w: temp dir: %v", ErrSpawn, err)
		}
		i.tmp = tmp
	}
	allowPath := filepath.Join(i.tmp, "allow.txt")
	if err := os.WriteFile(allowPath, []byte(strings.Join(i.allowlist(), "\n")), 0o600); err != nil {
		return fmt.Errorf("%w: allowlist: %v", ErrSpawn, err)
	}
	if err := i.createNetwork(ctx); err != nil {
		return err
	}
	_, _ = cli(ctx, i.cfg, "rm", "-f", i.proxyName)

	args := []string{
		"run", "-d", "--name", i.proxyName,
		"--label", sandboxLabel + "=1",
		"--network", i.netName,
		"--ip", i.proxyIP,
		"--network-alias", "egress",
		"--read-only",
		"--tmpfs", "/tmp:rw,size=16m",
		"--cap-drop", "ALL",
		"--cap-add", "NET_BIND_SERVICE",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "64",
		"--memory", "256m",
		"-v", bin + ":/egress:ro",
		"-v", allowPath + ":/etc/egress/allow.txt:ro",
	}
	if i.cfg.Upstream != "" {
		args = append(args, "--add-host", "host.containers.internal:host-gateway")
	}
	args = append(args,
		"--entrypoint", "/egress",
		i.cfg.Image,
		"-addr", ":"+proxyPort,
		"-allow-file", "/etc/egress/allow.txt",
	)
	if up := upstreamURL(i.cfg.Upstream); up != "" {
		args = append(args, "-upstream", up)
	}
	if out, err := cli(ctx, i.cfg, args...); err != nil {
		return fmt.Errorf("%w: egress proxy: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	// The proxy's second network gives it upstream access. Sandbox containers
	// never join it. A per-sandbox network is only created when an MTU cap is
	// configured; otherwise the proxy uses podman's shared upstream network.
	upNet := i.upstreamNetwork()
	if i.cfg.MTU == "" {
		_, _ = cli(ctx, i.cfg, "network", "create", "podman")
	}
	if out, err := cli(ctx, i.cfg, "network", "connect", upNet, i.proxyName); err != nil {
		return fmt.Errorf("%w: egress proxy upstream network: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	if err := waitProxy(ctx, i.cfg, i.proxyName); err != nil {
		return fmt.Errorf("%w: egress proxy not ready: %v", ErrSpawn, err)
	}
	i.ready = true
	return nil
}

func (i *infra) allowlist() []string {
	return i.cfg.ExtraAllow
}

func (i *infra) close(ctx context.Context) {
	i.mu.Lock()
	defer i.mu.Unlock()
	_, _ = cli(ctx, i.cfg, "rm", "-f", i.proxyName)
	_, _ = cli(ctx, i.cfg, "network", "rm", i.netName)
	if i.cfg.MTU != "" {
		_, _ = cli(ctx, i.cfg, "network", "rm", i.upName)
	}
	if i.tmp != "" {
		_ = os.RemoveAll(i.tmp)
	}
	i.ready = false
}

func upstreamURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	if u, err := url.Parse(raw); err == nil {
		return u.String()
	}
	return ""
}

// cli runs the configured container CLI (podman inside the app container).
func cli(ctx context.Context, cfg Config, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, cfg.CLI, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func waitProxy(ctx context.Context, cfg Config, name string) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		running, err := cli(ctx, cfg, "inspect", "-f", "{{.State.Running}}", name)
		if err == nil && strings.TrimSpace(running) != "true" {
			logs, _ := cli(ctx, cfg, "logs", "--tail", "20", name)
			return fmt.Errorf("proxy exited: %s", strings.TrimSpace(logs))
		}
		logs, _ := cli(ctx, cfg, "logs", name)
		if strings.Contains(logs, "egress proxy listening") {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	logs, _ := cli(ctx, cfg, "logs", "--tail", "20", name)
	return fmt.Errorf("timeout; logs: %s", strings.TrimSpace(logs))
}

// dockerRunner runs commands in one persistent container per intent.
type dockerRunner struct {
	infra   *infra
	name    string
	workdir string

	// mu serializes first-use bring-up only; execs after that run concurrently.
	mu      sync.Mutex
	started bool
}

func newDockerRunner(cfg Config, key string, allow []string) *dockerRunner {
	inf := newInfra(cfg, key)
	inf.cfg.ExtraAllow = dedupe(append(append([]string{}, cfg.ExtraAllow...), allow...))
	return &dockerRunner{infra: inf, name: inf.slug}
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
	}
	return out
}

func (d *dockerRunner) ensure(ctx context.Context, workdir string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started {
		return nil
	}
	if workdir == "" {
		return fmt.Errorf("%w: empty workdir", ErrSpawn)
	}
	if d.workdir == "" {
		d.workdir = workdir
	}
	if workdir != d.workdir {
		return fmt.Errorf("sandbox intent workdir changed: %s -> %s", d.workdir, workdir)
	}
	if err := d.infra.ensureProxy(ctx); err != nil {
		return err
	}
	if err := ensureWorkdir(d.workdir); err != nil {
		return fmt.Errorf("%w: workdir: %v", ErrSpawn, err)
	}
	_, _ = cli(ctx, d.infra.cfg, "rm", "-f", d.name)

	proxy := "http://" + d.infra.proxyIP + ":" + proxyPort
	args := []string{
		"create", "--name", d.name,
		"--label", sandboxLabel + "=1",
		"--network", d.infra.netName,
		"--read-only",
		"--tmpfs", "/tmp:rw,exec,size=512m",
		"--tmpfs", "/dev/shm:rw,exec,size=64m",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
	}
	args = append(args, resourceArgs(d.infra.cfg, "256", "2g", "1")...)
	args = append(args, capAddArgs(d.infra.cfg)...)
	args = append(args,
		"--dns", d.infra.proxyIP,
		"--workdir", "/work",
		"-v", d.workdir+":/work:rw",
		// The run dir is also visible at its host path so host-side file tools
		// (Read/Write) and sandboxed commands agree on paths.
		"-v", d.workdir+":"+d.workdir+":rw",
		"-e", "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"-e", "HOME=/work/.home",
		"-e", "XDG_CACHE_HOME=/work/.cache",
		"-e", "TMPDIR=/tmp",
		"-e", "HTTP_PROXY="+proxy,
		"-e", "HTTPS_PROXY="+proxy,
		"-e", "ALL_PROXY="+proxy,
		"-e", "NO_PROXY=",
	)
	caArgs, err := caEnvArgs(d.infra.cfg, d.infra.tmp)
	if err != nil {
		return fmt.Errorf("%w: ca bundle: %v", ErrSpawn, err)
	}
	args = append(args, caArgs...)
	args = append(args, hostToolsetArgs()...)
	args = append(args, d.infra.cfg.Image, "sleep", "infinity")
	if out, err := cli(ctx, d.infra.cfg, args...); err != nil {
		return fmt.Errorf("%w: create container: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	if out, err := cli(ctx, d.infra.cfg, "start", d.name); err != nil {
		return fmt.Errorf("%w: start container: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	d.started = true
	return nil
}

func (d *dockerRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	if err := d.ensure(ctx, spec.Workdir); err != nil {
		return Result{}, err
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	if spec.Detach {
		return d.runDetached(ctx, spec)
	}
	secs := int(math.Ceil(timeout.Seconds()))
	script := fmt.Sprintf(`cd /work || exit 1
SHELL_BIN=/bin/sh
if command -v bash >/dev/null 2>&1; then SHELL_BIN=/bin/bash; fi
if command -v timeout >/dev/null 2>&1; then
  exec timeout -k 5 %d "$SHELL_BIN" -lc "$ARTIFEX_CMD"
fi
exec "$SHELL_BIN" -lc "$ARTIFEX_CMD"`, secs)

	args := []string{"exec", "-i", "-e", "ARTIFEX_CMD=" + spec.Command}
	for _, e := range filterProxyEnv(spec.Env) {
		args = append(args, "-e", e)
	}
	args = append(args, d.name, "/bin/sh", "-lc", script)

	cctx, cancel := context.WithTimeout(ctx, timeout+20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, d.infra.cfg.CLI, args...)
	if len(spec.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(spec.Stdin)
	}
	out, err := cmd.CombinedOutput()
	res := Result{Output: truncateOutput(string(out))}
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

func (d *dockerRunner) runDetached(ctx context.Context, spec Spec) (Result, error) {
	if err := sandboxDir(d.workdir); err != nil {
		return Result{}, err
	}
	name := fmt.Sprintf("task-%d.log", time.Now().UnixNano())
	// The model reads this path from inside the sandbox (cwd /work), so it must
	// be the sandbox path, never one that only exists on the host.
	logPath := sandboxLogDir + "/" + name
	script := fmt.Sprintf(`cd /work || exit 1
SHELL_BIN=/bin/sh
if command -v bash >/dev/null 2>&1; then SHELL_BIN=/bin/bash; fi
nohup "$SHELL_BIN" -lc "$ARTIFEX_CMD" > %s/%s 2>&1 &
echo $!`, sandboxLogDir, name)
	args := []string{"exec", "-d", "-e", "ARTIFEX_CMD=" + spec.Command}
	for _, e := range filterProxyEnv(spec.Env) {
		args = append(args, "-e", e)
	}
	args = append(args, d.name, "/bin/sh", "-lc", script)
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if out, err := cli(cctx, d.infra.cfg, args...); err != nil {
		return Result{}, fmt.Errorf("start background command: %v (%s)", err, strings.TrimSpace(out))
	}
	return Result{LogPath: logPath}, nil
}

func (d *dockerRunner) Close(ctx context.Context) error {
	_, _ = cli(ctx, d.infra.cfg, "rm", "-f", d.name)
	d.infra.close(ctx)
	return nil
}

func truncateOutput(s string) string {
	if len(s) <= outputCharCap {
		return s
	}
	head := s[:outputCharCap/2]
	tail := s[len(s)-outputCharCap/2:]
	return head + "\n... [output truncated] ...\n" + tail
}

// egressBinary returns a linux binary for the scoped proxy. It prefers an
// operator-provided or image-baked binary and otherwise cross-compiles it.
func egressBinary(ctx context.Context, cfg Config) (string, error) {
	if cfg.EgressBin != "" {
		return cfg.EgressBin, nil
	}
	if p := "/app/artifex-egress"; fileExists(p) {
		return p, nil
	}
	arch := containerArch(ctx, cfg)
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	dir := filepath.Join(cache, "artifex", "sandbox")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	out := filepath.Join(dir, "artifex-egress-linux-"+arch)
	if freshBinary(out) {
		return out, nil
	}
	if _, err := exec.LookPath("go"); err != nil {
		return "", fmt.Errorf("no %s and Go toolchain unavailable to build it", out)
	}
	root := moduleRoot()
	if root == "" {
		return "", errors.New("cannot locate module root")
	}
	// A per-build temp file, never a shared "<out>.tmp": two runners starting at
	// the same time would otherwise write over each other's output and one
	// rename would publish a half-written binary.
	tmp, err := os.CreateTemp(dir, "artifex-egress-*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	if err := os.Remove(tmpName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-ldflags", "-s -w", "-o", tmpName, "./cmd/artifex-egress")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("build: %v (%s)", err, strings.TrimSpace(string(b)))
	}
	if err := os.Rename(tmpName, out); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return out, nil
}

func containerArch(ctx context.Context, cfg Config) string {
	out, err := cli(ctx, cfg, "info", "--format", "{{.Host.Arch}}")
	if err != nil {
		out, err = cli(ctx, cfg, "version", "--format", "{{.Server.Arch}}")
	}
	if err == nil {
		switch a := strings.TrimSpace(out); a {
		case "amd64", "arm64":
			return a
		}
	}
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		return runtime.GOARCH
	}
	return "amd64"
}

func moduleRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return ""
	}
	return filepath.Dir(filepath.Dir(file))
}

func freshBinary(path string) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	newest := st.ModTime()
	for _, dir := range []string{filepath.Join(moduleRoot(), "sandbox", "egress"), filepath.Join(moduleRoot(), "cmd", "artifex-egress")} {
		_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && strings.HasSuffix(p, ".go") && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
			return nil
		})
	}
	return newest.Equal(st.ModTime())
}

func caEnvArgs(cfg Config, dir string) ([]string, error) {
	ca := strings.TrimSpace(cfg.CACert)
	if ca == "" {
		return nil, nil
	}
	if _, err := os.Stat(ca); err != nil {
		return nil, nil
	}
	bundle, err := caBundle(dir, ca)
	if err != nil {
		return nil, err
	}
	return []string{
		"-v", bundle + ":/etc/artifex/ca-bundle.pem:ro",
		"-e", "SSL_CERT_FILE=/etc/artifex/ca-bundle.pem",
		"-e", "REQUESTS_CA_BUNDLE=/etc/artifex/ca-bundle.pem",
		"-e", "CURL_CA_BUNDLE=/etc/artifex/ca-bundle.pem",
		"-e", "NODE_EXTRA_CA_CERTS=/etc/artifex/ca-bundle.pem",
		"-e", "GIT_SSL_CAINFO=/etc/artifex/ca-bundle.pem",
	}, nil
}

// caBundle combines the host's public roots with the operator CA so container
// tools trust both the internet and the intercepting capture proxy.
func caBundle(dir, ca string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("no temp dir")
	}
	extra, err := os.ReadFile(ca)
	if err != nil {
		return "", err
	}
	out := filepath.Join(dir, "ca-bundle.pem")
	var base []byte
	for _, p := range []string{"/etc/ssl/cert.pem", "/etc/ssl/certs/ca-certificates.crt"} {
		if b, err := os.ReadFile(p); err == nil {
			base = b
			break
		}
	}
	combined := append(append([]byte{}, base...), '\n')
	combined = append(combined, extra...)
	if err := os.WriteFile(out, combined, 0o644); err != nil {
		return "", err
	}
	return out, nil
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
