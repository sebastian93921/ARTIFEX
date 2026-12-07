package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Proxy is a forward proxy that only dials destinations in its allowlist.
type Proxy struct {
	Allow    *Allowlist
	Upstream *url.URL
	Logf     func(format string, args ...any)
}

func (p *Proxy) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/healthz" && !r.URL.IsAbs() {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r)
		return
	}
	p.forward(w, r)
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	if target == "" {
		http.Error(w, "egress denied: empty CONNECT target", http.StatusForbidden)
		return
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		host, port = target, "443"
	}
	if !p.Allow.Allows(host) {
		p.logf("egress refused: CONNECT %s (out of scope)", target)
		http.Error(w, "egress denied: "+host+" not in scope", http.StatusForbidden)
		return
	}
	dest, err := p.resolve(host, port)
	if err != nil {
		p.logf("egress refused: CONNECT %s (%v)", target, err)
		http.Error(w, "egress denied: "+err.Error(), http.StatusForbidden)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	client, clientBuf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer client.Close()

	var upstream net.Conn
	if p.Upstream != nil {
		upstream, err = p.dialUpstreamConnect(dest)
	} else {
		upstream, err = (&net.Dialer{Timeout: 15 * time.Second}).Dial("tcp", dest)
	}
	if err != nil {
		p.logf("egress connect failed: %s (%v)", target, err)
		_, _ = clientBuf.WriteString("HTTP/1.1 502 Bad Gateway\r\n\r\n")
		_ = clientBuf.Flush()
		return
	}
	defer upstream.Close()
	p.logf("egress allowed: CONNECT %s", target)

	_, _ = clientBuf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
	if err := clientBuf.Flush(); err != nil {
		return
	}
	pipe(clientBuf.Reader, client, upstream)
}

// pipe copies both directions until either side closes.
func pipe(clientReader *bufio.Reader, client, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, clientReader)
		if c, ok := upstream.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if c, ok := client.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
}

func (p *Proxy) dialUpstreamConnect(dest string) (net.Conn, error) {
	conn, err := (&net.Dialer{Timeout: 15 * time.Second}).Dial("tcp", p.Upstream.Host)
	if err != nil {
		return nil, err
	}
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: dest}, Host: dest}
	if p.Upstream.User != nil {
		pw, _ := p.Upstream.User.Password()
		req.SetBasicAuth(p.Upstream.User.Username(), pw)
	}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("upstream proxy status %d", resp.StatusCode)
	}
	return &bufferedConn{Conn: conn, r: br}, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	if !r.URL.IsAbs() || r.URL.Host == "" {
		http.Error(w, "egress denied: proxy requires an absolute URL", http.StatusForbidden)
		return
	}
	host := r.URL.Hostname()
	if !p.Allow.Allows(host) {
		p.logf("egress refused: %s %s (out of scope)", r.Method, r.URL.Host)
		http.Error(w, "egress denied: "+host+" not in scope", http.StatusForbidden)
		return
	}
	port := r.URL.Port()
	if port == "" {
		port = "80"
		if r.URL.Scheme == "https" {
			port = "443"
		}
	}
	if _, err := p.resolve(host, port); err != nil {
		p.logf("egress refused: %s %s (%v)", r.Method, r.URL.Host, err)
		http.Error(w, "egress denied: "+err.Error(), http.StatusForbidden)
		return
	}

	out := r.Clone(r.Context())
	out.RequestURI = ""
	if _, ok := out.Header["User-Agent"]; !ok {
		out.Header.Set("User-Agent", "artifex-sandbox-egress")
	}
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         p.dialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		DisableKeepAlives:   true,
	}
	if p.Upstream != nil {
		tr.Proxy = http.ProxyURL(p.Upstream)
	}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(out)
	if err != nil {
		p.logf("egress request failed: %s %s (%v)", r.Method, r.URL.Host, err)
		http.Error(w, "egress upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	p.logf("egress allowed: %s %s", r.Method, r.URL.Host)
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	dest, err := p.resolve(host, port)
	if err != nil {
		return nil, err
	}
	return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", dest)
}

var errBlockedAddress = errors.New("destination address is not public")

// resolve pins a destination to one public IP, defeating DNS rebinding.
func (p *Proxy) resolve(host, port string) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		if !p.ipAllowed(ip) {
			return "", errBlockedAddress
		}
		return net.JoinHostPort(ip.String(), port), nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return "", err
	}
	for _, ip := range ips {
		if p.ipAllowed(ip) {
			return net.JoinHostPort(ip.String(), port), nil
		}
	}
	return "", errBlockedAddress
}

func (p *Proxy) ipAllowed(ip net.IP) bool {
	if isPublicIP(ip) {
		return true
	}
	for _, n := range p.Allow.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 169 && v4[1] == 254 {
			return false
		}
	}
	return true
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		if strings.EqualFold(k, "Connection") || strings.EqualFold(k, "Transfer-Encoding") {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}
