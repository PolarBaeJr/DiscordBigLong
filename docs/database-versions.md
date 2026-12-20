# 資料庫版本與切換前檢查

頻道摘要新增 PostgreSQL `011` 和 DuckDB `002`，兩者都只建立 `channel_summaries` 一張表，不改動既有資料。不要將同一份資料庫或 inbox 同時交給兩個 bot 程序。既有 PostgreSQL 不需要搬檔或匯入資料，但必須由操作員在備份後執行 `discord-bot db migrate` 升到 `011`，否則新版拒絕啟動。DuckDB 在啟動時自行升級。

發行包的 `sql/postgres-preflight.sql` 只讀。對每個 PostgreSQL 資料庫執行：

```sh
psql -X -h db.example.internal -p 5432 -U bot_role -d bot_db \
  -v ON_ERROR_STOP=1 -f sql/postgres-preflight.sql
```

核對資料庫名稱、`pgvector_version` 和版本陣列。已到 `{1,2,3,4,5,6,7,8,9,10,11}` 時直接使用原資料庫；停在 `10` 時備份後執行 `discord-bot db migrate`。若缺少 `vector`，由資料庫管理員在目標資料庫啟用後再檢查。對於有缺號或高於 `011` 的版本，保留現場和備份，先釐清是哪個 release 寫入，切勿手動補版本記錄。

| PostgreSQL 版本 | 用途 |
| --- | --- |
| 001 | 頻道、訊息、佇列、向量、稽核 |
| 002 | 頻道安裝事件 |
| 003 | Thinking 佔位狀態 |
| 004 | 關聯稽核與欄位 |
| 005 | 單則對話的彙總記錄 |
| 006 | Discord 指令稽核 |
| 007 | bot 互聊與持久額度 |
| 008 | 手動參考資料 |
| 009 | DM 共用資料 |
| 010 | 模型路線及要求的模型名稱 |
| 011 | 頻道滾動摘要 |

例如從 `007` 升級時，發行包的 `sql/migrations/` 已包含 `008-manual-memory.sql`、`009-dm-memory.sql`、`010-model-routes.sql`、`011-channel-summaries.sql`。停服務與備份後，以相同資料庫設定執行 `discord-bot db migrate`。CLI 在交易內取得鎖，依序執行 SQL 並記錄版本，遇到錯誤整筆交易回滾。先在還原的副本驗證，再處理正式資料庫。回查版本與待處理數，確認沒有因切換遺漏訊息。

DuckDB 用 `SELECT version FROM bot_migrations ORDER BY version;` 確認為 `1`、`2`。新檔會自動載入 `sql/duckdb/` 的全部版本；只有 `1` 的既有檔在啟動時自動套用 `002-channel-summaries.sql`，升級前先備份。升級後的檔案不能再交給只認得 `1` 的舊版。用同一引擎版本驗證備份，停止程序後備份 `.duckdb` 及如有的 `.wal`，並保存 inbox 和設定。從 Git 回滾時，先驗證目標版本可讀取現有資料庫與 spool。
