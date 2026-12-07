# ARTIFEX Foothold Registry — ISTQB SDLC 測試計劃

## 1. 目的與範圍

本計劃針對 `C:\projects\ARTIFEX` commit `977d3e0b` 移植的 Foothold registry 核心能力，完整執行 ISTQB SDLC 七階段（計劃、監控、分析、設計、實現、執行、收尾），產出可追溯的計劃、案例、缺陷與報告。

測試範圍：

- 據點註冊、T0–T4 規則分級、ATT&CK v19.2 映射與舊 ID 改寫、purge 腳本登錄與執行。
- 自動化開關（full-auto red team）與確認詞 ACK 閘門、task/company scope 守衛。
- 心跳探測、衰減、TTL 清道夫、併發註冊、任務刪除級聯。
- db / foothold / attack / agent / guard / locale / server 分層與 REST API。
- 使用者視角（WL）走查工具與 API 回傳文案、下一步指引。
- 全量回歸，區分新缺陷、真回歸與既有環境失敗。

不在範圍：Web UI（本輪移植未含）、testlab Docker 場景、既有 python3 缺失與 Windows 檔案權限環境失敗的修復。

## 2. ISTQB 七階段與交付物

| 階段 | 活動 | 交付物 | 狀態 |
|---|---|---|---|
| 計劃 | 訂定範圍、風險、進入/退出準則、環境、監控方式 | 本文件 | 進行中 |
| 監控 | 逐 TC 記錄狀態、工時、實際結果與缺陷編號 | 本文件 §7 + 測試報告 §2 | 待執行 |
| 分析 | 需求功能點拆解、移植刪減項斷鏈檢查、缺陷根因分析 | 測試案例文件 §2 + 測試報告 §3 | 待執行 |
| 設計 | F→TC 追溯矩陣、edge 場景、前置條件與預期結果 | 測試案例文件 | 待執行 |
| 實現 | 撰寫 Go 測試（單元/DB/API/edge/WL） | 新增 `*_edge_test.go`、`*_walkthrough_test.go` | 待執行 |
| 執行 | 跑建置/靜態/定向/全量測試，WL 走查，邊測邊修 | 測試報告 §4–§5 | 待執行 |
| 收尾 | 準出評估、安全審計、報告歸檔、本機提交 | 測試報告 §6–§8 | 待執行 |

## 3. 測試環境

- Repo：`C:\projects\ARTIFEX`，HEAD `977d3e0b`，工作區起點乾淨。
- DB：本機 postgres 容器 + `127.0.0.1:15432` 代理，獨立資料庫 `artifex_test`；DSN 僅在測試命令以環境變數 `ARTIFEX_PG_DSN` 提供，不寫入檔案、報告或提交。
- 工具鏈：Go `build` / `vet` / `test`、內容級 gofmt（CRLF→LF 後比對）。
- 基線：`go build ./...`、`go vet ./...` 乾淨；42 個異動檔案內容級 gofmt 乾淨。
- 隔離：不碰 `xbootes`、`xbootes_test`、`xbootes_edge` 或任何生產庫；全域 settings 寫入必須 `t.Cleanup` 還原。

## 4. 進入準則

1. `artifex_test` 建立且 DSN 可連通（已驗證：`go test ./db` 定向案例通過）。
2. 全樹 build/vet 乾淨。
3. 基準測試結果已記錄，已知環境失敗已分類。

## 5. 退出準則

1. 七階段文件齊備，F→TC 追溯完整，無未覆蓋功能點。
2. 所有 TC 執行完畢，無 `FAIL` 遺留（SKIP 須有明確原因與替代驗證）。
3. 缺陷 `DEF-FH-xx` 全部修復並重測通過；觀察項 `OBS-FH-xx` 有處置結論。
4. 全量 `go test ./...` 完成，失敗仅属既有环境失败且已逐条归类。
5. 安全審計 0 真命中、陽性對照有效、報告文件複審乾淨。
6. 本機提交完成，author/committer 為 `Henry Chau <hinwaizau@gmail.com>`，無 push。

## 6. 風險與緩解

| 風險 | 影響 | 緩解 |
|---|---|---|
| schema DDL 與資料事務死鎖 | DB 測試假失敗 | 使用獨立庫；必要時重跑並記錄 |
| 全域 settings 污染後續案例 | 交叉污染 | fixture 清理注册早於任何 `t.Fatal`；Cleanup 還原舊值 |
| 移植刪減項殘留斷鏈 | 功能不可用 | 分析階段逐項檢查 relay/listener/persona/vulnintel/antihack/patrol/refusal-guard 無引用 |
| 提示文案不完整 | 使用者誤解 | WL 走查實際輸出並固化為斷言 |
| 既有環境失敗誤判為回歸 | 浪費修復成本 | 全量結果三分類，只修 foothold 相關與真回歸 |
| 敏感資料入庫 | 安全問題 | 真 `git add` 後審計 staged diff；RFC 5737 佔位；報告用引用式表述 |

## 7. 監控方式

- 每個 TC 記錄：`狀態`（PASS / FAIL / SKIP / BLOCK）、`執行時間`、`實際結果`、`缺陷編號`。
- 缺陷編號 `DEF-FH-01..`，觀察項 `OBS-FH-01..`；缺陷需記錄重現步驟、根因與修復檔案。
- 監控節奏：每完成一個分層套件更新一次狀態；出現 FAIL 先歸類再修復，修復後必須重跑該 TC 與相鄰 TC。
- 進度與偏離寫入測試報告 §2，不以口頭結論代替證據。

## 8. 追溯結構

功能點 `F1..Fn` 定義於測試案例文件 §2；每個 F 至少對應一個 TC。edge 案例以 `TC-EDGE-*` 編號，WL 走查以 `TC-WL-*` 編號。缺陷須回指 TC，TC 須回指 F，形成雙向追溯。

## 9. 缺陷與修復邊界

- 只修 foothold 相關缺陷與真回歸；python3 缺失、Windows 檔案權限語意、既有 DSN 缺失造成的失敗只記錄不修。
- 修復前用 `code-explorer` 評估 blast radius，確認不波及其他分層。
- 修復後執行單體、分層與全量三級驗證。

## 10. 收尾邊界

- 真 `git add` 後才審計 staged diff；詞表僅以來源檔案引用，不在報告中逐字列出。
- 以 `198.51.100.x` 作陽性對照證明審計管線有效。
- 完成後僅本機 commit，不執行任何 `git push`；提交前核對 author、committer、status 與 remote。
