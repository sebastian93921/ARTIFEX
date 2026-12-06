package db

// Foothold registry: the persistent list of assets an agent took control of
// during an engagement and deliberately kept for later reuse. It is modelled
// on the session/beacon list of an offensive C2 (Sliver session, Mythic
// callback, Cobalt Strike beacon) but with two properties no C2 has:
//
//   - every row is bound to the task that produced it and to an asset that is
//     already inside that task's / company's scope (see FootholdScopeCheck);
//   - every row carries an idempotent purge script and a TTL written at
//     registration time, so nothing can be left behind silently.
//
// `relays` stays the transport-level record (ssh -R callback forwarding); a
// foothold is the broader "we own this host, here is what it gives us" record.
// SSH footholds also file a relay row so existing tooling keeps working.
//
// auth_ref is a REFERENCE (path to a key under the task work dir), never key
// material — same rule as relays.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sebastian93921/artifex/locale"
)

// Foothold statuses. pending = registered but never beat yet; active = recent
// heartbeat; dormant = repeated failures but not given up; lost = heartbeat
// exhausted or TTL passed; revoked = operator/agent took it down voluntarily;
// purged = artefact removal was attempted (see foothold_purges).
const (
	FootholdPending = "pending"
	FootholdActive  = "active"
	FootholdDormant = "dormant"
	FootholdLost    = "lost"
	FootholdRevoked = "revoked"
	FootholdPurged  = "purged"
)

// Foothold access / persistence / heartbeat enumerations. They mirror the
// CHECK constraints in db/schema.sql.
var (
	FootholdAccessKinds = []string{"ssh", "winrm", "smb", "web_shell", "beacon", "http"}
	FootholdPrivileges  = []string{"unknown", "user", "service", "admin", "root", "domain_admin"}
	FootholdPersistKind = []string{"none", "ssh_key", "cron", "systemd", "webshell", "beacon", "stego"}
	FootholdBeatKinds   = []string{"probe", "beacon"}
	// FootholdIsolations is where the session actually lives. A container shell is
	// worth less than a host shell of the same privilege unless it can escape, so
	// grading keys off this field instead of guessing from the access kind.
	FootholdIsolations = []string{"host", "vm", "container", "pod", "appliance", "network_device"}
	// FootholdEscapes are the container escape surfaces the grader understands.
	FootholdEscapes = []string{"privileged", "docker_sock", "host_pid", "host_path", "host_network", "cap_sys_admin"}
	// FootholdCredScopes is how far the captured credentials reach.
	FootholdCredScopes = []string{"unknown", "none", "local", "domain", "cloud"}
	// FootholdTiers is the battle-damage ladder (see foothold/grade.go).
	FootholdTiers = []string{"", "T0", "T1", "T2", "T3", "T4"}
)

// TTPEntry is one MITRE ATT&CK technique attached to a foothold. ID is always a
// catalog-validated, current-form id (v19 revocations are resolved before
// storage); Evidence names the ledger field the mapping came from so a reviewer
// can audit it without trusting the model.
type TTPEntry struct {
	ID         string `json:"id"`
	Tactic     string `json:"tactic"`
	Name       string `json:"name"`
	Evidence   string `json:"evidence,omitempty"`
	Source     string `json:"source,omitempty"`     // rules | agent | appraiser | manual
	Confidence string `json:"confidence,omitempty"` // high | medium | low
	Noise      string `json:"noise,omitempty"`      // loud | moderate | quiet
	DataSource string `json:"data_source,omitempty"`
}

// Foothold is one row of the registry.
type Foothold struct {
	ID            int64          `json:"id"`
	TaskID        int64          `json:"task_id"`
	ExplorationID int64          `json:"exploration_id"`
	CompanyID     int64          `json:"company_id"`
	CompanyName   string         `json:"company_name"`
	AssetID       int64          `json:"asset_id"`
	Label         string         `json:"label"`
	Host          string         `json:"host"`
	IP            string         `json:"ip"`
	Port          int            `json:"port"`
	Hostname      string         `json:"hostname"`
	OS            string         `json:"os"`
	Arch          string         `json:"arch"`
	AccessKind    string         `json:"access_kind"`
	AccessUser    string         `json:"access_user"`
	AuthRef       string         `json:"auth_ref"`
	Privilege     string         `json:"privilege"`
	PersistKind   string         `json:"persist_kind"`
	PersistPath   string         `json:"persist_path"`
	PurgeScript   string         `json:"purge_script"`
	MarkerToken   string         `json:"marker_token"`
	TTLAt         *time.Time     `json:"ttl_at,omitempty"`
	Reachable     []string       `json:"reachable_cidrs"`
	Capabilities  []string       `json:"capabilities"`
	Identity      map[string]any `json:"identity,omitempty"`
	BeaconKind    string         `json:"beacon_kind"`
	BeatProtocol  string         `json:"beat_protocol"`
	BeatSeconds   int            `json:"beat_seconds"`
	LastSeen      *time.Time     `json:"last_seen,omitempty"`
	NextSeen      time.Time      `json:"next_seen"`
	FailStreak    int            `json:"fail_streak"`
	Status        string         `json:"status"`
	Note          string         `json:"note"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`

	// Battle-damage appraisal (see foothold/grade.go).
	Isolation       string         `json:"isolation"`
	IsolationFlags  []string       `json:"isolation_flags"`
	CredentialScope string         `json:"credential_scope"`
	TTPs            []TTPEntry     `json:"ttps"`
	Tier            string         `json:"tier"`
	TierOverride    string         `json:"tier_override"`
	RedScore        int            `json:"red_score"`
	BlueScore       int            `json:"blue_score"`
	Stage           string         `json:"stage"`
	Appraisal       map[string]any `json:"appraisal,omitempty"`
	AppraiseSource  string         `json:"appraise_source"`
	AppraisedAt     *time.Time     `json:"appraised_at,omitempty"`
}

// FootholdInput is what an agent supplies when registering a foothold.
type FootholdInput struct {
	TaskID          int64
	ExplorationID   int64
	CompanyID       int64
	AssetID         int64
	Label           string
	Host            string
	IP              string
	Port            int
	Hostname        string
	OS              string
	Arch            string
	AccessKind      string
	AccessUser      string
	AuthRef         string
	Privilege       string
	PersistKind     string
	PersistPath     string
	PurgeScript     string
	MarkerToken     string
	TTL             time.Duration
	Reachable       []string
	Capabilities    []string
	Identity        map[string]any
	BeaconKind      string
	BeatProtocol    string
	BeatSeconds     int
	Note            string
	Isolation       string
	IsolationFlags  []string
	CredentialScope string
	TierOverride    string
}

