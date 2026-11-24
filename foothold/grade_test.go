package foothold

import (
	"testing"

	"github.com/sebastian93921/artifex/attack"
)

func hasTTP(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func TestGradeTiers(t *testing.T) {
	cases := []struct {
		name string
		in   GradeInput
		want string
	}{
		{
			name: "credentials only, no shell",
			in:   GradeInput{AccessKind: "http", Privilege: "unknown", Isolation: "host"},
			want: "T0",
		},
		{
			name: "unprivileged ssh shell",
			in:   GradeInput{AccessKind: "ssh", Privilege: "user", Isolation: "host"},
			want: "T1",
		},
		{
			name: "root shell, nothing else",
			in:   GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host"},
			want: "T2",
		},
		{
			name: "root shell with key, domain creds and two segments is a hub",
			in: GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host", AuthRef: "/tmp/k",
				CredentialScope: "domain", Reachable: []string{"203.0.113.0/24", "192.0.2.0/24"}},
			want: "T3",
		},
		{
			name: "domain admin is a campaign pivot",
			in:   GradeInput{AccessKind: "ssh", Privilege: "domain_admin", Isolation: "host"},
			want: "T4",
		},
		{
			name: "container root without an escape surface is capped",
			in:   GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "container"},
			want: "T1",
		},
		{
			name: "container root with a privileged flag is back on host level",
			in: GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "container",
				IsolationFlags: []string{"privileged"}},
			want: "T2",
		},
		{
			name: "escaped container with hub traits reaches T3",
			in: GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "container",
				IsolationFlags: []string{"docker_sock"}, AuthRef: "/tmp/k",
				CredentialScope: "domain", Reachable: []string{"203.0.113.0/24", "192.0.2.0/24"}},
			want: "T3",
		},
		{
			name: "network device with admin is a pivot",
			in:   GradeInput{AccessKind: "ssh", Privilege: "admin", Isolation: "network_device"},
			want: "T4",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := GradeFoothold(tc.in)
			if g.Tier != tc.want {
				t.Fatalf("tier = %s, want %s (red=%d blue=%d reasons=%v)", g.Tier, tc.want, g.RedScore, g.BlueScore, g.RedReasons)
			}
			if g.RedScore < 0 || g.RedScore > 100 || g.BlueScore < 0 || g.BlueScore > 100 {
				t.Fatalf("scores out of range: red=%d blue=%d", g.RedScore, g.BlueScore)
			}
			for _, id := range g.TTPs {
				if _, ok := attack.Lookup(id); !ok {
					t.Fatalf("rule emitted unknown technique %s", id)
				}
			}
		})
	}
}

func TestGradeRedScoreMonotonic(t *testing.T) {
	user := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "user", Isolation: "host"})
	root := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host"})
	hub := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host", AuthRef: "/k",
		CredentialScope: "domain", Reachable: []string{"a", "b"}})
	dom := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "domain_admin", Isolation: "host"})
	if !(user.RedScore < root.RedScore && root.RedScore < hub.RedScore && hub.RedScore < dom.RedScore) {
		t.Fatalf("red scores not monotonic: %d %d %d %d", user.RedScore, root.RedScore, hub.RedScore, dom.RedScore)
	}
}

func TestGradeBlueScoreReflectsNoise(t *testing.T) {
	quiet := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "user", Isolation: "host",
		PersistKind: "none", BeatSeconds: 3600})
	web := GradeFoothold(GradeInput{AccessKind: "web_shell", Privilege: "user", Isolation: "host",
		PersistKind: "webshell", BeatSeconds: 60})
	if web.BlueScore <= quiet.BlueScore {
		t.Fatalf("loud web shell (%d) should be more exposed than quiet ssh (%d)", web.BlueScore, quiet.BlueScore)
	}
	// A container shell with no persistence is the quietest place to sit.
	box := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "container",
		BeatSeconds: 3600})
	host := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host",
		BeatSeconds: 3600})
	if box.BlueScore >= host.BlueScore {
		t.Fatalf("container (%d) should be less exposed than host (%d)", box.BlueScore, host.BlueScore)
	}
}

