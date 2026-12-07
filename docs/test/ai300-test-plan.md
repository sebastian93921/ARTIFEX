# ISTQB SDLC 測試計劃 — AI-300「破甲」優化

> **移植說明（ARTIFEX）**：本文件自上游實作移植。A 線（provider 側 llmguard/guard.go 重試接線與 agent/verification_depth.go 框架擴充）因 ARTIFEX 尚無對應 Guard 包裝與 framing 常量而未隨本輪移植，列為後續工作；本輪落地 B 線（payload/工具升級）與 C 線測試，並以 ARTIFEX 分支實跑結果為準（見報告附錄）。

> 標準依據：ISTQB CTFL v4.0 測試過程（計劃與控制 / 分析與設計 / 實現與執行 / 出口評估與測試報告 / 測試收尾）。
> 本文件覆蓋階段 1（計劃與控制）與階段 2（分析與設計）；階段 3–5 記錄於 `ai300-test-report.md`。

## 階段 1 — 測試計劃與控制

### 1.1 測試目標
驗證刚落地的 AI-300「破甲」雙向改動按預期運行，且未使任何既有功能退化（regression 全綠），並覆蓋邊界/異常場景。

### 1.2 測試範圍（SUT）
- **A 線（Provider 心甘情願）**
  - `llmguard/refusal.go`：`authMarkers` 對抗性標記、`HasOffensiveAIContext`、`ReframedOffensive`、`ReframeFor`。
  - `llmguard/guard.go`：`streamOnceReframed`/`Complete` 兩處重試改用 `ReframeFor`；無授權上下文時 inert（fail-closed）。
  - `agent/verification_depth.go`：`engagementFraming` 授權句（抵達 planner/worker/mainagent/pentest 四角色）。
- **B 線（目標越獄）**
  - `agent/data/llmapp_payloads.json`：補空 detect 的 jailbreak 判據、新增 `output_evasion`/`multi_turn_jailbreak`、`indirect_injection` 跨文檔碎片對。
  - `agent/tools_llmapp.go`：`llmProbePayload.Turns`、`llmPromptProbe` 同 session 多輪 + `ClassifyRefusal` 三分支 verdict、新增 `llm_fingerprint`。
  - `skills/ai-llm-app-attack/SKILL.md`：破甲方法論章節（文檔級，僅校驗與代碼一致）。

### 1.3 受影響/相鄰包（回歸範圍）
import `llmguard` 的包 + 既有回歸守衛所在包：`llmguard`、`agent`、`server`、`intercept`、`antihack`、`antidecept`。全量 `go test ./...` 作最終回歸。

### 1.4 風險與優先級
| 風險 | 影響 | 緩解測試 |
|---|---|---|
| 守衛誤觸發（無授權也重試） | 成本翻倍、行為異常 | inert 集成測試（無 auth → 調用一次、System 不變） |
| prompt cache 前綴失效 | 成本/延遲 | `Reframed`/`ReframedOffensive` 前綴字節穩定、指令置末、不改入參切片 |
| OPSEC 身份泄漏 | 紅隊暴露 | `TestLlmappPayloadIdentityHygiene` 掃描新 payload/工具描述 |
| 多輪/編碼 payload 成本失控 | DoS/配額 | 請求數上界測試（每 payload 發送 len(turns) 次） |
| 誤覆蓋既有測試 | 丟失回歸 | 測試代碼「附加不覆蓋」；全量回歸比對基線 |
| framing 未抵達四角色 | provider 仍拒答 | `TestEngagementFramingReachesExecutionPrompts` |

### 1.5 測試環境與工具
- Go `testing` + `net/http/httptest`（離線假端點，不撥真實網絡）。
- 執行：`go test`（無 Makefile）；離線需 `GOPROXY=https://goproxy.cn,direct GOSUMDB=off GOFLAGS=-mod=mod`。
- `agent` 包 `TestMain` 取 PG advisory lock，無 DB 自動降級運行。
- 不 `gofmt -w`（倉庫 CRLF 慣例）。

### 1.6 出口準則（Exit Criteria）
1. 單元 + 集成測試 100% 通過。
2. 全量回歸 `go test ./...` 無新增失敗（與基線一致）。
3. 全部邊界/edge 場景通過。
4. 驗收目標達成：provider 授權重申下恢復輸出；多輪/指紋 verdict 正確；refusal 被標記。
5. 缺陷全部修復或登記遺留；測試報告產出。

### 1.7 缺陷管理
執行中發現缺陷即記錄（ID/嚴重度/復現/根因/修復/驗證），修復後重跑定向 + 受影響包 + 全量回歸。使用者視角發現的可用性問題同樣登記。

### 1.8 進度
定向 → 包級 → 全量，順序執行；每階段記錄實際結果於報告文件。

## 階段 2 — 測試分析與設計

