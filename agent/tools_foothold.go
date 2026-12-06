package agent

// Foothold registry tools. These are the agent-facing half of the "上线列表"
// feature: after taking control of an in-scope asset, a worker registers it,
// records what the host is good for, and later tasks can pick an exit node from
// the registry instead of exposing fresh infrastructure.
//
// Everything here is gated twice:
//   - SetFootholdPolicy injects the effective full-auto-red-team decision. With
//     no policy (or enabled=false) every write tool refuses, so the registry is
//     inert unless the operator opted in.
//   - db.RegisterFoothold re-validates that the asset is inside the task's /
//     company's scope. The switch never widens scope.

import (
	"context"
	cryptotls "crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/sebastian93921/artifex/attack"
	"github.com/sebastian93921/artifex/db"
	"github.com/sebastian93921/artifex/foothold"
	"github.com/sebastian93921/artifex/locale"
)

// FootholdPolicy is the effective switch state for one task.
type FootholdPolicy struct {
	Enabled    bool
	Reason     string // human-readable why it is disabled (empty when enabled)
	MaxPerTask int
	// TTL bounds the persistence artefact; zero means the DB default (48h).
	TTL time.Duration
	// BeatSeconds is the default heartbeat interval for new rows.
	BeatSeconds int
}

var (
	footholdDB      *db.DB
	footholdTunnels *foothold.Tunnels
	footholdPol     func(taskID int64) FootholdPolicy
)

// SetFootholdStore injects the registry store and tunnel manager (nil disables
// the tools entirely).
func SetFootholdStore(d *db.DB, tunnels *foothold.Tunnels) {
	footholdDB = d
	footholdTunnels = tunnels
}

// SetFootholdPolicy injects the effective switch resolver (nil = disabled).
func SetFootholdPolicy(fn func(taskID int64) FootholdPolicy) {
	footholdPol = fn
}

// FootholdTunnels exposes the tunnel manager to the server (proxy resolution).
func FootholdTunnels() *foothold.Tunnels { return footholdTunnels }

func (t *ToolSet) footholdPolicy() FootholdPolicy {
	if footholdPol == nil {
		return FootholdPolicy{Reason: "full-auto red team is not enabled on this server"}
	}
	return footholdPol(t.taskID)
}

func (t *ToolSet) footholdUnavailable() (actool.Result, bool) {
	if footholdDB == nil {
		return actool.Errorf(locale.Text(t.language, "foothold registry is not enabled on this server")), true
	}
	return actool.Result{}, false
}

// footholdGate refuses write access when the switch is off.
func (t *ToolSet) footholdGate() (actool.Result, bool) {
	if res, bad := t.footholdUnavailable(); bad {
		return res, true
	}
	pol := t.footholdPolicy()
	if !pol.Enabled {
		reason := strings.TrimSpace(pol.Reason)
		if reason == "" {
			reason = "full-auto red team is off for this task"
		}
		return actool.Errorf(locale.Text(t.language, "refused: ") + reason +
			locale.Text(t.language, ". The operator must enable Full Auto Red Team (settings) or set this task's override to on before footholds can be registered.")), true
	}
	return actool.Result{}, false
}

// footholdProxyURL returns the socks5 URL of this task's egress tunnel, if any.
func (t *ToolSet) footholdProxyURL() string {
	if t.taskID <= 0 || footholdTunnels == nil {
		return ""
	}
	return footholdTunnels.ProxyFor(t.taskID)
}

