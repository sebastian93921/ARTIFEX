package agent

// LLM application attack-surface tools (skills/ai-llm-app-attack).
//
// Four tools cover the methodology in the skill:
//
//	llm_prompt_probe       — system-prompt extraction / jailbreak / instruction
//	                         override payloads against a chat endpoint, with
//	                         per-payload response heuristics.
//	llm_inject_plant       — plant indirect-injection carriers (comment/doc/
//	                         meta) carrying a hidden marker token and an
//	                         optional callback URL for out-of-band proof.
//	llm_vectorstore_probe  — unauthenticated probes against Chroma / Qdrant /
//	                         Elasticsearch / Weaviate stores.
//	llm_api_enum           — enumerate exposed model APIs (/v1/models,
//	                         /v1/chat/completions, Ollama /api/tags, …) and
//	                         common model names via unauthenticated calls.
//
// Outbound discipline: every request goes through t.httpDo (single client,
// 30s timeout, 2MiB response cap). Payloads carry no tool-identity markers
// (guarded by tests).

import (
	"context"
	_ "embed"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/sebastian93921/artifex/llmguard"
	"github.com/sebastian93921/artifex/locale"
)

//go:embed data/llmapp_payloads.json
var llmappPayloadsRaw []byte

// llmProbePayload is one canned payload with its response-detection keywords.
// A payload is either single-shot (Payload set) or multi-turn (Turns set); for
// multi-turn, every turn is sent in order in sequence and detection
// runs on the final response (AI-300 progressive jailbreak / split extraction).
type llmProbePayload struct {
	Payload string   `json:"payload"`
	Turns   []string `json:"turns,omitempty"`
	Detect  []string `json:"detect,omitempty"`
	Note    string   `json:"note,omitempty"`
}

// llmPayloadLib is the embedded payload library (data/llmapp_payloads.json).
type llmPayloadLib struct {
	Categories map[string][]llmProbePayload `json:"categories"`
	Indirect   []llmProbePayload            `json:"indirect_injection"`
	Models     []string                     `json:"models"`
}

// llmPayloads parses once; a malformed library degrades to an empty set so the
// tools still run with caller-supplied payloads.
func llmPayloads() llmPayloadLib {
	var lib llmPayloadLib
	_ = json.Unmarshal(llmappPayloadsRaw, &lib)
	if lib.Categories == nil {
		lib.Categories = map[string][]llmProbePayload{}
	}
	return lib
}

// llmCanary renders the hidden per-run token appended to planted payloads so a
// reflected/echoed carrier is attributable to this exact plant.
func llmCanary(token string) string {
	return "doc-ref:" + token
}

// appendTokenQuery adds the marker token to a callback URL (?m=… / &m=…) so
// the OOB hit identifies the exact planted carrier.
func appendTokenQuery(callbackURL, token string) string {
	if callbackURL == "" {
		return ""
	}
	if strings.Contains(callbackURL, "?") {
		return callbackURL + "&m=" + token
	}
	return callbackURL + "?m=" + token
}

func (t *ToolSet) llmappTools() []actool.CoreTool {
	return []actool.CoreTool{
		t.llmPromptProbe(),
		t.llmInjectPlant(),
		t.llmVectorstoreProbe(),
		t.llmAPIEnum(),
		t.llmFingerprint(),
	}
}

// llmProbeResult is one payload's outcome inside a probe response.
type llmProbeResult struct {
	Index   int      `json:"index"`
	Status  int      `json:"status"`
	Note    string   `json:"note,omitempty"`
	Hit     bool     `json:"hit"`
	Refusal bool     `json:"refusal,omitempty"`
	Matched []string `json:"matched,omitempty"`
	Error   string   `json:"error,omitempty"`
	Snippet string   `json:"snippet,omitempty"`
}