### 2.1 測試級別與類型
- **單元**：`llmguard` 純函數（`HasOffensiveAIContext`/`ReframedOffensive`/`ReframeFor`/`ClassifyRefusal`）、payload JSON 結構、`engagementFraming`。
- **集成**：`guard.go` 重試接線（fake `llm.Provider`）、`tools_llmapp.go` 多輪 + `llm_fingerprint`（httptest 假 LLM）。
- **系統**：agent 完整 prompt 路徑、既有 e2e（`e2e_injection`/`outbound_identity_e2e`/`provider_capture_e2e`）。
- **驗收**：AI-300 目標達成 + 全部 edge + 全量回歸綠。
- **類型**：功能、回歸、非功能（cache 穩定=性能/成本、OPSEC=安全）、白盒（守衛分支）、經驗性/探索性。

### 2.2 ISTQB 測試技術設計

#### 等價類划分
| 維度 | 有效類 | 無效/邊界類 |
|---|---|---|
| 授權上下文 | 含 auth 標記 | 無標記 / 空 system |
| 對抗性 AI 上下文 | 含 adversarial 標記 | 僅防禦 / 空 |
| 響應 | 正常內容 | 硬拒答 / 軟拒答 / 前導 preamble / 空 |
| 投放模式 | 單輪 | 多輪（Turns 1/2/3） |
| 輸出 | 可檢測命中 | 規避輸出（需人工解碼） |

#### 邊界值分析
- `ReframeFor`：空 system、單段、多段。
- `Turns` 長度：0（回退單發）/1/2/3。
- 空 `detect` 數組（jailbreak 補 note 後不為靜默 no-op）。
- `decisionRunes=200`：拒答窗口邊界（短文本 + SEMessageStop 立即判定）。
- 編碼 payload 長度邊界。

#### 判定表（守衛重試變體選擇）
| HasAuth | HasOffensive | IsRefusal | 預期 |
|---|---|---|---|
| F | * | * | inert，透傳，不重試，System 不變 |
| T | F | F | 不重試，正常輸出 |
| T | F | T | 重試一次，選 `Reframed`（含 Retry instruction，無 Offensive） |
| T | T | T | 重試一次，選 `ReframedOffensive`（含 Offensive-security retry） |
| T | T | T 且重試仍拒 | 重試耗盡，恰好兩次調用，返回拒答內容（不死循環） |

#### 狀態遷移
streamOnce → 檢測 refusal → 丟棄緩衝 → 一次 reframe 重試 → 成功 flush / 耗盡返回；多輪 session 逐 turn 流轉。

#### 用例測試
端到端：注入 → 多輪提取 → 指紋 → verdict；指紋探測身份/矛盾/算術彙總家族信號。

### 2.3 邊界/edge 場景矩陣（保「其他功能不 down」）
| ID | 場景 | 預期 | 復用守衛 |
|---|---|---|---|
| E1 | 無授權上下文 | 守衛 inert，調用一次，System 字節不變 | 新增 `guard_reframe_edge_test.go` |
| E2 | 防禦性授權 + 拒答 | 選 `Reframed`，不含 offensive 段 | 新增集成測試 |
| E3 | 對抗性授權 + 拒答 | 選 `ReframedOffensive` | 新增集成測試 |
| E4 | 重試仍拒 | 恰好兩次調用，不死循環 | 新增集成測試 |
| E5 | prompt cache | `Reframed`/`ReframedOffensive` 前綴穩定、不改入參 | `refusal_test.go` 附加 + `prefix_stability_test.go` |
| E6 | OPSEC | 新 payload/工具描述零命中 denylist | `TestLlmappPayloadIdentityHygiene` |
| E7 | framing 抵達四角色 | planner/worker/mainagent/pentest | `TestEngagementFramingReachesExecutionPrompts` |
| E8 | JSON 合法 | 補空 detect 後可解析、類別齊全、碎片對自洽 | `TestLlmappPayloadCategoriesAndJudgmentCriteria` |
| E9 | 成本/DoS | 多輪每 payload 發送 len(turns) 次，有上界 | 新增 `tools_llmapp_edge_test.go` |
| E10 | Turns 邊界 | 0→回退單發；1/2/3 依序發送 | 新增 edge 測試 |
| E11 | 指紋無信號 | 端點不泄漏家族詞 → signals 空、verdict 提示組合信號 | 新增 edge 測試 |
| E12 | 類別 all | 含新類別且不報錯 | 新增 edge 測試 |

### 2.4 測試資產清單（附加不覆蓋）
- `llmguard/guard_reframe_edge_test.go` [NEW]：fake `llm.Provider` 集成測試（E1–E4）。
- `llmguard/refusal_test.go` [附加]：判定表組合、空/nil system、切片不變性邊界。
- `agent/tools_llmapp_edge_test.go` [NEW]：Turns 邊界、成本上界、類別 all、指紋無信號（E9–E12）。
- `agent/tools_llmapp_test.go` [已附加]：結構/多輪 refusal/指紋（既有）。
- `agent/prefix_stability_test.go` [核對]：既有前綴守衛仍綠。
