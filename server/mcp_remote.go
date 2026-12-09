package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/locale"
)

// The MCP runtime is a separate local process: the official SDK's Streamable
// HTTP server lives in adapters/agent and is reached only over loopback. /mcp
// on the application origin is the single MCP entry point; the runtime itself
// is never published on its own port.
const (
	mcpDefaultsURL       = "http://127.0.0.1:8790"
	mcpMaxRequestBytes   = 256 << 10
	mcpRequestTimeout    = 130 * time.Second
	mcpResponseWaitLimit = 120 * time.Second
	mcpScopesHeader      = "X-Artifex-Mcp-Scopes"
	mcpLocalSecretHeader = "X-Artifex-Mcp-Local"
)

// mcpRuntimeURL reads the loopback origin of the MCP runtime. Only a plain HTTP
// origin on the loopback interface is accepted: no credentials, path, query or
// TLS, so a misconfiguration cannot turn /mcp into a proxy for another host.
func mcpRuntimeURL() (*url.URL, error) {
	raw := strings.TrimSpace(os.Getenv("ARTIFEX_MCP_URL"))
	if raw == "" {
		raw = mcpDefaultsURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, locale.Errorf("ARTIFEX_MCP_URL must be a loopback HTTP origin, for example %s", mcpDefaultsURL)
	}
	if !isLoopbackHost(u.Hostname()) {
		return nil, locale.Errorf("ARTIFEX_MCP_URL must point at the loopback interface")
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	switch host {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// mcpLocalSecret reads the per-boot secret the supervisor shares with the runtime
// through a 0600 file. Empty means the handshake is not configured (the runtime
// was started outside start.sh), so the gateway sends no proof.
func mcpLocalSecret() string {
	path := strings.TrimSpace(os.Getenv("ARTIFEX_MCP_LOCAL_SECRET_FILE"))
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// mcpScopesFor returns the caller's MCP scopes in canonical order, or nil when
// the key is not allowed on /mcp. A key without mcp:read never reaches the
// runtime, so tasks:* keys keep their existing REST-only surface.
func mcpScopesFor(k *db.APIKey) []string {
	if k == nil {
		return nil
	}
	var out []string
	for _, scope := range k.Scopes {
		if scope == scopeMCPRead || scope == scopeMCPWrite {
			out = append(out, scope)
		}
	}
	sort.Strings(out)
	for _, scope := range out {
		if scope == scopeMCPRead {
			return out
		}
	}
	return nil
}

var errMCPRedirect = errors.New("mcp runtime redirect")

// mcpScopesContextKey carries the authenticated scopes to the proxy rewrite.
type mcpScopesContextKey struct{}

// mcpConnGuard closes the runtime connection when the caller gives up. A
// cancelled request context alone does not reliably tear down an in-flight
// HTTP/1.1 exchange, so /mcp tracks the socket it opened and closes it.
type mcpConnGuard struct {
	mu     sync.Mutex
	conns  []net.Conn
	closed bool
}

func (g *mcpConnGuard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		_ = conn.Close()
		return nil, context.Canceled
	}
	g.conns = append(g.conns, conn)
	return conn, nil
}

func (g *mcpConnGuard) closeAll() {
	g.mu.Lock()
	g.closed = true
	conns := g.conns
	g.conns = nil
	g.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}

func (s *Server) mcpHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target, err := mcpRuntimeURL()
		if err != nil {
			writeErr(w, 503, err.Error())
			return
		}
		if r.Header.Get("X-API-Key") != "" {
			writeErr(w, 401, "MCP requires Authorization: Bearer <artifex key>")
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			writeErr(w, 401, "MCP requires Authorization: Bearer <artifex key>")
			return
		}
		raw := strings.TrimPrefix(auth, "Bearer ")
		if !strings.HasPrefix(raw, apiKeyPrefix) {
			// An admin JWT (or any other credential) is never forwarded to the
			// runtime, which acts only on behalf of the calling API key.
			writeErr(w, 401, "MCP requires an artifex API key")
			return
		}
		k, ok := s.authenticateAPIKey(w, r, raw)
		if !ok {
			return
		}
		scopes := mcpScopesFor(k)
		if scopes == nil {
			writeErr(w, 403, "API key is missing the mcp:read scope")
			return
		}
		if r.ContentLength > mcpMaxRequestBytes {
			writeErr(w, 413, "MCP request body is too large")
			return
		}
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, mcpMaxRequestBytes)
		}
		ctx, cancel := context.WithTimeout(r.Context(), mcpRequestTimeout)
		defer cancel()
		r = r.WithContext(context.WithValue(ctx, mcpScopesContextKey{}, scopes))

		guard := &mcpConnGuard{}
		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				// The scope hint is regenerated from the authenticated key, so a
				// caller-supplied value is dropped and can never widen tools.
				pr.Out.Header.Del(mcpScopesHeader)
				pr.Out.Header.Set(mcpScopesHeader, strings.Join(scopes, ","))
				// Prove to the runtime that this request came through the gateway.
				pr.Out.Header.Del(mcpLocalSecretHeader)
				if secret := mcpLocalSecret(); secret != "" {
					pr.Out.Header.Set(mcpLocalSecretHeader, secret)
				}
				pr.Out.Header.Del("X-API-Key")
				pr.Out.Header.Del("Cookie")
			},
			// No keep-alive: one socket per request keeps the cancellation guard
			// exact and leaves no idle connection to the runtime behind.
			Transport: &http.Transport{
				Proxy:                 nil,
				DialContext:           guard.dial,
				DisableKeepAlives:     true,
				DisableCompression:    true,
				ResponseHeaderTimeout: mcpResponseWaitLimit,
			},
			// A redirect from the local runtime is a fault, not a hop: the caller's
			// key must never be forwarded to another address.
			ModifyResponse: func(resp *http.Response) error {
				if resp.StatusCode >= 300 && resp.StatusCode < 400 {
					return errMCPRedirect
				}
				return nil
			},
			FlushInterval: -1, // stream every frame: the runtime may answer with SSE
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				var tooLarge *http.MaxBytesError
				switch {
				case errors.As(err, &tooLarge):
					writeErr(w, 413, "MCP request body is too large")
					return
				case errors.Is(err, errMCPRedirect):
					writeErr(w, 502, "MCP runtime returned a redirect")
					return
				}
				writeErr(w, 502, "MCP runtime is unavailable")
			},
		}
		settled := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				guard.closeAll()
			case <-settled:
			}
		}()
		proxy.ServeHTTP(w, r)
		close(settled)
	})
}