// FootholdBeat is one heartbeat observation.
type FootholdBeat struct {
	ID         int64     `json:"id"`
	FootholdID int64     `json:"foothold_id"`
	At         time.Time `json:"at"`
	OK         bool      `json:"ok"`
	LatencyMS  int       `json:"latency_ms"`
	Detail     string    `json:"detail"`
}

// FootholdPurge is one cleanup attempt (and the cleanup report row).
type FootholdPurge struct {
	ID         int64     `json:"id"`
	FootholdID int64     `json:"foothold_id"`
	TaskID     int64     `json:"task_id"`
	Scope      string    `json:"scope"`
	OK         bool      `json:"ok"`
	Skipped    bool      `json:"skipped"`
	Residual   string    `json:"residual"`
	Output     string    `json:"output"`
	Operator   string    `json:"operator"`
	At         time.Time `json:"at"`
}

// FootholdFilter narrows a registry listing. Zero values mean "no filter".
type FootholdFilter struct {
	TaskID        int64
	CompanyID     int64
	Status        string
	Statuses      []string
	Company       string // case-insensitive substring
	Query         string // label/host/ip/hostname substring
	Tier          string // effective tier (override wins)
	TTP           string // exact ATT&CK technique id
	Tactic        string // ATT&CK tactic slug
	IncludeClosed bool   // include revoked/purged rows
	Limit         int
	Offset        int
}

const footholdCols = `id, COALESCE(task_id,0), exploration_id, COALESCE(company_id,0), company_name,
COALESCE(asset_id,0), label, host, ip, port, hostname, os, arch, access_kind, access_user, auth_ref,
privilege, persist_kind, persist_path, purge_script, marker_token, ttl_at,
array_to_json(reachable_cidrs)::text, array_to_json(capabilities)::text, identity::text,
beacon_kind, beat_protocol, beat_seconds, last_seen, next_seen, fail_streak, status, note,
created_at, updated_at,
isolation, array_to_json(isolation_flags)::text, credential_scope, ttps::text, tier, tier_override,
red_score, blue_score, stage, appraisal::text, appraise_source, appraised_at`

func scanFoothold(sc interface{ Scan(...any) error }) (*Foothold, error) {
	var f Foothold
	var ttl, lastSeen, appraised sql.NullTime
	var reachable, caps, identity, flags, ttps, appraisal string
	if err := sc.Scan(&f.ID, &f.TaskID, &f.ExplorationID, &f.CompanyID, &f.CompanyName,
		&f.AssetID, &f.Label, &f.Host, &f.IP, &f.Port, &f.Hostname, &f.OS, &f.Arch,
		&f.AccessKind, &f.AccessUser, &f.AuthRef, &f.Privilege, &f.PersistKind,
		&f.PersistPath, &f.PurgeScript, &f.MarkerToken, &ttl, &reachable, &caps,
		&identity, &f.BeaconKind, &f.BeatProtocol, &f.BeatSeconds, &lastSeen,
		&f.NextSeen, &f.FailStreak, &f.Status, &f.Note, &f.CreatedAt, &f.UpdatedAt,
		&f.Isolation, &flags, &f.CredentialScope, &ttps, &f.Tier, &f.TierOverride,
		&f.RedScore, &f.BlueScore, &f.Stage, &appraisal, &f.AppraiseSource, &appraised); err != nil {
		return nil, err
	}
	if ttl.Valid {
		t := ttl.Time
		f.TTLAt = &t
	}
	if lastSeen.Valid {
		t := lastSeen.Time
		f.LastSeen = &t
	}
	if appraised.Valid {
		t := appraised.Time
		f.AppraisedAt = &t
	}
	f.Reachable = decodeStringJSON(reachable)
	f.Capabilities = decodeStringJSON(caps)
	f.IsolationFlags = decodeStringJSON(flags)
	f.Identity = decodeMapJSON(identity)
	f.TTPs = decodeTTPs(ttps)
	f.Appraisal = decodeMapJSON(appraisal)
	return &f, nil
}

func decodeTTPs(raw string) []TTPEntry {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil
	}
	var out []TTPEntry
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func decodeStringJSON(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func decodeMapJSON(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// NormalizeAutoRedteam validates the per-task override value.
func NormalizeAutoRedteam(v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return "", nil
	case "on":
		return "on", nil
	case "off":
		return "off", nil
	}
	return "", locale.Errorf("auto_redteam must be \"\", \"on\" or \"off\", got %q", v)
}

func normalizeFootholdEnum(value string, allowed []string, field, def string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(value))
	if v == "" {
		return def, nil
	}
	for _, a := range allowed {
		if v == a {
			return v, nil
		}
	}
	return "", locale.Errorf("%s must be one of %s, got %q", field, strings.Join(allowed, "|"), value)
}

// FootholdScopeCheck reports whether assetID is inside the task's authorized
// surface. Registration and reuse both call it; the full-auto-red-team switch
// never bypasses it.
//
// Allowed when any of the following holds:
//   - the asset is linked to the task (assets.task_ids / task_asset_links);
//   - the task's scope contains the asset's company, or covers its
//     domain/ip via task_scope (root_domain/subdomain suffix, ip/cidr containment);
//   - the asset belongs to a company referenced by the task's scope AND falls
//     inside that company's scope (company_scope), which is how assets are
//     normally admitted to a task in the first place.
func (d *DB) FootholdScopeCheck(taskID, assetID int64) (bool, string, error) {
	if taskID <= 0 || assetID <= 0 {
		return false, "task and asset are required", nil
	}
	var label, reason string
	err := d.QueryRow(`
SELECT COALESCE(NULLIF(a.domain,''), NULLIF(a.app_name,''), NULLIF(a.ip,''), 'asset#'||a.id),
       CASE
         WHEN $1 = ANY(a.task_ids) THEN 'linked to task'
         WHEN EXISTS (SELECT 1 FROM task_asset_links l WHERE l.task_id=$1 AND l.asset_id=a.id) THEN 'linked to task'
         WHEN EXISTS (
           SELECT 1 FROM task_scope s
           WHERE s.task_id=$1 AND (
             (s.kind='company' AND s.company_id IS NOT NULL AND s.company_id=a.company_id)
             OR (s.kind IN ('root_domain','subdomain') AND s.domain IS NOT NULL AND a.domain IS NOT NULL
                 AND (lower(a.domain)=lower(s.domain) OR lower(a.domain) LIKE '%.'||lower(s.domain)))
             OR (s.kind IN ('ip','cidr') AND s.net IS NOT NULL AND try_inet(a.ip) IS NOT NULL AND try_inet(a.ip) << s.net)
           )
         ) THEN 'task scope'
         WHEN EXISTS (
           SELECT 1 FROM task_scope s
           JOIN company_scope cs ON cs.company_id=s.company_id
           WHERE s.task_id=$1 AND s.kind='company' AND s.company_id=a.company_id
             AND (
               (cs.domain IS NOT NULL AND a.domain IS NOT NULL
                AND (lower(a.domain)=lower(cs.domain) OR lower(a.domain) LIKE '%.'||lower(cs.domain)))
               OR (cs.net IS NOT NULL AND try_inet(a.ip) IS NOT NULL AND try_inet(a.ip) << cs.net)
             )
         ) THEN 'company scope'
         ELSE ''
       END
FROM assets a WHERE a.id=$2`, taskID, assetID).Scan(&label, &reason)
	if err == sql.ErrNoRows {
		return false, "asset not found", nil
	}
	if err != nil {
		return false, "", locale.Errorf("scope check: %w", err)
	}
	if reason == "" {
		return false, fmt.Sprintf("asset %s is outside this task's scope", label), nil
	}
	return true, reason, nil
}

