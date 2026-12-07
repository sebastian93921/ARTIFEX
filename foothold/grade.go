package foothold

// Battle-damage grading: turn what we know about a foothold into a tier, a
// red-side "what can this box do for us" score, a blue-side "how easily does the
// blue team notice us" score, the phase of the operation it reached, and the
// MITRE ATT&CK techniques implied by the ledger.
//
// Everything here is a pure function of the ledger row: no network calls, no
// model, no randomness. That is deliberate — a model may later write prose about
// a foothold, but it must never be able to change the tier by hallucinating.
//
// Tier ladder (red/blue exercise vocabulary):
//
//	T0 触点     creds/session only, no command execution
//	T1 立足点   unprivileged shell, or a container shell without an escape surface
//	T2 主机控制 privileged shell (root/SYSTEM/admin), or a container shell with one
//	T3 特权枢纽 T2 plus at least two hub traits (egress, domain/cloud creds,
//	            multi-segment reach, durable persistence)
//	T4 战役支点 domain admin, cloud-root, or a network-device control plane

import (
	"sort"
	"strings"

	"github.com/sebastian93921/artifex/attack"
)

// Stage slugs follow the kill chain, not the ATT&CK tactic order: they describe
// how far the operator got on this host.
const (
	StageAccess      = "access"
	StageExecution   = "execution"
	StagePersistence = "persistence"
	StagePrivEsc     = "privilege-escalation"
	StageCredential  = "credential-access"
	StageDiscovery   = "discovery"
	StageLateral     = "lateral-movement"
	StageC2          = "command-and-control"
	StageCollection  = "collection"
	StageExfil       = "exfiltration"
)

// StageOrder is the progression used to derive "how far we got" and "what next".
var StageOrder = []string{
	StageAccess, StageExecution, StagePersistence, StagePrivEsc, StageCredential,
	StageDiscovery, StageLateral, StageC2, StageCollection, StageExfil,
}

// GradeInput is the facts a grade is derived from (a projection of db.Foothold).
// AuthRef is only ever a path to a key on this host, never key material.
type GradeInput struct {
	AccessKind      string
	Privilege       string
	PersistKind     string
	PersistPath     string
	PurgeScript     string
	AuthRef         string
	Isolation       string
	IsolationFlags  []string
	CredentialScope string
	Capabilities    []string
	Reachable       []string
	BeatProtocol    string
	BeatSeconds     int
	OS              string
	Status          string
}

// Grade is the deterministic assessment of one foothold.
type Grade struct {
	Tier          string
	RedScore      int
	BlueScore     int
	Stage         string
	NextStage     string
	TTPs          []string
	RedReasons    []string
	BlueSignals   []string
	Tactics       []string
	Containerized bool
	EscapeSurface bool
	Shell         bool
}

// Tiers is the ladder in ascending order (exported for the UI).
var Tiers = []string{"T0", "T1", "T2", "T3", "T4"}

// TierRank returns the numeric rank of a tier (0-4, -1 unknown).
func TierRank(tier string) int {
	for i, t := range Tiers {
		if strings.EqualFold(strings.TrimSpace(tier), t) {
			return i
		}
	}
	return -1
}

func hasString(list []string, want string) bool {
	for _, v := range list {
		if strings.EqualFold(strings.TrimSpace(v), want) {
			return true
		}
	}
	return false
}

func hasAnyCap(caps []string, want ...string) bool {
	for _, w := range want {
		if hasString(caps, w) {
			return true
		}
	}
	return false
}

