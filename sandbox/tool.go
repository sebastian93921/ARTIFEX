package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"
)

// Wrap routes shell-executing tools through the session's sandbox.
func (s *Session) Wrap(tools []actool.CoreTool) []actool.CoreTool {
	out := make([]actool.CoreTool, len(tools))
	for i, t := range tools {
		switch t.Name() {
		case "Bash":
			out[i] = &bashTool{CoreTool: t, s: s}
		case "shell_open":
			out[i] = &shellOpenTool{CoreTool: t, s: s}
		default:
			out[i] = t
		}
	}
	return out
}

type bashTool struct {
	actool.CoreTool
	s *Session
}

func (b *bashTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	var a struct {
		Command         string `json:"command"`
		TimeoutMS       int    `json:"timeout_ms"`
		RunInBackground bool   `json:"run_in_background"`
	}
	if err := json.Unmarshal(in, &a); err != nil {
		return actool.Result{}, err
	}
	if strings.TrimSpace(a.Command) == "" {
		return actool.Errorf("Error: command is required"), nil
	}
	timeout := 120 * time.Second
	if a.TimeoutMS > 0 {
		timeout = time.Duration(a.TimeoutMS) * time.Millisecond
		if timeout > 600*time.Second {
			timeout = 600 * time.Second
		}
	}
	var workdir string
	var env []string
	if tc != nil {
		workdir = tc.WorkingDir
		env = tc.Env
	}
	res, err := b.s.Run(ctx, Spec{Command: a.Command, Workdir: workdir, Env: env, Timeout: timeout, Detach: a.RunInBackground})
	if err != nil {
		return actool.Errorf("[sandbox] " + err.Error()), nil
	}
	if a.RunInBackground {
		return actool.Text(fmt.Sprintf("Running in the sandbox. Output file: %s\nRead it with the Bash tool (e.g. `tail -n 40 %s`); it is a path inside the sandbox, not on the host.", res.LogPath, res.LogPath)), nil
	}
	out := actool.Capture(tc, res.Output)
	if res.TimedOut {
		return actool.Errorf(out + fmt.Sprintf("\n\n[command timed out after %s]", timeout)), nil
	}
	if res.ExitCode != 0 {
		if strings.TrimSpace(out) == "" {
			out = "(no output)"
		}
		return actool.Errorf(fmt.Sprintf("%s\n\n[exit code %d]", out, res.ExitCode)), nil
	}
	if strings.TrimSpace(out) == "" {
		out = "(command produced no output)"
	}
	return actool.Text(out), nil
}

type shellOpenTool struct {
	actool.CoreTool
	s *Session
}

func (t *shellOpenTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	var a map[string]any
	if err := json.Unmarshal(in, &a); err != nil {
		return actool.Result{}, err
	}
	command, _ := a["command"].(string)
	workdir := ""
	if tc != nil {
		workdir = tc.WorkingDir
	}
	if strings.TrimSpace(command) == "" {
		return t.CoreTool.Call(ctx, in, tc)
	}
	// Bring the container up, then open the PTY inside it.
	if _, err := t.s.Run(ctx, Spec{Command: "true", Workdir: workdir, Timeout: 30 * time.Second}); err != nil {
		return actool.Errorf("[sandbox] " + err.Error()), nil
	}
	name := t.s.ContainerName()
	if name == "" {
		return t.CoreTool.Call(ctx, in, tc)
	}
	a["command"] = t.s.cfg.CLI + " exec -it " + name + " /bin/sh -lc " + shellQuote(command)
	rewritten, _ := json.Marshal(a)
	return t.CoreTool.Call(ctx, rewritten, tc)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// filterProxyEnv drops host proxy settings from a sandbox exec environment; the
// container's own proxy/CA env is authoritative.
func filterProxyEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		k, _, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(k) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
			"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS",
			"GIT_SSL_CAINFO":
			continue
		}
		out = append(out, e)
	}
	return out
}