// RegisterFoothold validates and files one foothold. maxPerTask caps the number
// of live rows for a task (<=0 means no cap). The row is rejected when the same
// host+access path is already live for this task, so a chatty agent cannot
// create duplicates of one machine.
func (d *DB) RegisterFoothold(in FootholdInput, maxPerTask int) (*Foothold, error) {
	in.Label = strings.TrimSpace(in.Label)
	in.Host = strings.TrimSpace(in.Host)
	in.IP = strings.TrimSpace(in.IP)
	in.Hostname = strings.TrimSpace(in.Hostname)
	in.AccessUser = strings.TrimSpace(in.AccessUser)
	in.AuthRef = strings.TrimSpace(in.AuthRef)
	in.PersistPath = strings.TrimSpace(in.PersistPath)
	in.PurgeScript = strings.TrimSpace(in.PurgeScript)
	in.MarkerToken = strings.TrimSpace(in.MarkerToken)
	in.BeatProtocol = strings.TrimSpace(in.BeatProtocol)
	in.Note = strings.TrimSpace(in.Note)
	in.OS = strings.TrimSpace(in.OS)
	in.Arch = strings.TrimSpace(in.Arch)

	if in.TaskID <= 0 {
		return nil, locale.Errorf("foothold requires a task id")
	}
	if in.Label == "" {
		return nil, locale.Errorf("foothold label is required")
	}
	if in.Host == "" && in.IP == "" {
		return nil, locale.Errorf("foothold host or ip is required")
	}
	if in.Port < 0 || in.Port > 65535 {
		return nil, locale.Errorf("foothold port %d out of range 0-65535", in.Port)
	}
	var err error
	if in.AccessKind, err = normalizeFootholdEnum(in.AccessKind, FootholdAccessKinds, "access_kind", "ssh"); err != nil {
		return nil, err
	}
	if in.Privilege, err = normalizeFootholdEnum(in.Privilege, FootholdPrivileges, "privilege", "unknown"); err != nil {
		return nil, err
	}
	if in.PersistKind, err = normalizeFootholdEnum(in.PersistKind, FootholdPersistKind, "persist_kind", "none"); err != nil {
		return nil, err
	}
	if in.BeaconKind, err = normalizeFootholdEnum(in.BeaconKind, FootholdBeatKinds, "beacon_kind", "probe"); err != nil {
		return nil, err
	}
	if in.Isolation, err = normalizeFootholdEnum(in.Isolation, FootholdIsolations, "isolation", "host"); err != nil {
		return nil, err
	}
	if in.CredentialScope, err = normalizeFootholdEnum(in.CredentialScope, FootholdCredScopes, "credential_scope", "unknown"); err != nil {
		return nil, err
	}
	if in.IsolationFlags, err = normalizeFootholdFlags(in.IsolationFlags); err != nil {
		return nil, err
	}
	if in.TierOverride, err = NormalizeFootholdTier(in.TierOverride); err != nil {
		return nil, err
	}
	// Hard rule: persistence without a purge path is not registrable. This is
	// what keeps "one-click cleanup" honest for every row in the table.
	if in.PersistKind != "none" && in.PurgeScript == "" {
		return nil, locale.Errorf("persist_kind=%s requires a purge_script (how to remove the artefact)", in.PersistKind)
	}
	// The purge executor refuses a script that cannot prove which artefact it
	// removes. Catch the mismatch at registration instead of leaving a row that
	// silently skips cleanup later.
	if in.MarkerToken != "" && in.PurgeScript != "" && !strings.Contains(in.PurgeScript, in.MarkerToken) {
		return nil, locale.Errorf("purge_script must reference marker_token %q so cleanup can prove which artefact it removes", in.MarkerToken)
	}
	switch in.BeatSeconds {
	case 0:
		in.BeatSeconds = 300
	default:
		if in.BeatSeconds < 30 || in.BeatSeconds > 86400 {
			return nil, locale.Errorf("beat_seconds %d out of range 30-86400", in.BeatSeconds)
		}
	}
	if in.BeatProtocol == "" {
		in.BeatProtocol = in.AccessKind
	}
	if in.TTL <= 0 {
		in.TTL = 48 * time.Hour
	}
	if in.TTL > 30*24*time.Hour {
		in.TTL = 30 * 24 * time.Hour
	}

	// Scope binding is mandatory: a foothold must point at an asset row that is
	// inside this task's / company's surface. Hosts discovered off-graph are
	// inserted with insert_assets first (which also links them to the task), so
	// there is no legitimate path that skips this check.
	if in.AssetID <= 0 {
		return nil, locale.Errorf("asset_id is required: insert_assets the host first so the registry can verify it is in scope")
	}
	ok, reason, err := d.FootholdScopeCheck(in.TaskID, in.AssetID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, locale.Errorf("%s", reason)
	}

	// Count/dedupe/insert must be one atomic step: two workers can otherwise
	// register the same host twice or exceed the per-task cap. The advisory lock
	// is transaction-scoped and serialises registrations for this task only.
	tx, err := d.Begin()
	if err != nil {
		return nil, locale.Errorf("register foothold: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, in.TaskID); err != nil {
		return nil, locale.Errorf("foothold register lock: %w", err)
	}
	if maxPerTask > 0 {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM footholds
WHERE task_id=$1 AND status IN ('pending','active','dormant')`, in.TaskID).Scan(&n); err != nil {
			return nil, locale.Errorf("foothold count: %w", err)
		}
		if n >= maxPerTask {
			return nil, locale.Errorf("task %d already holds %d live footholds (limit %d); revoke or purge one first", in.TaskID, n, maxPerTask)
		}
	}

	var dup int64
	if err := tx.QueryRow(`SELECT id FROM footholds
WHERE task_id=$1 AND (host=$2 OR ($2='' AND ip=$3)) AND access_kind=$4
  AND status IN ('pending','active','dormant') ORDER BY id DESC LIMIT 1`,
		in.TaskID, in.Host, in.IP, in.AccessKind).Scan(&dup); err == nil && dup > 0 {
		return nil, locale.Errorf("host %s is already registered as foothold #%d for this task", in.Host, dup)
	} else if err != nil && err != sql.ErrNoRows {
		return nil, locale.Errorf("foothold dedupe: %w", err)
	}

	companyName := ""
	if in.CompanyID > 0 {
		_ = tx.QueryRow(`SELECT name FROM companies WHERE id=$1`, in.CompanyID).Scan(&companyName)
	}
	if companyName == "" && in.AssetID > 0 {
		_ = tx.QueryRow(`SELECT COALESCE(c.name,'') FROM assets a LEFT JOIN companies c ON c.id=a.company_id WHERE a.id=$1`, in.AssetID).Scan(&companyName)
	}
	identity := "{}"
	if len(in.Identity) > 0 {
		if b, mErr := json.Marshal(in.Identity); mErr == nil {
			identity = string(b)
		}
	}

	f, err := scanFoothold(tx.QueryRow(`
INSERT INTO footholds(
  task_id, exploration_id, company_id, company_name, asset_id, label, host, ip, port,
  hostname, os, arch, access_kind, access_user, auth_ref, privilege, persist_kind,
  persist_path, purge_script, marker_token, ttl_at, reachable_cidrs, capabilities,
  identity, beacon_kind, beat_protocol, beat_seconds, next_seen, status, note,
  isolation, isolation_flags, credential_scope)
VALUES ($1,$2,NULLIF($3,0),$4,NULLIF($5,0),$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,
        now()+make_interval(secs => $21::double precision),$22::text[],$23::text[],$24::jsonb,$25,$26,$27,now(),$28,$29,
        $30,$31::text[],$32)
RETURNING `+footholdCols,
		in.TaskID, in.ExplorationID, in.CompanyID, companyName, in.AssetID, in.Label, in.Host,
		in.IP, in.Port, in.Hostname, in.OS, in.Arch, in.AccessKind, in.AccessUser, in.AuthRef,
		in.Privilege, in.PersistKind, in.PersistPath, in.PurgeScript, in.MarkerToken,
		int64(in.TTL.Seconds()), marshalStringArray(in.Reachable), marshalStringArray(in.Capabilities),
		identity, in.BeaconKind, in.BeatProtocol, in.BeatSeconds, FootholdPending, in.Note,
		in.Isolation, marshalStringArray(in.IsolationFlags), in.CredentialScope))
	if err != nil {
		return nil, locale.Errorf("register foothold %q: %w", in.Label, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, locale.Errorf("register foothold commit: %w", err)
	}
	return f, nil
}

// GetFoothold returns one row (nil when absent).
func (d *DB) GetFoothold(id int64) (*Foothold, error) {
	f, err := scanFoothold(d.QueryRow(`SELECT `+footholdCols+` FROM footholds WHERE id=$1`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, locale.Errorf("foothold %d: %w", id, err)
	}
	return f, nil
}

func footholdFilterSQL(f FootholdFilter) (string, []any) {
	var where []string
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if f.TaskID > 0 {
		where = append(where, "task_id = "+arg(f.TaskID))
	}
	if f.CompanyID > 0 {
		where = append(where, "company_id = "+arg(f.CompanyID))
	}
	if f.Status != "" {
		where = append(where, "status = "+arg(f.Status))
	}
	if len(f.Statuses) > 0 {
		where = append(where, "status = ANY("+arg(marshalStringArray(f.Statuses))+"::text[])")
	}
	if !f.IncludeClosed && f.Status == "" && len(f.Statuses) == 0 {
		where = append(where, "status NOT IN ('revoked','purged')")
	}
	if f.Company != "" {
		where = append(where, "lower(company_name) LIKE "+arg("%"+strings.ToLower(f.Company)+"%"))
	}
	if f.Query != "" {
		like := "%" + strings.ToLower(f.Query) + "%"
		where = append(where, "(lower(label) LIKE "+arg(like)+" OR lower(host) LIKE "+arg(like)+
			" OR lower(ip) LIKE "+arg(like)+" OR lower(hostname) LIKE "+arg(like)+")")
	}
	if f.Tier != "" {
		// The operator override wins over the computed tier everywhere.
		where = append(where, "COALESCE(NULLIF(tier_override,''), tier) = "+arg(f.Tier))
	}
	if f.TTP != "" {
		where = append(where, "ttps @> "+arg(ttpFilterJSON(f.TTP))+"::jsonb")
	}
	if f.Tactic != "" {
		where = append(where, "EXISTS (SELECT 1 FROM jsonb_array_elements(ttps) e WHERE e->>'tactic' = "+arg(f.Tactic)+")")
	}
	if len(where) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

// ListFootholds returns registry rows, active first then newest heartbeat.
func (d *DB) ListFootholds(f FootholdFilter) ([]Foothold, error) {
	where, args := footholdFilterSQL(f)
	q := `SELECT ` + footholdCols + ` FROM footholds` + where +
		` ORDER BY (status='active') DESC, last_seen DESC NULLS LAST, id DESC`
	// pageClause emits its own ORDER BY, which cannot follow this one; append
	// the paging clause directly instead.
	if f.Limit > 0 {
		args = append(args, f.Limit)
		q += fmt.Sprintf(` LIMIT $%d`, len(args))
	}
	if f.Offset > 0 {
		args = append(args, f.Offset)
		q += fmt.Sprintf(` OFFSET $%d`, len(args))
	}
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, locale.Errorf("footholds: %w", err)
	}
	defer rows.Close()
	var out []Foothold
	for rows.Next() {
		fh, err := scanFoothold(rows)
		if err != nil {
			return nil, locale.Errorf("foothold scan: %w", err)
		}
		out = append(out, *fh)
	}
	return out, rows.Err()
}

// CountFootholdsByStatus returns the status histogram used by the UI header.
func (d *DB) CountFootholdsByStatus() (map[string]int, error) {
	rows, err := d.Query(`SELECT status, count(*) FROM footholds GROUP BY status`)
	if err != nil {
		return nil, locale.Errorf("foothold counts: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		out[status] = n
	}
	return out, rows.Err()
}

// SetFootholdStatus moves one row to a new state.
func (d *DB) SetFootholdStatus(id int64, status string) error {
	switch status {
	case FootholdPending, FootholdActive, FootholdDormant, FootholdLost, FootholdRevoked, FootholdPurged:
	default:
		return locale.Errorf("invalid foothold status %q", status)
	}
	_, err := d.Exec(`UPDATE footholds SET status=$2 WHERE id=$1`, id, status)
	return err
}

// UpdateFoothold rewrites the mutable metadata of one row. Only non-empty
// fields are applied (the agent patches incrementally).
func (d *DB) UpdateFoothold(id int64, patch FootholdInput) (*Foothold, error) {
	// Escape flags feed the deterministic grade; an unvalidated patch could
	// inflate a container foothold's tier without any real escape surface.
	if len(patch.IsolationFlags) > 0 {
		flags, err := normalizeFootholdFlags(patch.IsolationFlags)
		if err != nil {
			return nil, err
		}
		patch.IsolationFlags = flags
	}
	// Normalize enum fields so a casing slip from the agent cannot trip a DB
	// CHECK constraint (RegisterFoothold already normalizes on the way in).
	for _, e := range []struct {
		value   *string
		allowed []string
		field   string
		def     string
	}{
		{&patch.Privilege, FootholdPrivileges, "privilege", "unknown"},
		{&patch.PersistKind, FootholdPersistKind, "persist_kind", "none"},
		{&patch.BeaconKind, FootholdBeatKinds, "beacon_kind", "probe"},
		{&patch.Isolation, FootholdIsolations, "isolation", "host"},
		{&patch.CredentialScope, FootholdCredScopes, "credential_scope", "unknown"},
	} {
		if strings.TrimSpace(*e.value) == "" {
			continue
		}
		v, err := normalizeFootholdEnum(*e.value, e.allowed, e.field, e.def)
		if err != nil {
			return nil, err
		}
		*e.value = v
	}
	if patch.BeatSeconds > 0 && (patch.BeatSeconds < 30 || patch.BeatSeconds > 86400) {
		return nil, locale.Errorf("beat_seconds %d out of range 30-86400", patch.BeatSeconds)
	}
	if patch.TTL < 0 {
		return nil, locale.Errorf("ttl must not be negative")
	}
	if patch.TTL > 30*24*time.Hour {
		patch.TTL = 30 * 24 * time.Hour
	}
	cur, err := d.GetFoothold(id)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, nil
	}
	if patch.PersistKind != "" && patch.PersistKind != "none" && patch.PurgeScript == "" && cur.PurgeScript == "" {
		return nil, locale.Errorf("persist_kind=%s requires a purge_script (how to remove the artefact)", patch.PersistKind)
	}
	if patch.MarkerToken != "" && patch.PurgeScript != "" && !strings.Contains(patch.PurgeScript, patch.MarkerToken) {
		return nil, locale.Errorf("purge_script must reference marker_token %q so cleanup can prove which artefact it removes", patch.MarkerToken)
	}
	if patch.PurgeScript != "" && cur.MarkerToken != "" && !strings.Contains(patch.PurgeScript, cur.MarkerToken) {
		return nil, locale.Errorf("purge_script must reference the existing marker_token %q", cur.MarkerToken)
	}
	if patch.MarkerToken != "" && cur.PurgeScript != "" && !strings.Contains(cur.PurgeScript, patch.MarkerToken) {
		return nil, locale.Errorf("existing purge_script must reference the new marker_token %q", patch.MarkerToken)
	}
	f, err := scanFoothold(d.QueryRow(`UPDATE footholds SET
  host        = CASE WHEN $2='' THEN host ELSE $2 END,
  ip          = CASE WHEN $3='' THEN ip ELSE $3 END,
  port        = CASE WHEN $4=0 THEN port ELSE $4 END,
  hostname    = CASE WHEN $5='' THEN hostname ELSE $5 END,
  os          = CASE WHEN $6='' THEN os ELSE $6 END,
  arch        = CASE WHEN $7='' THEN arch ELSE $7 END,
  access_user = CASE WHEN $8='' THEN access_user ELSE $8 END,
  auth_ref    = CASE WHEN $9='' THEN auth_ref ELSE $9 END,
  privilege   = CASE WHEN $10='' THEN privilege ELSE $10 END,
  reachable_cidrs = CASE WHEN $11::text[] IS NULL THEN reachable_cidrs ELSE $11::text[] END,
  capabilities    = CASE WHEN $12::text[] IS NULL THEN capabilities ELSE $12::text[] END,
  identity        = CASE WHEN $13::jsonb IS NULL THEN identity ELSE $13::jsonb END,
  note            = CASE WHEN $14='' THEN note ELSE $14 END,
  isolation       = CASE WHEN $15='' THEN isolation ELSE $15 END,
  isolation_flags = CASE WHEN $16::text[] IS NULL THEN isolation_flags ELSE $16::text[] END,
  credential_scope= CASE WHEN $17='' THEN credential_scope ELSE $17 END,
  persist_kind    = CASE WHEN $18='' THEN persist_kind ELSE $18 END,
  persist_path    = CASE WHEN $19='' THEN persist_path ELSE $19 END,
  purge_script    = CASE WHEN $20='' THEN purge_script ELSE $20 END,
  marker_token    = CASE WHEN $21='' THEN marker_token ELSE $21 END,
  beacon_kind     = CASE WHEN $22='' THEN beacon_kind ELSE $22 END,
  beat_protocol   = CASE WHEN $23='' THEN beat_protocol ELSE $23 END,
  beat_seconds    = CASE WHEN $24=0 THEN beat_seconds ELSE $24 END,
  ttl_at          = CASE WHEN $25=0 THEN ttl_at ELSE now()+make_interval(secs => $25::double precision) END
WHERE id=$1 RETURNING `+footholdCols,
		id, strings.TrimSpace(patch.Host), strings.TrimSpace(patch.IP), patch.Port,
		strings.TrimSpace(patch.Hostname), strings.TrimSpace(patch.OS), strings.TrimSpace(patch.Arch),
		strings.TrimSpace(patch.AccessUser), strings.TrimSpace(patch.AuthRef), strings.TrimSpace(patch.Privilege),
		marshalOptionalArray(patch.Reachable), marshalOptionalArray(patch.Capabilities),
		marshalOptionalJSON(patch.Identity), strings.TrimSpace(patch.Note),
		strings.TrimSpace(patch.Isolation), marshalOptionalArray(patch.IsolationFlags),
		strings.TrimSpace(patch.CredentialScope),
		strings.TrimSpace(patch.PersistKind), strings.TrimSpace(patch.PersistPath),
		strings.TrimSpace(patch.PurgeScript), strings.TrimSpace(patch.MarkerToken),
		strings.TrimSpace(patch.BeaconKind), strings.TrimSpace(patch.BeatProtocol),
		patch.BeatSeconds, int64(patch.TTL.Seconds())))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, locale.Errorf("update foothold %d: %w", id, err)
	}
	return f, nil
}

// marshalOptionalArray returns nil when the slice is nil/empty so the SQL CASE
// leaves the stored value untouched (mirrors the pointer-based task patch).
func marshalOptionalArray(items []string) any {
	if len(items) == 0 {
		return nil
	}
	return marshalStringArray(items)
}

func marshalOptionalJSON(m map[string]any) any {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return string(b)
}

// ClaimDueFootholds atomically picks rows whose heartbeat is due and pushes
// next_seen forward, so two sweepers (or two ticks) never probe the same row.
// The interval carries +/-20% jitter so a fleet never beacons in lockstep.
func (d *DB) ClaimDueFootholds(limit int) ([]Foothold, error) {
	if limit <= 0 {
		limit = 32
	}
	// The CTE column is aliased: RETURNING uses the shared bare column list, so a
	// plain `id` in the FROM clause would be ambiguous.
	q := `WITH due AS (
  SELECT id AS due_id FROM footholds
  WHERE status IN ('pending','active','dormant') AND next_seen <= now()
  ORDER BY next_seen
  LIMIT $1
  FOR UPDATE SKIP LOCKED
)
UPDATE footholds f
SET next_seen = now() + make_interval(secs => (f.beat_seconds * (0.8 + random()*0.4))::double precision)
FROM due WHERE f.id = due.due_id
RETURNING ` + footholdCols
	rows, err := d.Query(q, limit)
	if err != nil {
		return nil, locale.Errorf("claim due footholds: %w", err)
	}
	defer rows.Close()
	var out []Foothold
	for rows.Next() {
		fh, err := scanFoothold(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *fh)
	}
	return out, rows.Err()
}

// nextFootholdStatus implements the heartbeat state machine:
// success -> active (streak reset); 3 consecutive failures -> dormant;
// 10 consecutive failures -> lost. TTL expiry always wins.
func nextFootholdStatus(current string, ok bool, failStreak int, ttlExpired bool) string {
	// Revoked/purged are terminal: a manual probe must not resurrect a row the
	// operator already took out of service.
	if current == FootholdRevoked || current == FootholdPurged {
		return current
	}
	if ttlExpired {
		return FootholdLost
	}
	if ok {
		return FootholdActive
	}
	if current == FootholdLost {
		return FootholdLost
	}
	if failStreak >= 10 {
		return FootholdLost
	}
	if failStreak >= 3 {
		return FootholdDormant
	}
	return current
}

// RecordFootholdBeat appends one observation and advances the row's state.
func (d *DB) RecordFootholdBeat(id int64, ok bool, latencyMS int, detail string) (*Foothold, error) {
	// Lock the row for the read-modify-write so two concurrent beats cannot
	// both read the same fail_streak and lose a failure.
	tx, err := d.Begin()
	if err != nil {
		return nil, locale.Errorf("record beat %d: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()
	f, err := scanFoothold(tx.QueryRow(`SELECT `+footholdCols+` FROM footholds WHERE id=$1 FOR UPDATE`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, locale.Errorf("record beat %d: %w", id, err)
	}
	streak := 0
	if !ok {
		streak = f.FailStreak + 1
	}
	ttlExpired := f.TTLAt != nil && time.Now().After(*f.TTLAt)
	status := nextFootholdStatus(f.Status, ok, streak, ttlExpired)
	if _, err := tx.Exec(`
UPDATE footholds SET
  status      = $2,
  fail_streak = $3,
  last_seen   = CASE WHEN $4 THEN now() ELSE last_seen END,
  next_seen   = now() + make_interval(secs => (beat_seconds * (0.8 + random()*0.4))::double precision)
WHERE id=$1`, id, status, streak, ok); err != nil {
		return nil, locale.Errorf("record beat %d: %w", id, err)
	}
	if _, err := tx.Exec(`INSERT INTO foothold_beats(foothold_id, ok, latency_ms, detail) VALUES ($1,$2,$3,$4)`,
		id, ok, latencyMS, truncateDetail(detail)); err != nil {
		return nil, locale.Errorf("insert beat %d: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, locale.Errorf("record beat commit %d: %w", id, err)
	}
	return d.GetFoothold(id)
}

func truncateDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 500 {
		return s[:500]
	}
	return s
}

// ListFootholdBeats returns the newest beats for one row (sparkline source).
func (d *DB) ListFootholdBeats(id int64, limit int) ([]FootholdBeat, error) {
	if limit <= 0 || limit > 500 {
		limit = 60
	}
	rows, err := d.Query(`SELECT id, foothold_id, at, ok, latency_ms, detail
FROM foothold_beats WHERE foothold_id=$1 ORDER BY at DESC LIMIT $2`, id, limit)
	if err != nil {
		return nil, locale.Errorf("beats %d: %w", id, err)
	}
	defer rows.Close()
	var out []FootholdBeat
	for rows.Next() {
		var b FootholdBeat
		if err := rows.Scan(&b.ID, &b.FootholdID, &b.At, &b.OK, &b.LatencyMS, &b.Detail); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// PruneFootholdBeats keeps only the newest `keep` beats per foothold.
func (d *DB) PruneFootholdBeats(keep int) error {
	if keep <= 0 {
		keep = 200
	}
	_, err := d.Exec(`DELETE FROM foothold_beats b USING (
  SELECT id, row_number() OVER (PARTITION BY foothold_id ORDER BY at DESC) AS rn
  FROM foothold_beats
) ranked WHERE b.id = ranked.id AND ranked.rn > $1`, keep)
	if err != nil {
		return locale.Errorf("prune beats: %w", err)
	}
	return nil
}

// PurgeCandidates returns rows a cleanup run must handle, newest first.
// scope: single (one id) | task | company | all.
func (d *DB) PurgeCandidates(scope string, taskID, companyID, footholdID int64) ([]Foothold, error) {
	// Revoked rows still carry their persistence artefact: revoke only stops
	// using the foothold, so they must stay purgeable. Purged rows are the only
	// ones with nothing left to remove.
	q := `SELECT ` + footholdCols + ` FROM footholds WHERE status != 'purged'`
	var args []any
	switch scope {
	case "single":
		if footholdID <= 0 {
			return nil, locale.Errorf("single-scope purge requires a foothold id")
		}
		args = append(args, footholdID)
		q += ` AND id=$1`
		// An agent-scoped single purge must never execute another task's
		// cleanup script. taskID=0 keeps the operator's purge-any behaviour;
		// detached rows (task_id=0) remain purgeable from task context.
		if taskID > 0 {
			args = append(args, taskID)
			q += ` AND (task_id=$2 OR task_id=0)`
		}
	case "task":
		if taskID <= 0 {
			return nil, locale.Errorf("task-scope purge requires a task id")
		}
		args = append(args, taskID)
		q += ` AND task_id=$1`
	case "company":
		if companyID <= 0 {
			return nil, locale.Errorf("company-scope purge requires a company id")
		}
		args = append(args, companyID)
		q += ` AND company_id=$1`
	case "all":
		// no extra predicate
	default:
		return nil, locale.Errorf("purge scope must be single|task|company|all, got %q", scope)
	}
	rows, err := d.Query(q+` ORDER BY id DESC`, args...)
	if err != nil {
		return nil, locale.Errorf("purge candidates: %w", err)
	}
	defer rows.Close()
	var out []Foothold
	for rows.Next() {
		fh, err := scanFoothold(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *fh)
	}
	return out, rows.Err()
}

// RecordFootholdPurge stores one cleanup attempt and, when it succeeded, moves
// the row to purged. A skipped attempt (no marker / nothing to remove) keeps
// the row as-is so the operator can inspect it.
func (d *DB) RecordFootholdPurge(p FootholdPurge) error {
	if p.Scope == "" {
		p.Scope = "single"
	}
	if _, err := d.Exec(`INSERT INTO foothold_purges(foothold_id, task_id, scope, ok, skipped, residual, output, operator)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		p.FootholdID, p.TaskID, p.Scope, p.OK, p.Skipped, truncateDetail(p.Residual), truncateDetail(p.Output), p.Operator); err != nil {
		return locale.Errorf("record purge %d: %w", p.FootholdID, err)
	}
	if p.OK {
		if _, err := d.Exec(`UPDATE footholds SET status=$2, note=CASE WHEN note='' THEN $3 ELSE note END WHERE id=$1`,
			p.FootholdID, FootholdPurged, "purged "+time.Now().UTC().Format(time.RFC3339)); err != nil {
			return locale.Errorf("mark purged %d: %w", p.FootholdID, err)
		}
	}
	return nil
}

// ListFootholdPurges returns the cleanup ledger (optionally for one foothold).
func (d *DB) ListFootholdPurges(footholdID int64, limit int) ([]FootholdPurge, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, foothold_id, task_id, scope, ok, skipped, residual, output, operator, at FROM foothold_purges`
	var args []any
	if footholdID > 0 {
		args = append(args, footholdID)
		q += ` WHERE foothold_id=$1`
	}
	args = append(args, limit)
	q += fmt.Sprintf(` ORDER BY id DESC LIMIT $%d`, len(args))
	rows, err := d.Query(q, args...)
	if err != nil {
		return nil, locale.Errorf("purge ledger: %w", err)
	}
	defer rows.Close()
	var out []FootholdPurge
	for rows.Next() {
		var p FootholdPurge
		if err := rows.Scan(&p.ID, &p.FootholdID, &p.TaskID, &p.Scope, &p.OK, &p.Skipped,
			&p.Residual, &p.Output, &p.Operator, &p.At); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// FootholdBriefRows returns the rows injected into agent prompts: live rows
// only, freshest first, capped so the prompt stays small.
func (d *DB) FootholdBriefRows(limit int) ([]Foothold, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	return d.ListFootholds(FootholdFilter{
		Statuses: []string{FootholdActive, FootholdDormant, FootholdPending},
		Limit:    limit,
	})
}

// LiveFootholdsForTask returns the live rows a given task may reuse. Rows
// produced by this task come first (they are already inside its scope), then
// rows from other tasks (reuse across tasks is the whole point of the registry).
func (d *DB) LiveFootholdsForTask(taskID int64, limit int) ([]Foothold, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	all, err := d.ListFootholds(FootholdFilter{
		Statuses: []string{FootholdActive, FootholdDormant, FootholdPending},
		Limit:    limit * 3,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Foothold, 0, limit)
	for _, f := range all {
		if f.TaskID == taskID {
			out = append(out, f)
		}
	}
	for _, f := range all {
		if len(out) >= limit {
			break
		}
		if f.TaskID != taskID {
			out = append(out, f)
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// normalizeFootholdFlags lowercases, dedupes and validates container escape
// surfaces. Empty input is valid (a plain host shell has no escape surface).
func normalizeFootholdFlags(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		known := false
		for _, k := range FootholdEscapes {
			if v == k {
				known = true
				break
			}
		}
		if !known {
			return nil, locale.Errorf("isolation_flags must be a subset of %s, got %q",
				strings.Join(FootholdEscapes, "|"), raw)
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out, nil
}

// NormalizeFootholdTier validates a tier value; "" is the explicit "no tier yet"
// / "clear the override" value.
func NormalizeFootholdTier(v string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(v))
	for _, t := range FootholdTiers {
		if s == t {
			return s, nil
		}
	}
	return "", locale.Errorf("tier must be one of T0|T1|T2|T3|T4 (or empty), got %q", v)
}

// ttpFilterJSON builds the containment literal for a technique filter without
// string-concatenating user input into JSON.
func ttpFilterJSON(id string) string {
	b, err := json.Marshal([]map[string]string{{"id": strings.ToUpper(strings.TrimSpace(id))}})
	if err != nil {
		return "[]"
	}
	return string(b)
}

// FootholdAppraisal is one immutable assessment record.
type FootholdAppraisal struct {
	ID          int64          `json:"id"`
	FootholdID  int64          `json:"foothold_id"`
	Source      string         `json:"source"`
	Tier        string         `json:"tier"`
	RedScore    int            `json:"red_score"`
	BlueScore   int            `json:"blue_score"`
	Stage       string         `json:"stage"`
	TTPs        []TTPEntry     `json:"ttps"`
	Evidence    map[string]any `json:"evidence,omitempty"`
	Narrative   map[string]any `json:"narrative,omitempty"`
	Model       string         `json:"model"`
	DroppedTTPs []string       `json:"dropped_ttps,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
}

// AppraisalUpdate is what the rules engine and the appraiser write back.
type AppraisalUpdate struct {
	Tier          string
	RedScore      int
	BlueScore     int
	Stage         string
	TTPs          []TTPEntry
	Appraisal     map[string]any
	Source        string // rules | llm | manual
	Model         string
	DroppedTTPs   []string
	RecordHistory bool
}

// SetFootholdAppraisal writes the live grade and (optionally) one history row in
// the same transaction, so a reader never sees a grade without its record.
func (d *DB) SetFootholdAppraisal(id int64, u AppraisalUpdate) (*Foothold, error) {
	source := strings.TrimSpace(u.Source)
	switch source {
	case "", "rules", "llm", "manual":
	default:
		return nil, locale.Errorf("appraise source must be rules|llm|manual, got %q", u.Source)
	}
	if source == "" {
		source = "rules"
	}
	ttps, err := json.Marshal(u.TTPs)
	if err != nil {
		ttps = []byte("[]")
	}
	appraisal, err := json.Marshal(u.Appraisal)
	if err != nil {
		appraisal = []byte("{}")
	}
	tx, err := d.Begin()
	if err != nil {
		return nil, locale.Errorf("appraise %d: %w", id, err)
	}
	defer func() { _ = tx.Rollback() }()

	f, err := scanFoothold(tx.QueryRow(`UPDATE footholds SET
  tier=$2, red_score=$3, blue_score=$4, stage=$5, ttps=$6::jsonb,
  appraisal=$7::jsonb, appraise_source=$8, appraised_at=now()
WHERE id=$1 RETURNING `+footholdCols,
		id, u.Tier, u.RedScore, u.BlueScore, u.Stage, string(ttps), string(appraisal), source))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, locale.Errorf("appraise foothold %d: %w", id, err)
	}
	if u.RecordHistory {
		if _, err := tx.Exec(`INSERT INTO foothold_appraisals(
  foothold_id, source, tier, red_score, blue_score, stage, ttps, narrative, model, dropped_ttps)
VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8::jsonb,$9,$10::text[])`,
			id, source, u.Tier, u.RedScore, u.BlueScore, u.Stage, string(ttps), string(appraisal),
			u.Model, marshalStringArray(u.DroppedTTPs)); err != nil {
			return nil, locale.Errorf("appraisal history %d: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, locale.Errorf("appraise commit %d: %w", id, err)
	}
	return f, nil
}

// SetFootholdTierOverride pins (or clears, with "") the operator tier. Automatic
// re-grades keep writing footholds.tier; the effective tier is the override when
// one is set, so an appraisal can never silently undo an operator decision.
func (d *DB) SetFootholdTierOverride(id int64, tier string) (*Foothold, error) {
	t, err := NormalizeFootholdTier(tier)
	if err != nil {
		return nil, err
	}
	f, err := scanFoothold(d.QueryRow(`UPDATE footholds SET tier_override=$2 WHERE id=$1 RETURNING `+footholdCols, id, t))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, locale.Errorf("tier override %d: %w", id, err)
	}
	return f, nil
}

// SetFootholdTTPs replaces the stored technique list (manual edits / agent
// declarations already validated against the ATT&CK catalog).
func (d *DB) SetFootholdTTPs(id int64, entries []TTPEntry) (*Foothold, error) {
	raw, err := json.Marshal(entries)
	if err != nil {
		raw = []byte("[]")
	}
	f, err := scanFoothold(d.QueryRow(`UPDATE footholds SET ttps=$2::jsonb WHERE id=$1 RETURNING `+footholdCols, id, string(raw)))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, locale.Errorf("set ttps %d: %w", id, err)
	}
	return f, nil
}

