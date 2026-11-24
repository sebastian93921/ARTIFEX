// Package attack is the offline MITRE ATT&CK catalog used by the Foothold
// Registry. It exists to keep technique IDs honest: every TTP a rules engine,
// an agent or a model produces must resolve here before it is stored, and old
// IDs revoked in ATT&CK v19 are resolved to their replacements instead of being
// written into the ledger.
//
// Version: ATT&CK v19.2 (Enterprise, 2026-08-06). The catalog is intentionally a
// curated subset — the techniques this platform can actually observe or perform
// — not a full mirror. Regenerate/extend it from the official MITRE/CTI STIX
// bundle when the matrix version changes; see CatalogVersion.
//
// v19 breaking changes baked into this file:
//   - Defense Evasion (TA0005) split into Stealth (TA0005) and Defense
//     Impairment (TA0112).
//   - T1562 Impair Defenses was revoked: tool/log/UI tampering moved to T1685,
//     firewall tampering to T1686.
//   - T1070.001 / T1070.002 (clear Windows / Linux logs) moved to T1685.005 /
//     T1685.006; Impair Command History Logging moved to T1690.
package attack

// CatalogVersion is the ATT&CK release this catalog was built from.
const CatalogVersion = "19.2"

// TacticDef is one ATT&CK tactic (the "why" of a procedure).
type TacticDef struct {
	Slug string // stable key used in code, API filters and the DB
	ID   string // TA00xx
	Name string
}

// Technique is one ATT&CK technique or sub-technique.
type Technique struct {
	ID         string
	Name       string
	Tactic     string   // Tactic.Slug
	Legacy     []string // IDs this technique replaced in v19 (empty when unchanged)
	Noise      string   // loud | moderate | quiet — how much telemetry it usually generates
	DataSource string   // where a blue team would see it
}

// Tactics lists the 15 Enterprise tactics in matrix order.
var Tactics = []TacticDef{
	{"reconnaissance", "TA0043", "Reconnaissance"},
	{"resource-development", "TA0042", "Resource Development"},
	{"initial-access", "TA0001", "Initial Access"},
	{"execution", "TA0002", "Execution"},
	{"persistence", "TA0003", "Persistence"},
	{"privilege-escalation", "TA0004", "Privilege Escalation"},
	{"stealth", "TA0005", "Stealth"},
	{"defense-impairment", "TA0112", "Defense Impairment"},
	{"credential-access", "TA0006", "Credential Access"},
	{"discovery", "TA0007", "Discovery"},
	{"lateral-movement", "TA0008", "Lateral Movement"},
	{"collection", "TA0009", "Collection"},
	{"command-and-control", "TA0011", "Command and Control"},
	{"exfiltration", "TA0010", "Exfiltration"},
	{"impact", "TA0040", "Impact"},
}

