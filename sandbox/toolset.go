package sandbox

import (
	"os"
	"strings"
)

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '	' || r == '\n' }) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// resourceArgs renders resource caps; 0 means omit the limit entirely.
func resourceArgs(cfg Config, defaultPids, defaultMemory, defaultCPUs string) []string {
	pids, memory, cpus := cfg.Pids, cfg.Memory, cfg.CPUs
	if pids == "" {
		pids = defaultPids
	}
	if memory == "" {
		memory = defaultMemory
	}
	if cpus == "" {
		cpus = defaultCPUs
	}
	var args []string
	if pids == "0" {
		args = append(args, "--pids-limit", "-1")
	} else {
		args = append(args, "--pids-limit", pids)
	}
	if memory != "0" {
		args = append(args, "--memory", memory)
	}
	if cpus != "0" {
		args = append(args, "--cpus", cpus)
	}
	return args
}

func capAddArgs(cfg Config) []string {
	var args []string
	for _, cap := range cfg.CapAdd {
		if cap = strings.TrimSpace(cap); cap != "" {
			args = append(args, "--cap-add", cap)
		}
	}
	return args
}

// hostToolsetArgs mirrors the app image's tools read-only, never its data,
// credentials or run-time state. Set ARTIFEX_SANDBOX_HOST_TOOLSET=0 to opt out.
func hostToolsetArgs() []string {
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ARTIFEX_SANDBOX_HOST_TOOLSET"))); v == "0" || v == "false" || v == "off" || v == "no" {
		return nil
	}
	paths := []string{
		"/usr",
		"/opt",
		"/etc/alternatives",
		"/root/.cache/ms-playwright",
		"/app/browser_engine",
		"/app/skills",
	}
	var args []string
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		args = append(args, "-v", p+":"+p+":ro")
	}
	return args
}
