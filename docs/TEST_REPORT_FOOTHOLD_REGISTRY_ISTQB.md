# ARTIFEX Foothold Registry — ISTQB SDLC 測試報告

## 1. 範圍與環境

- 對象：`C:\projects\ARTIFEX` commit `977d3e0b` 移植的 Foothold registry（42 檔）。
- 環境：本機 postgres + `127.0.0.1:15432` 代理，獨立資料庫 `artifex_test`；DSN 只在測試命令環境提供，未寫入任何檔案。
- 七階段文件：`TEST_PLAN_FOOTHOLD_REGISTRY_ISTQB.md`、`TEST_CASES_FOOTHOLD_REGISTRY_ISTQB.md`、本報告。
- 起點：`go build ./...`、`go vet ./...`、內容級 gofmt 皆乾淨。

## 2. 監控（階段二）

| TC 組 | 案例數 | 初跑 | 修復後 | 狀態 |
|---|---|---|---|---|
| TC-FH / TC-DB（db 層） | 8 | 2 FAIL | 全 PASS | 完成 |
| TC-API（server API） | 5 | 3 FAIL | 全 PASS | 完成 |
| TC-AG（agent 工具面） | 3 | 0 FAIL（修正測試假設後） | 全 PASS | 完成 |
| TC-EDGE（foothold / guard / locale / db / server） | 20 | 5 FAIL | 全 PASS | 完成 |
| TC-WL（使用者走查） | 2 | 1 FAIL（測試欄位假設錯誤） | 全 PASS | 完成 |
| TC-REG（全量回歸） | 全庫 | 環境失敗見 §7 | 已分類 | 完成 |

缺陷編號 `DEF-FH-01..06`，觀察項 `OBS-FH-01..03`。所有 FAIL 先歸類再修，修後重跑該 TC 與相鄰 TC。

## 3. 分析（階段三）

- 功能點 F1–F17 與程式位置、既有測試、缺口已列於測試案例文件 §2。
- 移植刪減項斷鏈檢查：relay、listener、persona、vulnintel、antihack、patrol、`wrapRefusalGuard` 在 ARTIFEX 無對應實作；本輪確認移植時已移除引用，建置與 vet 無 dangling symbol。
- `foothold_tunnel_stop` 不存在於原提交 `2630221`，屬後續功能；edge 測試初版誤列為必要工具，已修正預期（非缺陷）。
- 根因分析聚焦五個真缺陷：缺 task predicate、忽略 Decode 錯誤、缺存在性檢查、缺參數驗證、缺 flag 正規化。

## 4. 設計（階段四）

- F→TC 雙向追溯矩陣見測試案例文件 §2；edge 場景 `TC-EDGE-01..20` 涵蓋安全語意、DB 一致性、API 驗證與使用者可見性。
- 風險優先順序：跨任務 purge > 資料驗證 > API 狀態語意 > 提示與回傳可讀性。
- 測試資料全部使用 RFC 5737 佔位；全域 settings 與 DB fixture 皆在 `t.Cleanup` 還原/刪除。

## 5. 實現與執行（階段五、六）

新增測試檔：

- `db/footholds_edge_test.go`：跨任務 purge、TTL 過期 beat、併發失敗 beat、任務刪除 detach、schema 幂等、未知 isolation flag。
- `server/footholds_api_edge_test.go`：未知 id revoke、 revoked use、malformed body、list 參數界限、ACK 抹除 fail-closed。
- `server/footholds_walkthrough_test.go`：實際列印 list / detail / use / purge 回傳並檢查下一步指引可讀性。
- `agent/tools_foothold_edge_test.go`：三工具面註冊、nil store fail-closed、prompt 不泄漏內部欄位。
- `foothold/grade_edge_test.go`：規則分級、container 逃逸矩陣、ATT&CK 驗證。
- `guard/guard_autoapprove_edge_test.go`：全域/實例 auto-approve 決策與 nil 回復。
- `locale/foothold_locale_edge_test.go`：foothold 翻譯鍵與格式動詞相容性。

執行門禁：`go build ./...`、`go vet ./...` 乾淨；內容級 gofmt 檢查最終乾淨；以上定向套件在修復後全綠。

