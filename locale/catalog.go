package locale

import (
	"fmt"
	"sync"
)

// catalog holds every localizable human message keyed by a stable message key.
// English is authoritative: every key MUST have an En entry. An unknown key
// falls back to the key itself, so a lookup never panics.
//
// Keys are dotted, namespaced by domain (e.g. "api.task.not_found"). Interpolation
// uses fmt verbs; pass args to T in the same order the verbs appear.
var catalog = map[string]string{}

// catalogMu guards both catalogs. Registration normally happens in init(), but
// tests register dynamic templates while background goroutines may translate.
var catalogMu sync.RWMutex

// Register adds (or overrides) a catalog entry for a message key. Packages call
// this from init() so their domain strings live next to the code that uses them
// while the negotiation/formatting logic stays here. En is required.
func Register(key, en string) {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	catalog[key] = en
}

// Lookup returns the raw (un-interpolated) template for key. The zh catalog is
// consulted first when lang is Zh; keys without a zh translation fall back to
// English. ok reports whether any catalog entry was found; a total miss returns
// the key itself so a missing translation is visible but never fatal.
func Lookup(l Lang, key string) (string, bool) {
	catalogMu.RLock()
	defer catalogMu.RUnlock()
	if l == Zh {
		if zh, ok := zhCatalog[key]; ok && zh != "" {
			return zh, true
		}
	}
	s, exists := catalog[key]
	if !exists {
		return key, false
	}
	return s, true
}

// T resolves key for lang and interpolates args with fmt.Sprintf when any are
// given. Unknown keys return the key verbatim so a missing translation is visible
// but never fatal.
func T(l Lang, key string, args ...any) string {
	s, _ := Lookup(l, key)
	if len(args) == 0 {
		return s
	}
	return fmt.Sprintf(s, args...)
}

// Has reports whether key exists in the catalog (any language).
func Has(key string) bool {
	catalogMu.RLock()
	defer catalogMu.RUnlock()
	_, ok := catalog[key]
	return ok
}

// Text translates an explicitly selected built-in English template only.
// Do not pass arbitrary user content or evidence to this function.
func Text(l Lang, english string, args ...any) string { return T(l, english, args...) }
