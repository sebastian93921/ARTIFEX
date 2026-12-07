package attack

// Lookup, validation and legacy resolution for the offline catalog.

import (
	"regexp"
	"sort"
	"strings"
)

// idPattern matches a technique (Txxxx) or sub-technique (Txxxx.yyy) ID.
var idPattern = regexp.MustCompile(`^T\d{4}(\.\d{3})?$`)

var (
	byID     = map[string]Technique{}
	bySlug   = map[string]TacticDef{}
	legacyTo = map[string]string{}
)

func init() {
	for _, t := range Techniques {
		byID[t.ID] = t
		for _, old := range t.Legacy {
			// First writer wins: a revoked ID maps to one replacement.
			if _, ok := legacyTo[old]; !ok {
				legacyTo[old] = t.ID
			}
		}
	}
	for _, t := range Tactics {
		bySlug[t.Slug] = t
	}
}

// Normalize cleans user/agent/model input into canonical form. It accepts a
// lowercase id, a missing T prefix, or a dash used instead of a dot.
func Normalize(id string) string {
	s := strings.ToUpper(strings.TrimSpace(id))
	s = strings.TrimPrefix(s, "MITRE:")
	s = strings.ReplaceAll(s, " ", "")
	if s == "" {
		return ""
	}
	if !strings.HasPrefix(s, "T") && idPattern.MatchString("T"+s) {
		s = "T" + s
	}
	// T1505-003 -> T1505.003 (typo tolerance for model output).
	if i := strings.Index(s, "-"); i > 0 && !strings.Contains(s, ".") {
		if idPattern.MatchString(s[:i] + "." + s[i+1:]) {
			s = s[:i] + "." + s[i+1:]
		}
	}
	return s
}

// Lookup resolves a current technique. It does NOT follow legacy IDs; use
// Resolve for that.
func Lookup(id string) (Technique, bool) {
	t, ok := byID[Normalize(id)]
	return t, ok
}

// Resolve maps a technique ID to its current form, following a v19 revocation
// when needed. The second return reports whether the input was a revoked ID.
func Resolve(id string) (current string, wasLegacy bool, ok bool) {
	n := Normalize(id)
	if _, found := byID[n]; found {
		return n, false, true
	}
	if next, found := legacyTo[n]; found {
		return next, true, true
	}
	return n, false, false
}

// Tactic returns the tactic slug for a technique (empty when unknown).
func Tactic(id string) string {
	if t, ok := Lookup(id); ok {
		return t.Tactic
	}
	return ""
}

// TacticOf maps a slug to its definition.
func TacticOf(slug string) (TacticDef, bool) {
	t, ok := bySlug[strings.ToLower(strings.TrimSpace(slug))]
	return t, ok
}

// TacticName returns the display name for a slug (the slug itself when unknown).
func TacticName(slug string) string {
	if t, ok := TacticOf(slug); ok {
		return t.Name
	}
	return slug
}

// TacticOrder returns a slug's position in the matrix (0-based, -1 unknown).
func TacticOrder(slug string) int {
	slug = strings.ToLower(strings.TrimSpace(slug))
	for i, t := range Tactics {
		if t.Slug == slug {
			return i
		}
	}
	return -1
}

// Candidates returns up to n catalog IDs closest to the input, for error
// messages that help an agent self-correct instead of guessing again.
func Candidates(id string, n int) []string {
	want := Normalize(id)
	if n <= 0 {
		return nil
	}
	type scored struct {
		id   string
		dist int
	}
	out := make([]scored, 0, len(Techniques))
	for _, t := range Techniques {
		out = append(out, scored{t.ID, levenshtein(want, t.ID)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].dist != out[j].dist {
			return out[i].dist < out[j].dist
		}
		return out[i].id < out[j].id
	})
	res := make([]string, 0, n)
	for i := 0; i < len(out) && i < n; i++ {
		res = append(res, out[i].id)
	}
	return res
}

// Validate checks a list of IDs, resolving revoked ones. unknown holds inputs
// that resolved to nothing; changed holds legacy -> current rewrites.
func Validate(ids []string) (clean []string, changed map[string]string, unknown []string) {
	changed = map[string]string{}
	seen := map[string]bool{}
	for _, raw := range ids {
		cur, wasLegacy, ok := Resolve(raw)
		if !ok {
			unknown = append(unknown, strings.TrimSpace(raw))
			continue
		}
		if wasLegacy {
			changed[strings.TrimSpace(raw)] = cur
		}
		if seen[cur] {
			continue
		}
		seen[cur] = true
		clean = append(clean, cur)
	}
	sort.Slice(clean, func(i, j int) bool {
		oi, oj := TacticOrder(Tactic(clean[i])), TacticOrder(Tactic(clean[j]))
		if oi != oj {
			return oi < oj
		}
		return clean[i] < clean[j]
	})
	return clean, changed, unknown
}

// ByTactic groups the catalog by tactic slug, in matrix order.
func ByTactic() map[string][]Technique {
	out := make(map[string][]Technique, len(Tactics))
	for _, t := range Techniques {
		out[t.Tactic] = append(out[t.Tactic], t)
	}
	for k := range out {
		items := out[k]
		sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
		out[k] = items
	}
	return out
}

func levenshtein(a, b string) int {
	if a == b {
		return 0
	}
	if a == "" {
		return len(b)
	}
	if b == "" {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := 0; j <= len(b); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if cur[j-1]+1 < m {
				m = cur[j-1] + 1
			}
			if prev[j-1]+cost < m {
				m = prev[j-1] + cost
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