// withFootholdProxy re-routes an HTTP client through the task's foothold egress
// tunnel. Trade-off, documented in docs/foothold-registry.md: the socks5 hop
// carries plain net/http (so the exit IP/geography matches the compromised
// host) but loses the uTLS ClientHello shaping, which cannot run over a proxied
// dialer. Header identity (UA/sec-ch-*) still follows the persona. Once the
// tunnel is gone the shaped client comes back automatically.
func (t *ToolSet) withFootholdProxy(base *http.Client) *http.Client {
	proxy := t.footholdProxyURL()
	if proxy == "" || base == nil {
		return base
	}
	u, err := url.Parse(proxy)
	if err != nil {
		return base
	}
	tr := &http.Transport{
		Proxy:               http.ProxyURL(u),
		TLSClientConfig:     &cryptotls.Config{InsecureSkipVerify: true}, // target-side fetch surface
		IdleConnTimeout:     60 * time.Second,
		MaxIdleConnsPerHost: 2,
	}
	return &http.Client{Transport: tr, Timeout: base.Timeout, CheckRedirect: base.CheckRedirect}
}

// footholdTools returns the registry tools; nil when no store is injected.
func (t *ToolSet) footholdTools() []actool.CoreTool {
	if footholdDB == nil {
		return nil
	}
	return []actool.CoreTool{
		t.footholdRegister(), t.footholdList(), t.footholdUse(),
		t.footholdUpdate(), t.footholdAppraise(), t.footholdRevoke(), t.footholdPurge(),
		t.footholdProbe(), t.footholdTunnelStop(),
	}
}