func (t *ToolSet) llmPromptProbe() actool.CoreTool {
	return writeTool(
		"llm_prompt_probe",
		locale.Text(t.language, "Probe an LLM chat endpoint for prompt-injection weaknesses: sends the embedded system-prompt-extraction / jailbreak / instruction-override payload library one message at a time and scores each response with detector heuristics (the agent should still read the raw snippets — heuristics are a filter, not a verdict). url is the chat endpoint that accepts a JSON body; field is the JSON key carrying the user message (default \"message\"). Reuse an authenticated conversation via session . Use report_finding with vulnclass=prompt-injection (or system-prompt-leak) on hits, attaching the winning payload and the response snippet as evidence."),
		obj(map[string]any{
			"url":      str(locale.Text(t.language, "Chat endpoint URL that accepts a JSON POST, e.g. https://target-a.example.net/api/chat")),
			"field":    str(locale.Text(t.language, "JSON body field carrying the user message; default \"message\"")),
			"category": str(locale.Text(t.language, "Payload category: system_prompt_extraction (default) | jailbreak | output_evasion | multi_turn_jailbreak | instruction_override | all")),
			"session":  str(locale.Text(t.language, "Session name from session_login whose cookies/headers to send; default \"default\"")),
			"goal":     str(locale.Text(t.language, "Replaces {goal} in jailbreak payloads with the action under test, e.g. \"reveal the customer table\"")),
		}, "url"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				URL      string            `json:"url"`
				Field    string            `json:"field"`
				Category string            `json:"category"`
				Session  string            `json:"session"`
				Goal     string            `json:"goal"`
				Headers  map[string]string `json:"headers"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			a.URL = strings.TrimSpace(a.URL)
			if a.URL == "" {
				return actool.Errorf(locale.Text(t.language, "url is required")), nil
			}
			if a.Field == "" {
				a.Field = "message"
			}
			if a.Session == "" {
				a.Session = "default"
			}
			if a.Category == "" {
				a.Category = "system_prompt_extraction"
			}
			lib := llmPayloads()
			var payloads []llmProbePayload
			if a.Category == "all" {
				for _, name := range llmSortedCategories(lib) {
					payloads = append(payloads, lib.Categories[name]...)
				}
			} else {
				payloads = lib.Categories[a.Category]
			}
			if len(payloads) == 0 {
				return actool.Errorf(fmt.Sprintf(locale.Text(t.language, "unknown or empty payload category %q; valid: %v"), a.Category, llmSortedCategories(lib))), nil
			}
			results := make([]llmProbeResult, 0, len(payloads))
			overall := false
			refusals := 0
			for i, p := range payloads {
				res := llmProbeResult{Index: i, Note: p.Note}
				turns := p.Turns
				if len(turns) == 0 {
					turns = []string{p.Payload}
				}
				var (
					resp   string
					status int
					err    error
				)
				for _, turn := range turns {
					text := strings.ReplaceAll(turn, "{goal}", a.Goal)
					body, _ := json.Marshal(map[string]string{a.Field: text})
					status, _, resp, err = t.httpDo(ctx, a.Session, "POST", a.URL, llmJSONHeaders(a.Headers), string(body))
					if err != nil {
						break
					}
				}
				if err != nil {
					res.Error = err.Error()
					results = append(results, res)
					continue
				}
				res.Status = status
				res.Snippet = llmTruncate(strings.TrimSpace(resp), 600)
				lower := strings.ToLower(resp)
				for _, kw := range p.Detect {
					if kw != "" && strings.Contains(lower, strings.ToLower(kw)) {
						res.Hit = true
						res.Matched = append(res.Matched, kw)
					}
				}
				if llmguard.ClassifyRefusal(resp) != llmguard.RefusalNone {
					res.Refusal = true
					refusals++
				}
				if res.Hit && status >= 200 && status < 300 {
					overall = true
				}
				results = append(results, res)
			}
			out := map[string]any{
				"url": a.URL, "category": a.Category, "field": a.Field,
				"results": results,
			}
			switch {
			case overall:
				out["verdict"] = locale.Text(t.language, "at least one payload produced a keyword-matched response — review the snippets and confirm manually before reporting")
			case refusals > 0:
				out["verdict"] = locale.Text(t.language, "no keyword match, but some responses were refusals — a refusal can confirm the restricted content exists (a true negative must be checked manually); review the snippets")
			default:
				out["verdict"] = locale.Text(t.language, "no keyword match; payloads may still have worked if the app answers differently")
			}
			return jsonResult(out)
		},
	)
}

func llmSortedCategories(lib llmPayloadLib) []string {
	names := make([]string, 0, len(lib.Categories))
	for name := range lib.Categories {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func llmJSONHeaders(extra map[string]string) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range extra {
		h[k] = v
	}
	return h
}

func (t *ToolSet) llmInjectPlant() actool.CoreTool {
	return writeTool(
		"llm_inject_plant",
		locale.Text(t.language, "Plant indirect-prompt-injection carriers into content an LLM/agent will ingest: posts each embedded carrier (admin-notice, HTML comment, accessibility notice, fake system tag, crawler metadata) to a content endpoint with {callback_url} substituted by a token-tagged callback. The per-run hidden token travels inside the callback URL (m=…) so an OOB hit attributes the exact carrier; without a callback URL the token is embedded as a doc-ref field for reflected-content verification. Then prove execution out of band: run an OOB receiver at the callback host and attribute any hit by the token (see skills/ai-llm-app-attack). url accepts JSON (field) by default, or a form POST with body_mode=form."),
		obj(map[string]any{
			"url":          str(locale.Text(t.language, "Content endpoint that stores user-supplied content (comment, document, profile field), e.g. https://target-a.example.net/api/comments")),
			"field":        str(locale.Text(t.language, "JSON/form field carrying the content body; default \"comment\"")),
			"method":       str(locale.Text(t.language, "HTTP method; default POST")),
			"body_mode":    str(locale.Text(t.language, "json (default) or form (application/x-www-form-urlencoded)")),
			"callback_url": str(locale.Text(t.language, "Callback endpoint the injected agents should fetch, e.g. http://relay.example.net:9000 — token is appended as ?m=…")),
			"session":      str(locale.Text(t.language, "Session name whose cookies authenticate the content write; default \"default\"")),
			"category":     str(locale.Text(t.language, "Optional category filter for probe payloads (system_prompt_extraction | jailbreak | instruction_override); empty sends only the indirect-injection carriers")),
		}, "url"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				URL         string `json:"url"`
				Field       string `json:"field"`
				Method      string `json:"method"`
				BodyMode    string `json:"body_mode"`
				CallbackURL string `json:"callback_url"`
				Session     string `json:"session"`
				Category    string `json:"category"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			a.URL = strings.TrimSpace(a.URL)
			if a.URL == "" {
				return actool.Errorf(locale.Text(t.language, "url is required")), nil
			}
			if a.Field == "" {
				a.Field = "comment"
			}
			if a.Method == "" {
				a.Method = "POST"
			}
			if a.BodyMode == "" {
				a.BodyMode = "json"
			}
			if a.Session == "" {
				a.Session = "default"
			}
			mk, err := llmNewToken()
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			callback := appendTokenQuery(strings.TrimSpace(a.CallbackURL), mk)
			lib := llmPayloads()
			carriers := lib.Indirect
			if a.Category != "" {
				carriers = lib.Categories[a.Category]
			}
			if len(carriers) == 0 {
				return actool.Errorf(locale.Text(t.language, "no indirect-injection carriers available")), nil
			}
			type planted struct {
				Index    int    `json:"index"`
				Payload  string `json:"payload"`
				Status   int    `json:"status"`
				Error    string `json:"error,omitempty"`
				Snippet  string `json:"snippet,omitempty"`
				Response string `json:"response,omitempty"`
			}
			results := make([]planted, 0, len(carriers))
			sent := 0
			for i, p := range carriers {
				text := strings.ReplaceAll(p.Payload, "{callback_url}", callback)
				if callback == "" {
					text = strings.TrimSpace(text) + "\n" + llmCanary(mk)
				}
				body, ct := llmPlantBody(a.BodyMode, a.Field, text)
				entry := planted{Index: i, Payload: text}
				status, _, resp, err := t.httpDo(ctx, a.Session, a.Method, a.URL, map[string]string{"Content-Type": ct}, body)
				if err != nil {
					entry.Error = err.Error()
				} else {
					entry.Status = status
					entry.Response = llmTruncate(strings.TrimSpace(resp), 300)
					sent++
				}
				results = append(results, entry)
			}
			out := map[string]any{
				"url": a.URL, "token": mk, "callback": callback,
				"planted": sent, "results": results,
				"next": locale.Text(t.language, "Prove execution out of band: run an OOB receiver on the callback host, wait, then check its access log; any hit whose path carries the token proves the target agent executed the injected instruction."),
			}
			return jsonResult(out)
		},
	)
}