func TestGradeStageAndNext(t *testing.T) {
	g := GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "user", Isolation: "host",
		Capabilities: []string{"lateral"}})
	if g.Stage != StageLateral {
		t.Fatalf("stage = %s, want lateral-movement", g.Stage)
	}
	if g.NextStage != StageC2 {
		t.Fatalf("next = %s, want command-and-control", g.NextStage)
	}
	// egress overrides lateral: the box is now an exit node, which is later in
	// the chain than moving through it.
	g = GradeFoothold(GradeInput{AccessKind: "ssh", Privilege: "root", Isolation: "host", AuthRef: "/k",
		Capabilities: []string{"lateral", "egress"}})
	if g.Stage != StageC2 {
		t.Fatalf("stage = %s, want command-and-control", g.Stage)
	}
	// No shell means nothing beyond access.
	g = GradeFoothold(GradeInput{AccessKind: "http", Privilege: "unknown", Isolation: "host"})
	if g.Stage != StageAccess || g.NextStage != StageExecution {
		t.Fatalf("stage = %s next = %s", g.Stage, g.NextStage)
	}
}

func TestGradeTTPMapping(t *testing.T) {
	g := GradeFoothold(GradeInput{
		AccessKind: "web_shell", Privilege: "root", Isolation: "container",
		IsolationFlags: []string{"docker_sock"}, PersistKind: "webshell",
		CredentialScope: "domain", PurgeScript: "rm -f /var/www/x.php # marker",
		OS: "linux", Reachable: []string{"203.0.113.0/24", "192.0.2.0/24"},
		Capabilities: []string{"lateral", "egress"},
	})
	wants := []string{
		"T1190",     // public-facing exploit
		"T1505.003", // web shell
		"T1609",     // container admin command
		"T1611",     // escape to host
		"T1098.004", // no: not ssh_key — ensure absence below instead
	}
	for _, want := range wants[:4] {
		if !hasTTP(g.TTPs, want) {
			t.Fatalf("missing %s in %v", want, g.TTPs)
		}
	}
	if hasTTP(g.TTPs, "T1098.004") {
		t.Fatalf("ssh_key technique leaked into a webshell mapping: %v", g.TTPs)
	}
	// Cleanup is a technique too, and v19 moved the log-clearing item.
	for _, want := range []string{"T1070.004", "T1070.003", "T1685.006"} {
		if !hasTTP(g.TTPs, want) {
			t.Fatalf("missing cleanup technique %s in %v", want, g.TTPs)
		}
	}
	if !hasTTP(g.TTPs, "T1090.001") || !hasTTP(g.TTPs, "T1572") {
		t.Fatalf("egress foothold missing proxy/tunnel techniques: %v", g.TTPs)
	}
	if len(g.Tactics) == 0 {
		t.Fatal("no tactics derived")
	}
}

func TestGradeStegoPersist(t *testing.T) {
	g := GradeFoothold(GradeInput{AccessKind: "web_shell", Privilege: "user", Isolation: "host",
		PersistKind: "stego", PersistPath: "/var/www/i/logo.png", PurgeScript: "rm -f /var/www/i/logo.png"})
	if !hasTTP(g.TTPs, "T1027.003") {
		t.Fatalf("stego persistence must map to T1027.003, got %v", g.TTPs)
	}
}

func TestTierRankAndClamp(t *testing.T) {
	if TierRank("T3") != 3 || TierRank("t0") != 0 || TierRank("") != -1 {
		t.Fatal("TierRank broken")
	}
	if clamp(-5) != 0 || clamp(150) != 100 || clamp(42) != 42 {
		t.Fatal("clamp broken")
	}
}