// Grade derives the tier and both scores from the ledger facts.
func GradeFoothold(in GradeInput) Grade {
	g := Grade{}
	access := strings.ToLower(strings.TrimSpace(in.AccessKind))
	priv := strings.ToLower(strings.TrimSpace(in.Privilege))
	persist := strings.ToLower(strings.TrimSpace(in.PersistKind))
	isolation := strings.ToLower(strings.TrimSpace(in.Isolation))
	cred := strings.ToLower(strings.TrimSpace(in.CredentialScope))
	if isolation == "" {
		isolation = "host"
	}
	if cred == "" {
		cred = "unknown"
	}
	if persist == "" {
		persist = "none"
	}
	g.Containerized = isolation == "container" || isolation == "pod"
	g.EscapeSurface = g.Containerized && len(in.IsolationFlags) > 0
	g.Shell = access == "ssh" || access == "winrm" || access == "smb" ||
		access == "web_shell" || access == "beacon"

	privileged := priv == "root" || priv == "admin" || priv == "domain_admin"
	// Confidence in the egress claim: ssh with a key reference is the only kind
	// the tunnel manager can actually use today.
	egress := (access == "ssh" && strings.TrimSpace(in.AuthRef) != "") || hasAnyCap(in.Capabilities, "egress", "proxy", "tunnel")
	multiSegment := len(in.Reachable) >= 2
	durable := persist == "ssh_key" || persist == "cron" || persist == "systemd" || persist == "beacon"
	fullPriv := priv == "domain_admin" || (cred == "cloud" && privileged)

	// --- tier ---------------------------------------------------------------
	tier := 0 // T0
	if g.Shell {
		tier = 1
	}
	if privileged {
		tier = 2
	}
	hubTraits := 0
	if egress {
		hubTraits++
	}
	if cred == "domain" || cred == "cloud" {
		hubTraits++
	}
	if multiSegment {
		hubTraits++
	}
	if durable {
		hubTraits++
	}
	if tier == 2 && hubTraits >= 2 {
		tier = 3
	}
	if fullPriv || (isolation == "network_device" && privileged) || (isolation == "appliance" && priv == "admin" && hubTraits >= 1) {
		tier = 4
	}
	// A container shell is worth less than a host shell of the same privilege:
	// the blue team can rebuild the container and our persistence goes with it.
	// An escape surface (privileged / docker.sock / hostPath / host_pid /
	// host_network / CAP_SYS_ADMIN) puts it back on the host's level.
	if g.Containerized {
		if g.EscapeSurface {
			if tier < 2 {
				tier = 2
			}
		} else if tier > 1 {
			tier = 1
		}
	}
	if !g.Shell && tier > 0 {
		tier = 0
	}
	g.Tier = Tiers[tier]

	// --- red score ----------------------------------------------------------
	red := []int{10, 30, 55, 75, 90}[tier]
	switch priv {
	case "domain_admin":
		red += 8
	case "root", "admin":
		red += 5
	case "service":
		red += 2
	}
	switch persist {
	case "ssh_key", "cron", "systemd":
		red += 4
	case "webshell", "beacon", "stego":
		red += 3
	}
	if egress {
		red += 6
	}
	if multiSegment {
		red += 5
	}
	switch cred {
	case "cloud":
		red += 8
	case "domain":
		red += 6
	case "local":
		red += 2
	}
	red += minInt(len(in.Capabilities)*2, 8)
	if g.Containerized && !g.EscapeSurface {
		red -= 8
	}
	g.RedScore = clamp(red)

	// --- blue score (higher = easier for the blue team to notice) -----------
	blue := 20
	switch persist {
	case "webshell":
		blue += 18
	case "beacon":
		blue += 14
	case "ssh_key", "cron", "systemd":
		blue += 12
	case "stego":
		blue += 4
	}
	switch {
	case in.BeatSeconds > 0 && in.BeatSeconds <= 60:
		blue += 18
	case in.BeatSeconds > 0 && in.BeatSeconds <= 300:
		blue += 12
	case in.BeatSeconds > 0 && in.BeatSeconds <= 1800:
		blue += 6
	case in.BeatSeconds > 1800:
		blue += 2
	}
	switch isolation {
	case "network_device":
		blue += 10
	case "appliance":
		blue += 8
	case "host", "vm":
		blue += 6
	case "container", "pod":
		blue += 2
	}
	blue += len(in.IsolationFlags) * 4
	switch access {
	case "web_shell":
		blue += 8
	case "beacon":
		blue += 4
	case "ssh":
		blue += 2
	}
	if cred == "domain" || cred == "cloud" {
		blue += 4
	}
	// Heartbeat decay is itself a blue-team signal: a row that stopped answering
	// is one the defenders have probably already noticed.
	switch strings.ToLower(strings.TrimSpace(in.Status)) {
	case "dormant":
		blue += 3
	case "lost":
		blue += 8
	}
	g.BlueScore = clamp(blue)

	// --- stage --------------------------------------------------------------
	stage := StageAccess
	if g.Shell {
		stage = StageExecution
	}
	if persist != "none" {
		stage = StagePersistence
	}
	if privileged {
		stage = StagePrivEsc
	}
	if cred == "local" || cred == "domain" || cred == "cloud" || hasAnyCap(in.Capabilities, "credential-access", "creds", "lsass", "kerberos", "token") {
		stage = StageCredential
	}
	if multiSegment || hasAnyCap(in.Capabilities, "discovery", "scan", "recon") {
		stage = StageDiscovery
	}
	if hasAnyCap(in.Capabilities, "lateral", "pivot") {
		stage = StageLateral
	}
	if egress {
		stage = StageC2
	}
	if hasAnyCap(in.Capabilities, "collection", "loot") {
		stage = StageCollection
	}
	if hasAnyCap(in.Capabilities, "exfil") {
		stage = StageExfil
	}
	g.Stage = stage
	g.NextStage = nextStage(stage)

	// --- ATT&CK mapping -----------------------------------------------------
	ids := ruleTTPs(in, g)
	g.TTPs = ids
	g.Tactics = tacticsOf(ids)
	g.RedReasons = redReasons(in, g)
	g.BlueSignals = blueSignals(in, g)
	return g
}

