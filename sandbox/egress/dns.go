package egress

import (
	"encoding/binary"
	"net"
	"strings"
	"time"
)

// DNSServer forwards queries for allowlisted names only; everything else gets
// NXDOMAIN, so the sandbox cannot resolve out-of-scope or exfiltration hosts.
type DNSServer struct {
	Allow    *Allowlist
	Upstream string
	Logf     func(format string, args ...any)
}

func (s *DNSServer) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

func (s *DNSServer) ListenAndServe(addr string) error {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	for {
		buf := make([]byte, 1500)
		n, peer, err := pc.ReadFrom(buf)
		if err != nil {
			return err
		}
		msg := append([]byte(nil), buf[:n]...)
		go s.handle(pc, peer, msg)
	}
}

func (s *DNSServer) handle(pc net.PacketConn, peer net.Addr, msg []byte) {
	name, ok := QuestionName(msg)
	if !ok || len(msg) < 12 {
		return
	}
	if !s.Allow.Allows(name) {
		s.logf("dns refused: %s (out of scope)", name)
		_, _ = pc.WriteTo(RefuseResponse(msg), peer)
		return
	}
	resp, err := s.forward(msg)
	if err != nil {
		s.logf("dns failed: %s (%v)", name, err)
		_, _ = pc.WriteTo(RefuseResponse(msg), peer)
		return
	}
	_, _ = pc.WriteTo(resp, peer)
}

func (s *DNSServer) forward(msg []byte) ([]byte, error) {
	upstream := s.Upstream
	if upstream == "" {
		upstream = "127.0.0.1:53"
	}
	conn, err := net.DialTimeout("udp", upstream, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(msg); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), buf[:n]...), nil
}

// QuestionName parses the first question name (uncompressed) from a DNS message.
func QuestionName(msg []byte) (string, bool) {
	if len(msg) < 12 {
		return "", false
	}
	off := 12
	var labels []string
	for {
		if off >= len(msg) {
			return "", false
		}
		l := int(msg[off])
		off++
		if l == 0 {
			break
		}
		if l&0xc0 != 0 || l > 63 || off+l > len(msg) {
			return "", false
		}
		labels = append(labels, string(msg[off:off+l]))
		off += l
	}
	if len(labels) == 0 {
		return "", false
	}
	return strings.ToLower(strings.Join(labels, ".")), true
}

// RefuseResponse builds a minimal NXDOMAIN answer that echoes the question.
func RefuseResponse(msg []byte) []byte {
	resp := append([]byte(nil), msg...)
	if len(resp) < 12 {
		return resp
	}
	resp[2] |= 0x80 // QR
	resp[3] = (resp[3] & 0xf0) | 0x03
	binary.BigEndian.PutUint16(resp[6:8], 0)  // ANCOUNT
	binary.BigEndian.PutUint16(resp[8:10], 0) // NSCOUNT
	binary.BigEndian.PutUint16(resp[10:12], 0)
	if q := questionEnd(msg); q > 0 && q <= len(resp) {
		return resp[:q]
	}
	return resp
}

func questionEnd(msg []byte) int {
	off := 12
	for {
		if off >= len(msg) {
			return 0
		}
		l := int(msg[off])
		off++
		if l == 0 {
			break
		}
		if l&0xc0 != 0 || off+l > len(msg) {
			return 0
		}
		off += l
	}
	if off+4 <= len(msg) {
		return off + 4
	}
	return 0
}
