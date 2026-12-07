package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"
	"github.com/sebastian93921/artifex/locale"
	"github.com/sebastian93921/artifex/sandbox"
)

func sandboxEnv(tc *actool.ToolContext) []string {
	if tc != nil {
		return tc.Env
	}
	return nil
}

func sandboxCommand(ctx context.Context, command, workdir string, env []string, tc *actool.ToolContext, timeout time.Duration) (actool.Result, error) {
	res, err := sandbox.Run(ctx, sandbox.Spec{Command: command, Workdir: workdir, Env: env, Timeout: timeout})
	if err != nil {
		return actool.Errorf("[sandbox] " + err.Error()), nil
	}
	out := actool.Capture(tc, res.Output)
	if res.TimedOut {
		return actool.Errorf(out + locale.Text(locale.FromContext(ctx), "\n... [terminated after timeout] ...")), nil
	}
	if res.ExitCode != 0 {
		if strings.TrimSpace(out) == "" {
			out = locale.Text(locale.FromContext(ctx), "(no output)")
		}
		return actool.Errorf(out + "\n" + locale.Text(locale.FromContext(ctx), "[exit code %d]", res.ExitCode)), nil
	}
	return actool.Text(out), nil
}

// toolScriptDir is the run-dir scratch directory tool scripts are written to.
// The sandbox sees the run dir at /work, so the sandboxed command refers to the
// script relatively.
const toolScriptDir = ".tools"

// writeToolScript writes code to a fresh file under workDir/.tools and returns
// the script path relative to workDir (slash-separated). Both the directory and
// the file are created through os.Root, which refuses to follow a symlink out of
// the run dir: a hostile `.tools -> /etc` cannot redirect the write, it fails.
func writeToolScript(workDir, key, code string) (string, error) {
	root, err := os.OpenRoot(workDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := root.MkdirAll(toolScriptDir, 0o755); err != nil {
		return "", err
	}
	// os.Root has no CreateTemp; O_CREATE|O_EXCL on a random name is the
	// equivalent, and it never truncates an existing file.
	for attempt := 0; attempt < 32; attempt++ {
		rel := toolScriptDir + "/" + key + "-" + randomSuffix() + ".py"
		f, err := root.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err := f.WriteString(code); err != nil {
			f.Close()
			_ = root.Remove(rel)
			return "", err
		}
		if err := f.Close(); err != nil {
			_ = root.Remove(rel)
			return "", err
		}
		return rel, nil
	}
	return "", errors.New("could not allocate a unique tool script name")
}

func randomSuffix() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "tmp"
	}
	return hex.EncodeToString(b[:])
}

// execPythonSandbox writes the script under the run dir and executes it inside
// the intent's sandbox with the params JSON on stdin.
func execPythonSandbox(ctx context.Context, interp, key, code string, params map[string]any, tc *actool.ToolContext, workDir string, timeout time.Duration) (string, error) {
	rel, err := writeToolScript(workDir, key, code)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(filepath.Join(workDir, filepath.FromSlash(rel))) }()

	env := append([]string{}, sandboxEnv(tc)...)
	for k, v := range params {
		if sv, ok := scalarStr(v); ok {
			env = append(env, "TOOL_"+strings.ToUpper(k)+"="+sv)
		}
	}
	pj, _ := json.Marshal(params)
	// Relative to the run dir, so the same command works inside the sandbox
	// (cwd /work) and on host fallback (cmd.Dir=workDir).
	line := filepath.Base(interp) + " " + shellQuote("./"+rel)
	res, err := sandbox.Run(ctx, sandbox.Spec{Command: line, Workdir: workDir, Env: env, Stdin: pj, Timeout: timeout})
	if err != nil {
		return "", err
	}
	body := res.Output
	if res.TimedOut {
		body += locale.Text(locale.FromContext(ctx), "\n... [terminated after timeout] ...")
	} else if res.ExitCode != 0 {
		body += locale.Text(locale.FromContext(ctx), "\n[exit: exit status %d]", res.ExitCode)
	}
	return body, nil
}