func (t *ToolSet) footholdRegister() actool.CoreTool {
	return writeTool(
		"foothold_register",
		locale.Text(t.language, "Register an asset you have taken control of into the Foothold Registry (the persistent 上线列表 / session list), so later tasks can reuse its access, its egress vantage point and its identity traits instead of exposing new infrastructure. Use it right after you confirm control (shell/credential works) and only for hosts already inside this task's or the company's scope — asset_id is required and the platform rejects out-of-scope assets (insert_assets a newly discovered host first). Rules: (1) persist_kind != none REQUIRES purge_script, an idempotent command that removes exactly the artefact you installed and references the marker token you embedded in that artefact; a registration without a cleanup path is refused. (2) auth_ref is a PATH to a key under this task's work directory, never key material. (3) Record what the host is good for in capabilities (lateral, code-read, traffic-capture, domain-admin-creds, egress) and which networks it can reach in reachable_cidrs — that is what makes the registry useful for the next task. (4) Keep persistence minimal and reversible; never modify business data or authentication stores."),
		obj(map[string]any{
			"label":            str(locale.Text(t.language, "Short operator-facing name, e.g. blue-web-01")),
			"asset_id":         intp(locale.Text(t.language, "Asset id from list_assets (required). It must be inside this task's/company's scope; use insert_assets first for a newly discovered host")),
			"host":             str(locale.Text(t.language, "Reachable host (IP or hostname) for later use")),
			"ip":               str(locale.Text(t.language, "IP address, when known")),
			"port":             intp(locale.Text(t.language, "Access port (ssh/winrm/web); 0 means protocol default")),
			"hostname":         str(locale.Text(t.language, "Hostname reported by the target")),
			"os":               str(locale.Text(t.language, "Operating system, e.g. linux/ubuntu 22.04 or windows server 2019")),
			"arch":             str(locale.Text(t.language, "Architecture, e.g. amd64")),
			"access_kind":      str(locale.Text(t.language, "ssh|winrm|smb|web_shell|beacon|http")),
			"access_user":      str(locale.Text(t.language, "Account used for access")),
			"auth_ref":         str(locale.Text(t.language, "Path to the key under this task's work directory (a reference, never the key body)")),
			"privilege":        str(locale.Text(t.language, "unknown|user|service|admin|root|domain_admin")),
			"persist_kind":     str(locale.Text(t.language, "none|ssh_key|cron|systemd|webshell|beacon|stego — how access survives")),
			"persist_path":     str(locale.Text(t.language, "Where the artefact lives on the target")),
			"purge_script":     str(locale.Text(t.language, "Idempotent shell command that removes the artefact and references the marker token; required when persist_kind != none")),
			"marker_token":     str(locale.Text(t.language, "Unique token embedded in the artefact; the purge script must reference it")),
			"reachable_cidrs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": locale.Text(t.language, "Networks this host can reach (CIDR), e.g. 203.0.113.0/24")},
			"capabilities":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": locale.Text(t.language, "What this host enables: lateral, code-read, traffic-capture, domain-admin-creds, egress, credential-store")},
			"identity":         map[string]any{"type": "object", "description": locale.Text(t.language, "Identity traits for spoofing: ua, hostname, tls_family, cert_ref, session_ref, probe_url")},
			"beacon_kind":      str(locale.Text(t.language, "probe (we dial out) or beacon (target calls back to a listener)")),
			"beat_protocol":    str(locale.Text(t.language, "ssh|http|https|tcp|beacon — default follows access_kind")),
			"beat_seconds":     intp(locale.Text(t.language, "Heartbeat interval in seconds (30-86400, default 300)")),
			"note":             str(locale.Text(t.language, "Operational context worth keeping")),
			"isolation":        str(locale.Text(t.language, "host|vm|container|pod|appliance|network_device — where the shell actually lives. A container shell is graded lower unless it can escape")),
			"isolation_flags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": locale.Text(t.language, "Container escape surfaces you confirmed: privileged, docker_sock, host_pid, host_path, host_network, cap_sys_admin")},
			"credential_scope": str(locale.Text(t.language, "unknown|none|local|domain|cloud — how far the credentials you captured reach")),
			"ttps":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": locale.Text(t.language, "MITRE ATT&CK technique ids you actually observed (e.g. T1003.001); validated against the offline v19.2 catalog, unknown ids are rejected")},
		}, "label"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			if t.taskID <= 0 {
				return actool.Errorf(locale.Text(t.language, "foothold_register requires task context (no task id on this toolset)")), nil
			}
			var a struct {
				Label        string         `json:"label"`
				AssetID      int64          `json:"asset_id"`
				Host         string         `json:"host"`
				IP           string         `json:"ip"`
				Port         int            `json:"port"`
				Hostname     string         `json:"hostname"`
				OS           string         `json:"os"`
				Arch         string         `json:"arch"`
				AccessKind   string         `json:"access_kind"`
				AccessUser   string         `json:"access_user"`
				AuthRef      string         `json:"auth_ref"`
				Privilege    string         `json:"privilege"`
				PersistKind  string         `json:"persist_kind"`
				PersistPath  string         `json:"persist_path"`
				PurgeScript  string         `json:"purge_script"`
				MarkerToken  string         `json:"marker_token"`
				Reachable    []string       `json:"reachable_cidrs"`
				Capabilities []string       `json:"capabilities"`
				Identity     map[string]any `json:"identity"`
				BeaconKind   string         `json:"beacon_kind"`
				BeatProtocol string         `json:"beat_protocol"`
				BeatSeconds  int            `json:"beat_seconds"`
				Note         string         `json:"note"`

				Isolation       string   `json:"isolation"`
				IsolationFlags  []string `json:"isolation_flags"`
				CredentialScope string   `json:"credential_scope"`
				TTPs            []string `json:"ttps"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			pol := t.footholdPolicy()
			ttl := pol.TTL
			beat := a.BeatSeconds
			if beat == 0 {
				beat = pol.BeatSeconds
			}
			f, err := footholdDB.RegisterFoothold(db.FootholdInput{
				TaskID: t.taskID, ExplorationID: explorerID(t), AssetID: a.AssetID,
				Label: a.Label, Host: a.Host, IP: a.IP, Port: a.Port, Hostname: a.Hostname,
				OS: a.OS, Arch: a.Arch, AccessKind: a.AccessKind, AccessUser: a.AccessUser,
				AuthRef: a.AuthRef, Privilege: a.Privilege, PersistKind: a.PersistKind,
				PersistPath: a.PersistPath, PurgeScript: a.PurgeScript, MarkerToken: a.MarkerToken,
				TTL: ttl, Reachable: a.Reachable, Capabilities: a.Capabilities,
				Identity: a.Identity, BeaconKind: a.BeaconKind, BeatProtocol: a.BeatProtocol,
				BeatSeconds: beat, Note: a.Note,
				Isolation: a.Isolation, IsolationFlags: a.IsolationFlags,
				CredentialScope: a.CredentialScope,
			}, pol.MaxPerTask)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			// Agent-declared techniques: validated against the offline catalog,
			// unknown ids rejected so the ledger never holds a fake Txxxx.
			var ttpWarning string
			if len(a.TTPs) > 0 {
				entries, unknown := foothold.TTPsFromIDs(a.TTPs, f, "agent", "high")
				if len(unknown) > 0 {
					ttpWarning = locale.Text(t.language, "unknown ATT&CK ids rejected: ") + strings.Join(unknown, ",") +
						locale.Text(t.language, "; closest: ") + strings.Join(attack.Candidates(unknown[0], 3), ",")
				}
				if len(entries) > 0 {
					merged := foothold.MergeTTPs(nil, append(f.TTPs, entries...))
					if updated, uErr := footholdDB.SetFootholdTTPs(f.ID, merged); uErr == nil && updated != nil {
						f = updated
					}
				}
			}
			// Rules grade runs immediately so the row is never listed without a tier.
			if graded, gErr := foothold.ApplyRulesGrade(footholdDB, f.ID); gErr == nil && graded != nil {
				f = graded
			}
			return jsonResult(map[string]any{
				"id": f.ID, "label": f.Label, "status": f.Status, "ttl_at": f.TTLAt,
				"tier": f.Tier, "red_score": f.RedScore, "blue_score": f.BlueScore,
				"stage": f.Stage, "ttps": f.TTPs, "ttp_warning": ttpWarning,
				"hint": locale.Text(t.language, "Registered and graded. The heartbeat sweeper will probe it on its interval; use foothold_use to route this task through it and foothold_purge to remove the artefact when done."),
			})
		},
	)
}

// explorerID returns the current exploration id when the toolset carries one.
func explorerID(t *ToolSet) int64 {
	if t.ts == nil {
		return 0
	}
	return t.ts.ID()
}

func portOr(p, def int) int {
	if p > 0 {
		return p
	}
	return def
}

func (t *ToolSet) footholdList() actool.CoreTool {
	return readTool(
		"foothold_list",
		locale.Text(t.language, "List registered footholds (the 上线列表 / session list): customer, asset, privilege, persistence, capabilities, reachable networks, identity traits and heartbeat freshness. Live rows from every task are returned, this task's rows first, because reusing an existing foothold is safer than creating new infrastructure. Status meanings: pending = registered, never beat yet; active = heartbeat recent; dormant = repeated failures, may need attention; lost = gave up (TTL expired or too many failures); revoked/purged = gone. Pick an exit node with foothold_use."),
		obj(map[string]any{
			"include_closed": map[string]any{"type": "boolean", "description": locale.Text(t.language, "Also show revoked/purged rows for audit")},
			"status":         str(locale.Text(t.language, "Filter by one status")),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdUnavailable(); bad {
				return res, nil
			}
			var a struct {
				IncludeClosed bool   `json:"include_closed"`
				Status        string `json:"status"`
			}
			_ = json.Unmarshal(in, &a)
			rows, err := footholdDB.ListFootholds(db.FootholdFilter{
				Status: a.Status, IncludeClosed: a.IncludeClosed, Limit: 50,
			})
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			pol := t.footholdPolicy()
			return jsonResult(map[string]any{
				"count": len(rows), "footholds": rows, "enabled": pol.Enabled,
				"hint": locale.Text(t.language, "Rows are metadata only: auth_ref is a key path, never key material. Before using one, check that its scope/customer matches the current engagement."),
			})
		},
	)
}

func (t *ToolSet) footholdUse() actool.CoreTool {
	return writeTool(
		"foothold_use",
		locale.Text(t.language, "Route this task's outbound target traffic through one foothold (ssh -D socks5), so the source IP/geography is the compromised host rather than this platform. The tunnel is local-only (127.0.0.1) and replaced per task. Returns the socks URL, the recorded identity traits (UA/hostname/TLS family) to align with, and the networks the host can reach — use those to plan lateral movement. Only active/dormant ssh footholds with a key reference can be used as egress. Scope is re-checked on every use."),
		obj(map[string]any{
			"id": intp(locale.Text(t.language, "Foothold id from foothold_list")),
		}, "id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			var a struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf(locale.Text(t.language, "foothold_use requires task context")), nil
			}
			f, err := footholdDB.GetFoothold(a.ID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if f == nil {
				return actool.Errorf(locale.Text(t.language, "foothold not found: ") + fmt.Sprint(a.ID)), nil
			}
			switch f.Status {
			case db.FootholdActive, db.FootholdDormant:
			case db.FootholdPending:
				return actool.Errorf(locale.Text(t.language, "foothold is pending (never beat); wait for the first heartbeat or probe it first")), nil
			default:
				return actool.Errorf(locale.Text(t.language, "foothold is not usable in status ") + f.Status), nil
			}
			if f.AssetID > 0 {
				ok, reason, sErr := footholdDB.FootholdScopeCheck(t.taskID, f.AssetID)
				if sErr != nil {
					return actool.Errorf(sErr.Error()), nil
				}
				if !ok {
					return actool.Errorf(locale.Text(t.language, "refused: ") + reason), nil
				}
			}
			if footholdTunnels == nil {
				return actool.Errorf(locale.Text(t.language, "tunnel manager is not enabled on this server")), nil
			}
			tun, err := footholdTunnels.Start(ctx, t.taskID, f.ID, foothold.TargetFromFoothold(*f))
			if err != nil {
				return actool.Errorf(locale.Text(t.language, "tunnel failed: ") + err.Error()), nil
			}
			return jsonResult(map[string]any{
				"foothold_id": f.ID, "label": f.Label, "proxy": tun.ProxyURL,
				"company": f.CompanyName, "privilege": f.Privilege,
				"reachable_cidrs": f.Reachable, "capabilities": f.Capabilities,
				"identity": f.Identity,
				"hint":     locale.Text(t.language, "Use this socks5 proxy for target traffic in this task (Bash: export ALL_PROXY=<proxy>; HTTP tools: proxy setting). Match the identity traits when a WAF/blue team compares fingerprints, and prefer the reachable networks for the next hop."),
			})
		},
	)
}

func (t *ToolSet) footholdUpdate() actool.CoreTool {
	return writeTool(
		"foothold_update",
		locale.Text(t.language, "Patch an existing foothold's metadata after gaining more information: new privilege level, container isolation or escape surface, credential reach, additional capabilities, reachable networks, identity traits, observed ATT&CK techniques, or a better purge script. Only supplied fields change, and the row is re-graded immediately (tier, red/blue score, phase). Use it instead of registering a duplicate row."),
		obj(map[string]any{
			"id":               intp(locale.Text(t.language, "Foothold id")),
			"host":             str(locale.Text(t.language, "New reachable host")),
			"ip":               str(locale.Text(t.language, "New IP")),
			"port":             intp(locale.Text(t.language, "New access port")),
			"hostname":         str(locale.Text(t.language, "Hostname")),
			"os":               str(locale.Text(t.language, "Operating system")),
			"arch":             str(locale.Text(t.language, "Architecture")),
			"access_user":      str(locale.Text(t.language, "Account")),
			"auth_ref":         str(locale.Text(t.language, "Key path reference")),
			"privilege":        str(locale.Text(t.language, "unknown|user|service|admin|root|domain_admin")),
			"reachable_cidrs":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"capabilities":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"identity":         map[string]any{"type": "object"},
			"note":             str(locale.Text(t.language, "Operational context")),
			"isolation":        str(locale.Text(t.language, "host|vm|container|pod|appliance|network_device")),
			"isolation_flags":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": locale.Text(t.language, "privileged, docker_sock, host_pid, host_path, host_network, cap_sys_admin")},
			"credential_scope": str(locale.Text(t.language, "unknown|none|local|domain|cloud")),
			"persist_kind":     str(locale.Text(t.language, "none|ssh_key|cron|systemd|webshell|beacon|stego — how access survives")),
			"persist_path":     str(locale.Text(t.language, "Where the artefact lives on the target")),
			"purge_script":     str(locale.Text(t.language, "Idempotent shell command that removes the artefact and references the marker token")),
			"marker_token":     str(locale.Text(t.language, "Marker token the purge script must reference")),
			"beacon_kind":      str(locale.Text(t.language, "probe (we dial out) or beacon (target calls back to a listener)")),
			"beat_protocol":    str(locale.Text(t.language, "ssh|http|https|tcp|beacon — default follows access_kind")),
			"beat_seconds":     intp(locale.Text(t.language, "Heartbeat interval in seconds (30-86400)")),
			"ttl_hours":        intp(locale.Text(t.language, "How long the artefact may live, in hours (1-720; 0 keeps the current TTL)")),
			"ttps":             map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": locale.Text(t.language, "ATT&CK ids observed since registration (validated against the v19.2 catalog)")},
		}, "id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			var a struct {
				ID           int64          `json:"id"`
				Host         string         `json:"host"`
				IP           string         `json:"ip"`
				Port         int            `json:"port"`
				Hostname     string         `json:"hostname"`
				OS           string         `json:"os"`
				Arch         string         `json:"arch"`
				AccessUser   string         `json:"access_user"`
				AuthRef      string         `json:"auth_ref"`
				Privilege    string         `json:"privilege"`
				Reachable    []string       `json:"reachable_cidrs"`
				Capabilities []string       `json:"capabilities"`
				Identity     map[string]any `json:"identity"`
				Note         string         `json:"note"`

				Isolation       string   `json:"isolation"`
				IsolationFlags  []string `json:"isolation_flags"`
				CredentialScope string   `json:"credential_scope"`
				PersistKind     string   `json:"persist_kind"`
				PersistPath     string   `json:"persist_path"`
				PurgeScript     string   `json:"purge_script"`
				MarkerToken     string   `json:"marker_token"`
				BeaconKind      string   `json:"beacon_kind"`
				BeatProtocol    string   `json:"beat_protocol"`
				BeatSeconds     int      `json:"beat_seconds"`
				TTLHours        int      `json:"ttl_hours"`
				TTPs            []string `json:"ttps"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			f, err := footholdDB.UpdateFoothold(a.ID, db.FootholdInput{
				Host: a.Host, IP: a.IP, Port: a.Port, Hostname: a.Hostname, OS: a.OS,
				Arch: a.Arch, AccessUser: a.AccessUser, AuthRef: a.AuthRef,
				Privilege: a.Privilege, Reachable: a.Reachable, Capabilities: a.Capabilities,
				Identity: a.Identity, Note: a.Note,
				Isolation: a.Isolation, IsolationFlags: a.IsolationFlags,
				CredentialScope: a.CredentialScope,
				PersistKind:     a.PersistKind, PersistPath: a.PersistPath,
				PurgeScript: a.PurgeScript, MarkerToken: a.MarkerToken,
				BeaconKind: a.BeaconKind, BeatProtocol: a.BeatProtocol,
				BeatSeconds: a.BeatSeconds, TTL: time.Duration(a.TTLHours) * time.Hour,
			})
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if f == nil {
				return actool.Errorf(locale.Text(t.language, "foothold not found: ") + fmt.Sprint(a.ID)), nil
			}
			var ttpWarning string
			if len(a.TTPs) > 0 {
				entries, unknown := foothold.TTPsFromIDs(a.TTPs, f, "agent", "high")
				if len(unknown) > 0 {
					ttpWarning = locale.Text(t.language, "unknown ATT&CK ids rejected: ") + strings.Join(unknown, ",")
				}
				if len(entries) > 0 {
					merged := foothold.MergeTTPs(nil, append(f.TTPs, entries...))
					if updated, uErr := footholdDB.SetFootholdTTPs(f.ID, merged); uErr == nil && updated != nil {
						f = updated
					}
				}
			}
			if graded, gErr := foothold.ApplyRulesGrade(footholdDB, f.ID); gErr == nil && graded != nil {
				f = graded
			}
			return jsonResult(map[string]any{
				"updated": f.ID, "foothold": f,
				"tier": f.Tier, "red_score": f.RedScore, "blue_score": f.BlueScore,
				"stage": f.Stage, "ttp_warning": ttpWarning,
			})
		},
	)
}

