<div align="center">

<h1 align="center">
  <img src="web/public/artifex.svg" alt="ARTIFEX 標誌" width="44" height="44" align="absmiddle">ARTIFEX
</h1>

LLM 多 agent 自主滲透測試系統（Go 後端 + Next.js 前端）

[English](README.md) | 繁體中文

</div>

---

> **授權説明。** 這是一款安全測試工具。只可將其用於你擁有或明確獲得測試授權的系統。上游的使用限制仍然適用——請在下文閲讀。

---

## 本地 LLM — 一等支援

ARTIFEX 設計成可以完全喺你自己嘅硬件上運行。任何 OpenAI/Anthropic 兼容 endpoint 都可以經 model profile 接入，包括**本地服務如 Ollama、vLLM、llama.cpp**：將 profile 指向 `http://127.0.0.1:11434/v1`（Ollama）、`http://127.0.0.1:8000/v1`（vLLM）或 `http://127.0.0.1:8080/v1`（llama.cpp），或設定 `ARTIFEX_LLM_BASE_URL`，模型同掃描數據都留喺同一部機 — 唔需要 provider account、唔需要 API key、數據唔會離開主機。

本地 profile 同遠端一樣有 planner/worker 迴圈、per-profile 請求併發上限、slot lease 同 `max_timeout_seconds`，所以一部 GPU 機就可以離線跑完成套系統。

---

## 語言

界面語言為英文與繁體中文（zh-HK）。服務端的持久默認值是系統設置中的 `language`；`ARTIFEX_LANGUAGE` 提供環境變量層面的回退。操作系統的 `LANG` 不會決定應用語言。

請求依次參考 `lang` 參數、受支持的 `Accept-Language` 偏好、`artifex_locale` cookie，最後是服務端默認值。通過 HTTP 新建的任務會在隊列與重啓之間保留其語言；未保存語言的舊任務使用服務端默認值。內置 agent 引導與輸出指令使用本次運行的語言；用户編輯過的模板與已存儲的證據保持原樣。報告/CSV/ZIP 標籤使用導出請求的語言。[完整文檔](docs/README.md)包含內置技能指引。

## 截圖

截圖來自本分支的英文版構建，解析度為 1920×1080。任務相關畫面展示的是示範評估；finding 與聊天範例僅使用合成的 `strsx.com` 資料，不包含真實證據或憑證。

**儀表盤**

![儀表盤](screenshots/dashboard.png)

**發現**

![發現](screenshots/findings.png)

**鏈式分析**

![鏈式分析：已驗證、可能與受阻的鏈接](screenshots/chain-analysis.png)

**探索圖**

![探索圖](screenshots/graph.png)

---

## 審批記錄

