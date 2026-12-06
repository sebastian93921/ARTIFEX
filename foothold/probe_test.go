package foothold

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A beacon row with a recorded callback URL is probed through that URL; the
// platform has no live callback receiver in this build, so this is the
// supported liveness path for beacon_kind=beacon.
func TestBeaconProbeUsesProbeURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	p := NewProber()
	res := p.Probe(context.Background(), Target{
		BeatProtocol: "beacon",
		Identity:     map[string]any{"probe_url": srv.URL},
	})
	if !res.OK {
		t.Fatalf("beacon probe with probe_url failed: %+v", res)
	}
	if !strings.Contains(res.Detail, "http 204") {
		t.Fatalf("unexpected detail: %q", res.Detail)
	}
}

// Without a callback URL and without an injected BeaconCheck the probe must say
// why it cannot decide, rather than silently reporting the row dead.
func TestBeaconProbeWithoutCallbackExplains(t *testing.T) {
	p := NewProber()
	res := p.Probe(context.Background(), Target{BeatProtocol: "beacon"})
	if res.OK {
		t.Fatalf("beacon probe without callback reported alive: %+v", res)
	}
	if !strings.Contains(res.Detail, "probe_url") {
		t.Fatalf("detail should name the missing probe_url: %q", res.Detail)
	}
}
