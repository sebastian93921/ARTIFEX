package locale

// Edge check: every foothold-facing English string that has a translation must
// resolve in the zh catalog (no silent English fallback), and format verbs must
// stay compatible with the English source.

import (
	"reflect"
	"testing"
)

func TestFHEdgeFootholdZHKeysRegistered(t *testing.T) {
	keys := []string{
		"foothold registry is not enabled on this server",
		"refused: ",
		"foothold not found: ",
		"foothold is pending (never beat); wait for the first heartbeat or probe it first",
		"tunnel manager is not enabled on this server",
		"scope must be single or task (company/all are operator-only)",
		"invalid arguments: ",
		"(no footholds yet — after taking control of an in-scope asset, register it with foothold_register: capabilities, reachable networks and identity traits are what make it reusable.)",
	}
	for _, key := range keys {
		zh, ok := zhCatalog[key]
		if !ok || zh == "" {
			t.Errorf("DEF candidate: zh catalog missing foothold key %q", key)
			continue
		}
		if zh == key {
			t.Errorf("DEF candidate: zh key %q has no translation", key)
		}
		if !reflect.DeepEqual(formatArguments(key), formatArguments(zh)) {
			t.Errorf("format verbs differ for %q: en=%v zh=%v", key, formatArguments(key), formatArguments(zh))
		}
	}
}

func TestFHEdgeFootholdRulesTranslationComplete(t *testing.T) {
	en := "Rules: (1) Route target traffic through an existing foothold's egress (foothold_use) before inventing new infrastructure"
	zh, ok := zhCatalog[en]
	if !ok {
		// The rule block is a long key; verify by suffix rather than exact match.
		for k, v := range zhCatalog {
			if len(k) > 40 && k[:40] == en[:40] {
				zh, ok = v, true
				break
			}
		}
	}
	if !ok || zh == "" {
		t.Errorf("DEF candidate: foothold rules block not translated")
	}
}
