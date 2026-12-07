package sandbox

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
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
	infra     *infra
	name      string
	relayName string
	port      int
}

func (b *Browser) CDP() string { return fmt.Sprintf("http://127.0.0.1:%d", b.port) }

func (b *Browser) Close(ctx context.Context) error {
	if b == nil || b.infra == nil {
		return nil
	}
	_, _ = cli(ctx, b.infra.cfg, "rm", "-f", b.relayName)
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
	b = &Browser{infra: inf, name: name, relayName: name + "-cdp", port: port}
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
		"-e", "NO_PROXY=",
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
	relay := fmt.Sprintf("/egress -relay-listen 0.0.0.0:%d -relay-target 127.0.0.1:%d & ", port, inner)
	var run string
	switch mode {
	case "chromium":
		chrome := chromiumBinary(ctx, inf.cfg, image)
		if chrome == "" {
			return nil, fmt.Errorf("no chromium binary in image %s", image)
		}
		run = fmt.Sprintf(`%s exec %s --headless=new --no-sandbox --disable-dev-shm-usage --remote-debugging-port=%d --remote-debugging-address=127.0.0.1 --proxy-server=http://%s:%s --ignore-certificate-errors --user-data-dir=/tmp/profile about:blank`,
			relay, chrome, inner, inf.proxyIP, proxyPort)
	default:
		run = fmt.Sprintf(`%s exec python3 /app/browser_engine/engine.py --port %d --proxy http://%s:%s --retry 5`,
			relay, inner, inf.proxyIP, proxyPort)
	}
	args := append(base, "--entrypoint", "/bin/sh", image, "-c", run)
	if out, err := cli(ctx, inf.cfg, args...); err != nil {
		return nil, fmt.Errorf("%w: browser container: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	if err := b.startCDPRelay(ctx, bin); err != nil {
		return nil, err
	}
	if err := waitCDP(ctx, port, 60*time.Second); err != nil {
		logs, _ := cli(ctx, inf.cfg, "logs", "--tail", "40", name)
		return nil, fmt.Errorf("%w: CDP not ready: %v (%s)", ErrSpawn, err, strings.TrimSpace(logs))
	}
	return b, nil
}

// startCDPRelay exposes only the browser's CDP port to the app container; the
// browser itself stays on the internal network.
func (b *Browser) startCDPRelay(ctx context.Context, bin string) error {
	_, _ = cli(ctx, b.infra.cfg, "rm", "-f", b.relayName)
	args := []string{
		"run", "-d", "--name", b.relayName,
		"--label", sandboxLabel + "=1",
		"--network", "podman",
		"--read-only",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--pids-limit", "32",
		"--memory", "64m",
		"-p", fmt.Sprintf("127.0.0.1:%d:%d", b.port, b.port),
		"-v", bin + ":/egress:ro",
		"--entrypoint", "/egress",
		b.infra.cfg.Image,
		"-relay-listen", fmt.Sprintf("0.0.0.0:%d", b.port),
		"-relay-target", browserIP(b.infra.subnet) + ":" + fmt.Sprint(b.port),
	}
	if out, err := cli(ctx, b.infra.cfg, args...); err != nil {
		return fmt.Errorf("%w: CDP relay: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	if out, err := cli(ctx, b.infra.cfg, "network", "connect", b.infra.netName, b.relayName); err != nil {
		return fmt.Errorf("%w: CDP relay network: %v (%s)", ErrSpawn, err, strings.TrimSpace(out))
	}
	return nil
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
