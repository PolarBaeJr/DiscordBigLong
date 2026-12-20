# DiscordBigFatFish

在 Discord 伺服器文字頻道聊天的龍叔。直接提及或回覆 Bot 可以呼叫它。管理員執行 `/install` 後，Bot 也會看同頻道的近期對話，自行決定何時回覆。

此 repo 含這隻 Bot 的 Go／Disgo 程式、人設和部署檔。 [Go 程式入口](cmd/discord-bot/main.go)

- 所有成員可用 `/help` 查看簡介、使用方式及 [Bot 網站](https://ai-discord-bot.gary05cx.com/)，或用 `/author` 取得 [作者網站](https://gary05cx.com/)。
- 未執行 `/install` 或已執行 `/uninstall` 的頻道，平常不記錄訊息。只有真人提及或回覆 Bot 時，才保存該次對話、向 Discord 讀取最近最多 20 則訊息作為前文，並保存實際使用的前文與處理紀錄。每次呼叫都會更新近期前文。
- 管理員可用 `/uninstall` 關閉頻道的持續記錄與自動回覆，改為提及或回覆 Bot 才觸發。先前的聊天紀錄仍保留並可用於前文。
- 伺服器成員可用 `/usage` 私下查詢各模型的用量。Wafer Serverless 路線有現行費率時，也會顯示美元費用估算。
- 一般頻道使用龍叔人設，年齡限制頻道對輸入和候選回覆各做一次審查。
- DuckDB 或 PostgreSQL 保存對話、實際前文和處理記錄。`turn_log` 每則進入處理流程的訊息一列，彙整決策、用量、回覆、來源和工具；按需讀取的前文保存於 `messages`。可啟用向量語意檢索補充較早的同頻道訊息。
- 每個一般頻道自動維護一份較早對話的滾動摘要，回覆時連同近期前文一併作為背景；年齡限制頻道不產生也不使用摘要。設定見[安裝與設定](docs/configuration.md#頻道摘要)。
- `command_log` 每個 slash command 一列，記錄執行者、位置、時間、結果及回覆送達狀態。
- 網路搜尋使用自架 SearXNG。圖片在本機以 Tesseract 讀取繁中、簡中和英文文字。

## 開始使用

解壓這隻 Bot 的 Go 發行包，進入含有 `bot-profile` 和三份人設的目錄。首次安裝才複製 `.env.example`，填寫 Discord Token、測試伺服器 ID 和模型設定。選 `LLM_PROVIDER` 即可套用 API 位址。新安裝預設用 DuckDB，首次啟動會自動建立資料庫。

```sh
cp .env.example .env
# 填寫 .env 後執行。Windows PowerShell 使用 .\bin\discord-bot.exe。
./bin/discord-bot config check
./bin/discord-bot commands deploy --scope guild --dry-run
./bin/discord-bot commands deploy --scope guild
./bin/discord-bot run
```

[安裝與設定](docs/configuration.md)包含下載驗證、Go 建置、指令註冊和移除，以及模型、DuckDB 和 PostgreSQL 設定。[Ubuntu 部署](docs/ubuntu.md)涵蓋 systemd、備份、遷移及回滾。

每隻 Bot 的 `BOT_MAX_CONCURRENT_TURNS` 預設為 `8`，允許 `1–8`。獨立問題可以同時處理，各自回覆原訊息。同一人在同頻道的請求及明確引用未完成回答的追問依序處理。部署時從 `2` 開始量測，逐步提高。設定為 `1` 可使用舊版的處理順序。

## 按需查詢向量記憶

設定 `EMBEDDING_PROVIDER` 或 `EMBEDDING_BASE_URL`，再填 `EMBEDDING_MODEL` 後，Bot 會繼續為本次訊息及缺少向量的近期前文建立 embedding。回答時若遇到不知道的資訊或現有前文不足，LLM 可提出一次 `memory_query`；資訊足夠時直接回答，不查詢舊記憶。

聊天歷史及頻道匯入資料限同頻道、同歷史範圍；DM 匯入是這隻 Bot 跨頻道使用的共用知識。所有檢索都限定相同 embedding 模型與維度，舊訊息和手動資料預設合計最多 5 則。`MEMORY_MIN_SIMILARITY` 控制最低 cosine similarity，預設 `0.7`，可設定為 `0` 至 `1`；低於門檻的資料不會送入 LLM。這是相似度篩選，不是內容正確性的保證。

有合適結果時，將其加入前文後回答。空結果、embedding 失敗或向量查詢錯誤時，後續 LLM 只收到原本前文，不附上失敗狀態或結果。回覆不提及內部記憶查詢及其成敗。查詢、結果 ID、失敗狀態與實際使用的前文仍保存於內部稽核；年齡限制頻道會再審查加入記憶後的前文。公開網路搜尋維持獨立的許可檢查。

## 手動加入參考資料

在專案根目錄的 `config.json` 填入可寫入資料的 Discord **user ID 字串**：

```json
{
  "rememberAllowedUserIds": ["123456789012345678", "234567890123456789"]
}
```

把範例 ID 換成要授權的帳號。預設清單為空，沒有任何人可寫入；檔案不存在或缺少此欄位時也預設不開放。無效 JSON 或不合法的 ID 會令啟動失敗。只比對 user ID，Discord 管理員、伺服器擁有人及身分組沒有自動通行。修改後重啟 Bot；更新 release 時保留已設定的 `config.json`。

白名單使用者有兩種 DM 輸入方式：直接把文字資料私訊給 Bot，或在 Bot 私訊執行：

```text
/remember content:集合地點是車站東門，活動時間是星期六下午三點。
```

白名單使用者的純文字 DM 會直接作為資料匯入，不會走一般聊天生成。未授權者的普通 DM、bot 及 webhook 訊息不處理；未授權的 `/remember` 會回覆拒絕。也支援在伺服器文字頻道使用 `/remember`，不需要「管理頻道」權限或 `/install`，且不會開啟自動回覆。

DM 匯入的資料是這隻 Bot 的共用知識，可供它在不同伺服器及頻道的公開回答檢索。伺服器頻道內匯入的資料仍限該頻道及當前的年齡限制範圍。每隻 Bot 使用自己的資料庫與設定檔。

每次接受最多 6000 字元，自動分成最多 700 字元、相鄰重疊 100 字元的片段並產生 embedding，全部成功後才寫入 `manual_memories`。手動資料不混入最近 20 則聊天；按需命中時才以 `knowledge` 參考資料交給 LLM，與舊訊息共用相似度門檻及總共 5 則結果的上限。需要先啟用 embedding；更換端點或模型後，既有向量不會自動重新計算。

完整輸入保存在 `command_log.input_text`；embedding 請求、回應、用量與寫入結果，以 `audit_events.command_interaction_id` 連到指令。普通 DM 匯入使用 `dm:訊息ID` 作為紀錄 ID。重複的 interaction 或 DM 訊息不會重複入庫。清理指令紀錄時也要處理該次手動資料、指令稽核，以及其他對話採用過的副本。請依[資料維護](docs/ubuntu.md#5-稽核與資料維護)操作。

部署時依資料庫版本決定是否執行 `./bin/discord-bot db migrate`，填好 `config.json`，並執行 `./bin/discord-bot commands deploy --scope global`。若原先另有 guild 指令，也在原範圍重新註冊所需指令。DM 斜線指令需要 global 註冊；直接貼文字的 DM 匯入不依賴斜線指令註冊。[Discord 指令使用情境](https://docs.discord.com/developers/interactions/application-commands#interaction-contexts)

## 多隻 Bot 共用頻道

每隻 Bot 各自使用獨立的 Discord application、資料庫、環境設定、spool 目錄和 systemd 服務。讓每隻 Bot 在目標頻道各自執行 `/install`（Discord 的指令選單會顯示所屬 application）。各 Bot 獨立判斷是否回答真人，所以同一個問題可以同時由多隻回答，沒有搶答鎖。

在每隻 Bot 的 `PEER_BOT_IDS` 填入要互聊的其他 Bot 的 Discord **使用者 ID**，以逗號分隔。這會讓它們看見彼此的完成回覆作為前文；其他 bot 和 webhook 不會觸發互聊。留空時停用。它們可以共用同一個本機 SearXNG，但不要共用資料庫或 spool。

預設每隻 Bot 在每個頻道、每則真人訊息後，最多**評估一次**其他 Bot 的訊息，頻道內另有 60 秒冷卻，而且 120 秒內必須有真人訊息。略過、失敗和審查拒絕也會消耗該次評估，不會重試燒 token。額度會存在資料庫，重啟後仍有效；超額時在組前文、embedding、OCR 和 LLM 前直接停止。使用預設值時，每隻 Bot 對一則真人訊息最多產生一次普通回覆及一次 bot 互聊評估；評估可能保持沉默。

可用 `PEER_MAX_TURNS_PER_HUMAN`（0–3，0 關閉互聊）、`PEER_COOLDOWN_SECONDS`（1–3600）、`PEER_HUMAN_WINDOW_SECONDS`（1–600）調整。真人直接提及或回覆 Bot 仍必須回答；Bot 的提及和回覆都受上述限制，且只在已安裝頻道處理。已安裝頻道的 `Thinking` 佔位會記錄但不觸發，編輯成正式答案後才評估一次。已安裝頻道中未觸發回覆的真人與白名單 bot 訊息也會保存；未安裝頻道的白名單 bot 訊息不會單獨記錄或觸發，仍可能在真人呼叫時作為前文讀取。

人格仍由 `systemPrompt.md` 和 `system18Prompt.md` 提供。程式補上臺灣繁中／香港粵語選擇、發話者辨識和克制互聊的提示。

## 推理與失敗復原

各階段分別控制推理，避免聊天用的高推理設定耗盡插話判斷或審查的輸出額度。以下是自訂 API 的預設值。供應商 preset 預設省略各階段的推理參數；可用環境變數或 [JSON](docs/configuration.md#設定備用供應商與參數) 調整。

| 階段 | 推理設定 | 每次請求輸出上限 | 逾時上限 |
| --- | --- | --- | --- |
| 插話判斷、搜尋許可 | `LLM_CONTROL_EFFORT=none` | `LLM_CONTROL_MAX_TOKENS=1024` | 30 秒 |
| 輸入、輸出審查 | `LLM_REVIEW_EFFORT=low` | `LLM_REVIEW_MAX_TOKENS=2048` | 60 秒 |
| 草稿、正式回答 | `LLM_EFFORT=low` | `LLM_MAX_OUTPUT_TOKENS=4096` | `LLM_TIMEOUT_MS=90000`，預設 90 秒 |

`LLM_TIMEOUT_MS` 是各階段的共同逾時天花板，調低時判斷與審查也會跟著調低。Token 上限包含供應商計入的推理與正文。`LLM_EFFORT=high` 只影響草稿與回答，不影響控制或審查。供應商不支援 `reasoning_effort` 時，將對應的 effort 設成 `provider` 以省略該參數。

每階段、每條路線由 `LLM_MAX_ATTEMPTS` 或 JSON 的 `maxAttempts` 限制為一至兩次請求，預設兩次。截斷或格式不符時，使用原始前文重新要求簡短的完整 JSON，生成及審查的高推理降為 `low`，插話／搜尋判斷降為 `none`；每次仍遵守原有 token 上限。`429`、`5xx`、逾時和網路故障也最多重試一次，與格式重試共用兩次總額度。`Retry-After` 超過 5 秒時直接記錄失敗，不提早重試或長時間佔住 worker；其他 `4xx` 不重試。

只有草稿或回答可取回輸出開頭已完整閉合、且通過欄位驗證的 JSON 物件，捨棄其後的異常續寫；不補字、不猜測半截 JSON，也不從前置推理文字中擷取。審查、插話與搜尋許可必須正常結束並通過完整 JSON 驗證。復原後的回答仍會經過公開文字清理及 NSFW 輸出審查。

每次模型請求前（包含重試和切換供應商）都重新確認頻道範圍及安裝狀態。一般對話的所有嘗試請求、原始回應、推理與用量都保留（`/catchup` 例外：僅保存模型與用量等中繼資料，不保存摘要或模型輸入正文）；`invalid`、`retry`、`recovered` 事件附上原因與次數。HTTP 失敗另保存供應商錯誤正文、request ID 與重試等待時間，`/usage` 會計入每次已回傳的用量。備援路線及冷卻設定見[安裝與設定](docs/configuration.md#設定備用供應商與參數)。


## License

Copyright (C) 2026 Gary05CX

This program is free software under the GNU General Public License v3.0 (SPDX: GPL-3.0-only). See [LICENSE](LICENSE) for the full terms.
