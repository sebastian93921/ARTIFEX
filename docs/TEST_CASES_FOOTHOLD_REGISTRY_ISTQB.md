# ARTIFEX Foothold Registry — ISTQB 測試案例與追溯矩陣

## 1. 編號與慣例

- 功能點 `F1..F17`：見 §2，來自 `977d3e0b` 實際實作。
- 一般案例 `TC-FH-01..`、`TC-DB-..`、`TC-API-..`、`TC-AG-..`：基本功能與分層案例。
- Edge 案例 `TC-EDGE-01..`：風險導向邊界（安全語意優先、其次使用者可見性）。
- 走查案例 `TC-WL-..`：使用者視角實際輸出檢查。
- 回歸案例 `TC-REG-..`：確認既有功能未被新功能影響。
- 缺陷 `DEF-FH-..`，觀察項 `OBS-FH-..`。所有測試資料使用 RFC 5737 的 `198.51.100.x` 或中性網域。

## 2. 功能點 → 測試案例追溯矩陣

| F | 功能點 | 實作位置 | 既有覆蓋 | 本輪案例 |
|---|---|---|---|---|
| F1 | 註冊（驗證、預設、scope 綁定、每任务上限、去重、寫入） | `db/footholds.go:373-518`；`agent/tools_foothold.go:139-261` | DB lifecycle | TC-FH-01, TC-EDGE-01, TC-EDGE-02, TC-AG-01 |
| F2 | T0–T4 規則分級、red/blue 分數、stage | `foothold/grade.go:117-320`；`foothold/apply.go:56-73` | grade_test | TC-FH-02, TC-EDGE-05, TC-EDGE-06 |
| F3 | ATT&CK 映射、舊 ID 改寫 | `foothold/grade.go:348-482`；`foothold/ttps.go:16-119`；`attack/lookup.go:139-165` | 部分 | TC-FH-03, TC-EDGE-07, TC-WL-03 |
| F4 | purge marker 契約與 ledger | `foothold/purge.go:64-141`；`db/footholds.go:830-921` | purge_test / DB | TC-FH-04, TC-EDGE-04, TC-EDGE-10, TC-WL-04 |
| F5 | 全自動開關 + 確認詞 ACK + task override | `server/manager.go:610-626`；`server/server.go:3578-3609`；`server/footholds.go:55-92` | settings 測試 | TC-API-01, TC-EDGE-09, TC-EDGE-12 |
| F6 | scope 守衛（註冊與 reuse） | `db/footholds.go:325-367,448-461`；`agent/tools_foothold.go:344-352`；`server/footholds_api.go:204-214` | 僅 DB 註冊 | TC-EDGE-02, TC-EDGE-03, TC-AG-02 |
| F7 | 心跳/衰減、狀態機、beat retention、重評級 | `db/footholds.go:700-826`；`foothold/sweeper.go:49-124` | 純函數 | TC-DB-01, TC-EDGE-07, TC-EDGE-08 |
| F8 | TTL 鉗制、到期判失敗 | `db/footholds.go:441-446,756-766`；`db/schema.sql:1549-1550` | 僅純布林 | TC-EDGE-06, TC-DB-02 |
| F9 | 併發（SKIP LOCKED、semaphore、appraisal 去重、cache lock） | `db/footholds.go:706-716`；`foothold/sweeper.go:93-122`；`server/foothold_appraise.go:107-111` | 無 | TC-EDGE-08, TC-EDGE-11, TC-REG-04 |
| F10 | 任務刪除/terminate 清理（實際為 DETACH + hook autopurge） | `db/schema.sql:1461`；`server/footholds.go:185-220` | 無 | TC-EDGE-13, TC-WL-05 |
| F11 | schema 幂等（启动套用、IF NOT EXISTS、DO 守衛） | `db/db.go:20-23,46-57`；`db/schema.sql:1459-1609` | 隱含 | TC-DB-03 |
| F12 | REST API 16 端點與驗證 | `server/server.go:830-844`；`server/footholds_api.go:35-429` | 部分 | TC-API-01..08, TC-EDGE-10, TC-EDGE-14 |
| F13 | 工具面（planner/worker/main）+ tunnel | `agent/tools_foothold.go:129-137`；`agent/tools.go:2093`；`agent/tools_insert.go:662,686` | 無 | TC-AG-01, TC-AG-02, TC-EDGE-17 |
| F14 | 提示 block（20 列上限、空狀態指引） | `agent/foothold_prompt.go:28-107`；`planner.go/worker.go/mainagent.go` 注入 | 有 | TC-AG-03, TC-EDGE-15 |
| F15 | locale en/zh（DB 模板 + 工具/提示） | `locale/db_footholds.go`；`locale/zh_footholds.go` | 無 foothold zh | TC-EDGE-15, TC-REG-03 |
| F16 | guard auto-approve 白名單與 ask-only | `server/footholds.go:42-53,94-106`；`guard/guard.go:36-104` | 無 | TC-EDGE-11, TC-AG-04 |
| F17 | LLM appraisal narrative、降級、tier 不被模型改寫 | `server/foothold_appraise.go:100-404` | 有 | TC-EDGE-09, TC-WL-03 |

