# Ubuntu 24.04 LTS 部署

以單一 systemd 服務部署。Bot 透過 Discord Gateway 與 REST 對外連線。PostgreSQL 和 SearXNG 在同一台主機部署時，將兩者綁在本機。將資料庫目錄、Bot 的 StateDirectory 及備份放在有靜態加密的儲存空間，例如 LUKS 或雲端加密磁碟。

## 1. 準備 Go 發行包與選用套件

依[安裝與設定](configuration.md)取得並驗證對應的 Go 發行包。已使用 PostgreSQL 的 Ubuntu 主機可使用 `postgres` 包。新安裝選含 DuckDB 的包時無須安裝資料庫服務。若需 OCR，安裝以下套件並設 `OCR_ENABLED=true`：

```sh
sudo apt update
sudo apt install tesseract-ocr tesseract-ocr-chi-tra tesseract-ocr-chi-sim tesseract-ocr-eng
tesseract --list-langs
```

若選用 PostgreSQL，另安裝 PostgreSQL 16 與 [pgvector](https://packages.ubuntu.com/noble/postgresql-16-pgvector)（apt 需啟用 Universe）：

```sh
sudo apt install postgresql-16 postgresql-16-pgvector
sudo systemctl enable --now postgresql
sudo -u postgres psql -X -v ON_ERROR_STOP=1 -d postgres
```

```sql
CREATE ROLE fatfish LOGIN;
\password fatfish
CREATE DATABASE discordbigfatfish OWNER fatfish;
\connect discordbigfatfish
CREATE EXTENSION IF NOT EXISTS vector;
\quit
```

驗證 PostgreSQL 與 pgvector。

```sh
psql -X -h 127.0.0.1 -U fatfish -d discordbigfatfish -W -c "SELECT '[1,0]'::vector;"
```

## 2. 設定 Discord 與模型

1. 在 Discord Developer Portal 建立 Bot，開啟 **Message Content Intent**。先用測試伺服器安裝。邀請時使用 `bot` 與 `applications.commands` scopes，授予 View Channel、Read Message History 和 Send Messages。 [Discord Gateway](https://docs.discord.com/developers/events/gateway#message-content-intent)
2. 公開使用前，在 Developer Portal 填寫隱私政策並提供資料查詢、修改、刪除與違規通報入口。向成員說明頻道記憶會使用其他人的訊息、資料會保存至業務用途結束或提出清理請求，以及有哪些受託服務會收到資料。使用 NSFW 人設前，依 Discord 的年齡限制要求配置應用程式與測試頻道。 [Discord 開發者條款](https://support-dev.discord.com/hc/en-us/articles/8562894815383-Discord-Developer-Terms-of-Service) · [Discord 開發者政策](https://support-dev.discord.com/hc/en-us/articles/8563934450327-Discord-Developer-Policy)
3. 依[安裝與設定](configuration.md)選擇聊天與選用的 embedding 供應商。若啟用備援，頻道前文可能會送到任一已設定的聊天供應商；把這些受託服務納入部署的隱私政策。

啟用 embedding 後，Bot 在資訊不足時可查詢一次同頻道的向量記憶。`MEMORY_MIN_SIMILARITY` 設定最低 cosine similarity（`0` 至 `1`，預設 `0.7`）。舊訊息與手動資料共用最多 5 則合適結果，加入 LLM 前文；空結果或查詢失敗只記入稽核，不把失敗狀態交給後續 LLM，也不在公開回覆提及內部查詢。

`config.json` 的 `rememberAllowedUserIds` 是可寫入參考資料的 Discord user ID 字串清單，預設空清單，不依賴 Discord 管理權限。修改後重啟服務。白名單使用者可直接把文字 DM 給 Bot，或在 Bot DM 使用 `/remember content:參考資料`。DM 匯入是這隻 Bot 在各伺服器、頻道回答時可檢索的共用知識；頻道內 `/remember` 匯入的資料仍維持原有的頻道與年齡限制範圍。每次最多 6000 字元，自動分段後寫入。

既有 PostgreSQL 安裝先用發行包的 `sql/postgres-preflight.sql` 檢查版本，未到 011 時備份後執行 `discord-bot db migrate`。DM 的 `/remember` 須註冊 global 指令；原本有 guild 註冊時也要在原範圍重跑，以清除舊的 Manage Channels 限制。直接貼文字的 DM 匯入不依賴指令註冊。

## 3. 自架 SearXNG（選用）

裝好 Docker 後，依 SearXNG 的容器文件啟動本機服務並開啟 JSON。這個 Bot 使用搜尋結果摘要，搜尋引擎以免金鑰的公開來源為主。 [SearXNG 容器安裝](https://docs.searxng.org/admin/installation-docker.html) · [Hermes Agent 搜尋架構](https://hermes-agent.nousresearch.com/docs/user-guide/features/web-search)

```sh
sudo install -d -m 0755 /etc/discordbigfatfish-searxng
search_secret="$(openssl rand -hex 32)"
sudo tee /etc/discordbigfatfish-searxng/settings.yml >/dev/null <<EOF_SEARCH
use_default_settings: true
server:
  secret_key: "$search_secret"
  limiter: false
search:
  formats: [html, json]
EOF_SEARCH
unset search_secret
sudo docker run -d --name fatfish-searxng --restart unless-stopped \
  -p 127.0.0.1:8888:8080 \
  -v /etc/discordbigfatfish-searxng:/etc/searxng \
  -v fatfish-searxng-cache:/var/cache/searxng \
  docker.io/searxng/searxng:latest
curl -fsS --get 'http://127.0.0.1:8888/search' --data-urlencode 'q=Ubuntu' --data 'format=json'
```

Bot 環境設定填入 `SEARXNG_URL=http://127.0.0.1:8888`。留空時仍可聊天。上游搜尋引擎可能限流，Bot 會記錄空結果與服務失敗。

## 4. 啟動服務

先在下載目錄解壓縮已驗證的 ZIP。把下列 `FILE.zip` 換成實際檔名。每個版本各用一個目錄，保留三份 Markdown 提示詞。專用帳號讀取 release，並對自己的狀態目錄有寫入權限。

```sh
getent passwd fatfish >/dev/null || \
  sudo useradd --system --user-group --home-dir /var/lib/discordbigfatfish --shell /usr/sbin/nologin fatfish
sudo install -d -m 0700 /etc/discordbigfatfish
archive=FILE.zip
release=/opt/discordbigfatfish/releases/${archive%.zip}
work=$(mktemp -d)
unzip -q "$archive" -d "$work"
test ! -e "$release" && sudo install -d -m 0755 "$release" && \
  sudo cp -R "$work/${archive%.zip}/." "$release/"
cd "$release"
test -x bin/discord-bot
./bin/discord-bot version

sudo test -e /etc/discordbigfatfish/bot.env || \
  sudo install -o root -g root -m 0600 .env.example /etc/discordbigfatfish/bot.env
sudoedit /etc/discordbigfatfish/bot.env
# 選用：需要備援或調整進階參數時先建立 JSON。
test -e config.json || sudo install -o root -g fatfish -m 0640 config.example.json config.json
```

在 `config.json` 的 `rememberAllowedUserIds` 填入要授權的 user ID 字串；留空代表沒有人可以寫入。更新 release 時，把舊版的 `config.json` 和你修改過的三份提示詞複製到新目錄，核對服務帳號有讀取權限。

在環境檔填入 `DISCORD_TOKEN`、`DISCORD_TEST_GUILD_ID`、模型設定及自己的 `PRIVACY_POLICY_URL`。DuckDB 預設放在 `/var/lib/discordbigfatfish/bot.duckdb`。若自訂 `SPOOL_DIR` 或 `DUCKDB_PATH`，兩者都要放在服務可寫入的狀態目錄，並使用絕對路徑。用 PostgreSQL 時填 `DATABASE_DRIVER=postgres` 和 `DATABASE_URL`，密碼中的特殊字元需百分比編碼。單機之外的模型與 PostgreSQL 連線應使用 TLS。

```sh
run_release() {
  sudo systemd-run --quiet --wait --pipe --collect \
    -p User=fatfish -p Group=fatfish -p UMask=0077 \
    -p StateDirectory=discordbigfatfish -p CacheDirectory=discordbigfatfish \
    -p EnvironmentFile=/etc/discordbigfatfish/bot.env \
    --setenv=NODE_ENV=production --setenv=SPOOL_DIR=/var/lib/discordbigfatfish/inbox \
    -p "WorkingDirectory=$release" \
    -- "$release/bin/discord-bot" "$@"
}
run_release config check
# 新 PostgreSQL 或 schema 版本未到 011 時，備份後執行：
# run_release db migrate
run_release commands deploy --scope guild --dry-run
run_release commands deploy --scope guild

sudo ln -sfnT "$release" /opt/discordbigfatfish/current
sudo install -m 0644 "$release/deploy/systemd.service" /etc/systemd/system/discordbigfatfish.service
sudo systemd-analyze verify /etc/systemd/system/discordbigfatfish.service
sudo systemctl daemon-reload
sudo systemctl enable --now discordbigfatfish
sudo systemctl status discordbigfatfish --no-pager
sudo journalctl -u discordbigfatfish -n 50 --no-pager
```

在測試伺服器驗收後，可執行 `run_release commands deploy --scope global`。以一般成員和具備「管理頻道」權限的成員分別測試 `/install` 與 `/uninstall`。重複執行兩個指令，確認每次都有稽核紀錄。以一般成員測試 `/help` 的簡介及最下方網站連結，並確認 `/author` 僅回覆 `https://gary05cx.com/`。執行 `/uninstall` 後，確認頻道回到提及或 Reply 才觸發的模式。另測試多人前文與靜默判斷、繁中和粵語回覆、OCR、搜尋，以及年齡限制頻道的審查。使用測試模型或無害的預設拒絕樣本來核對審查與逾時路徑。

### 升級至 Go 與回滾

1. 核對執行檔版本、`bot-profile`、設定與校驗碼。保存現有 `current` 指向、systemd unit 和兩個註冊範圍的 `commands list`。同一 token 只啟動一個版本。
2. 停止舊版。備份 PostgreSQL 或 DuckDB、inbox、環境檔、`config.json` 與人設。先在備份副本驗證新版能讀取資料並重播 spool。
3. PostgreSQL 可用 `psql -X -v ON_ERROR_STOP=1 -f sql/postgres-preflight.sql`，在連線參數內選定目標 DB。版本為 001–011 時直接沿用資料庫。若缺版本（包括只到 010），先在副本驗證，再用 `run_release db migrate` 套用已附的 SQL。DuckDB 於啟動時自行升到版本 2。切換前執行 `run_release db replay-journal`。已入庫未完成的工作會由 Go 恢復。
4. 設 `BOT_MAX_CONCURRENT_TURNS=2`，切換 `current` 和 Go unit，執行 `systemctl daemon-reload` 並啟動。觀察 RAM、CPU、排隊、送達、逾時和 HTTP 429，確認有資源餘量後才試 4 和 8。核對既有指令及其權限，需要時在原範圍執行 `run_release commands deploy`。移除測試指令請依[設定手冊](configuration.md#註冊列出和移除-discord-指令)預覽後按 ID 執行。
5. 回滾時先停 Go。以 Go CLI 重播 inbox，保留切換後的新資料。將 `current` 指回先前驗證過的 Git 版本，安裝該版本的 `deploy/systemd.service`。若要回到 Bun 版，可從 Git 取出 `8f9ca0e`，依該 commit 的 README 準備依賴並驗證 schema。再執行 `systemctl daemon-reload` 並啟動。若註冊曾更動，依保存的各範圍清單恢復所需指令。資料本身受損才用備份還原，並先保存現場副本。

## 5. 稽核與資料維護

多 Bot 的設定與額度請見 [README](../README.md#多隻-bot-共用頻道)。第 007 號遷移新增發話者 bot 標記、佔位完成狀態和持久額度。若資料庫缺少此版本，依上面的升級步驟補齊；版本已到 007 以上時不必為此另行處理。既有 `.env` 可設定 `PEER_BOT_IDS` 和各項額度，白名單留空時不啟用互聊。

`messages.author_is_bot` 區分真人與 bot。`peer_turn_claims` 保存每次獲准評估的真人訊息 ID 與時間；`audit_events` 的 `peer_gate` 會記錄放行或略過原因，例如 `peer_turn_limit`、`peer_cooldown`、`peer_no_recent_human`。限制會先於任何付費模型呼叫，略過結果也會保存至 `turn_log`。清理資料時亦要移除對應的額度紀錄。

`/usage` 依目前設定的路線及模型加總用量。只有單一路線時，會一併計入模型名稱相符但沒有路線 ID 的舊紀錄。Wafer 路線有費率時按一般輸入、快取輸入及輸出估算美元費用，其他路線顯示 token 數。 [Wafer 計費文件](https://docs.wafer.ai/serverless/usage#how-requests-are-billed)

未安裝或已 `/uninstall` 的頻道不會持續記錄一般訊息，真人提及或回覆 Bot 時才保存該次對話。每次真人直接呼叫都會向 Discord 讀取最近最多 20 則前文，實際使用的前文仍保存於 `messages`，即使資料庫已有 20 則舊紀錄也會更新。已安裝頻道維持持續記錄與自動回覆。這項變更不清除既有資料，也不需要新增資料庫遷移；更新程式並重啟服務後生效。

`turn_log` 是稽核彙整（DuckDB view／PostgreSQL 實體表），每則進入處理流程的訊息一列，包含已安裝頻道中略過回覆的訊息，以及未安裝頻道中真人明確提及或回覆 Bot 的訊息。按需讀取的前文不會另外建立輪次。用伺服器、頻道和收訊時的安裝狀態篩選。收訊時建立紀錄，處理結束或中斷時彙整前文、用量、來源和工具，送達後寫入送達結果。

```sql
SELECT *
FROM turn_log
WHERE guild_id = '<SERVER_ID>' AND channel_id = '<CHANNEL_ID>'
  AND installed_at_receipt IS TRUE
ORDER BY logged_at DESC
LIMIT 50;
```

| 資料 | 欄位 |
| --- | --- |
| 收訊時間與身分 | `message_created_at`、`logged_at`、`guild_id`、`channel_id`、`author_id`、`user_nickname`、`message_id`。有伺服器暱稱時使用暱稱，否則使用 Discord 顯示名稱 |
| 輸入與前文 | `input_text`、`context_text`、`context_message_ids`。前文依模型收到的順序呈現，包含該輪提供的 OCR 文字 |
| 決策與審查 | `reply_accepted`、`reply_reason`、`processing_outcome`，以及 `input_review_*`、`output_review_*`。略過與審查拒絕分開，未定案或執行失敗時 `reply_accepted` 為 `NULL` |
| Token | `llm_input_tokens`、`llm_cached_input_tokens`、`llm_uncached_input_tokens`、`llm_output_tokens`、`llm_reasoning_tokens`、`llm_total_tokens`，另有決策、審查、搜尋判斷、生成和 embedding 的欄位 |
| 回覆 | `prepared_reply`、`delivered_reply`、`delivery_outcome`、`delivery_reason`。拒絕文案也可能成功送出 |
| 推理、來源與工具 | `generation_reasoning`、`search_source_urls`、`search_source_titles`、`search_source_snippets`、`model_reported_source_urls`，以及 `tool_names`、`tool_arguments`、`tool_outcomes`、`tool_started_at` |

Token 欄位加總供應商提供的數值，缺少整個指標時保留 `NULL`。供應商省略總量時，若能從已回傳的用量算出，會補上總量。推理 token 是輸出 token 的子集。來源與工具的各組陣列各自按相同順序排列。工具欄涵蓋實際啟動的網路搜尋、OCR、Discord 前文擷取、記憶檢索流程和 embedding。來源另標出模型自行回報採用的網址。推理只取供應商回傳的文字，Discord 只送出公開回覆。這張表及下列明細應由授權管理員在受控環境內查閱。

```sql
SELECT sequence, created_at, stage, outcome, route_id, requested_model
FROM audit_events WHERE turn_id = '<MESSAGE_ID>' ORDER BY sequence;

SELECT stage, reasoning
FROM audit_model_reasoning WHERE turn_id = '<MESSAGE_ID>' ORDER BY sequence, path;

SELECT source_index, title, url, snippet, model_reported_used
FROM audit_search_sources WHERE turn_id = '<MESSAGE_ID>' ORDER BY sequence, source_index;
```

更新前依上節流程停止 Bot 並備份資料庫，再執行 `discord-bot db migrate`。腳本按版本執行第 004 號和第 005 號遷移，把舊的訊息快照與稽核負載拆成有型別的欄位，並用原始模型請求和稽核紀錄回填 `turn_log`。舊紀錄缺少的欄位可保留 `NULL`。舊審查拒絕若只有判定，會顯示通用拒絕代碼。版本已套用時，重跑腳本會跳過該版本。

`command_log` 每個 Bot 收到的 slash command 一列，包含 `/install`、`/uninstall`、`/help`、`/author`、`/usage` 和 `/remember`。用 `outcome` 和 `result_code` 查詢成功、設定已是所需狀態、權限拒絕、用量為空或執行失敗。安裝指令的 `setting_changed` 與 `installed_after` 分別記錄是否改變設定及執行後的狀態。`occurred_at` 是 Discord 互動時間，`completed_at` 是 Bot 確定處理結果的時間。

```sql
SELECT occurred_at, completed_at, guild_id, channel_id, actor_id, user_nickname,
       command_name, outcome, result_code, setting_changed, installed_after,
       reply_text, reply_status, interaction_id
FROM command_log
WHERE guild_id = '<GUILD_ID>' AND channel_id = '<CHANNEL_ID>'
ORDER BY occurred_at DESC
LIMIT 50;
```

`/remember` 的原文保存在 `command_log.input_text`，分段與向量保存在 `manual_memories`。 DM 文字匯入的紀錄 ID 為 `dm:訊息ID`；DM 匯入資料的 `channel_id`、`epoch` 為空，表示這隻 Bot 的共用知識。以 `audit_events.command_interaction_id` 篩選 embedding 與寫入稽核，並透過 `audit_event_fields` 讀取有型別的請求、回應及用量。清理指令紀錄時亦要移除該次手動資料和指令稽核；其他對話中引用過的副本仍需另行清理。

`reply_text` 是送出前記下的回覆文字。`reply_status = 'sent'` 表示 Discord 已確認送出，`failed` 表示 Discord 明確拒絕，`unknown` 表示無法確認送達。第 006 號遷移會從 `channel_installation_events` 回填既有安裝紀錄，當時未保存的暱稱、回覆和送達狀態保留 `NULL`。Bot 重啟後會補記已寫入安裝歷史的設定結果，並將其餘尚未定案的指令標記為 `interrupted`。這張表包含只有執行者可見的指令回覆，應由授權管理員查閱。

`journalctl` 顯示服務狀態與錯誤代碼。資料庫暫時無法寫入時，已收到的事件保存在 `/var/lib/discordbigfatfish/inbox`，復原後依序入庫。佇列上限為 256 MiB，保留其中 16 MiB 給正在處理的稽核。監控磁碟容量、`journal_full`、`journal_flush_failed` 和 `delivery_unknown`。Bot 離線期間以 Discord 實際補送的事件為準。回覆時也會在權限允許下按需讀取近期前文。

資料由管理員按用途和請求清理。若要整個清理受影響頻道，先停止服務並檢查佇列是否已補存。佇列仍有檔案時，先修復資料庫，再於服務停止時執行：

```sh
sudo systemctl stop discordbigfatfish
run_release db replay-journal
```

依使用者 ID、訊息 ID 或指令互動 ID 核對 `messages`、`audit_events` 和 `command_log`，確認要清除的頻道。以下 PostgreSQL 做法會移除該頻道所有對話與稽核，包含其他人的對話及引用的前文。請在交易內先驗證頻道 ID 和影響範圍。刪除 `channels` 也會移除 `/install` 設定。

```sql
BEGIN;
DELETE FROM command_log WHERE channel_id = '<CHANNEL_ID>';
DELETE FROM turns WHERE channel_id = '<CHANNEL_ID>';
DELETE FROM messages WHERE channel_id = '<CHANNEL_ID>';
DELETE FROM channels WHERE id = '<CHANNEL_ID>';
COMMIT;
```

DuckDB 沒有上述的連帶刪除。停止 Bot 並確認佇列已入庫後，可用 DuckDB CLI 開啟檔案。請先備份，再在同一個交易按依賴順序清理，例如清理整個頻道：

```sql
BEGIN;
CREATE TEMP TABLE purge_turns AS SELECT id FROM turns WHERE channel_id = '<CHANNEL_ID>';
CREATE TEMP TABLE purge_messages AS SELECT id FROM messages WHERE channel_id = '<CHANNEL_ID>';
CREATE TEMP TABLE purge_commands AS SELECT interaction_id FROM command_log WHERE channel_id = '<CHANNEL_ID>';
CREATE TEMP TABLE purge_events AS
  SELECT id FROM audit_events WHERE turn_id IN (SELECT id FROM purge_turns)
    OR command_interaction_id IN (SELECT interaction_id FROM purge_commands);
DELETE FROM audit_event_fields WHERE event_id IN (SELECT id FROM purge_events);
DELETE FROM audit_events WHERE id IN (SELECT id FROM purge_events);
DELETE FROM peer_turn_claims WHERE channel_id = '<CHANNEL_ID>';
DELETE FROM channel_summaries WHERE channel_id = '<CHANNEL_ID>';
DELETE FROM message_embeddings WHERE message_id IN (SELECT id FROM purge_messages);
DELETE FROM message_attachments WHERE message_id IN (SELECT id FROM purge_messages);
DELETE FROM manual_memories WHERE interaction_id IN (SELECT interaction_id FROM purge_commands);
DELETE FROM command_log WHERE interaction_id IN (SELECT interaction_id FROM purge_commands);
DELETE FROM channel_installation_events WHERE channel_id = '<CHANNEL_ID>';
DELETE FROM turns WHERE id IN (SELECT id FROM purge_turns);
DELETE FROM messages WHERE id IN (SELECT id FROM purge_messages);
DELETE FROM channels WHERE id = '<CHANNEL_ID>';
COMMIT;
```

若只清理一筆 DuckDB 的手動資料，以 `interaction_id` 定位，再依序清理相關的 `audit_event_fields`、`audit_events`、`manual_memories` 和 `command_log`。依同一刪除請求處理已發到 Discord 的回覆及加密備份，並記下備份還原時必須重套的刪除。確認待刪歷史訊息已在 Discord 上刪除，或維持 Bot 對該頻道的讀取停用，避免按需讀取時重新匯入。更新或停用第三方受託服務時，依隱私政策處理其留存資料。

### PostgreSQL 備份與還原

使用目標資料庫的帳號與連線設定，將 dump 寫入私有目錄。連線密碼使用互動輸入或權限為 0600 的 `.pgpass`。以下範例先還原到新的隔離資料庫，再檢查版本和資料量。

```sh
umask 077
pg_dump -h db.example.internal -p 5432 -U bot_role -d bot_db -Fc -f bot-before-go.dump
createdb -h db.example.internal -p 5432 -U restore_role bot_restore_check
pg_restore --exit-on-error --single-transaction -h db.example.internal -p 5432 \
  -U restore_role -d bot_restore_check bot-before-go.dump
psql -X -h db.example.internal -p 5432 -U restore_role -d bot_restore_check \
  -v ON_ERROR_STOP=1 -f sql/postgres-preflight.sql
```

### DuckDB 備份

正常停止服務後備份 `/var/lib/discordbigfatfish/bot.duckdb`、`inbox` 及部署設定；自訂路徑時以實際設定為準。若仍有資料庫的 `.wal` 檔，一併保存。還原時維持 Bot 帳號可讀寫、其他帳號不能存取。若只需查詢，停機後可用 `duckdb -readonly /var/lib/discordbigfatfish/bot.duckdb` 執行本頁的 SELECT。