## 6. 缺陷與修復

| ID | 嚴重度 | 現象 | 根因 | 修復 | 重測 |
|---|---|---|---|---|---|
| DEF-FH-01 | 高 | task A 的 `scope=single` purge 可執行 task B 的 purge_script | `db.PurgeCandidates` 只過濾 id | 加 `(task_id=$2 OR task_id=0)`，保留 operator `taskID=0` 語意 | PASS |
| DEF-FH-02 | 中 | `/appraise` malformed JSON 回 200 | Decode 錯誤被丟棄 | 回 400；空 body 視為合法 | PASS |
| DEF-FH-03 | 中 | revoke 不存在 id 回 200 | `SetFootholdStatus` 更新 0 列仍回 nil | API 與 agent 工具先 `GetFoothold`，不存在回 404/錯誤 | PASS |
| DEF-FH-04 | 低 | list `offset=-5` 回 200 | 未驗證 offset | 負值回 400 | PASS |
| DEF-FH-05 | 中 | `UpdateFoothold` 可寫入未知 isolation flag 抬高 tier | _update_ 未走 `normalizeFootholdFlags` | 更新前驗證並回錯 | PASS |
| DEF-FH-06 | 低 | purge 缺 target id 回 500 | 驗證錯誤被當成 DB 錯誤 | 入口先檢查並回 400 | PASS |

真回歸 1 項：新增訊息字串未按既有 catalog 機制註冊，導致 `TestTaskTrancheMessageCatalogCoverage` 失敗；已補 en/zh 註冊，重測 PASS。記為 `DEF-FH-07`（流程缺陷，非功能）。

## 7. 全量回歸分類（階段六）

`go test ./... -count=1 -p 2 -parallel 2` 於乾淨 `artifex_test` 執行結果：

- 通過：`agent`、`attack`、`cmd/artifex`、`config`、`foothold`、`guard`、`intercept`、`internal/browsershot`、`llmpool`、`llmrec`、`locale`、`mcphttp`、`notify`、`report`、`selfupdate`、`sidequestion`。
- 失敗包：`db`、`evidence`、`server`、`traffic`。
- 失敗原因分類（全部為既有環境限制，非本輪缺陷）：
  - SQLSTATE 40P01 deadlock：`TestUpsertRootDomain`（單獨重跑 PASS）。
  - SQLSTATE 53300 too many clients：server 的 Notify / Intercept / Task counters / Retention / Integration 系列（代表樣本單獨重跑 PASS）。
  - Windows `Access is denied` 於 blob sync：evidence 與 finding-traffic 系列。
  - 缺 `python3`：`TestExecPython`。
  - Windows 路徑分隔符與 symlink 語意：`TestSkillRelPath`、task-archive 系列。
- 無 foothold 相關或未分類的新失敗。

## 8. 使用者視角走查（WL）

- list 回傳 `footholds` 與 `count`；detail 回傳 `foothold` 物件；use 失敗回傳可讀 `error`（例如「foothold is pending」），皆已固化為斷言。
- purge 回傳 `total/purged/skipped/failed` 與逐列 `report`；skipped 列明確說明「no persistence recorded; nothing to remove」。
- `OBS-FH-01`：真啟用開關時 framework 會從 DB 載入既有 LLM profile 並啟動 worker，測試需隔離乾淨庫以避免非預期背景活動（已用重置库缓解）；`OBS-FH-02`：operator purge API 回傳含 `marker_token`/`purge_script`，屬操作者視圖設計，不改；`OBS-FH-03`：TTL 到期目前靠下一次 beat 判定，無獨立 TTL sweeper，行為已由測試固化。

## 9. 收尾（階段七）

- 安全審計：真 `git add` 後對 staged diff 掃私鑰 / 憑據 / 真實目標 / 內網位置 / findings 內容；詞表以來源檔案引用，不在報告逐字列出；RFC 5737 佔位作陽性對照。
- 準出：七階段文件齊備、F→TC 追溯完整、所有缺陷修復重測通過、全量失敗已分類為既有環境限制、審計無真命中。
- 提交：以 `Henry Chau <hinwaizau@gmail.com>` 在本機提交，不 push。