// ListFootholdAppraisals returns the assessment history, newest first.
func (d *DB) ListFootholdAppraisals(footholdID int64, limit int) ([]FootholdAppraisal, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	rows, err := d.Query(`SELECT id, foothold_id, source, tier, red_score, blue_score, stage,
ttps::text, narrative::text, model, array_to_json(dropped_ttps)::text, created_at
FROM foothold_appraisals WHERE foothold_id=$1 ORDER BY id DESC LIMIT $2`, footholdID, limit)
	if err != nil {
		return nil, locale.Errorf("appraisal history: %w", err)
	}
	defer rows.Close()
	var out []FootholdAppraisal
	for rows.Next() {
		var a FootholdAppraisal
		var ttps, narrative, dropped string
		if err := rows.Scan(&a.ID, &a.FootholdID, &a.Source, &a.Tier, &a.RedScore, &a.BlueScore,
			&a.Stage, &ttps, &narrative, &a.Model, &dropped, &a.CreatedAt); err != nil {
			return nil, err
		}
		a.TTPs = decodeTTPs(ttps)
		a.Narrative = decodeMapJSON(narrative)
		a.DroppedTTPs = decodeStringJSON(dropped)
		out = append(out, a)
	}
	return out, rows.Err()
}

// FootholdSummary is the dashboard histogram (live rows only).
type FootholdSummary struct {
	Total    int            `json:"total"`
	ByStatus map[string]int `json:"by_status"`
	ByTier   map[string]int `json:"by_tier"`
	ByTactic map[string]int `json:"by_tactic"`
	AvgRed   int            `json:"avg_red"`
	AvgBlue  int            `json:"avg_blue"`
}