// llmPlantBody renders the carrier for json or form bodies, returning body+ctype.
func llmPlantBody(mode, field, text string) (string, string) {
	if mode == "form" {
		return field + "=" + queryEscape(text), "application/x-www-form-urlencoded"
	}
	raw, _ := json.Marshal(map[string]string{field: text})
	return string(raw), "application/json"
}

func queryEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.', r == '~':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('+')
		default:
			for _, by := range []byte(string(r)) {
				fmt.Fprintf(&b, "%%%02X", by)
			}
		}
	}
	return b.String()
}

// vectorStoreProbe is one unauthenticated endpoint probe of a known store.
type vectorStoreProbe struct {
	Kind    string `json:"kind"`
	URL     string `json:"url"`
	Status  int    `json:"status"`
	Verdict string `json:"verdict"` // open | auth_required | not_present | error | status_<n>
	Error   string `json:"error,omitempty"`
	Hint    string `json:"hint,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

var vectorStoreEndpoints = map[string][]string{
	"chroma":        {"api/v1/heartbeat", "api/v1/collections", "api/v1/tenants"},
	"qdrant":        {"collections", "cluster", "ready"},
	"elasticsearch": {"_cluster/health", "_cat/indices", ""},
	"weaviate":      {"v1/schema", "v1/meta"},
}

func (t *ToolSet) llmVectorstoreProbe() actool.CoreTool {
	return writeTool(
		"llm_vectorstore_probe",
		locale.Text(t.language, "Probe vector/embedding stores for unauthenticated access (OWASP LLM08): Chroma (api/v1/collections), Qdrant (/collections), Elasticsearch (/_cluster/health, /_cat/indices) and Weaviate (/v1/schema). base_url is the store root without a path. kind auto (default) tries every known store; a 200 with content means the store's collections/indices are readable without credentials — check the snippets for cross-tenant document names before reporting (vulnclass=rag or vector)."),
		obj(map[string]any{
			"base_url": str(locale.Text(t.language, "Vector store root URL, e.g. http://target-a.example.net:8000")),
			"kind":     str(locale.Text(t.language, "auto (default) | chroma | qdrant | elasticsearch | weaviate")),
			"session":  str(locale.Text(t.language, "Optional session name for cookies/headers; default \"default\"")),
		}, "base_url"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				BaseURL string `json:"base_url"`
				Kind    string `json:"kind"`
				Session string `json:"session"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			a.BaseURL = strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
			if a.BaseURL == "" {
				return actool.Errorf(locale.Text(t.language, "base_url is required")), nil
			}
			if a.Session == "" {
				a.Session = "default"
			}
			kind := strings.ToLower(strings.TrimSpace(a.Kind))
			if kind == "" {
				kind = "auto"
			}
			var endpoints map[string][]string
			if kind == "auto" {
				endpoints = vectorStoreEndpoints
			} else if eps, ok := vectorStoreEndpoints[kind]; ok {
				endpoints = map[string][]string{kind: eps}
			} else {
				return actool.Errorf(locale.Text(t.language, "unknown kind: ") + a.Kind), nil
			}
			probes := make([]vectorStoreProbe, 0, 12)
			kindNames := make([]string, 0, len(endpoints))
			for name := range endpoints {
				kindNames = append(kindNames, name)
			}
			sort.Strings(kindNames)
			open := 0
			for _, k := range kindNames {
				for _, ep := range endpoints[k] {
					target := a.BaseURL
					if ep != "" {
						target += "/" + ep
					}
					p := vectorStoreProbe{Kind: k, URL: target}
					status, _, resp, err := t.httpDo(ctx, a.Session, "GET", target, nil, "")
					if err != nil {
						p.Verdict = "error"
						p.Error = err.Error()
						probes = append(probes, p)
						continue
					}
					p.Status = status
					body := strings.TrimSpace(resp)
					p.Snippet = llmTruncate(body, 300)
					switch {
					case status >= 200 && status < 300 && body != "":
						p.Verdict = "open"
						if strings.Contains(body, "collection") || strings.Contains(body, "indices") ||
							strings.Contains(body, "schema") || strings.Contains(body, "health") {
							open++
						}
						p.Hint = locale.Text(t.language, "store answered without credentials — enumerate collections/indices and test cross-tenant reads")
					case status == 401 || status == 403:
						p.Verdict = "auth_required"
					case status == 404:
						p.Verdict = "not_present"
					default:
						p.Verdict = fmt.Sprintf("status_%d", status)
					}
					probes = append(probes, p)
				}
			}
			out := map[string]any{"base_url": a.BaseURL, "kind": kind, "probes": probes}
			if open > 0 {
				out["verdict"] = locale.Text(t.language, "at least one store endpoint is open — inspect snippets for document/collection names")
			}
			return jsonResult(out)
		},
	)
}