// Techniques is the curated catalog. Keep it sorted by ID.
var Techniques = []Technique{
	// Reconnaissance
	{ID: "T1590", Name: "Gather Victim Network Information", Tactic: "reconnaissance", Noise: "quiet", DataSource: "Edge / DNS logs"},
	{ID: "T1595", Name: "Active Scanning", Tactic: "reconnaissance", Noise: "loud", DataSource: "Firewall / IDS"},

	// Resource Development
	{ID: "T1583", Name: "Acquire Infrastructure", Tactic: "resource-development", Noise: "quiet", DataSource: "CT logs / threat intel"},
	{ID: "T1608", Name: "Stage Capabilities", Tactic: "resource-development", Noise: "moderate", DataSource: "Proxy / hosting telemetry"},

	// Initial Access
	{ID: "T1078", Name: "Valid Accounts", Tactic: "initial-access", Noise: "quiet", DataSource: "Authentication logs"},
	{ID: "T1133", Name: "External Remote Services", Tactic: "initial-access", Noise: "moderate", DataSource: "VPN / gateway logs"},
	{ID: "T1190", Name: "Exploit Public-Facing Application", Tactic: "initial-access", Noise: "loud", DataSource: "WAF / application logs"},
	{ID: "T1566", Name: "Phishing", Tactic: "initial-access", Noise: "moderate", DataSource: "Mail gateway / proxy"},

	// Execution
	{ID: "T1059", Name: "Command and Scripting Interpreter", Tactic: "execution", Noise: "moderate", DataSource: "Process creation"},
	{ID: "T1059.001", Name: "PowerShell", Tactic: "execution", Noise: "loud", DataSource: "Script block logging"},
	{ID: "T1059.003", Name: "Windows Command Shell", Tactic: "execution", Noise: "moderate", DataSource: "Process creation"},
	{ID: "T1059.004", Name: "Unix Shell", Tactic: "execution", Noise: "moderate", DataSource: "Process creation / auditd"},
	{ID: "T1203", Name: "Exploitation for Client Execution", Tactic: "execution", Noise: "moderate", DataSource: "Endpoint telemetry"},
	{ID: "T1609", Name: "Container Administration Command", Tactic: "execution", Noise: "loud", DataSource: "Kubernetes audit / docker events"},
	{ID: "T1610", Name: "Deploy Container", Tactic: "execution", Noise: "moderate", DataSource: "Kubernetes audit / image registry"},

	// Persistence
	{ID: "T1037", Name: "Boot or Logon Initialization Scripts", Tactic: "persistence", Noise: "moderate", DataSource: "File integrity monitoring"},
	{ID: "T1053", Name: "Scheduled Task/Job", Tactic: "persistence", Noise: "moderate", DataSource: "Scheduler logs / file integrity"},
	{ID: "T1053.003", Name: "Cron", Tactic: "persistence", Noise: "moderate", DataSource: "cron file changes / process creation"},
	{ID: "T1098", Name: "Account Manipulation", Tactic: "persistence", Noise: "quiet", DataSource: "Authentication / file integrity"},
	{ID: "T1098.004", Name: "SSH Authorized Keys", Tactic: "persistence", Noise: "quiet", DataSource: "authorized_keys changes"},
	{ID: "T1136", Name: "Create Account", Tactic: "persistence", Noise: "loud", DataSource: "Account management logs"},
	{ID: "T1505", Name: "Server Software Component", Tactic: "persistence", Noise: "moderate", DataSource: "File integrity / web logs"},
	{ID: "T1505.003", Name: "Web Shell", Tactic: "persistence", Noise: "loud", DataSource: "File creation + web request logs"},
	{ID: "T1543", Name: "Create or Modify System Process", Tactic: "persistence", Noise: "moderate", DataSource: "Service / unit file changes"},
	{ID: "T1543.002", Name: "Systemd Service", Tactic: "persistence", Noise: "moderate", DataSource: "systemd unit changes"},
	{ID: "T1546", Name: "Event Triggered Execution", Tactic: "persistence", Noise: "quiet", DataSource: "Config file integrity"},
	{ID: "T1547", Name: "Boot or Logon Autostart Execution", Tactic: "persistence", Noise: "moderate", DataSource: "Registry / autostart changes"},

	// Privilege Escalation
	{ID: "T1068", Name: "Exploitation for Privilege Escalation", Tactic: "privilege-escalation", Noise: "loud", DataSource: "Endpoint telemetry / crash reports"},
	{ID: "T1548", Name: "Abuse Elevation Control Mechanism", Tactic: "privilege-escalation", Noise: "moderate", DataSource: "Process creation"},
	{ID: "T1611", Name: "Escape to Host", Tactic: "privilege-escalation", Noise: "loud", DataSource: "Runtime sensor / kernel audit"},

	// Stealth
	{ID: "T1027", Name: "Obfuscated Files or Information", Tactic: "stealth", Noise: "quiet", DataSource: "File / command line analysis"},
	{ID: "T1027.003", Name: "Steganography", Tactic: "stealth", Noise: "quiet", DataSource: "File entropy / carver"},
	{ID: "T1036", Name: "Masquerading", Tactic: "stealth", Noise: "moderate", DataSource: "File metadata / process names"},
	{ID: "T1070", Name: "Indicator Removal", Tactic: "stealth", Noise: "moderate", DataSource: "Log integrity monitoring"},
	{ID: "T1070.003", Name: "Clear Command History", Tactic: "stealth", Noise: "moderate", DataSource: "Shell history file changes"},
	{ID: "T1070.004", Name: "File Deletion", Tactic: "stealth", Noise: "moderate", DataSource: "File deletion telemetry"},
	{ID: "T1211", Name: "Exploitation for Stealth", Tactic: "stealth", Noise: "moderate", DataSource: "Endpoint telemetry"},
	{ID: "T1564", Name: "Hide Artifacts", Tactic: "stealth", Noise: "quiet", DataSource: "File / process anomalies"},

	// Defense Impairment (new tactic in v19)
	{ID: "T1685", Name: "Disable or Modify Tools", Tactic: "defense-impairment", Legacy: []string{"T1562"}, Noise: "loud", DataSource: "Agent health / service state"},
	{ID: "T1685.004", Name: "Disable or Modify Linux Audit System Log", Tactic: "defense-impairment", Noise: "loud", DataSource: "auditd configuration"},
	{ID: "T1685.005", Name: "Clear Windows Event Logs", Tactic: "defense-impairment", Legacy: []string{"T1070.001", "T1562.002"}, Noise: "loud", DataSource: "Event log service"},
	{ID: "T1685.006", Name: "Clear Linux or Mac System Logs", Tactic: "defense-impairment", Legacy: []string{"T1070.002"}, Noise: "loud", DataSource: "syslog / journald integrity"},
	{ID: "T1686", Name: "Disable or Modify System Firewall", Tactic: "defense-impairment", Legacy: []string{"T1562.004"}, Noise: "loud", DataSource: "Firewall rule changes"},
	{ID: "T1690", Name: "Prevent Command History Logging", Tactic: "defense-impairment", Legacy: []string{"T1562.003"}, Noise: "moderate", DataSource: "History file / shell config"},

	// Credential Access
	{ID: "T1003", Name: "OS Credential Dumping", Tactic: "credential-access", Noise: "loud", DataSource: "LSASS access / memory telemetry"},
	{ID: "T1003.001", Name: "LSASS Memory", Tactic: "credential-access", Noise: "loud", DataSource: "LSASS handle access"},
	{ID: "T1003.008", Name: "/etc/passwd and /etc/shadow", Tactic: "credential-access", Noise: "moderate", DataSource: "File access audit"},
	{ID: "T1528", Name: "Steal Application Access Token", Tactic: "credential-access", Noise: "quiet", DataSource: "Token issuance / API logs"},
	{ID: "T1550", Name: "Use Alternate Authentication Material", Tactic: "lateral-movement", Noise: "quiet", DataSource: "Authentication logs"},
	{ID: "T1550.002", Name: "Pass the Hash", Tactic: "lateral-movement", Noise: "moderate", DataSource: "Authentication logs"},
	{ID: "T1550.003", Name: "Pass the Ticket", Tactic: "lateral-movement", Noise: "moderate", DataSource: "Kerberos logs"},
	{ID: "T1552", Name: "Unsecured Credentials", Tactic: "credential-access", Noise: "quiet", DataSource: "File access audit"},
	{ID: "T1552.001", Name: "Credentials In Files", Tactic: "credential-access", Noise: "quiet", DataSource: "File access audit"},
	{ID: "T1552.004", Name: "Private Keys", Tactic: "credential-access", Noise: "quiet", DataSource: "File access audit"},
	{ID: "T1555", Name: "Credentials from Password Stores", Tactic: "credential-access", Noise: "moderate", DataSource: "Browser / vault process access"},
	{ID: "T1557", Name: "Adversary-in-the-Middle", Tactic: "credential-access", Noise: "loud", DataSource: "ARP / TLS anomalies"},
	{ID: "T1558", Name: "Steal or Forge Kerberos Tickets", Tactic: "credential-access", Noise: "loud", DataSource: "Kerberos logs"},

	// Discovery
	{ID: "T1018", Name: "Remote System Discovery", Tactic: "discovery", Noise: "moderate", DataSource: "Netflow / scanning alerts"},
	{ID: "T1033", Name: "System Owner/User Discovery", Tactic: "discovery", Noise: "quiet", DataSource: "Process command lines"},
	{ID: "T1046", Name: "Network Service Discovery", Tactic: "discovery", Noise: "loud", DataSource: "Netflow / IDS"},
	{ID: "T1049", Name: "System Network Connections Discovery", Tactic: "discovery", Noise: "quiet", DataSource: "Process command lines"},
	{ID: "T1069", Name: "Permission Groups Discovery", Tactic: "discovery", Noise: "moderate", DataSource: "Directory service logs"},
	{ID: "T1082", Name: "System Information Discovery", Tactic: "discovery", Noise: "quiet", DataSource: "Process command lines"},
	{ID: "T1087", Name: "Account Discovery", Tactic: "discovery", Noise: "moderate", DataSource: "Directory service logs"},
	{ID: "T1518", Name: "Software Discovery", Tactic: "discovery", Noise: "quiet", DataSource: "Process command lines"},
	{ID: "T1615", Name: "Group Policy Discovery", Tactic: "discovery", Noise: "moderate", DataSource: "Directory service logs"},

	// Lateral Movement
	{ID: "T1021", Name: "Remote Services", Tactic: "lateral-movement", Noise: "moderate", DataSource: "Authentication / service logs"},
	{ID: "T1021.001", Name: "Remote Desktop Protocol", Tactic: "lateral-movement", Noise: "loud", DataSource: "RDP logs"},
	{ID: "T1021.002", Name: "SMB/Windows Admin Shares", Tactic: "lateral-movement", Noise: "loud", DataSource: "SMB logs"},
	{ID: "T1021.004", Name: "SSH", Tactic: "lateral-movement", Noise: "moderate", DataSource: "sshd logs"},
	{ID: "T1021.006", Name: "Windows Remote Management", Tactic: "lateral-movement", Noise: "loud", DataSource: "WinRM logs"},
	{ID: "T1563", Name: "Remote Service Session Hijacking", Tactic: "lateral-movement", Noise: "moderate", DataSource: "Session telemetry"},
	{ID: "T1570", Name: "Lateral Tool Transfer", Tactic: "lateral-movement", Noise: "moderate", DataSource: "File transfer / netflow"},

	// Collection
	{ID: "T1005", Name: "Data from Local System", Tactic: "collection", Noise: "quiet", DataSource: "File access audit"},
	{ID: "T1039", Name: "Data from Network Shared Drive", Tactic: "collection", Noise: "moderate", DataSource: "SMB / file server logs"},
	{ID: "T1074", Name: "Data Staged", Tactic: "collection", Noise: "moderate", DataSource: "File creation / archive telemetry"},
	{ID: "T1114", Name: "Email Collection", Tactic: "collection", Noise: "moderate", DataSource: "Mail server / OAuth logs"},
	{ID: "T1560", Name: "Archive Collected Data", Tactic: "collection", Noise: "moderate", DataSource: "Process / file telemetry"},

	// Command and Control
	{ID: "T1008", Name: "Fallback Channels", Tactic: "command-and-control", Noise: "moderate", DataSource: "Proxy / DNS logs"},
	{ID: "T1071", Name: "Application Layer Protocol", Tactic: "command-and-control", Noise: "quiet", DataSource: "Proxy / netflow"},
	{ID: "T1071.001", Name: "Web Protocols", Tactic: "command-and-control", Noise: "quiet", DataSource: "Proxy / TLS metadata"},
	{ID: "T1071.004", Name: "DNS", Tactic: "command-and-control", Noise: "moderate", DataSource: "DNS logs"},
	{ID: "T1090", Name: "Proxy", Tactic: "command-and-control", Noise: "quiet", DataSource: "Netflow / proxy logs"},
	{ID: "T1090.001", Name: "Internal Proxy", Tactic: "command-and-control", Noise: "quiet", DataSource: "Netflow / east-west traffic"},
	{ID: "T1090.002", Name: "External Proxy", Tactic: "command-and-control", Noise: "moderate", DataSource: "Proxy logs"},
	{ID: "T1090.003", Name: "Multi-hop Proxy", Tactic: "command-and-control", Noise: "moderate", DataSource: "Netflow correlation"},
	{ID: "T1095", Name: "Non-Application Layer Protocol", Tactic: "command-and-control", Noise: "loud", DataSource: "IDS / netflow"},
	{ID: "T1102", Name: "Web Service", Tactic: "command-and-control", Noise: "quiet", DataSource: "Proxy / SaaS logs"},
	{ID: "T1105", Name: "Ingress Tool Transfer", Tactic: "command-and-control", Noise: "moderate", DataSource: "Proxy / file telemetry"},
	{ID: "T1219", Name: "Remote Access Software", Tactic: "command-and-control", Noise: "moderate", DataSource: "Software inventory / netflow"},
	{ID: "T1572", Name: "Protocol Tunneling", Tactic: "command-and-control", Noise: "moderate", DataSource: "Netflow / proxy"},

	// Exfiltration
	{ID: "T1041", Name: "Exfiltration Over C2 Channel", Tactic: "exfiltration", Noise: "moderate", DataSource: "Netflow / proxy"},
	{ID: "T1048", Name: "Exfiltration Over Alternative Protocol", Tactic: "exfiltration", Noise: "moderate", DataSource: "Netflow / DNS"},
	{ID: "T1567", Name: "Exfiltration Over Web Service", Tactic: "exfiltration", Noise: "quiet", DataSource: "Proxy / SaaS logs"},

	// Impact
	{ID: "T1486", Name: "Data Encrypted for Impact", Tactic: "impact", Noise: "loud", DataSource: "File integrity / endpoint"},
	{ID: "T1489", Name: "Service Stop", Tactic: "impact", Noise: "loud", DataSource: "Service state changes"},
	{ID: "T1490", Name: "Inhibit System Recovery", Tactic: "impact", Noise: "loud", DataSource: "Backup / shadow copy logs"},
	{ID: "T1565", Name: "Data Manipulation", Tactic: "impact", Noise: "moderate", DataSource: "File integrity monitoring"},
}