// SummaryFootholds aggregates the registry by status, effective tier and ATT&CK
// tactic coverage. Revoked/purged rows are excluded so the numbers describe what
// is actually still in hand.
func (d *DB) SummaryFootholds() (*FootholdSummary, error) {
	out := &FootholdSummary{ByStatus: map[string]int{}, ByTier: map[string]int{}, ByTactic: map[string]int{}}
	rows, err := d.Query(`SELECT status,
  COALESCE(NULLIF(tier_override,''), tier) AS eff,
  count(*), COALESCE(avg(red_score),0)::int, COALESCE(avg(blue_score),0)::int
FROM footholds WHERE status NOT IN ('revoked','purged')
GROUP BY status, eff`)
	if err != nil {
		return nil, locale.Errorf("foothold summary: %w", err)
	}
	for rows.Next() {
		var status, tier string
		var n, avgRed, avgBlue int
		if err := rows.Scan(&status, &tier, &n, &avgRed, &avgBlue); err != nil {
			rows.Close()
			return nil, err
		}
		out.ByStatus[status] += n
		out.ByTier[tier] += n
		out.Total += n
		// Weighted average over all live rows.
		out.AvgRed += avgRed * n
		out.AvgBlue += avgBlue * n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out.Total > 0 {
		out.AvgRed /= out.Total
		out.AvgBlue /= out.Total
	}
	trows, err := d.Query(`SELECT e->>'tactic' AS tactic, count(DISTINCT f.id)
FROM footholds f, jsonb_array_elements(f.ttps) e
WHERE f.status NOT IN ('revoked','purged') GROUP BY 1`)
	if err != nil {
		return nil, locale.Errorf("foothold tactic summary: %w", err)
	}
	defer trows.Close()
	for trows.Next() {
		var tactic string
		var n int
		if err := trows.Scan(&tactic, &n); err != nil {
			return nil, err
		}
		out.ByTactic[tactic] = n
	}
	return out, trows.Err()
}
