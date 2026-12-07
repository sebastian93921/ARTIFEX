package server

import (
	"context"

	"github.com/sebastian93921/artifex/agent"
	"github.com/sebastian93921/artifex/db"
)

// sandboxScope resolves the allowlisted egress hosts for an agent run.
func sandboxScope(pg *db.DB) func(context.Context, agent.RunInfo) []string {
	return func(ctx context.Context, ri agent.RunInfo) []string {
		var out []string
		if ri.TaskID > 0 {
			if hosts, err := pg.SandboxHostsForTask(ri.TaskID); err == nil {
				out = append(out, hosts...)
			}
		}
		if id := db.ConversationIDFromSession(ri.SessionID); id > 0 {
			if hosts, err := pg.SandboxHostsForConversation(id); err == nil {
				out = append(out, hosts...)
			}
		}
		out = append(out, pg.LLMGatewayHosts()...)
		return out
	}
}