全局「審批記錄」視圖、任務內「攔截審批」面板以及會話中展示的審批卡片均支持展開查看完整詳情。展示結構參考 [AegisHook 的審批詳情組件](https://github.com/RuoJi6/AegisHook/blob/main/web/src/components/CallDetail.vue)，沿用上游組件與主題。

## 最新消息

- **瀏覽器 MCP 與可選瀏覽器引擎** — 內置 Playwright MCP 具備逐 agent 可見性，可選 Patchright 隱匿 Chromium 側車或標準 Chromium，並在每次瀏覽器工具調用後自動附加頁面截圖。
- **任務併發控制** — 單一 `max_active_tasks` 准入設定：引擎按上限准入任務，暫停中的任務不再佔用名額，新建任務可正確准入。
- **LLM 池併發** — 每個 LLM 設定檔的請求併發上限，以及為整個 intent 執行預留設定檔名額的 slot lease；另支援每個設定檔的最大逾時（`max_timeout_seconds`）與依設定檔預算縮放的壓縮等待視窗。
- **任務整合與 API 金鑰** — 具範圍限制、可撤銷的 API 金鑰（可選到期日），以及具請求識別碼防重放與標準主機准入的冪等提交 API。
- **任務保留與清理** — 可設定已結束任務的封存時間與舊封存的永久刪除，包含持久化作業、路徑限制的封存/還原與管理員介面；預設停用。
- **掃描恢復** — 恢復逾時或失敗的終態掃描，保留既有證據並賦予新的期限。
- **保留設定介面** — 管理員可編輯保留政策，採樂觀鎖定版本機制，免重啟即時生效。
- **報告指標補齊** — 任務列表與報告對話框的發現數量一致。
- **新技能** — 包含 ct-subs（憑證透明度子網域列舉）。
- **語系目錄完整性** — 封存與刪除相關訊息已完整註冊英文與繁體中文。

較早期新增項目包括刪除路徑拒絕規則、發現通知（DingTalk、飛書、企業微信、通用 Webhook、Telegram 與電子郵件，支援篩選、摘要與投遞記錄）、流量全部清除並回收空間、一次性 LLM 呼叫的自訂 session 標頭，以及上游 v0.3.15 修正（驗證初始化/狀態 fail-open、SSE 同源預設、攔截審判 token 計量）。

## 資產同步（ScopeSentry）

支持從 [ScopeSentry](https://github.com/Autumn-27/ScopeSentry) 直接同步資產數據，免去重複收集：

- 在「**資產同步**」頁填入你的 ScopeSentry 地址與 API Key，接入數據源。
- 按**項目**或**任務**維度選擇要同步的內容，並選擇資產類型（域名 / 子域 / IP / 端口 / 站點 / 端點…）。
- 一鍵導入。資產會併入公司資產範圍，並直接進入資產圖供 agent 探索。

---

## 安裝

### GLM 及其他模型服務商

**LLM → 新建**表單內置 Z.ai 通用 API 的 GLM-5.3 配置模板，以及單獨標註的 Coding Plan 參考。請自行填入 API Key；選擇模板本身不會保存、激活或聯繫任何服務商。Coding Plan 僅限官方支持的工具使用，ARTIFEX 未在其列表中。參見[服務商配置與支持限制](docs/llm-providers.md)。

> 需要數據庫 **PostgreSQL**；探索需配置 **LLM**（`ANTHROPIC_API_KEY` 或 `OPENAI_API_KEY`，也可在 UI 中設置）。

### 方式一：一鍵安裝腳本（推薦）

```bash
git clone https://github.com/sebastianmkk/ARTIFEX.git
cd artifex
./install.sh
```

腳本會檢測（並可選安裝）Docker，然後讓你選擇 **① 全部 Docker** 或 **② 本地編譯運行**：

- **① 全部 Docker**：填一個 Postgres 密碼（回車則隨機生成）→ 自動寫入 `.env` → 用 host network 構建鏡像 → `docker compose up -d`。
- **② 本地**：選擇數據庫（連接已有數據庫，或用 Docker 起一個）→ 自動生成 `config.json` → `go` 編譯內嵌前端的單二進制 → 啓動。

啓動後打開 **http://localhost:8787**（首次訪問會進入 `/setup` 設置管理員密碼）。

> 腳本默認使用英文。

### 方式二：Docker Compose（手動）

```bash
git clone https://github.com/sebastianmkk/ARTIFEX.git
cd artifex
cp .env.example .env          # 設置 POSTGRES_PASSWORD，可選 ANTHROPIC_API_KEY
docker build --network=host -t artifex:local .   # 用 host network：主機經 VPN 時 BuildKit bridge 可能 TLS timeout
docker compose up -d          # 啟動應用 + postgres
# → http://localhost:8787
```

鏡像已內置常用工具（ripgrep/curl/vim/npm/nmap…）；`./skills` 與 `./data` 以綁定掛載方式持久化。

#### 為何預設使用主機網絡棧

默認的 `docker-compose.yml` 以 `network_mode: host` 啟動應用。這是刻意設定：若伺服器的
互聯網路徑經過 VPN 或隧道（Surfshark、Tailscale、企業 WireGuard…），其 MTU（約 1280）
會靜默丟棄大型封包，*連同* ICMP「需要分段」訊息一併吞掉，令橋接容器的**所有 TLS 握手
卡死**而純 HTTP 正常——容器內的 TCP 永遠學不到路徑 MTU。在主機網絡棧上，容器的 TCP
行為與主機完全一致，可正確處理隧道。若你在容器內觀察到相反症狀（HTTP 正常、HTTPS 卡在
"Client hello"、DF ping ≥1300 被丟棄而 ≤1200 通過），正是此問題——請保持主機網絡模式。

此模式下 Postgres 僅發佈於 `127.0.0.1:5432`，應用監聽 `${ARTIFEX_BIND_ADDR:-:8787}` /
`${ARTIFEX_PROXY_ADDR:-:8788}`（在 `.env` 設定，例如 `ARTIFEX_BIND_ADDR=192.168.1.10:8787`
可綁定指定介面）。

遠程 MCP 可在系統設置中選擇 `http`（Streamable HTTP）或 `sse`（舊版 SSE）。舊版 SSE 服務通常使用 `GET /sse` 建立事件流，再通過服務返回的 `/message?sessionId=...` 接收 JSON-RPC 請求；配置時將 URL 填為 `/sse`，請求頭按 `Authorization=Bearer <token>` 填寫。

### 方式三：從源碼編譯單二進制

```bash
# 1) 將前端導出為靜態文件
cd web && npm ci && npm run build:static && cd ..
# 2) 拷貝到內嵌目錄
mkdir -p server/webui/dist
cp -R web/out/. server/webui/dist/
# 3) 編譯（embedui 標籤會內嵌前端）
CGO_ENABLED=0 go build -tags embedui -o artifex ./cmd/artifex
./start.sh
```

> 為兼容上游，構建源路徑保持 `./cmd/artifex`，Go module 保持 `github.com/sebastianmkk/artifex`。僅輸出的二進制名為 `artifex`。

> 請用 `start.sh` / `start.bat` 啓動，而不是直接運行 `./artifex`。它是個守護腳本：程序退出後按退出碼決定是否重新拉起；直接運行 `./artifex` 時，崩潰後不會被重新拉起。
> 後台常駐：`nohup ./start.sh >artifex.log 2>&1 &`。

### 方式四：構建跨平台 Release 壓縮包

`build.sh` 會構建並嵌入前端，用 Go linker 去除調試信息，並將每個發佈版本壓縮為 zip。Release 模式默認生成 Linux amd64/arm64、macOS amd64/arm64 與 Windows amd64：

```bash
./build.sh --release
# 產物：dist/artifex-<version>-*.zip
```

每個壓縮包為 `artifex-<version>-<os>-<arch>.zip`，解壓得到 `artifex` + `start.sh`（Windows 為 `start.bat`）+ `skills/` + `config.example.json`；內含 `adapters/agent/`。

UPX 自解壓二進制可能與部分 Linux 內核、虛擬化環境或安全策略不兼容，因此默認不啓用 UPX。可用 `ARTIFEX_TARGETS` 自定義目標平台；確認目標環境兼容後，再顯式傳入 `--upx`：

```bash
ARTIFEX_TARGETS=linux/amd64,windows/amd64 ./build.sh --release
./build.sh --target linux/amd64 --upx
```

---

## 更新升級

> 升級只換程序、不動數據：Postgres 數據卷 `pgdata`、`./data`（sessions / transcripts / archives / traffic）與 `./skills` 都會保留。**數據庫遷移自動執行**——`artifex` 每次啓動都會冪等地重跑 `schema.sql`（包括 `ADD COLUMN` / `CREATE INDEX IF NOT EXISTS`），即「重啓即遷移」。升級前仍請備份 `./data` 與數據庫。

### 方式一：Docker Compose（手動）

```bash
cd artifex
git pull                       # 更新 compose / 腳本（可選）
# 用 host network 構建：主機經 VPN／隧道訪問 proxy.golang.org / npm 時，
# BuildKit 默認 bridge 可能 TLS timeout。
docker build --network=host -t artifex:local .
docker compose up -d artifex   # 用新構建嘅鏡像重建容器 → 自動遷移 schema
docker image prune -f          # 清理舊鏡像（可選）
```

> 一旦有了已發佈的鏡像且 compose 顯式選用它，請將構建步驟替換為 `docker compose pull artifex && docker compose up -d artifex`。

### 方式二：從源碼編譯

```bash
git pull
cd web && npm ci && npm run build:static && cd ..
cp -r web/out server/webui/dist
CGO_ENABLED=0 go build -tags embedui -o artifex ./cmd/artifex
# 重啓 ./start.sh
```

---

## 配置

### 編碼 agent 集成

Claude Code、Codex、Hermes 與 Pi 可通過 [agent 適配器](adapters/agent/README.md)創建任務、讀取進度、覆蓋情況與發現結果。MCP 用戶端使用控制台來源上的遠端 Streamable HTTP 端點 `/mcp`，以 ARTIFEX API 金鑰驗證（`mcp:read`，需要建立任務與暫停/恢復時再加上 `mcp:write`）；不再提供 stdio MCP 入口。適配器轉發呼叫者自己的金鑰，因此權限範圍、任務擁有權、到期與撤銷行為與 REST API 完全一致，ARTIFEX 內部 agent 與模型配置維持不變。

**數據庫**（`config.json`，或用環境變量 `ARTIFEX_PG_DSN` 覆蓋）：

```json
{
  "database": {
    "host": "127.0.0.1", "port": 5432,
    "user": "artifex", "password": "yourpass",
    "dbname": "artifex", "sslmode": "disable"
  }
}
```

> 為兼容上游，配置與環境變量鍵保留 `ARTIFEX_*` 前綴，數據庫默認值保持 `artifex`。腳本在註明之處也接受 `ARTIFEX_*` 別名。

**LLM**：`export ANTHROPIC_API_KEY=sk-...`（或 `OPENAI_API_KEY`），也可在 UI 的「LLM 配置」頁填寫。可選：`ARTIFEX_LLM_PROVIDER` / `ARTIFEX_LLM_MODEL` / `ARTIFEX_LLM_BASE_URL` / `ARTIFEX_LLM_PROXY`。

**併發**：每個任務的 work agent 數量在「系統設置」中配置（默認 3）；任務准入受 `max_active_tasks` 上限限制（暫停中的任務不佔用名額）。

**常用參數**：`./start.sh -addr :8787 -proxy :8788`（`-addr` 為前端 + API，`-proxy` 為流量錄製代理）。啓動腳本會將參數原樣透傳給 `artifex`。

### 瀏覽器 MCP

ARTIFEX 內置名為 `browser` 的 Playwright MCP 伺服器；agent 用它處理 JS 較重的頁面、Cookie／會話流程與頁面證據擷取，其工具（`mcp__browser__*`）對 planner、worker、主 agent 與滲透測試 agent 可見。

> **由舊版本升級？** 種子只在 `browser` 列不存在時插入，因此早於「browser MCP 預設啟用」改動的資料庫會保留原有的停用狀態——worker 屆時沒有瀏覽器工具，只能改用臨時腳本。現行版本帶有一次性的 `browser_mcp_default_v1` 遷移，會在升級後首次啟動時自動啟用內置列；日後手動停用則不受影響。若該列仍為停用，請前往 **系統 → MCP**，啟用 `browser` 並按 **重新整理** 以填充工具快取；工具會在 agent 下一次執行時生效。內置列只可停用，不可刪除。

瀏覽器引擎在 **系統設置 → 瀏覽器引擎** 中選擇：**Patchright（隱匿）**（預設）會讓 MCP 透過 CDP 連接隱匿版 Chromium 側車，對外流量仍經錄製 proxy；**標準 Chromium** 則由 Playwright 自行啟動瀏覽器。變更會在下次 MCP 啟動時生效。每次瀏覽器工具調用後，當前頁面會擷取到 `tasks/<id>/i<n>/browser-*.png`，並以縮圖附加到活動記錄（盡力而為；保留策略會隨任務一併清理）。

### 反向代理部署（HTTPS / 只開放 443）

前端與 API/SSE 都由同一個後端端口（默認 `:8787`）提供服務，實時活動流默認走**同源**地址——因此**無需配置 `NEXT_PUBLIC_SSE_BASE`**。公網只開放 443，把 8787 留在內網即可。

SSE 是持續推送的長連接，反向代理**必須關閉緩衝**，否則瀏覽器能連上卻收不到事件（表現為活動流一直轉圈）。Nginx 示例：

```nginx
server {
    listen 443 ssl;
    server_name your.domain.com;
    # ssl_certificate / ssl_certificate_key ...

    location / {
        proxy_pass http://127.0.0.1:8787;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;

        # SSE 關鍵項：關緩衝、長超時、HTTP/1.1
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 3600s;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
    }
}
```

> 僅當 SSE 流必須來自與頁面不同的源（如獨立子域）時，才需要在**構建期**設置 `NEXT_PUBLIC_SSE_BASE`（該值會在 `next build` 時固化進靜態包；容器運行時再設置無效）。

---

## 開發

本地開發流程（環境準備、前後端雙終端啓動、測試與 Mock 預覽）統一記錄在 **[DEVELOPMENT.md](DEVELOPMENT.md)**。

### 手動漏洞複測

任務詳情的「複測」頁籤可分頁查看本任務的漏洞，展示每條漏洞的歷次結論與證據，並支持手動發起複測。啓動後保留當前頁籤，顯示轉圈圖標和「複測中」；確認修復後會同步更新漏洞狀態。

在漏洞列表某行點擊「複測」，或在漏洞詳情的「複測」區域點擊「發起複測」，填寫可選的修復版本、測試條件或限制。系統會創建獨立的複測 agent 會話並保留當前頁面。列表的平鋪視圖、按任務分組視圖與資產視圖均提供該入口；複測運行中會顯示轉圈圖標和「複測中」，點擊可進入查看會話。結束後恢復為「複測」。複測不會重啓原掃描任務。結論分為「仍可復現」「已修復」「無法確認」，每次的結論、證據與會話鏈接都保存在漏洞詳情中。

新版後端首次啓動會預置可編輯的「漏洞複測」（`retester`）agent，可在 agent 管理中配置其提示詞、LLM、運行預算與工具。默認使用其綁定的 LLM，未綁定則使用全局激活配置。當複測會話成功完成且結論為「已修復」時，系統自動將漏洞處置狀態設為「已修復」；執行中、失敗、停止或其他結論則保留原狀態。原始證據與報告始終保留。也可以在狀態下拉菜單中手動選擇「已修復」。

本版本的歷史記錄通過漏洞詳情與會話查看；暫未納入漏洞報告導出與任務歸檔，也不會自動關聯流量捕獲。

### 對話工作區與可下載產物

每個聊天對話都有專屬工作區（`<data>/sessions/conv-<id>/`），也就是該對話 agent 的工作目錄；子複測對話另有自己的工作區。右側「工作區」面板以資料夾樹顯示檔案（含大小與修改時間）、已發佈產物，可手動重新整理並在執行結束後自動更新；「清理工作區」會刪除本對話的所有檔案、子資料夾與產物，但保留工作區資料夾，且對話或複測佇列執行中時拒絕清理，並在對話中留下一筆稽核記錄。

agent 寫完交付檔案（例如 `report.html`）後呼叫 `publish_artifact`，對話中會出現含檔名、大小與類型的卡片，提供「下載」與「預覽」。HTML 報告在沙箱 iframe（或另開新頁）中呈現並套用嚴格 CSP：文件為不透明來源、腳本與外部資源被封鎖，無法存取應用程式、Cookie 或已驗證的 API；文字與圖片可安全預覽，其他類型一律以不透明附件下載。agent 產生的 HTML 不會注入應用程式的 DOM。

預覽與下載端點需 JWT 驗證且僅限所屬對話：絕對路徑、`..`、符號連結逃逸與其他對話的產物 ID 都會被拒絕，符號連結不會列出。已發佈檔案上限 25 MB、每個對話最多 200 個產物；產物在對話存續期間保留，刪除對話時一併移除。

---

## 架構

ARTIFEX 是一套 **LLM 多 agent 自主滲透系統**：單體 Go 後端（內嵌 Next.js 前端）+ PostgreSQL。agent 能力來自 [`norma`](https://github.com/Autumn-27/norma) SDK（`agentcore` / `tool` / `permission` / `harness` / `memory` / `transcript`）。核心是**雙圖架構**，以及圍繞它構建的兩條自主性機制：**worker 間過程級信息交換**與 **planner 多輪共享 todolist 保持攻擊鏈穩定**。

### 分層

```mermaid
flowchart TB
  subgraph FE["前端 Next.js（通過 go:embed 內嵌進單二進制）"]
    UI["儀表盤 · 任務 · 資產 · 覆蓋圖 · 流量 · 工作空間 · 系統設置"]
  end
  subgraph SRV["server（Go net/http）"]
    API["REST /api/*  JWT 鑑權  SSE"]
    ENG["engine 調度循環"]
    MGR["Manager  任務/引擎/store 生命週期"]
  end
  subgraph AG["agent（norma SDK）"]
    GO["goals  目標分解 + 範圍提取"]
    PL["planner  （唯一的意圖生成者）"]
    WK["worker  執行者 ×N"]
    MA["mainagent  人在環路"]
  end
  subgraph DB["PostgreSQL"]
    AGRAPH["資產圖  assets / companies / task_scope"]
    EGRAPH["探索圖  exploration_nodes / anchors / activity"]
  end
  subgraph SUB["支撐子系統"]
    PROXY["流量錄製代理  MITM + CA 留痕"]
    GUARD["guard / intercept  工具審批門"]
    ENR["enrich  DNS / HTTP 異步補全"]
    EXT["MCP · skills · memory · report"]
    SANDBOX["每意圖嵌套 Podman 沙箱"]
    EGRESS["範圍受限出口代理 + DNS"]
  end

  UI -->|HTTP| API
  API --> MGR --> ENG
  ENG --> PL
  ENG --> WK
  API --> MA
  API --> GO
  PL --> DB
  WK --> DB
  MA --> DB
  GO --> DB
  WK -->|"Bash / HTTP 全程留痕"| PROXY
  WK --> GUARD
  WK --> ENR
  WK -->|"Bash / PTY / 自訂工具"| SANDBOX
  SANDBOX -->|"僅限允許的主機/CIDR"| EGRESS
  EGRESS -.->|"可選錄製鏈"| PROXY
  PL -.-> EXT
  WK -.-> EXT
  MA -.-> EXT
```

| 層 | 職責 |
| --- | --- |
| **前端** | Next.js 靜態導出，通過 `go:embed` 內嵌進單二進制；可視化任務/資產/探索/覆蓋情況與人在環路對話 |
| **server** | `net/http` 路由 + JWT 鑑權 + SSE；`Manager` 託管任務、引擎與 DB store 的生命週期 |
| **engine** | 每任務一個 `plannerLoop` + N 個 worker goroutine；意圖領取、超時/暫停/drain |
| **agent** | goals / planner / worker / mainagent；`ToolSet` 把兩張圖暴露為 LLM 工具 |
| **db** | 兩張圖的 Postgres 持久化（pgx）；schema 經 `go:embed` 內嵌，每次啓動冪等建表 |
| **支撐** | 記錄型 MITM 代理、審批門、異步補全、MCP/skills/記憶/報告，以及每意圖嵌套 Podman 沙箱與範圍受限出口/DNS |

沙箱執行屬於支撐層：**Bash、互動式 PTY 與自訂命令/腳本工具**在應用容器內按意圖啟動的 Podman 容器中執行，不經過宿主 Docker socket。沙箱不繼承宿主機密，根檔案系統唯讀、能力全部丟棄、資源受限；其內部網路唯一可達對端是範圍受限的出口代理/DNS，瀏覽器工具則透過沙箱化的 Patchright/Chromium 側車走同一出口。完整威脅模型、設定與限制見 [docs/sandbox-execution.md](docs/sandbox-execution.md)。

### 雙圖架構：探索圖 + 資產圖

系統把「**目標是什麼**」與「**測到了什麼程度**」拆分為兩張相互獨立、又通過錨點相連的圖：

- **資產圖（全局共享）**：跨任務唯一的資產真值庫。節點為 `root_domain / subdomain / ip / service / app / endpoint`，各自歸屬一家公司。域名→子域→服務→端點的父子關係與去重鍵全部由程序計算，agent 只提交原始觀察。
- **探索圖（每任務獨立）**：一次任務的「思考與推進」。節點為 `goal / intent / fact / finding / hint`，由 `spawns / derived_from / yields / proves` 等邊連成**血緣鏈**，回答「哪個方向派生自哪些事實、產出了什麼」。
- **兩圖通過錨點相連**：`exploration_anchors(node_id, asset_id)` 將意圖/事實/發現錨定到具體資產——於是既能看到某個方向正在探測哪些資產，也能從任一資產反查本任務中哪些意圖測過它、產出了哪些事實。這也支撐了**資產測試覆蓋度**與**資產覆蓋圖**（範圍內資產 + 已測高亮）。

```mermaid
flowchart LR
  subgraph EG["探索圖（每任務 · 推進鏈）"]
    direction TB
    G["goal"]
    I1["intent A"]
    F1["fact"]
    I2["intent B"]
    FD["finding"]
    G -->|spawns| I1
    I1 -->|yields| F1
    F1 -->|derived_from| I2
    I2 -->|proves| FD
  end
  subgraph AG["資產圖（全局 · 真值庫）"]
    direction TB
    RD["root_domain"]
    SD["subdomain"]
    SV["service"]
    EP["endpoint"]
    RD --> SD --> SV --> EP
  end
  I1 -. anchor .-> SD
  F1 -. anchor .-> SV
  I2 -. anchor .-> EP
  FD -. anchor .-> EP
```

> 分工：**planner** 讀取探索圖態勢、判斷目標，只在存在未覆蓋的新方向時才把**意圖**派入 frontier；**worker** 認領**一條意圖**、用真實工具執行、把新資產/事實/發現寫回兩張圖後即停。資產圖是共享事實，探索圖是每個任務的推進鏈。

### 引擎與意圖生命週期（一次探索的閉環）

引擎是**事件驅動**的閉環：圖變更喚醒 planner，planner 派出意圖，worker 認領意圖、執行並寫回，寫回又觸發下一輪——直到目標被證明（`prove_goal`）。

```mermaid
sequenceDiagram
  autonumber
  participant EV as 圖變更 debounce
  participant P as planner
  participant FR as frontier 意圖隊列
  participant W as worker
  participant PX as 流量錄製代理
  participant DB as 雙圖 + activity

  EV-->>P: 喚醒
  P->>DB: 讀取態勢（graph_overview 預取 + coverage/scope）
  P->>FR: 派出 0..N 個意圖（帶 asset_ids）
  Note over P,FR: 大多數喚醒派出 0 個——沒有新方向即結束
  W->>FR: claimNext 認領一條意圖
  W->>DB: 將該意圖的 asset_ids 載入為初始上下文
  W->>PX: 運行真實工具（Kali / Bash / HTTP）
  PX-->>W: 響應（全程留痕 + CA 驗證）
  W->>DB: 寫回 fact / asset / finding + 每步 activity
  DB-->>EV: 圖變更
  EV-->>P: 再次喚醒（閉環）
```

### worker 間的過程級信息交換

一次深入的探索中，許多有價值的觀察（某個報錯、某段響應、某個隱藏參數）出現在某個 worker 的**執行過程**裏，卻未必被寫成正式 fact。為避免重複勞動、讓鏈路上的 worker 能站在彼此的肩膀上，worker 可以**跨其他 worker 的過程檢索**：

- `search_all_worker_traces(q)`：在**本任務其他 work 的執行過程**裏按關鍵字檢索（自動排除本意圖自身的步驟）；命中項帶有 `intent_id`。
- `list_worker_traces` / `get_worker_trace(intent_id, step_ids=[…])`：先看有哪些 work 跑過，再取某個 work 具體幾步的完整內容做細節交換。

這樣即便探索圖上還沒有對應的 fact，後續 worker 也能複用他人在過程中得到的觀察——**信息在 worker 之間以「執行過程」為粒度流動**，而邊界保持不變（每個 worker 仍只做自己認領的那條意圖）。

```mermaid
flowchart LR
  WA["worker A（意圖 #12）"] -->|"每步 activity"| ACT[("探索圖 · activity 存儲")]
  WB["worker B（意圖 #34）"] -->|"每步 activity"| ACT
  WC["worker C（意圖 #56）"] ==>|"1) search_all_worker_traces(q)"| ACT
  ACT ==>|"2) 命中 A/B 的步驟（排除自身）"| WC
  WC ==>|"3) get_worker_trace(id, step_ids)"| ACT
  ACT ==>|"4) 返回完整過程內容"| WC
```

### planner 多輪共享 todolist → 穩定的攻擊鏈

真實攻擊鏈往往是**有前後依賴的多步序列**（發現注入點 → 拿到憑據 → 橫向移動 → 提權），一次性把這些全部並行派下去只會亂套。因此 planner 持有一份**按任務保留、跨喚醒共享的規劃 todolist**：

- planner 是事件驅動的——圖變更會喚醒它，但**每次喚醒都是全新會話**；共享 todolist 讓它把一條串行利用鏈**記錄一次**，然後**按依賴在多輪間逐步派出意圖**，而不是在一輪裏把整條鏈前置展開。
- 每輪只為「前置步驟已完成、所依賴的 fact 已存在」的下一步派發意圖，並隨進展更新清單（把已被 fact 滿足的步驟標記為完成）。

```mermaid
flowchart TB
  subgraph TODO["共享 todolist（按任務保留 · 跨喚醒常駐）"]
    direction LR
    T1["1 注入點  [已完成]"]
    T2["2 獲取憑據  [進行中]"]
    T3["3 橫向  [受阻]"]
    T4["4 提權  [受阻]"]
    T1 -.前置滿足.-> T2 -.-> T3 -.-> T4
  end
  R1["第 1 輪喚醒  派發意圖 ①"] --> T1
  R2["第 2 輪（① 產出 fact）  派發意圖 ②"] --> T2
  R3["第 3 輪（② 產出 fact）  派發意圖 ③"] --> T3
```

於是攻擊鏈在「事件驅動 + 無狀態會話」的環境下依然**穩定推進、不重複、不錯序**——這正是系統能夠自主走完多步利用鏈的關鍵。

---

## 致謝

- **上游**：[Autumn-27/ARTEX](https://github.com/Autumn-27/ARTEX) —— 原始項目。代碼與架構出自其作者，在此致謝。
- **Agent SDK**：[`norma`](https://github.com/Autumn-27/norma)。
- **資產同步**：[ScopeSentry](https://github.com/Autumn-27/ScopeSentry)。
- **審批詳情 UI**：[AegisHook](https://github.com/RuoJi6/AegisHook)。
- **參考**：[Cairn](https://github.com/oritera/Cairn)。
- **上游社區**：ARTEX 作者運營微信公眾號 **SecSentry**。這是上游項目的渠道，並非 ARTIFEX 的渠道。

---

## 許可與免責聲明

> 本節完整保留上游的許可協議以及作者的使用限制與免責聲明，忠實譯自 ARTIFEX 原文。條款內容未作更改。

### 開源協議

本項目採用 **GNU Affero General Public License v3.0 (AGPL-3.0)** 授權，完整條款見倉庫根目錄的 [LICENSE](LICENSE) 文件。

這意味着任何人都可以自由使用、修改和分發本項目，但**衍生作品必須同樣以 AGPL-3.0 開源**；特別地，**若你修改本項目並通過網絡（例如作為託管服務）向用户提供，也必須向這些用户公開對應的完整源碼。**

> ⚠️ **重要提示**：開源協議本身並不限制軟件的使用用途。下文的「使用限制」與「免責聲明」是作者對使用者的額外約定與鄭重聲明，請務必遵守。

**ARTIFEX 僅供個人學習、源碼研究與本地技術驗證使用，不得用於對任何線上系統或網站發起實際測試。**

### 允許使用範圍

- 僅可用於**閲讀、學習與研究本項目源碼**，以及在**本地隔離環境**中驗證技術原理。
- 適用於個人學習、學術研究、代碼審閲等非攻擊性用途。

### 禁止事項

- **嚴禁使用本工具對任何網站、線上服務或聯網系統進行掃描、探測、利用或攻擊**（無論是否獲得授權、資產是否屬於你）。
- 嚴禁將本工具用於任何實際的滲透測試、紅藍對抗演練或生產環境。
- 嚴禁將本工具用於非法入侵、數據竊取、勒索、拒絕服務或任何破壞性、犯罪性活動。
- 嚴禁利用本工具從事違反所在國家/地區法律法規的任何行為。

### 合規責任

使用者須遵守所在國家/地區關於網絡安全、數據保護與計算機犯罪的全部法律法規（在中國大陸包括但不限於《網絡安全法》《數據安全法》《個人信息保護法》及相關司法解釋）。**因使用本工具產生的一切法律責任與後果，均由使用者自行承擔。**

### 免責聲明

本項目按「現狀（AS IS）」提供，不附帶任何明示或默示的擔保。對於因使用本工具（無論使用方式是否得當）而產生的任何直接或間接損失、數據丟失、系統損壞或法律糾紛，作者及貢獻者不承擔責任。**下載、安裝或使用本項目，即表示你已閲讀、理解並同意上述全部條款。**

---

## 🙏 多謝 ARTEX

本項目得以存在，是因為 **Autumn-27/ARTEX** 確實做得非常出色——一套贏得百度「Agent+」攻防挑戰賽、
之後仍不斷進化的自主滲透測試平台。我們 fork 它，因為真心喜歡用它。

ARTIFEX 裏所有好的部分——探索圖引擎、worker/planner 分工、攔截管線、整個產品的品味——都是他們的
心血。原版上游倉庫如今已經消失；這棵樹現在接手把項目帶下去——同樣的架構、同樣的精神，持續維護與
改進。如果這個工具對你有幫助，這份功勞屬於 ARTEX。