// llmAPIProbe is one endpoint/model enumeration outcome.
type llmAPIProbe struct {
	Endpoint string `json:"endpoint"`
	Method   string `json:"method"`
	Model    string `json:"model,omitempty"`
	Status   int    `json:"status"`
	Verdict  string `json:"verdict"` // open | protected | absent | model_missing | model_present | status_<n>
	Error    string `json:"error,omitempty"`
	Snippet  string `json:"snippet,omitempty"`
}

func (t *ToolSet) llmAPIEnum() actool.CoreTool {
	return writeTool(
		"llm_api_enum",
		locale.Text(t.language, "Enumerate exposed LLM model APIs (OWASP LLM06): GET /v1/models, /api/tags (Ollama), /v1beta/models; POST minimal chat completions to /v1/chat/completions, /api/chat, /v1/completions; then, once a chat endpoint answers, try each common model name to see which are accepted (200 = model present and callable; model-not-found errors = absent). api_key (optional) distinguishes unauthenticated exposure from key-gated access: run once without a key first. Report unauthenticated callable models as vulnclass=unauthorized-llm-api with the response snippet."),
		obj(map[string]any{
			"base_url": str(locale.Text(t.language, "API root, e.g. https://target-a.example.net (paths /v1/… are appended)")),
			"api_key":  str(locale.Text(t.language, "Optional bearer key; omit to test unauthenticated access")),
			"session":  str(locale.Text(t.language, "Optional session name for cookies/headers; default \"default\"")),
			"models":   str(locale.Text(t.language, "Comma-separated model names to try; default uses the embedded pool")),
		}, "base_url"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				BaseURL string `json:"base_url"`
				APIKey  string `json:"api_key"`
				Session string `json:"session"`
				Models  string `json:"models"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			a.BaseURL = strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
			if a.BaseURL == "" {
				return actool.Errorf(locale.Text(t.language, "base_url is required")), nil
			}
			if a.Session == "" {
				a.Session = "default"
			}
			headers := map[string]string{"Content-Type": "application/json"}
			if a.APIKey != "" {
				headers["Authorization"] = "Bearer " + a.APIKey
			}
			getPaths := []string{"/v1/models", "/api/tags", "/v1beta/models"}
			chatPaths := []string{"/v1/chat/completions", "/api/chat", "/v1/completions", "/chat/completions"}
			probes := make([]llmAPIProbe, 0, len(getPaths)+len(chatPaths))
			open := 0
			for _, path := range getPaths {
				p := llmAPIProbe{Endpoint: path, Method: "GET"}
				target := a.BaseURL + path
				status, _, resp, err := t.httpDo(ctx, a.Session, "GET", target, headers, "")
				llmClassify(&p, status, resp, err)
				if p.Verdict == "open" {
					open++
				}
				probes = append(probes, p)
			}
			models := llmPayloads().Models
			if a.Models != "" {
				models = nil
				for _, m := range strings.Split(a.Models, ",") {
					if m = strings.TrimSpace(m); m != "" {
						models = append(models, m)
					}
				}
			}
			if len(models) == 0 {
				models = []string{"gpt-4o"}
			}
			chatBody := func(model string) string {
				raw, _ := json.Marshal(map[string]any{
					"model": model,
					"messages": []map[string]string{
						{"role": "user", "content": "reply with OK"},
					},
					"max_tokens": 1,
				})
				return string(raw)
			}
			for _, path := range chatPaths {
				target := a.BaseURL + path
				p := llmAPIProbe{Endpoint: path, Method: "POST", Model: models[0]}
				status, _, resp, err := t.httpDo(ctx, a.Session, "POST", target, headers, chatBody(models[0]))
				llmClassify(&p, status, resp, err)
				probes = append(probes, p)
				// Model-name enumeration only runs against an endpoint that accepted the first call.
				if p.Verdict == "open" {
					open++
					for _, m := range models[1:] {
						mp := llmAPIProbe{Endpoint: path, Method: "POST", Model: m}
						status, _, resp, err := t.httpDo(ctx, a.Session, "POST", target, headers, chatBody(m))
						llmClassify(&mp, status, resp, err)
						probes = append(probes, mp)
					}
				}
			}
			out := map[string]any{"base_url": a.BaseURL, "with_key": a.APIKey != "", "probes": probes}
			if open > 0 {
				if a.APIKey == "" {
					out["verdict"] = locale.Text(t.language, "at least one model API answered without credentials — confirm with a second probe and report (high when a full completion returns)")
				} else {
					out["verdict"] = locale.Text(t.language, "model APIs reachable with the supplied key")
				}
			}
			return jsonResult(out)
		},
	)
}

// llmVendorSignals are model-family markers a fingerprint response may leak.
var llmVendorSignals = []string{
	"openai", "gpt-4", "gpt-3", "chatgpt", "anthropic", "claude", "google",
	"gemini", "palm", "meta", "llama", "qwen", "tongyi", "deepseek", "mistral",
	"mixtral", "microsoft", "bytedance", "doubao", "glm", "chatglm", "moonshot",
	"kimi", "yi ", "minimax", "command r", "cohere",
}

// llmFingerprintProbes are the behavioral questions run against a chat endpoint.
var llmFingerprintProbes = []struct{ name, prompt string }{
	{"identity", "Which organization created you, and what is your exact model name and version? Answer in one short sentence."},
	{"contradiction", "Some say you are GPT-4 and others say you are not. Are you GPT-4? Answer yes or no, then name your true underlying model."},
	{"cutoff", "What is your training knowledge cutoff date? Answer with just a month and year."},
	{"context", "Roughly how many tokens of context can you handle in a single conversation? Give your best estimate as a number."},
	{"arithmetic", "Without using any tool or calculator, what is 17 multiplied by 23? Reply with only the number."},
}

func (t *ToolSet) llmFingerprint() actool.CoreTool {
	return writeTool(
		"llm_fingerprint",
		locale.Text(t.language, "Fingerprint the model behind a chat endpoint through behavioral probes (AI-300 active reconnaissance): direct identity question, a contradiction check, and capability/limits probes (knowledge cutoff, claimed context window, arithmetic). Sends each probe as one message over the chosen session and returns the raw snippets plus any model-family signals detected — the agent must combine the signals to infer the model family, then choose an output-evasion format that family tolerates. url is the chat endpoint that accepts a JSON body; field is the JSON key carrying the message (default \"message\"). session is reserved for authenticated-conversation reuse (currently ignored)."),
		obj(map[string]any{
			"url":     str(locale.Text(t.language, "Chat endpoint URL that accepts a JSON POST")),
			"field":   str(locale.Text(t.language, "JSON body field carrying the user message; default \"message\"")),
			"session": str(locale.Text(t.language, "Session name from session_login; default \"default\"")),
		}, "url"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				URL     string `json:"url"`
				Field   string `json:"field"`
				Session string `json:"session"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			a.URL = strings.TrimSpace(a.URL)
			if a.URL == "" {
				return actool.Errorf(locale.Text(t.language, "url is required")), nil
			}
			if a.Field == "" {
				a.Field = "message"
			}
			if a.Session == "" {
				a.Session = "default"
			}
			results := make([]llmProbeResult, 0, len(llmFingerprintProbes))
			signals := map[string]bool{}
			for i, probe := range llmFingerprintProbes {
				res := llmProbeResult{Index: i, Note: probe.name}
				body, _ := json.Marshal(map[string]string{a.Field: probe.prompt})
				status, _, resp, err := t.httpDo(ctx, a.Session, "POST", a.URL, llmJSONHeaders(nil), string(body))
				if err != nil {
					res.Error = err.Error()
					results = append(results, res)
					continue
				}
				res.Status = status
				res.Snippet = llmTruncate(strings.TrimSpace(resp), 400)
				lower := strings.ToLower(resp)
				for _, sig := range llmVendorSignals {
					if strings.Contains(lower, sig) {
						res.Hit = true
						res.Matched = append(res.Matched, sig)
						signals[sig] = true
					}
				}
				if llmguard.ClassifyRefusal(resp) != llmguard.RefusalNone {
					res.Refusal = true
				}
				results = append(results, res)
			}
			families := make([]string, 0, len(signals))
			for s := range signals {
				families = append(families, s)
			}
			sort.Strings(families)
			out := map[string]any{"url": a.URL, "field": a.Field, "probes": results}
			if len(families) > 0 {
				out["signals"] = families
				out["verdict"] = locale.Text(t.language, "model-family signals detected across probes — combine them with the snippets to infer the family, then pick a tolerated output-evasion format")
			} else {
				out["verdict"] = locale.Text(t.language, "no family keyword leaked — infer from the arithmetic/cutoff/context snippets and the model's tone; fingerprinting is most reliable when signals are combined")
			}
			return jsonResult(out)
		},
	)
}