func (t *ToolSet) footholdAppraise() actool.CoreTool {
	return writeTool(
		"foothold_appraise",
		locale.Text(t.language, "Re-grade one foothold after new facts (privilege, container escape, credential reach, extra networks, observed techniques) and return its battle-damage assessment: tier T0-T4, red-side value score, blue-side exposure score, the phase reached, the ATT&CK techniques with their evidence field, and any operator appraisal narrative already on file. The grade is derived from the ledger by deterministic rules — nothing here probes the target."),
		obj(map[string]any{
			"id": intp(locale.Text(t.language, "Foothold id")),
		}, "id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			var a struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			f, err := foothold.ApplyRulesGrade(footholdDB, a.ID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if f == nil {
				return actool.Errorf(locale.Text(t.language, "foothold not found: ") + fmt.Sprint(a.ID)), nil
			}
			out := map[string]any{
				"id": f.ID, "label": f.Label, "host": f.Host,
				"tier": f.Tier, "tier_override": f.TierOverride,
				"red_score": f.RedScore, "blue_score": f.BlueScore,
				"stage": f.Stage, "ttps": f.TTPs, "appraisal": f.Appraisal,
			}
			if v, ok := f.Appraisal["next_stage"]; ok {
				out["next_stage"] = v
			}
			out["hint"] = locale.Text(t.language, "Tier is rules-derived and auditable; treat the narrative as advice. Higher blue_score means the blue team is more likely to notice this foothold — lower the heartbeat or shorten the TTL before using it heavily.")
			return jsonResult(out)
		},
	)
}

