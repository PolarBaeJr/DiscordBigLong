# 安裝與設定

## 第一次啟動

1. 取得這隻 Bot 和你的 OS／CPU 相符的 ZIP 與同名 `.zip.sha256`。Ubuntu 用 `sha256sum -c <檔名>.zip.sha256`。macOS 用 `shasum -a 256 -c <檔名>.zip.sha256`。Windows 用 `Get-FileHash -Algorithm SHA256 <檔名>.zip` 並比對檔內的雜湊。預設選含 DuckDB 的包。已有 PostgreSQL 的 Ubuntu 主機可選 `postgres` 包。
2. 為這隻 Bot 在 Discord Developer Portal 建立 application，開啟 **Message Content Intent**，用 `bot`、`applications.commands` scopes 邀請到測試伺服器，授予 View Channel、Read Message History、Send Messages。
3. 在解壓後的目錄複製 `.env.example` 成 `.env`，填寫 `DISCORD_TOKEN`、`DISCORD_APPLICATION_ID`、`DISCORD_TEST_GUILD_ID`、模型及 API 金鑰。已有安裝時保留原設定和三份人設。可使用 `BOT_CONFIG_PATH` 指向保留的 JSON 設定。指令在包含 `bot-profile` 和人設的目錄執行。

```sh
./bin/discord-bot version
./bin/discord-bot config check
./bin/discord-bot commands deploy --scope guild --dry-run
./bin/discord-bot commands deploy --scope guild
./bin/discord-bot run
```

Windows PowerShell 用 `.\bin\discord-bot.exe` 代替 `./bin/discord-bot`。Go 已建置於發行包，執行時不需安裝 Go。 `config check` 離線驗證環境變數、JSON 和人設，列出資料庫、模型與並行設定，不顯示金鑰。用一般成員測 `/help` 和 `/usage`，再提及 Bot。需要自動聊天時由具備管理頻道權限的成員使用 `/install`。

### 從原始碼建置

在此 repo 目錄建置，Go 版本以 `go.mod` 為準。DuckDB 版需要 C/C++ 編譯器（Ubuntu 的 `build-essential`、macOS 的 Xcode Command Line Tools、Windows AMD64 的 MSYS2 UCRT64 GCC）。

```sh
mkdir -p bin
CGO_ENABLED=1 go build -trimpath -o bin/discord-bot ./cmd/discord-bot
# Ubuntu 已有 PostgreSQL 時可改用較小的純 Go 版本
CGO_ENABLED=0 go build -trimpath -tags postgresonly -o bin/discord-bot ./cmd/discord-bot
```

Windows 在設好 UCRT64 GCC 的 shell 執行第一個 build，輸出為 `bin/discord-bot.exe`。維護者可用 `python3 deploy/package-go.py --binary bin/discord-bot --target <OS-架構> --kind <duckdb 或 postgres> --version <版本> --output dist` 打包。**Build Go release packages** workflow 會從目前 repo 建置 ZIP 和 SHA-256。留空 `release_tag` 時只產生 workflow artifacts。填入指向所選 commit 的既有 tag 時，workflow 會驗證七個發行包並建立草稿 release。

Windows Arm64 或使用 musl 的 Linux 可從原始碼建置 `postgresonly` 版本，並設定 PostgreSQL。

### 註冊、列出和移除 Discord 指令

