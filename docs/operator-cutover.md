# 私人部署交接

助手不會 SSH 到操作員提供的 `100.83.136.52`，亦不會修改該主機。只有已授權的唯讀 PostgreSQL 檢查可由助手進行。備份、資料庫寫入、Discord 指令註冊、systemd 切換和回滾由操作員執行。正式位址、設定及連線憑證只供私人交接使用。

## 服務與順序

| 順序 | 服務／PostgreSQL 資料庫 | Unix 帳號 | 預設維護順序 |
| --- | --- | --- | --- |
| 1 | discordsennchan | sennchan | 先在測試伺服器用獨立 token 驗收 |
| 2 | discordkurone | kurone | 小千穩定後切換 |
| 3 | discordbigfatfish | fatfish | 前兩隻穩定後切換 |

三隻線上 PostgreSQL 上次唯讀查驗皆為 001–010。頻道摘要需要第 011 號遷移（新增 `channel_summaries`），由操作員在停服務並備份後執行 `db migrate`；未到 011 時新版不會啟動。將發行包的 `sql/postgres-preflight.sql` 分別跑一次，確認資料庫名稱及版本；資料庫版本對照見 [資料庫版本](database-versions.md)。

## 每隻切換

1. 從各 Bot 自己的 repo 取得對應版本的發行包，驗 SHA-256，記下 `readlink /opt/<service>/current`、unit 原本的路徑及實際環境檔。記下現行部署的 Git commit，並確認它支援 schema 010。套用 011 後，只認得 010 的舊版會因版本記錄較新而拒絕啟動。從該應用分別保存 global 及已用 guild 的 `commands list`。
2. 在測試伺服器驗六個指令、一般成員 `/usage`、兩種要保留順序的追問和八則獨立請求。用相同模型、提示和設定，先比對原版與新版的單工結果。不要使用正式 token 同時啟動兩套程序。
3. 停舊版並確認服務已停止。備份原資料庫、環境檔、JSON、人設、unit 和 spool。PG 版本為 001–010 時執行 `db migrate` 升到 011；已到 011 則不必再執行。執行 `db replay-journal` 讓所有已收事件落盤，再看唯讀預檢報表。仍有 `queued`、`ready` 或 `sending` 時保留，由原狀態恢復。
4. 按每隻的 [Ubuntu 手冊](ubuntu.md)安裝 unit、切換 `current`，設 `BOT_MAX_CONCURRENT_TURNS=2` 並啟動。用 `systemctl status`、`journalctl` 以及 `systemctl show <service> -p MemoryCurrent -p MemoryPeak -p CPUUsageNSec` 記錄尖峰。逐步試 4 和 8，對照相同流量下的入庫至開始時間、送達、逾時和 429。若有 OOM、持續 swap、配額或送達惡化，降回上一個穩定值。
5. 回滾時停 Go，重播事件，從 Git 取出先前的部署 commit，驗證資料庫與 spool 後切回該版本的 `current` 和 unit。切換後的新資料保留，只有資料受損時才按備份還原程序操作。曾變更 Discord 註冊時，按先前清單核對後逐條恢復。未變更的註冊可直接沿用。

## 同主機量測

先在測試頻道記錄原版的單工基準，再分別以 Go 的 `1`、`2`、`4`、`8` 各跑一輪。使用相同模型路線、提示、附件設定、獨立真人請求數和抵達節奏。每輪用不同時間窗。先量單隻，再在三隻同開時重測。記錄每隻服務及主機的總 RAM、峰值 RAM、CPU 差值和 swap。比較兩版單工時的常駐 RAM。再比較排隊和送達延遲、429、錯誤數及 OOM，決定上線值。

以下查詢使用既有稽核，可在各 PostgreSQL 資料庫量測，不新增資料表。連線後用 `\set start_utc '2026-11-17T10:00:00Z'` 和 `\set end_utc '2026-11-17T10:10:00Z'` 換成實際 UTC 時間窗。待該輪所有請求結束再執行。

```sql
BEGIN READ ONLY;

WITH samples AS (
  SELECT t.message_id, t.logged_at, t.message_created_at, t.state,
         min(a.created_at) FILTER (WHERE a.stage = 'turn' AND a.outcome = 'started') AS started_at,
         min(a.created_at) FILTER (WHERE a.stage = 'delivery' AND a.outcome = 'sent') AS sent_at,
         count(*) FILTER (WHERE a.outcome = 'rate_limited' OR EXISTS (
           SELECT 1 FROM audit_event_fields f
           WHERE f.event_id = a.id AND f.path = ARRAY['code'] AND f.text_value = 'provider_http_429'
         )) AS rate_limited
  FROM turn_log t LEFT JOIN audit_events a ON a.turn_id = t.message_id
  WHERE t.logged_at >= :'start_utc'::timestamptz AND t.logged_at < :'end_utc'::timestamptz
    AND t.trigger IN ('mention', 'reply')
  GROUP BY t.message_id, t.logged_at, t.message_created_at, t.state
)
SELECT count(*) AS turns,
       count(sent_at) AS sent,
       count(*) FILTER (WHERE state IN ('failed', 'delivery_failed', 'delivery_unknown', 'interrupted')) AS failures,
       coalesce(sum(rate_limited), 0) AS rate_limited,
       percentile_cont(0.95) WITHIN GROUP (ORDER BY started_at - logged_at) AS queue_p95,
       percentile_cont(0.95) WITHIN GROUP (ORDER BY sent_at - message_created_at) AS delivery_p95
FROM samples;

COMMIT;
```