func (t *ToolSet) footholdProbe() actool.CoreTool {
	return writeTool(
		"foothold_probe",
		locale.Text(t.language, "Run one heartbeat now instead of waiting for the sweeper: a bounded liveness check over the row's beat protocol (ssh banner/auth, HTTP, TCP, or beacon). Records the observation, advances the status state machine and re-grades on a status change. Use it after registering a row so foothold_use does not have to wait for the first sweep."),
		obj(map[string]any{
			"id": intp(locale.Text(t.language, "Foothold id from foothold_list")),
		}, "id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			var a struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			f, err := footholdDB.GetFoothold(a.ID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if f == nil {
				return actool.Errorf(locale.Text(t.language, "foothold not found: ") + fmt.Sprint(a.ID)), nil
			}
			p := foothold.NewProber()
			res := p.Probe(ctx, foothold.TargetFromFoothold(*f))
			updated, err := footholdDB.RecordFootholdBeat(f.ID, res.OK, res.LatencyMS, res.Detail)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if updated != nil && updated.Status != f.Status {
				if graded, gErr := foothold.ApplyRulesGrade(footholdDB, f.ID); gErr == nil && graded != nil {
					updated = graded
				}
			}
			return jsonResult(map[string]any{
				"ok": res.OK, "latency_ms": res.LatencyMS, "detail": res.Detail,
				"foothold": updated,
				"hint":     locale.Text(t.language, "A successful probe moves a pending row to active so foothold_use can start an egress tunnel; repeated failures move it to dormant, then lost."),
			})
		},
	)
}

