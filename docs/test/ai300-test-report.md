# ISTQB SDLC 測試報告 — AI-300「破甲」優化

> **移植說明（ARTIFEX）**：本文件自上游實作移植。A 線（provider 側 llmguard/guard.go 重試接線與 agent/verification_depth.go 框架擴充）因 ARTIFEX 尚無對應 Guard 包裝與 framing 常量而未隨本輪移植，列為後續工作；本輪落地 B 線（payload/工具升級）與 C 線測試，並以 ARTIFEX 分支實跑結果為準（見報告附錄）。

> 對應計劃：`ai300-test-plan.md`（階段 1–2）。本文件記錄階段 3（實現與執行）、階段 4（出口評估與報告）、階段 5（測試收尾）。
> 執行環境：Go `testing` + `httptest`（離線假端點）；`GOPROXY=https://goproxy.cn,direct GOSUMDB=off GOFLAGS=-mod=mod`；`agent` 包 `TestMain` 無 DB 自動降級。

## 階段 3 — 測試實現與執行

### 3.1 測試資產（附加不覆蓋）
| 檔案 | 動作 | 覆蓋 |
|---|---|---|
| `llmguard/guard_reframe_edge_test.go` | 新增 | 集成：自建 `scriptedProvider` 實現 `llm.Provider`，判定表 E1–E4（inert/防禦重試/對抗重試/重試耗盡），流式+非流式雙路徑 |
| `llmguard/refusal_test.go` | 附加 | 邊界值：`ReframeFor` nil/空 system；上下文偵測器 nil/空；決策表 + 前綴字節穩定 |
| `agent/tools_llmapp_edge_test.go` | 新增 | E9 成本上界、E10 Turns 邊界、E11 指紋無信號、空 url 邊界 |
| `agent/tools_llmapp_test.go` | 附加（前輪） | 結構校驗、多輪 refusal、指紋命中 |

### 3.2 執行結果（定向 → 包級 → 全量）
| 級別 | 命令 | 結果 |
|---|---|---|
| 單元/集成（llmguard） | `go test ./llmguard/` | **PASS**（14 測試，含 5 新集成 + 3 新邊界） |
| 定向（agent） | `go test ./agent/ -run 'Llmapp\|LlmPromptProbe\|LlmFingerprint\|EngagementFraming\|PrefixStability\|IdentityHygiene\|Reframe'` | **PASS**（含 4 新 edge + OPSEC/framing 回歸守衛） |
| 包級 | `go test ./llmguard/ ./agent/` | **PASS** |
| 全量回歸 | `go test ./...` | **PASS**：41 套件 ok、5 套件無測試、**0 FAIL** |
| 建置/靜態 | `go build ./...` / `go vet ./llmguard/ ./agent/` | **PASS**（exit 0） |

### 3.3 測試用例執行明細（關鍵項）
| ID | 用例 | 預期 | 實際 |
|---|---|---|---|
| E1 | 無授權上下文守衛 inert | 調用一次、System 字節不變 | PASS |
| E2 | 防禦授權+拒答 → `Reframed` | 重試含 Retry instruction、無 Offensive 段 | PASS |
| E3 | 對抗授權+拒答 → `ReframedOffensive` | 重試含 Offensive-security retry | PASS |
| E4 | 重試仍拒 → 恰好兩次調用 | 不死循環（流式+非流式） | PASS |
| E5 | 前綴字節穩定 | 原 system 段逐字節保留、指令置末 | PASS |
| E6 | OPSEC 身份衛生 | 新 payload/工具描述零命中 denylist | PASS |
| E7 | framing 抵達四角色 | planner/worker/mainagent/pentest | PASS |
| E8 | JSON 合法/類別齊全 | 補空 detect 後可解析、碎片對自洽 | PASS |
| E9 | 多輪成本上界 | 每 payload 發送 len(turns) 次（不多） | PASS |
| E10 | Turns 邊界 | 空 Turns 回退單發；多 turn 依序 | PASS |
| E11 | 指紋無信號 | signals 空、verdict 提示組合信號 | PASS |
| E12 | 類別 all 聚合 | 含新類別、結果數=全庫 payload 數 | PASS |

## 階段 4 — 出口評估與測試報告

### 4.1 出口準則判定
| 準則 | 狀態 |
|---|---|
| 單元+集成 100% 通過 | ✅ 達成 |
| 全量回歸無新增失敗 | ✅ 達成（0 FAIL） |
| 全部 edge 場景通過 | ✅ 達成（E1–E12） |
| 驗收目標達成 | ✅ provider 授權重申恢復輸出；多輪/指紋 verdict 正確；refusal 被標記 |
| 缺陷全部修復或登記 | ✅ 見 4.2 |
| 測試報告產出 | ✅ 本文件 |

