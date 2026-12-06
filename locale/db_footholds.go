package locale

// Database-owned messages for the foothold registry (db/footholds.go) and the
// seed migration that gates its tools (db/db.go). English is authoritative; the
// DB error-template coverage test requires every Errorf/NewError literal to be
// registered here.
func init() {
	pairs := [][2]string{
		{"seed intercept rules v6: %w", "種子攔截規則 v6：%w"},
		{`auto_redteam must be "", "on" or "off", got %q`, `auto_redteam 必須是 ""、"on" 或 "off"，收到 %q`},
		{"%s must be one of %s, got %q", "%s 必須是 %s 其中之一，收到 %q"},
		{"scope check: %w", "範圍檢查：%w"},
		{"foothold requires a task id", "上線資產需要 task id"},
		{"asset_id is required: insert_assets the host first so the registry can verify it is in scope", "必須提供 asset_id：請先用 insert_assets 登記該主機，讓上線列表能驗證其是否在範圍內"},
		{"foothold label is required", "上線資產需要 label"},
		{"foothold host or ip is required", "上線資產需要 host 或 ip"},
		{"foothold port %d out of range 0-65535", "上線資產連接埠 %d 超出 0-65535"},
		{"persist_kind=%s requires a purge_script (how to remove the artefact)", "persist_kind=%s 必須提供 purge_script（如何移除痕跡）"},
		{"beat_seconds %d out of range 30-86400", "beat_seconds %d 超出 30-86400"},
		{"%s", "%s"},
		{"foothold count: %w", "上線資產計數：%w"},
		{"task %d already holds %d live footholds (limit %d); revoke or purge one first", "任務 %d 已有 %d 個上線資產（上限 %d）；請先下線或清除一個"},
		{"host %s is already registered as foothold #%d for this task", "主機 %s 已登記為本任務的上線資產 #%d"},
		{"foothold dedupe: %w", "上線資產去重：%w"},
		{"register foothold %q: %w", "登記上線資產 %q：%w"},
		{"foothold %d: %w", "上線資產 %d：%w"},
		{"footholds: %w", "上線資產列表：%w"},
		{"foothold scan: %w", "上線資產讀取：%w"},
		{"foothold counts: %w", "上線資產統計：%w"},
		{"invalid foothold status %q", "無效的上線資產狀態 %q"},
		{"update foothold %d: %w", "更新上線資產 %d：%w"},
		{"claim due footholds: %w", "領取到期上線資產：%w"},
		{"record beat %d: %w", "記錄心跳 %d：%w"},
		{"insert beat %d: %w", "寫入心跳 %d：%w"},
		{"beats %d: %w", "心跳紀錄 %d：%w"},
		{"prune beats: %w", "清理心跳紀錄：%w"},
		{"single-scope purge requires a foothold id", "單條清除需要 foothold id"},
		{"task-scope purge requires a task id", "任務範圍清除需要 task id"},
		{"company-scope purge requires a company id", "客戶範圍清除需要 company id"},
		{"purge scope must be single|task|company|all, got %q", "清除範圍必須是 single|task|company|all，收到 %q"},
		{"purge candidates: %w", "清除候選：%w"},
		{"record purge %d: %w", "記錄清除 %d：%w"},
		{"mark purged %d: %w", "標記已清除 %d：%w"},
		{"purge ledger: %w", "清除紀錄：%w"},
		// Battle-damage appraisal (tier / ATT&CK mapping).
		{"isolation_flags must be a subset of %s, got %q", "isolation_flags 必須是 %s 的子集，收到 %q"},
		{"tier must be one of T0|T1|T2|T3|T4 (or empty), got %q", "tier 必須是 T0|T1|T2|T3|T4（或留空），收到 %q"},
		{"appraise source must be rules|llm|manual, got %q", "評估來源必須是 rules|llm|manual，收到 %q"},
		{"appraise %d: %w", "評估 %d：%w"},
		{"appraise foothold %d: %w", "評估上線資產 %d：%w"},
		{"appraisal history %d: %w", "評估歷史 %d：%w"},
		{"appraise commit %d: %w", "提交評估 %d：%w"},
		{"tier override %d: %w", "覆寫等級 %d：%w"},
		{"set ttps %d: %w", "設定 ATT&CK 技術 %d：%w"},
		{"appraisal history: %w", "評估歷史：%w"},
		{"foothold summary: %w", "上線資產彙總：%w"},
		{"foothold tactic summary: %w", "上線資產戰術彙總：%w"},
		{"purge_script must reference marker_token %q so cleanup can prove which artefact it removes", "purge_script 必須引用 marker_token %q，讓清理能證明移除的是哪個痕跡"},
		{"register foothold: %w", "登記上線資產：%w"},
		{"foothold register lock: %w", "上線資產登記鎖：%w"},
		{"register foothold commit: %w", "提交上線資產登記：%w"},
		{"ttl must not be negative", "ttl 不可為負數"},
		{"purge_script must reference the existing marker_token %q", "purge_script 必須引用既有的 marker_token %q"},
		{"existing purge_script must reference the new marker_token %q", "既有的 purge_script 必須引用新的 marker_token %q"},
		{"record beat commit %d: %w", "提交心跳 %d：%w"},
	}
	for _, p := range pairs {
		Register(p[0], p[0])
		RegisterZH(p[0], p[1])
	}
}
