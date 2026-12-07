package server

import (
	"github.com/sebastian93921/artifex/agent"
	"github.com/sebastian93921/artifex/guard"
)

// Close releases process-scoped resources owned by Server. Foothold egress
// tunnels are ssh child processes: stop them explicitly so a shutdown never
// leaves a socks listener behind pointing at a target. Safe to call repeatedly.
func (s *Server) Close() {
	if s == nil {
		return
	}
	if s.footholdTunnels != nil {
		s.footholdTunnels.StopAll()
	}
	agent.SetFootholdStore(nil, nil)
	agent.SetFootholdPolicy(nil)
	agent.SetFootholdBrief(nil)
	guard.SetAutoApprove(nil)
}
