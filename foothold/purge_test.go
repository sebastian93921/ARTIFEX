package foothold

// Cleanup-contract tests. These exercise the refusal rules that keep "one-click
// cleanup" honest: a script only runs when it can prove which artefact it
// removes, and a row that already reported purged is never executed twice.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/sebastian93921/artifex/db"
)

func TestPurgeOneRefusesAmbiguousOrMissingScripts(t *testing.T) {
	p := &Purger{Timeout: time.Second}
	called := 0
	run := func(context.Context, string) (string, error) {
		called++
		return "", nil
	}

	cases := []struct {
		name string
		row  db.Foothold
		want string // must appear in residual/skip reason
	}{
		{"no persistence", db.Foothold{ID: 1, PersistKind: "none"}, "no persistence recorded"},
		{"persistence without script", db.Foothold{ID: 2, PersistKind: "ssh_key", PersistPath: "/root/.ssh/authorized_keys"}, "no purge script recorded"},
		{"script without marker", db.Foothold{ID: 3, PersistKind: "cron", MarkerToken: "abc123", PurgeScript: "crontab -r"}, "does not reference this row's marker token"},
		{"already purged", db.Foothold{ID: 4, Status: db.FootholdPurged, PersistKind: "cron", PurgeScript: "echo abc"}, "already purged"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := p.purgeOne(context.Background(), tc.row, "single", time.Second, run)
			if res.OK {
				t.Fatal("refused script reported success")
			}
			if !res.Skipped {
				t.Fatalf("refusal should be reported as skipped: %+v", res)
			}
			blob := res.Residual + res.Output
			if !strings.Contains(blob, tc.want) {
				t.Fatalf("reason %q missing %q", blob, tc.want)
			}
		})
	}
	if called != 0 {
		t.Fatalf("refused scripts were executed %d time(s)", called)
	}
}

func TestPurgeOneRunsMarkerBoundScript(t *testing.T) {
	p := &Purger{Timeout: time.Second}
	var got string
	run := func(_ context.Context, script string) (string, error) {
		got = script
		return "removed", nil
	}
	row := db.Foothold{
		ID: 9, Label: "blue-web-01", PersistKind: "cron", MarkerToken: "tok-42",
		PurgeScript: "ssh host 'grep -v tok-42 /tmp/jobs | crontab -'",
	}
	res := p.purgeOne(context.Background(), row, "single", time.Second, run)
	if !res.OK || res.Skipped {
		t.Fatalf("marker-bound script should run: %+v", res)
	}
	if got != row.PurgeScript {
		t.Fatalf("executed %q, want %q", got, row.PurgeScript)
	}
	if res.Output != "removed" {
		t.Fatalf("output not captured: %q", res.Output)
	}
}

func TestPurgeOneReportsScriptFailureAsResidual(t *testing.T) {
	p := &Purger{Timeout: time.Second}
	run := func(context.Context, string) (string, error) {
		return "permission denied", errors.New("exit 1")
	}
	row := db.Foothold{
		ID: 10, PersistKind: "systemd", MarkerToken: "tok-9",
		PurgeScript: "ssh host 'rm -f /etc/systemd/system/tok-9.service'",
	}
	res := p.purgeOne(context.Background(), row, "single", time.Second, run)
	if res.OK || res.Skipped {
		t.Fatalf("failed script must be neither ok nor skipped: %+v", res)
	}
	if !strings.Contains(res.Residual, "exit 1") {
		t.Fatalf("residual lost the failure: %q", res.Residual)
	}
}

func TestPickFreePortIsLoopbackOnly(t *testing.T) {
	port, err := PickFreePort()
	if err != nil {
		t.Skipf("no loopback available (%v)", err)
	}
	if port < 1024 || port > 65535 {
		t.Fatalf("port %d outside the usable range", port)
	}
}

func TestProberRejectsUnknownHostQuickly(t *testing.T) {
	p := NewProber()
	p.Timeout = 300 * time.Millisecond
	start := time.Now()
	res := p.Probe(context.Background(), Target{Host: "127.0.0.1", Port: 1, BeatProtocol: "tcp"})
	if res.OK {
		t.Fatal("port 1 reported alive")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("probe ignored its timeout: %s", elapsed)
	}
	if res.Detail == "" {
		t.Fatal("failed probe carried no detail")
	}
}
