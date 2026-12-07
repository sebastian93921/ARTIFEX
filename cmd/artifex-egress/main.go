// Command artifex-egress runs the sandbox scoped forward proxy and DNS resolver.
package main

import (
	"flag"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/sebastian93921/artifex/sandbox/egress"
)

func main() {
	addr := flag.String("addr", ":3128", "listen address")
	allowFile := flag.String("allow-file", "", "allowlist file, one host, *.suffix or CIDR per line")
	upstream := flag.String("upstream", "", "optional upstream http proxy for capture")
	dnsAddr := flag.String("dns-addr", ":53", "DNS listen address (empty disables)")
	dnsUpstream := flag.String("dns-upstream", "", "DNS upstream server (default: first nameserver in /etc/resolv.conf)")
	health := flag.Bool("healthcheck", false, "probe the local listener and exit")
	relayListen := flag.String("relay-listen", "", "TCP relay listen address (browser CDP)")
	relayTarget := flag.String("relay-target", "", "TCP relay target address")
	flag.Parse()

	if *relayListen != "" {
		if err := egress.Relay(*relayListen, *relayTarget); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *health {
		conn, err := net.DialTimeout("tcp", "127.0.0.1:3128", time.Second)
		if err != nil {
			os.Exit(1)
		}
		_ = conn.Close()
		return
	}

	var entries []string
	if *allowFile != "" {
		raw, err := os.ReadFile(*allowFile)
		if err != nil {
			log.Fatalf("read allowlist: %v", err)
		}
		entries = strings.Split(string(raw), "\n")
	}
	allow := egress.NewAllowlist(entries)
	p := &egress.Proxy{Allow: allow}
	if *upstream != "" {
		u, err := url.Parse(*upstream)
		if err != nil {
			log.Fatalf("bad upstream: %v", err)
		}
		p.Upstream = u
	}
	if *dnsAddr != "" {
		dns := &egress.DNSServer{Allow: allow, Upstream: resolver(*dnsUpstream)}
		go func() {
			log.Printf("scoped DNS on %s (upstream %s)", *dnsAddr, dns.Upstream)
			if err := dns.ListenAndServe(*dnsAddr); err != nil {
				log.Printf("dns listener stopped: %v", err)
			}
		}()
	}
	srv := &http.Server{
		Addr:              *addr,
		Handler:           p,
		ReadHeaderTimeout: 20 * time.Second,
	}
	log.Printf("egress proxy listening on %s (%d allowlist entries, upstream=%v)", *addr, len(entries), p.Upstream != nil)
	log.Fatal(srv.ListenAndServe())
}

func resolver(override string) string {
	if override != "" {
		if _, _, err := net.SplitHostPort(override); err != nil {
			return net.JoinHostPort(override, "53")
		}
		return override
	}
	raw, err := os.ReadFile("/etc/resolv.conf")
	if err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && f[0] == "nameserver" {
				return net.JoinHostPort(f[1], "53")
			}
		}
	}
	return "8.8.8.8:53"
}
