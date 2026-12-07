package sandbox

import "testing"

// stubEnabledOverride replaces the process-wide hook for one test and restores the
// previous value afterwards, so no test leaks containment state into another.
func stubEnabledOverride(t *testing.T, fn func() (bool, bool)) {
	t.Helper()
	overrideMu.Lock()
	prev := overrideFn
	overrideFn = fn
	overrideMu.Unlock()
	t.Cleanup(func() {
		overrideMu.Lock()
		overrideFn = prev
		overrideMu.Unlock()
	})
}

func boolPtr(v bool) *bool { return &v }

func TestEnabledFollowsEnvWithoutOverride(t *testing.T) {
	cases := []struct {
		env  string
		want bool
	}{
		{env: "", want: true},
		{env: "host", want: false},
		{env: "off", want: false},
		{env: "false", want: false},
		{env: " docker ", want: true},
		{env: "podman", want: true},
		{env: "container", want: true},
		{env: "nonsense", want: true},
	}
	for _, c := range cases {
		t.Setenv("ARTIFEX_SANDBOX_EXEC", c.env)
		if got := Enabled(); got != c.want {
			t.Fatalf("Enabled() with ARTIFEX_SANDBOX_EXEC=%q = %v, want %v", c.env, got, c.want)
		}
		if got := ConfigFromEnv().Docker(); got != c.want {
			t.Fatalf("ConfigFromEnv().Docker() with ARTIFEX_SANDBOX_EXEC=%q = %v, want %v", c.env, got, c.want)
		}
	}
}

func TestEnabledOverrideBeatsEnvBothWays(t *testing.T) {
	cases := []struct {
		name     string
		env      string
		override *bool
		want     bool
	}{
		// A saved setting must win in both directions: env host + enabled, env docker + disabled.
		{name: "env host, setting on", env: "host", override: boolPtr(true), want: true},
		{name: "env docker, setting off", env: "docker", override: boolPtr(false), want: false},
		{name: "env podman, setting off", env: "podman", override: boolPtr(false), want: false},
		{name: "env unset, setting on", env: "", override: boolPtr(true), want: true},
		{name: "env unset, setting off", env: "", override: boolPtr(false), want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("ARTIFEX_SANDBOX_EXEC", c.env)
			on := *c.override
			stubEnabledOverride(t, func() (bool, bool) { return on, true })
			if got := Enabled(); got != c.want {
				t.Fatalf("Enabled() = %v, want %v", got, c.want)
			}
			cfg := ConfigFromEnv()
			if cfg.Docker() != c.want {
				t.Fatalf("ConfigFromEnv().Docker() = %v, want %v", cfg.Docker(), c.want)
			}
			// The override changes only the mode; the rest still comes from the environment.
			if cfg.CLI == "" || cfg.Image == "" {
				t.Fatalf("override dropped the env-derived config: %+v", cfg)
			}
		})
	}
}

func TestEnabledOverrideAbsentFallsThrough(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "docker")
	// ok=false means "no saved setting"; the env default must still apply.
	stubEnabledOverride(t, func() (bool, bool) { return false, false })
	if !Enabled() {
		t.Fatal("Enabled() = false with ARTIFEX_SANDBOX_EXEC=docker and no saved setting")
	}
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	if Enabled() {
		t.Fatal("Enabled() = true with ARTIFEX_SANDBOX_EXEC=host and no saved setting")
	}
}

func TestSetEnabledOverrideRestore(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	restoreA := SetEnabledOverride(func() (bool, bool) { return true, true })
	if !Enabled() {
		t.Fatal("Enabled() = false after installing an enabling override")
	}
	restoreB := SetEnabledOverride(func() (bool, bool) { return false, true })
	if Enabled() {
		t.Fatal("Enabled() = true after installing a disabling override")
	}
	// Restoring a superseded install is a no-op; the newest override still applies.
	restoreA()
	if Enabled() {
		t.Fatal("restoring a superseded override changed the effective mode")
	}
	restoreB()
	if Enabled() {
		t.Fatal("Enabled() = true after clearing the override with ARTIFEX_SANDBOX_EXEC=host")
	}
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "docker")
	if !Enabled() {
		t.Fatal("Enabled() = false after clearing the override with ARTIFEX_SANDBOX_EXEC=docker")
	}
}

func TestSessionConfigUsesOverride(t *testing.T) {
	t.Setenv("ARTIFEX_SANDBOX_EXEC", "host")
	stubEnabledOverride(t, func() (bool, bool) { return true, true })
	m := &Manager{sessions: map[string]*Session{}}
	s := m.Session(t.Context(), t.TempDir())
	if s == nil {
		t.Fatal("Session() = nil")
	}
	if !s.cfg.Docker() {
		t.Fatalf("new session config = %q, want %q", s.cfg.Mode, ModeDocker)
	}
}
