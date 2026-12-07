package egress

import (
	"net"
	"strings"
)

// Allowlist matches destination hostnames, wildcard suffixes and IP/CIDR entries.
type Allowlist struct {
	exact    map[string]struct{}
	suffixes []string
	nets     []*net.IPNet
}

func NewAllowlist(entries []string) *Allowlist {
	a := &Allowlist{exact: map[string]struct{}{}}
	for _, raw := range entries {
		e := strings.ToLower(strings.TrimSpace(raw))
		if e == "" || strings.HasPrefix(e, "#") {
			continue
		}
		if strings.HasPrefix(e, "*.") {
			a.suffixes = append(a.suffixes, strings.TrimPrefix(e, "*."))
			continue
		}
		if _, n, err := net.ParseCIDR(e); err == nil {
			a.nets = append(a.nets, n)
			continue
		}
		if ip := net.ParseIP(e); ip != nil {
			bits := 128
			if v4 := ip.To4(); v4 != nil {
				ip, bits = v4, 32
			}
			a.nets = append(a.nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		a.exact[e] = struct{}{}
	}
	return a
}

func (a *Allowlist) Empty() bool {
	return a == nil || (len(a.exact) == 0 && len(a.suffixes) == 0 && len(a.nets) == 0)
}

// Allows reports whether host (hostname or IP literal, optionally host:port) is
// in scope.
func (a *Allowlist) Allows(host string) bool {
	if a == nil {
		return false
	}
	host = normalizeHost(host)
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		for _, n := range a.nets {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	}
	if _, ok := a.exact[host]; ok {
		return true
	}
	for _, s := range a.suffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

func normalizeHost(host string) string {
	host = strings.TrimSpace(strings.ToLower(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.Trim(host, "[]")
}