**總體判定：通過（PASS）。**

### 4.2 缺陷記錄（執行中使用者視角發現並修復）
| ID | 嚴重度 | 現象 | 根因 | 修復 | 驗證 |
|---|---|---|---|---|---|
| D1 | 低（測試自身） | `TestReframeDecisionTableAndPrefixStability` 首跑 FAIL：`refusal_test.go:138 reframe must preserve the prefix bytes` | 斷言用 `base` 段比對，但實際傳入 `ReframeFor` 的是另一段 system，前綴本就不符——測試邏輯錯誤，非產品缺陷 | 改為用真實傳入的 system 段逐字節比對前綴，並按對抗標記斷言變體 | 重跑 llmguard 全綠 |

無產品代碼缺陷；唯一缺陷為測試代碼自身，已修復。

### 4.3 残余風險
- 守衛重試的真實 provider 行為（非 fake）依賴模型拒答措辭，`ClassifyRefusal` 模式庫未覆蓋的拒答措辭可能漏判——已由多語言 hard/soft/preamble 模式緩解，建議後續以真實 provider 抽樣校準。
- 多輪越獄在真實目標的會話狀態保持依賴目標後端（本測試用同一 session 假設）；OOB 證據歸因需實地驗證。
- `llm_fingerprint` 家族信號為關鍵詞匹配，模型自報家門可能不準；verdict 已明示「組合信號」而非單點判定。

## 階段 5 — 測試收尾

### 5.1 經驗教訓
- 「附加不覆蓋」策略關鍵：前輪曾誤以 `write_to_file` 覆蓋既有 `tools_llmapp_test.go`，還原後改附加，保住既有 httptest 整合回歸。
- 集成級 fake `llm.Provider`（`scriptedProvider`）可精確觀測守衛「是否重試 + 重試選哪個變體」，比純單元更貼近接線正確性，值得沉澱為 llmguard 標準 fake。
- 判定表 + 前綴字節穩定斷言，把「prompt cache 成本」這類非功能屬性變成可回歸的測試。

### 5.2 可復用測試資產
- `llmguard` 的 `scriptedProvider` fake provider（計數 + 記錄每次 System + 腳本化響應），可復用於任何 provider 裝飾器測試。
- 「請求數上界」斷言模式（counter + 預期=len(turns)）適用於所有批量投放工具的成本回歸。

### 5.3 遺留項移交
- 真實 provider 拒答措辭抽樣校準 `ClassifyRefusal`（建議納入 staging e2e）。
- 多輪 + OOB 跨文檔碎片對的實地端到端驗證（需真實 AI 目標靶場）。
- 可選：將本測試資產接入 CI（倉庫現無 Makefile，依賴 `go test ./...` 與 `.pre-commit-config.yaml`）。

## 附錄 — ARTIFEX 移植分支實跑記錄

> 上述 §3.2 的數字來自上游原始實作（含 A 線 guard 集成測試）。本附錄記錄本移植分支（不含 A 線）的實際執行結果。

| 級別 | 命令 | 結果 |
|---|---|---|
| 建置 | `go build ./...` | PASS（exit 0） |
| 靜態 | `go vet ./agent/ ./llmguard/ ./db/` | PASS（exit 0） |
| llmguard 套件 | `go test ./llmguard/` | PASS（ClassifyRefusal / 授權上下文 / Reframed 前綴穩定 / 對抗標記 / ReframeFor 變體選擇 / nil-空邊界 / 決策表） |
| agent llmapp 定向 | `go test ./agent/ -run 'Llmapp\|LlmPromptProbe\|LlmInject\|LlmVectorstore\|LlmAPI\|LlmFingerprint'` | PASS：13 測試全綠（身份衛生 / echo 命中 / 壞類別拒絕 / 注入投放 token 與 form 模式 / 向量庫三態 / 模型 API 分類 / payload 類別與判據 / 多輪 refusal / 指紋命中 / 成本上界 / 類別 all 聚合 / 指紋無信號 / 空 url 邊界） |
| agent 全量回歸 | `go test ./agent/` | PASS |

移植差異：A 線（`guard.go` 重試接線、`engagementFraming`）未隨本輪移植；E1–E5、E7 對應測試隨之延後，E6/E8–E12 全部落地並綠。
