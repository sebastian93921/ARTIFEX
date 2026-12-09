package agent

import (
	"context"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/sebastianmkk/artifex/db"
	"github.com/sebastianmkk/artifex/sidequestion"
)

func attachSideCapture(ctx context.Context, opts *agentcore.Options) context.Context {
	ri := RunInfoFrom(ctx)
	p := sidequestion.Parent{TaskID: ri.TaskID, ExplorationID: ri.ExplorationID, IntentID: ri.IntentID}
	if id, _, ok := db.ParseConversationSession(ri.SessionID); ok {
		p.ConversationID = id
	}
	if p.ConversationID == 0 && (p.TaskID == 0 || p.ExplorationID == 0) {
		return ctx
	}
	ctx, opts.Deps = sidequestion.Attach(ctx, p, opts.Deps, opts.Provider)
	return ctx
}
