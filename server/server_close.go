package server

import (
	"time"

	"github.com/sebastianmkk/artifex/agent"
	"github.com/sebastianmkk/artifex/guard"
)

// Close releases process-scoped resources owned by Server. Foothold egress
// tunnels are ssh child processes: stop them explicitly so a shutdown never
// leaves a socks listener behind pointing at a target. Safe to call repeatedly.
func (s *Server) Close() {
	if s == nil {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.engine.StopAll()
	if s.footholdTunnels != nil {
		s.footholdTunnels.StopAll()
	}
	done := make(chan struct{})
	go func() {
		s.archiveWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(managerShutdownTimeout):
	}
	agent.SetFootholdStore(nil, nil)
	agent.SetFootholdPolicy(nil)
	agent.SetFootholdBrief(nil)
	guard.SetAutoApprove(nil)
}
