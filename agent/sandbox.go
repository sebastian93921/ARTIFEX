package agent

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/sebastian93921/artifex/sandbox"
)

// SandboxScope returns extra allowlisted target hosts for a run. The server wires
// it to the task scope and the finding a retest conversation belongs to.
var SandboxScope func(ctx context.Context, ri RunInfo) []string

func init() { sandbox.Intent = sandboxIntent }

func sandboxIntent(ctx context.Context) (string, []string, bool) {
	ri := RunInfoFrom(ctx)
	key := sandboxRunKey(ri)
	if key == "" {
		return "", nil, false
	}
	allow := llmGatewayHosts()
	if SandboxScope != nil {
		allow = append(allow, SandboxScope(ctx, ri)...)
	}
	return key, allow, true
}

func sandboxRunKey(ri RunInfo) string {
	switch {
	case ri.IntentID > 0:
		return fmt.Sprintf("task%d-intent%d", ri.TaskID, ri.IntentID)
	case ri.TaskID > 0:
		return fmt.Sprintf("task%d", ri.TaskID)
	case ri.SessionID != "":
		return ri.SessionID
	}
	return ""
}

func llmGatewayHosts() []string {
	base := strings.TrimSpace(os.Getenv("ARTIFEX_LLM_BASE_URL"))
	if base == "" {
		return nil
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	return []string{u.Hostname()}
}