## 3. 基本功能案例

| ID | 前置條件 | 步驟 | 預期結果 |
|---|---|---|---|
| TC-FH-01 | 空 DB、scope 含 `198.51.100.7` | 呼叫 `RegisterFoothold` 合法資料 | 寫入成功、status=pending、ttl_at 被鉗制、tier 由規則產生 |
| TC-FH-02 | 既有 foothold | 呼叫 `ApplyRulesGrade` | T0–T4、red/blue、stage 與規則表一致 |
| TC-FH-03 | 含舊 ATT&CK ID 的 TTP 輸入 | `TTPsFromIDs` + `ApplyRulesGrade` | 舊 ID 改寫為現行 ID 並落庫 |
| TC-FH-04 | persist_kind≠none 且 purge_script 含 marker | `Purger.Purge` | ledger 寫 purged、狀態 purged、重跑冪等 |
| TC-DB-01 | due foothold | `ClaimDueFootholds` | `FOR UPDATE SKIP LOCKED` 取到且不重複 |
| TC-DB-02 | ttl_at 已過期 | `RecordFootholdBeat(ok=true)` | 狀態 lost、blue_score 上升、重評級 |
| TC-DB-03 | 已初始化 DB | 再次 `db.Open` 同一庫 | schema 套用幂等、無 DDL 錯誤、seed gate 不重複 |
| TC-API-01 | settings 乾淨 | 無確認詞啟用 / 帶確認詞啟用 / 清除 ACK | 400 / 200+ack / 失敗關閉 |
| TC-API-02 | foothold 存在 | `GET /api/footholds` 帶 filter | 200、count 與 filter 一致 |
| TC-API-03 | foothold 存在 | `GET /api/footholds/{id}` | 200、含 foothold/beats/purges；不存在 404 |
| TC-API-04 | foothold 存在 | `POST /{id}/probe` | 200、回傳 ok/latency/detail、Brief cache 失效 |
| TC-API-05 | foothold 存在 | `POST /{id}/revoke` | 200、狀態 revoked |
| TC-API-06 | task_id 合法 | `POST /{id}/use` | 200 回 proxy 或 400/403 依 scope |
| TC-API-07 | foothold 存在 | `POST /{id}/appraise` | 200、tier 不被模型改寫 |
| TC-API-08 | foothold 存在 | `PUT /{id}/tier`、`PUT /{id}/ttps` | 200、重評級、未知 ID 400 併 candidates |
| TC-AG-01 | ToolSet 注入 store | 呼叫 `foothold_register/list/use/purge` | 工具可見且回傳 JSON 鍵完整 |
| TC-AG-02 | store=nil 或 automation off | 呼叫註冊工具 | 明確拒絕文案，不寫 DB |
| TC-AG-03 | 有/無 foothold | `FootholdBlock` | 有表頭與列、無空狀態指引、不泄漏 auth_ref/purge_script |
| TC-AG-04 | guard 注入 AutoApprove | ask foothold_register | 白名單放行；deny 仍阻擋 |

## 4. Edge 場景