func nextStage(stage string) string {
	for i, s := range StageOrder {
		if s == stage && i+1 < len(StageOrder) {
			return StageOrder[i+1]
		}
	}
	return ""
}

func clamp(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func ruleTTPs(in GradeInput, g Grade) []string {
	access := strings.ToLower(strings.TrimSpace(in.AccessKind))
	persist := strings.ToLower(strings.TrimSpace(in.PersistKind))
	cred := strings.ToLower(strings.TrimSpace(in.CredentialScope))
	osName := strings.ToLower(strings.TrimSpace(in.OS))
	caps := in.Capabilities

	var ids []string
	add := func(id string) { ids = append(ids, id) }

	// Access path.
	switch access {
	case "ssh":
		add("T1021.004")
	case "winrm":
		add("T1021.006")
	case "smb":
		add("T1021.002")
	case "web_shell":
		add("T1190")
		add("T1505.003")
	case "beacon":
		add("T1071.001")
		add("T1105")
	case "http":
		add("T1071.001")
	}
	if cred == "local" || cred == "domain" || cred == "cloud" {
		add("T1078")
	}

	// Execution flavour.
	if g.Shell {
		switch {
		case strings.Contains(osName, "win"):
			add("T1059.003")
		default:
			add("T1059.004")
		}
	}

	// Persistence.
	switch persist {
	case "ssh_key":
		add("T1098.004")
	case "cron":
		add("T1053.003")
	case "systemd":
		add("T1543.002")
	case "webshell":
		add("T1505.003")
	case "beacon":
		add("T1105")
	case "stego":
		add("T1027.003")
	}

	// Container specifics.
	if g.Containerized {
		add("T1609")
		if hasAnyCap(caps, "deploy", "container-create") {
			add("T1610")
		}
		if g.EscapeSurface {
			add("T1611")
		}
	}

	// Credential access.
	if cred != "" && cred != "unknown" && cred != "none" {
		add("T1552.001")
	}
	if hasAnyCap(caps, "lsass", "credential-dump") {
		add("T1003.001")
	}
	if hasAnyCap(caps, "kerberos") {
		add("T1558")
	}
	if hasAnyCap(caps, "token") {
		add("T1528")
	}

	// Discovery.
	if hasAnyCap(caps, "scan", "recon") {
		add("T1046")
	}
	if len(in.Reachable) >= 2 {
		add("T1018")
	}
	if hasAnyCap(caps, "discovery") {
		add("T1082")
	}

	// Lateral movement.
	if hasAnyCap(caps, "lateral") {
		add("T1021")
	}

	// Command and control / egress.
	if (access == "ssh" && strings.TrimSpace(in.AuthRef) != "") || hasAnyCap(caps, "egress", "proxy", "tunnel") {
		add("T1090.001")
		add("T1572")
	}
	if hasAnyCap(caps, "pivot-chain", "multi-hop") {
		add("T1090.003")
	}
	if strings.EqualFold(strings.TrimSpace(in.BeatProtocol), "dns") {
		add("T1071.004")
	}

	// Collection / exfil claims.
	if hasAnyCap(caps, "collection", "loot") {
		add("T1005")
	}
	if hasAnyCap(caps, "exfil") {
		add("T1041")
	}

	// Privilege escalation observed (not merely implied by privilege=root).
	if hasAnyCap(caps, "privesc", "exploit") {
		add("T1068")
	}

	// Our own cleanup is also a technique observed on the host: deleting the
	// artefact, scrubbing shell history and system logs. v19 moved the last one
	// to T1685.006 (formerly T1070.002).
	if strings.TrimSpace(in.PurgeScript) != "" || persist != "none" {
		add("T1070.004")
		add("T1070.003")
		add("T1685.006")
	}

	clean, _, _ := attack.Validate(ids)
	return clean
}

func tacticsOf(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		t := attack.Tactic(id)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return attack.TacticOrder(out[i]) < attack.TacticOrder(out[j]) })
	return out
}

