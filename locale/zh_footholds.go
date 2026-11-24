package locale

// English source text and Traditional Chinese translations for the foothold
// registry (agent/tools_foothold.go, agent/foothold_prompt.go). English is
// primary; long tool descriptions intentionally stay English and fall back.
func init() {
	pairs := [][2]string{
		{
			"[Foothold Registry — assets this engagement already controls. Highest-value context for lateral movement and identity reuse; prefer an existing foothold over building new infrastructure]:",
			"[上線列表 — 本次演練已控制之資產。橫向移動與身份複用的最高價值情報；優先複用既有上線資產，而非新建基礎設施]：",
		},
		{
			"(no footholds yet — after taking control of an in-scope asset, register it with foothold_register: capabilities, reachable networks and identity traits are what make it reusable.)",
			"（尚無上線資產——控制範圍內資產後，請用 foothold_register 登記：能力、可達網段與身份特徵才讓它可被複用。）",
		},
		{
			"Rules: (1) Route target traffic through an existing foothold's egress (foothold_use) before inventing new infrastructure — blue-team attribution follows new IPs. (2) Use the listed reachable networks and capabilities to choose the next hop and the right worker intent. (3) Match the recorded identity traits (UA/TLS family/hostname) when reusing a host, so one host never shows two fingerprints. (4) Only reuse rows whose customer/scope matches the current engagement. (5) Every persistence artefact must be purged (foothold_purge) when it is no longer needed and before the task ends.",
			"規則：(1) 先用既有上線資產的出口（foothold_use）承載目標流量，再考慮新建基礎設施——藍隊溯源會跟著新 IP 走。(2) 依列出的可達網段與能力選擇下一跳與對應的 worker 意圖。(3) 複用主機時對齊已記錄的身份特徵（UA/TLS 家族/主機名），同一主機不可出現兩套指紋。(4) 僅複用客戶/範圍與本次演練相符的紀錄。(5) 持久化痕跡在不需要時、且必須在任務結束前以 foothold_purge 清除。",
		},
		{
			"foothold registry is not enabled on this server",
			"此伺服器未啟用上線列表",
		},
		{
			"refused: ",
			"已拒絕：",
		},
		{
			". The operator must enable Full Auto Red Team (settings) or set this task's override to on before footholds can be registered.",
			"。操作者必須在設定中開啟「全自動紅隊」，或把本任務的覆寫設為 on，才能登記上線資產。",
		},
		{
			"foothold_register requires task context (no task id on this toolset)",
			"foothold_register 需要任務上下文（此工具集沒有 task id）",
		},
		{
			"foothold_use requires task context",
			"foothold_use 需要任務上下文",
		},
		{
			"foothold_purge requires task context",
			"foothold_purge 需要任務上下文",
		},
		{
			"foothold not found: ",
			"找不到上線資產：",
		},
		{
			"foothold is pending (never beat); wait for the first heartbeat or probe it first",
			"上線資產仍為 pending（從未心跳）；請等待第一次心跳或先手動探測",
		},
		{
			"foothold is not usable in status ",
			"上線資產在此狀態下不可使用：",
		},
		{
			"tunnel manager is not enabled on this server",
			"此伺服器未啟用隧道管理器",
		},
		{
			"tunnel failed: ",
			"隧道建立失敗：",
		},
		{
			"scope must be single or task (company/all are operator-only)",
			"scope 必須是 single 或 task（company/all 僅限操作者）",
		},
		{
			"invalid arguments: ",
			"參數無效：",
		},
		{
			"Provide at least name, pinned, persona, or auto_redteam",
			"請至少提供 name、pinned、persona 或 auto_redteam 其中之一",
		},
		{
			"Registered. The heartbeat sweeper will probe it on its interval; use foothold_use to route this task through it and foothold_purge to remove the artefact when done.",
			"已登記。心跳排程會依間隔探測；用 foothold_use 讓本任務經它出站，結束時用 foothold_purge 移除痕跡。",
		},
		{
			"Rows are metadata only: auth_ref is a key path, never key material. Before using one, check that its scope/customer matches the current engagement.",
			"回傳僅為中繼資料：auth_ref 是金鑰路徑，絕非金鑰內容。使用前請確認其範圍/客戶與本次演練相符。",
		},
		{
			"Use this socks5 proxy for target traffic in this task (Bash: export ALL_PROXY=<proxy>; HTTP tools: proxy setting). Match the identity traits when a WAF/blue team compares fingerprints, and prefer the reachable networks for the next hop.",
			"本任務的目標流量請走此 socks5 代理（Bash：export ALL_PROXY=<proxy>；HTTP 工具：proxy 設定）。當 WAF/藍隊比對指紋時請對齊身份特徵，下一跳優先選可達網段。",
		},
	}
	for _, p := range pairs {
		Register(p[0], p[0])
		RegisterZH(p[0], p[1])
	}
}