| ID | 場景 | 預期（依現行碼） | 懷疑缺陷 |
|---|---|---|---|
| TC-EDGE-01 | 空 DB 首次註冊 | 成功且全部預設值合法 | — |
| TC-EDGE-02 | 重複註冊同 host/task | 命中去重、不新增列 | — |
| TC-EDGE-03 | scope 外註冊 / reuse 且 asset_id=0 | 拒絕；asset_id=0 不可驗證時也應拒絕 | 后者目前跳過守衛 → DEF 候選 |
| TC-EDGE-04 | purge_script 缺 marker、marker 只有 1 字元 | 拒絕或 token boundary 校驗 | 目前 `Contains` 單字元可通過 → DEF 候選 |
| TC-EDGE-05 | grader 邊界（root/container/flag 組合） | 分數與 tier 精確符合規則表 | — |
| TC-EDGE-06 | 模型敘事宣稱 root 但無規則證據 / TTL 過期 beat | tier 不被敘事改寫；TTL 過期轉 lost | TTL 無獨立 sweeper → OBS 候選 |
| TC-EDGE-07 | 未知 TTP + 舊 ID 同時出現 | 未知回 `unknown`，舊 ID 靜默改寫為現行 ID | 改寫無 warning → WL 觀察 |
| TC-EDGE-08 | 3 次失敗 beat 與手動 probe 併發 | fail_streak 恰 3 → dormant | Get-then-Update 非原子 → DEF 候選 |
| TC-EDGE-09 | global OFF + task ON + ACK；ACK 被清除但 boolean 仍 true | 前者 effective=true；後者 fail closed | — |
| TC-EDGE-10 | malformed body 各端點 | 400 | `/appraise` 忽略 Decode 錯誤 → DEF 候選 |
| TC-EDGE-11 | 併發 appraisal；auto-approve 白名單與 seed regex 比對 | 回傳已評級列或明確 202；白名單與 regex 一致 | 併發回 stale 列、appraise 白名單為死項 → DEF/OBS 候選 |
| TC-EDGE-12 | 確認詞大小寫、purge all word | 大小寫敏感且符合常數 | — |
| TC-EDGE-13 | 任務刪除後 foothold 仍活著 | terminate hook 正確 purge；若無 hook 則記錄 orphan | FK 為 SET NULL → OBS 候選 |
| TC-EDGE-14 | list limit>500、negative offset | 400 或標準化 | 目前靜默钳制/負值通過 → DEF 候選 |
| TC-EDGE-15 | zh locale 提示與規則 | 輸出完整翻譯、規則 1–7 一致 | key drift 導致整句回退英文 → DEF 候選 |
| TC-EDGE-16 | `UpdateFoothold` 寫入未知 privilege/isolation/flags | 驗證或忽略未知值 | 目前可注入並抬高 tier → DEF 候選 |
| TC-EDGE-17 | `foothold_use` 提示與實際 egress | 提示與實際代理行為一致 | `withFootholdProxy` 無呼叫點 → OBS 候選 |
| TC-EDGE-18 | 跨任务 `scope=single` purge | 不得執行其他任务的 purge_script | 目前無 task predicate → 最高風險 DEF 候選 |
| TC-EDGE-19 | revoke 不存在 id | 404 | 目前回 200 revoked → DEF 候選 |
| TC-EDGE-20 | API use 對 revoked/purged | 400/403 | 目前無狀態閘門 → DEF 候選 |

## 5. 使用者視角走查（WL）

| ID | 動作 | 檢查點 |
|---|---|---|
| TC-WL-01 | 註冊 → 列表 → 使用 → purge 串聯 | 每步 JSON 的 `hint`、`status`、`tier`、`scope`、`purged` 可讀且下一步明確 |
| TC-WL-02 | 開關關閉、scope 外、pending 狀態下試用 | 拒絕文案指出原因與如何解除，不出現内部術語或空白 |
| TC-WL-03 | appraise 後查看 `next_stage`、`ttp_warning` | 模型建議與規則結果一致，降級有說明 |
| TC-WL-04 | purge 部分失敗 | `report` 列出失敗項與重試方式 |
| TC-WL-05 | 任務結束後列表 | 不留仍 active 的孤兒據點 |

走查方式：先在臨時測試打印真實輸出，閱讀後把可讀性與下一步斷言固化到 `footholds_walkthrough_test.go`；臨時測試完成後刪除。

## 6. 回歸案例

| ID | 範圍 | 預期 |
|---|---|---|
| TC-REG-01 | `go build ./...`、`go vet ./...`、內容級 gofmt | 全綠 |
| TC-REG-02 | `agent`/`attack`/`foothold`/`locale`/`guard`/`intercept` 全量 | 全綠 |
| TC-REG-03 | DB locale 模板覆蓋、catalog en/zh 完整性 | 全綠 |
| TC-REG-04 | `go test ./... -count=1` 全量 | 失敗仅属既有環境失敗（缺 python3、Windows 檔案權限、缺 DSN 已補），無新回歸 |
| TC-REG-05 | 其他既有 API（tasks/findings/settings/notifications）定向 | 與基線一致 |

## 7. 資料與清理約定

- 所有 DB fixture 使用 RFC 5737 佔位；清理 `t.Cleanup` 必須在可能 `t.Fatalf` 的步驟之前註冊。
- 全域 settings 寫入保存舊值並於 Cleanup 還原，避免污染後續案例。
- 測試庫 `artifex_test` 與生產/共享庫完全隔離；DSN 只存在於命令環境，不落檔。