- 正式註冊使用 `./bin/discord-bot commands deploy --scope global`，包括支援 Bot DM 的 `/remember`。Guild scope 僅用於指定的伺服器，可用 `--guild-id ID` 覆蓋測試 ID。切換版本時維持既有註冊範圍，註冊會逐條更新本 Bot 的七個同名指令（停用 `catchup` 時為六個）。
- 使用 `./bin/discord-bot commands list --scope guild`（或 `--scope global`）取得 ID。執行 `./bin/discord-bot commands delete --scope guild --id ID` 預覽，核對 application、伺服器及名稱後才加 `--apply`。全域指令改用 `--scope global`。
- 刪除註冊會從 Discord 指令選單移除該項。要關閉特定頻道的自動回覆，用 `/uninstall`。資料刪除另依 [Ubuntu 資料維護](ubuntu.md#5-稽核與資料維護)執行。

## 選擇資料庫

| 選項 | 設定 | 使用方式 |
| --- | --- | --- |
| DuckDB（新安裝預設） | 不需設定，或設 `DATABASE_DRIVER=duckdb`；`DUCKDB_PATH` 可自訂 | 首次啟動自動建立並遷移資料庫。預設 `.state/bot.duckdb`，或放在自訂 `SPOOL_DIR` 的上一層。路徑可含空格與中文。檔名使用不含問號及百分號的形式。 |
| PostgreSQL + pgvector | 設 `DATABASE_DRIVER=postgres` 和 `DATABASE_URL` | 在目標 DB 執行 `CREATE EXTENSION IF NOT EXISTS vector;`，再執行 `./bin/discord-bot db migrate` |

原有安裝若已填 `DATABASE_URL` 且未指定 driver，仍用 PostgreSQL。升級前先備份並停止 Bot。已套用 001–010 的 PostgreSQL 沿用原資料庫，備份後執行 `./bin/discord-bot db migrate` 補上第 011 號遷移（頻道摘要）；未到 011 時 Bot 不會啟動。DuckDB 在啟動時自行升級。切換 driver 會使用另一個資料庫，現有紀錄不會自動搬移。

DuckDB 可保存對話、指令、稽核、用量及向量記憶，不需另裝資料庫或向量 extension。每個檔案只供一個 Bot 程序使用。多隻 Bot 要用不同的資料庫和佇列目錄；需讓多個程序存取同一資料庫時用 PostgreSQL。DuckDB 檔案應放在本機磁碟和只允許 Bot 帳號存取的目錄，停機後備份或使用 CLI 查閱。

## 供應商預設

下表的名稱可填入 `LLM_PROVIDER`，不用另找 API root。選擇該供應商支援 OpenAI 相容 `/chat/completions` 及 JSON 物件輸出的模型，將 ID 填入 `LLM_MODEL`。用單一供應商時，也可把金鑰直接放在 `LLM_API_KEY`。

| 名稱 | API root | 預設環境變數 |
| --- | --- | --- |
| [`openai`](https://developers.openai.com/api/reference/resources/chat) | `https://api.openai.com/v1` | `OPENAI_API_KEY` |
| [`openrouter`](https://openrouter.ai/developers) | `https://openrouter.ai/api/v1` | `OPENROUTER_API_KEY` |
| [`deepseek`](https://api-docs.deepseek.com/) | `https://api.deepseek.com` | `DEEPSEEK_API_KEY` |
| [`gemini`](https://ai.google.dev/gemini-api/docs/openai) | `https://generativelanguage.googleapis.com/v1beta/openai` | `GEMINI_API_KEY` |
| [`groq`](https://console.groq.com/docs/openai) | `https://api.groq.com/openai/v1` | `GROQ_API_KEY` |
| [`mistral`](https://docs.mistral.ai/api) | `https://api.mistral.ai/v1` | `MISTRAL_API_KEY` |
| [`together`](https://docs.together.ai/docs/inference/openai-compatibility) | `https://api.together.ai/v1` | `TOGETHER_API_KEY` |
| [`fireworks`](https://docs.fireworks.ai/tools-sdks/openai-compatibility) | `https://api.fireworks.ai/inference/v1` | `FIREWORKS_API_KEY` |
| [`xai`](https://docs.x.ai/developers/rest-api-reference) | `https://api.x.ai/v1` | `XAI_API_KEY` |
| [`wafer`](https://docs.wafer.ai/serverless/models) | `https://pass.wafer.ai/v1` | `WAFER_API_KEY` |
| `anthropic` | `https://api.anthropic.com/v1` | `ANTHROPIC_API_KEY` |
| [`ollama`](https://docs.ollama.com/api/openai-compatibility) | `http://127.0.0.1:11434/v1` | 無 |
| [`lmstudio`](https://lmstudio.ai/docs/developer/openai-compat) | `http://127.0.0.1:1234/v1` | 無 |
| [`vllm`](https://docs.vllm.ai/en/stable/serving/openai_compatible_server/) | `http://127.0.0.1:8000/v1` | 無 |

本機模型須先下載並啟動 API。部分模型的 JSON 或參數支援不同；如端點不接受 `response_format`，在 JSON 對該路線設 `"jsonMode": false`，Bot 仍會要求並驗證 JSON。OpenAI 和 Groq 預設送 `max_completion_tokens`，其他送 `max_tokens`；可用 `tokenParameter` 覆寫。預設省略供應商的 `reasoning_effort`，可在模型設定指定。

`anthropic` 不走 `/chat/completions`，而是使用原生 `/messages`：人設提示會獨立成一個 system 區塊並標記 prompt caching，同一人設的各階段和後續對話可重用快取。快取存活 5 分鐘，每次命中會續期；提示太短不會建立快取，例如 Haiku 5.5 最少要 512 tokens。原生路線每個階段都關閉 thinking 並固定送 effort `low`，`effort`、`controlEffort`、`reviewEffort`、`tokenParameter` 和 `jsonMode` 都不生效。Anthropic 沒有 embeddings 端點，`EMBEDDING_PROVIDER` 不能填 `anthropic`。

向量記憶獨立設定：填 `EMBEDDING_PROVIDER` 或 `EMBEDDING_BASE_URL`，再填 `EMBEDDING_MODEL`。須確認端點支援相容的 `/embeddings`；可用 `EMBEDDING_API_KEY` 或上表的金鑰變數。聊天供應商切換不會更換 embedding，避免把不同模型的向量混在同一次檢索。

## 設定備用供應商與參數

Bot 預設讀專案內的 `config.json`。可從 [config.example.json](../config.example.json) 複製，也可用 `BOT_CONFIG_PATH` 指向自訂檔案，例如 `config.local.json`。金鑰只放在環境變數或 `.env`；`apiKeyEnv` 只接受變數名稱。修改後執行 `./bin/discord-bot config check`，再重啟 Bot。

```json
{
  "llmProviders": [
    { "id": "primary", "provider": "deepseek", "model": "deepseek-flash" },
    { "id": "backup", "provider": "openai", "model": "gpt-4o-mini" }
  ],
  "modelDefaults": { "maxOutputTokens": 4096, "maxAttempts": 2 },
  "failover": { "quotaCooldownSeconds": 300, "failureCooldownSeconds": 30 },
  "conversation": { "historyMessages": 20, "memoryResults": 5, "ocrAttachments": 2 }
}
```

這個例子要在 `.env` 設定 `DEEPSEEK_API_KEY`、`OPENAI_API_KEY`。每個 `id` 必須唯一，最多 5 條路線。用自架 API 可省略 `provider`，改填 `baseUrl`；如有金鑰，就填 `apiKeyEnv`。覆寫 preset 的 URL 時，預設金鑰不會送到其他地址。JSON 路線有值時取代單一 LLM 的環境設定；省略或留空時繼續用原設定。路線個別設定優先於 `modelDefaults`。兩者可調 `effort`、`controlEffort`、`reviewEffort`、`maxOutputTokens`、`controlMaxTokens`、`reviewMaxTokens`、`requestTimeoutMs`、`maxAttempts`、`tokenParameter` 和 `jsonMode`。

路線可用 `api` 指定請求格式：`"anthropic"` 使用原生 `/messages`，`"openai"` 使用 `/chat/completions`。省略時，`provider` 為 `anthropic` 的路線用原生格式，其他一律用 OpenAI 相容格式。經自架閘道轉送 Anthropic API 時，填 `baseUrl` 並指定 `api`：

```json
{ "id": "claude", "baseUrl": "https://gateway.example/v1", "apiKeyEnv": "GATEWAY_API_KEY", "model": "claude-haiku-5-5", "api": "anthropic" }
```

原生路線的稽核會把 `usage.input_tokens` 改寫成輸入總量，包含快取讀取和快取寫入，並在 `usage.input_tokens_details.cached_tokens` 記下快取讀取量；`/usage` 因此把快取讀取算作已快取輸入，快取寫入算作未快取輸入。原本的 `cache_creation_input_tokens` 和 `cache_read_input_tokens` 會保留。

餘額或配額用完時，Bot 直接依順序試下一個已設定的路線。限流、服務故障、逾時及無法使用的回應也可切換；安全攔截或有效的審查拒絕會照常處理。配額、認證或模型找不到時預設冷卻 300 秒，暫時故障預設 30 秒，供應商回傳較長的 `Retry-After` 時會延長冷卻，最多 24 小時。冷卻到期後，下次請求可再嘗試優先路線。每條路線每階段最多一至兩次嘗試，備援呼叫也會使用該路線的配額，並在稽核留下路線 ID。

## 頻道摘要

`config.json` 的 `conversation` 可調整自動摘要：

| 設定 | 預設 | 說明 |
| --- | ---: | --- |
| `summary` | `true` | 設為 `false` 時不產生摘要，回覆也不帶入既有摘要 |
| `summaryTriggerMessages` | 50 | 20–500，尚未摘要的較舊訊息累積到這個數量才更新 |

每處理完一則訊息，Bot 會在背景檢查該頻道。最新的 `historyMessages` 則訊息屬於近期前文，不列入摘要；比它們更舊、尚未摘要的已記錄訊息達到門檻時，才連同既有摘要交給模型合併。因此首次摘要出現在已記錄訊息達到 `historyMessages` 加門檻之後，預設為 70 則。每次最多處理 150 則，其餘留待下次；同一頻道至少間隔一分鐘，模型失敗後等十分鐘再試。摘要只涵蓋資料庫已記錄的訊息，未執行 `/install` 的頻道累積較慢。

摘要以 `summary` 欄位隨近期前文交給草稿與正式回答，優先度低於前文和目前訊息，不提供給是否插話的判斷。每個頻道每個年齡限制狀態各保存一份於 `channel_summaries`；切換年齡限制後重新累積。年齡限制頻道不產生也不使用摘要。

摘要使用與聊天相同的模型路線，階段名稱為 `summary`，用量計入 `/usage`。模型的輸入、輸出與產生的摘要全文都保存在觸發該次更新的訊息的稽核紀錄（`summary` 與 `channel_summary` 階段），不像 `/catchup` 只留中繼資料。

## 懶人包 `/catchup`

預設啟用，僅限伺服器文字頻道；不需 `/install`。使用者和 Bot 都須有檢視頻道、讀取訊息歷史權限。回覆一律公開且不發送通知。預設由你上次發言之後開始，最多 12 小時；`hours` 可指定時數並忽略上次發言。頻道的歷史起點仍優先。訊息太少時只列出內容，不生成摘要；成人頻道仍須通過輸入／輸出審查。

`config.json` 可加入 `catchup` 物件，省略的欄位沿用下表預設。未知欄位、超出範圍或無效時區會令設定驗證失敗。

| 欄位 | 預設 | 範圍／說明 |
| --- | --- | --- |
| `enabled` | `true` | 啟用指令；停用後已有的註冊需由管理者移除 |
| `maxHours` | 12 | 1–24 |
| `minMessages` | 5 | 1–50，少於此數只列出最多 5 則 |
| `maxMessages` | 600 | 50–2000，保留最新訊息 |
| `pageCap` | 10 | 1–30，每頁最多 100 則，總讀取時限 45 秒 |
| `singlePassChars` | 20000 | 4000–60000，超過後分塊整理再合併 |
| `maxChunks` | 4 | 1–8，每塊最多 16000 字元，保留最新塊 |
| `maxReplyChars` | 1900 | 500–1990 |
| `includePeerBots` | `true` | 包含 `PEER_BOT_IDS` 設定的同伴 Bot |
| `persistFetched` | `true` | 透過既有儲存流程回填合資格的訊息，依 ID 去重，遵守歷史起點與 epoch |
| `cooldownSeconds` | 120 | 0–3600，每位使用者冷卻 |
| `maxConcurrent` | 2 | 1–8，全 Bot 同時整理上限；每頻道仍限一次 |
| `maxRunsPerChannelPerHour` | 12 | 1–120 |
| `timezone` | `Asia/Hong_Kong` | 有效的 IANA 時區 |

摘要採用目前載入的人設作輕微語氣參考。懶人包及成人審查的模型稽核不保存逐字稿、摘要或供應商錯誤正文；只保存模型、用量及數量等中繼資料，費用仍計入 `/usage`。指令結果不保存摘要。`persistFetched` 回填的是原始頻道訊息，與摘要稽核分開；設為 `false` 可關閉這項回填。

`conversation` 可調近期前文數（1–100）、一次向量檢索的結果上限（1–15）及每則訊息最多讀取的圖片數（1–5）。`rememberAllowedUserIds` 可開放指定 Discord 使用者匯入參考資料。SearXNG、OCR、手動資料匯入及其他 Bot 互聊皆可按需啟用。