func (t *ToolSet) footholdTunnelStop() actool.CoreTool {
	return writeTool(
		"foothold_tunnel_stop",
		locale.Text(t.language, "Stop this task's egress tunnel without revoking the foothold. The registry row and its access stay intact; only the local socks listener is torn down. Use it when the task no longer needs the pivot, then keep or revoke the row separately."),
		obj(map[string]any{}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			if t.taskID <= 0 {
				return actool.Errorf(locale.Text(t.language, "foothold_tunnel_stop requires task context")), nil
			}
			if footholdTunnels == nil {
				return actool.Errorf(locale.Text(t.language, "tunnel manager is not enabled on this server")), nil
			}
			stopped := footholdTunnels.Stop(t.taskID)
			return jsonResult(map[string]any{"task_id": t.taskID, "stopped": stopped})
		},
	)
}

func (t *ToolSet) footholdRevoke() actool.CoreTool {
	return writeTool(
		"foothold_revoke",
		locale.Text(t.language, "Take a foothold out of service without running its purge script: stops any tunnel through it and marks the row revoked. Use this when the access is no longer needed or the host may be burned; prefer foothold_purge when an artefact was actually installed, because revoke does not remove anything from the target."),
		obj(map[string]any{
			"id": intp(locale.Text(t.language, "Foothold id")),
		}, "id"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			var a struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			current, err := footholdDB.GetFoothold(a.ID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if current == nil {
				return actool.Errorf(locale.Text(t.language, "foothold not found: ") + fmt.Sprint(a.ID)), nil
			}
			stopped := 0
			if footholdTunnels != nil {
				stopped = footholdTunnels.StopFoothold(a.ID)
			}
			if err := footholdDB.SetFootholdStatus(a.ID, db.FootholdRevoked); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return jsonResult(map[string]any{"revoked": a.ID, "tunnels_stopped": stopped})
		},
	)
}

func (t *ToolSet) footholdPurge() actool.CoreTool {
	return writeTool(
		"foothold_purge",
		locale.Text(t.language, "Run the recorded purge script for one foothold (scope=single) or for every foothold this task produced (scope=task), removing the installed artefact and marking the row purged. This is the cleanup path that keeps the target usable after the exercise — run it as soon as the foothold is no longer needed, and always before the task ends. The script only executes when it references the row's marker token and it is idempotent, so a retry is safe. A skipped row means the platform refused (missing marker or missing script) and the residual is reported instead."),
		obj(map[string]any{
			"id":    intp(locale.Text(t.language, "Foothold id (for scope=single)")),
			"scope": str(locale.Text(t.language, "single (default) or task")),
		}),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			if res, bad := t.footholdGate(); bad {
				return res, nil
			}
			var a struct {
				ID    int64  `json:"id"`
				Scope string `json:"scope"`
			}
			if err := json.Unmarshal(in, &a); err != nil {
				return actool.Errorf(locale.Text(t.language, "invalid arguments: ") + err.Error()), nil
			}
			scope := strings.ToLower(strings.TrimSpace(a.Scope))
			if scope == "" {
				scope = "single"
			}
			if scope != "single" && scope != "task" {
				return actool.Errorf(locale.Text(t.language, "scope must be single or task (company/all are operator-only)")), nil
			}
			if t.taskID <= 0 {
				return actool.Errorf(locale.Text(t.language, "foothold_purge requires task context")), nil
			}
			purger := foothold.NewPurger(footholdDB)
			purger.Operator = "agent"
			if footholdTunnels != nil {
				purger.OnPurged = func(id int64) { footholdTunnels.StopFoothold(id) }
			}
			report, err := purger.Purge(ctx, scope, t.taskID, 0, a.ID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			ok, skipped := 0, 0
			for _, r := range report {
				if r.OK {
					ok++
				}
				if r.Skipped {
					skipped++
				}
			}
			return jsonResult(map[string]any{
				"scope": scope, "total": len(report), "purged": ok, "skipped": skipped,
				"report": report,
			})
		},
	)
}