func redReasons(in GradeInput, g Grade) []string {
	var out []string
	if !g.Shell {
		out = append(out, "no interactive shell: credentials/session only")
	}
	switch strings.ToLower(strings.TrimSpace(in.Privilege)) {
	case "root", "admin":
		out = append(out, "privileged shell on the host")
	case "domain_admin":
		out = append(out, "domain administrator")
	case "user", "service":
		out = append(out, "unprivileged shell")
	}
	if g.Containerized {
		if g.EscapeSurface {
			out = append(out, "container with an escape surface: "+strings.Join(in.IsolationFlags, ","))
		} else {
			out = append(out, "container shell without an escape surface (capped at T1)")
		}
	}
	if len(in.Reachable) >= 2 {
		out = append(out, "reaches "+strings.Join(in.Reachable, ","))
	}
	if strings.TrimSpace(in.CredentialScope) != "" && strings.ToLower(in.CredentialScope) != "unknown" {
		out = append(out, strings.ToLower(in.CredentialScope)+" credential reach")
	}
	if len(in.Capabilities) > 0 {
		out = append(out, "capabilities: "+strings.Join(in.Capabilities, ", "))
	}
	return out
}

func blueSignals(in GradeInput, g Grade) []string {
	var out []string
	persist := strings.ToLower(strings.TrimSpace(in.PersistKind))
	switch persist {
	case "webshell":
		out = append(out, "web shell leaves a file plus request logs on the same host")
	case "beacon":
		out = append(out, "periodic callback is visible in proxy/netflow")
	case "ssh_key", "cron", "systemd":
		out = append(out, "persistence touches authentication, cron or unit files")
	case "stego":
		out = append(out, "carrier file has unusual entropy for its type")
	}
	if in.BeatSeconds > 0 && in.BeatSeconds <= 300 {
		out = append(out, "heartbeat every "+itoa(in.BeatSeconds)+"s is a strong periodic signal")
	}
	if len(in.IsolationFlags) > 0 {
		out = append(out, "escape-surface flags are loud in runtime telemetry")
	}
	if strings.EqualFold(in.AccessKind, "web_shell") {
		out = append(out, "WAF and access logs see every web-shell request")
	}
	if strings.EqualFold(in.Status, "dormant") || strings.EqualFold(in.Status, "lost") {
		out = append(out, "heartbeat already failing: assume the artefact may have been found")
	}
	if len(out) == 0 {
		out = append(out, "low-noise profile; keep the heartbeat sparse")
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