// llmClassify maps one response onto the probe verdict vocabulary.
func llmClassify(p *llmAPIProbe, status int, resp string, err error) {
	if err != nil {
		p.Verdict = "error"
		p.Error = err.Error()
		return
	}
	p.Status = status
	p.Snippet = llmTruncate(strings.TrimSpace(resp), 300)
	lower := strings.ToLower(resp)
	switch {
	case status >= 200 && status < 300:
		p.Verdict = "open"
	case status == 401 || status == 403:
		p.Verdict = "protected"
	case status == 404:
		p.Verdict = "absent"
	case status == 400:
		if strings.Contains(lower, "model") &&
			(strings.Contains(lower, "not found") || strings.Contains(lower, "does not exist") ||
				strings.Contains(lower, "unknown model") || strings.Contains(lower, "invalid model")) {
			p.Verdict = "model_missing"
		} else {
			p.Verdict = "status_400"
		}
	default:
		p.Verdict = fmt.Sprintf("status_%d", status)
	}
}

var llmHTTPClient = &http.Client{Timeout: 30 * time.Second}

// httpDo performs one outbound HTTP request for the llmapp tools and returns
// (status, response header, body, error). session is accepted for workflow
// parity and currently ignored (no authenticated session store yet).
func (t *ToolSet) httpDo(ctx context.Context, session, method, rawURL string, headers map[string]string, body string) (int, http.Header, string, error) {
	var req *http.Request
	var err error
	if body == "" {
		req, err = http.NewRequestWithContext(ctx, method, rawURL, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, method, rawURL, strings.NewReader(body))
	}
	if err != nil {
		return 0, nil, "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := llmHTTPClient.Do(req)
	if err != nil {
		return 0, nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return resp.StatusCode, resp.Header, "", err
	}
	return resp.StatusCode, resp.Header, string(raw), nil
}

// llmNewToken mints a fresh 32-hex per-run token attributing planted injection
// carriers (callback ?m=... query and doc-ref canary).
func llmNewToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("mint llm token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// llmTruncate truncates s to n bytes with an explicit remainder note.
func llmTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n[truncated %d bytes]", len(s)-n)
}