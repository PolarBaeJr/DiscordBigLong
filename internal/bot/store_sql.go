package bot

// PostgreSQL and DuckDB queries share the persisted schema. Only dialect-specific casts, locking and
// vector expressions are substituted by the Store.
const (
	qObserve = `INSERT INTO channels (id, guild_id, adult, observed_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (id) DO UPDATE SET
  epoch = channels.epoch + (channels.adult <> excluded.adult AND
    excluded.observed_at >= channels.observed_at)::integer,
  history_after = CASE WHEN channels.adult <> excluded.adult AND
    excluded.observed_at >= channels.observed_at THEN $5::timestamptz
    ELSE channels.history_after END,
  adult = CASE WHEN excluded.observed_at >= channels.observed_at THEN excluded.adult ELSE channels.adult END,
  observed_at = greatest(channels.observed_at, excluded.observed_at)
RETURNING id AS channel_id, guild_id, adult, epoch, observed_at, history_after`
	qAddMessage = `INSERT INTO messages (id, channel_id, epoch, author_id, author_name, role, content, created_at, reference_id, ocr, author_is_bot)
VALUES ($1, $2, $3, $4, $5,
  $6, $7, $8, $9, $10,
  $11)
ON CONFLICT (id) DO NOTHING RETURNING id`
	qAddAttachment = `INSERT INTO message_attachments
      (message_id, position, id, filename, url, content_type, bytes, width, height)
      VALUES ($1, $2, $3, $4, $5,
        $6, $7, $8, $9)`
	qAddAudit = `INSERT INTO audit_events (id, turn_id, command_interaction_id, stage, outcome, route_id, requested_model)
      VALUES ($1, $2, $3, $4, $5, $6, $7)`
	qDuckFields = `INSERT INTO audit_event_fields
          (event_id, ordinal, path, value_type, text_value, number_value, boolean_value, vector_values)
          WITH RECURSIVE tree AS MATERIALIZED (SELECT * FROM json_tree($1::JSON)),
          fields(id, path, kind, value) AS (
            SELECT id, []::TEXT[], lower(type), value FROM tree WHERE parent IS NULL
            UNION ALL
            SELECT t.id, list_append(f.path, t.key),
              CASE WHEN $2 = 'embedding' AND len(f.path) = 2 AND f.path[1] = 'data'
                AND t.key = 'embedding' AND t.type = 'ARRAY'
                AND NOT EXISTS (SELECT 1 FROM json_each(t.value) WHERE type NOT IN ('DOUBLE', 'BIGINT', 'UBIGINT'))
              THEN 'embedding' ELSE lower(t.type) END, t.value
            FROM fields f JOIN tree t ON t.parent = f.id WHERE f.kind IN ('array', 'object')
          )
          SELECT $3::UUID, row_number() OVER (ORDER BY id), path,
            CASE WHEN kind = 'varchar' THEN 'string' WHEN kind IN ('double', 'bigint', 'ubigint') THEN 'number' ELSE kind END,
            CASE WHEN kind = 'varchar' THEN json_extract_string(value, '$') END,
            CASE WHEN kind IN ('double', 'bigint', 'ubigint') THEN value::TEXT END,
            CASE WHEN kind = 'boolean' THEN value::BOOLEAN END,
            CASE WHEN kind = 'embedding' THEN value::DOUBLE[] END
          FROM fields WHERE len(path) > 0 OR value::TEXT <> '{}'`
	qPgFields      = `SELECT write_audit_fields($1, $2, $3::text::jsonb)`
	qRefresh       = `SELECT refresh_turn_log($1)`
	qInstalled     = `SELECT id FROM channels WHERE installed_at IS NOT NULL`
	qLockPeer      = `SELECT pg_advisory_xact_lock(hashtextextended($1, 7))`
	qChannelActive = `SELECT
        installed_at <= $1::timestamptz AND epoch = $2 AS active
        FROM channels WHERE id = $3`
	qPeerHuman = `SELECT m.id FROM messages m JOIN channels c ON c.id = m.channel_id
        WHERE m.channel_id = $1 AND m.epoch = $2
          AND NOT m.author_is_bot AND m.role = 'user' AND m.id::__ID_TYPE__ < $3::__ID_TYPE__
          AND m.created_at >= c.installed_at
          AND m.created_at >= now() - $4 * interval '1 second'
          AND m.created_at <= now()
        ORDER BY m.id::__ID_TYPE__ DESC LIMIT 1`
	qPeerBudget = `SELECT
        (SELECT count(*)::integer FROM peer_turn_claims WHERE channel_id = $1
          AND epoch = $2 AND human_message_id = $3) AS used,
        EXISTS (SELECT 1 FROM peer_turn_claims WHERE channel_id = $4
          AND claimed_at > now() - $5 * interval '1 second') AS cooling`
	qReservePeer = `INSERT INTO peer_turn_claims (turn_id, channel_id, epoch, human_message_id)
        VALUES ($1, $2, $3, $4)
        ON CONFLICT DO NOTHING RETURNING turn_id`
	qUsage = `WITH responses AS (
  SELECT lower(COALESCE(e.requested_model, fields.model)) = lower($1) AS same_model,
    fields.input, COALESCE(fields.cached, '0') AS cached, fields.output
  FROM audit_events e
  CROSS JOIN LATERAL (
    SELECT
      max(text_value) FILTER (WHERE path = ARRAY['model']) AS model,
      max(coalesce(number_value::text, text_value))
        FILTER (WHERE path IN (ARRAY['usage', 'prompt_tokens'], ARRAY['usage', 'input_tokens'])) AS input,
      coalesce(
        max(coalesce(number_value::text, text_value, nullif(value_type, 'null'))) FILTER (WHERE path IN
          (ARRAY['usage', 'prompt_tokens_details', 'cached_tokens'], ARRAY['usage', 'input_tokens_details', 'cached_tokens'])),
        max(coalesce(number_value::text, text_value)) FILTER (WHERE path = ARRAY['usage', 'prompt_cache_hit_tokens'])
      ) AS cached,
      max(coalesce(number_value::text, text_value))
        FILTER (WHERE path IN (ARRAY['usage', 'completion_tokens'], ARRAY['usage', 'output_tokens'])) AS output
    FROM audit_event_fields WHERE event_id = e.id
  ) fields
  WHERE e.outcome = 'received'
    AND ($2::text IS NULL OR e.route_id = $3
      OR ($4 AND e.route_id IS NULL))
    AND e.stage IN ('decide', 'filter_input', 'filter_output', 'draft', 'search_gate', 'answer', 'catchup', 'catchup_map', 'catchup_reduce', 'summary')
), tokens AS (
  SELECT same_model,
    CASE WHEN input ~ '^[0-9]{1,18}$' THEN input::bigint END AS input,
    CASE WHEN cached ~ '^[0-9]{1,18}$' THEN cached::bigint END AS cached,
    CASE WHEN output ~ '^[0-9]{1,18}$' THEN output::bigint END AS output
  FROM responses
), metered AS (
  SELECT *, same_model AND cached <= input AND output IS NOT NULL AS matched FROM tokens
)
SELECT (count(*) FILTER (WHERE matched))::float8 AS matched,
  COALESCE(sum(input - cached) FILTER (WHERE matched), 0)::float8 AS uncached,
  COALESCE(sum(cached) FILTER (WHERE matched), 0)::float8 AS cached,
  COALESCE(sum(output) FILTER (WHERE matched), 0)::float8 AS output
FROM metered`
	qInsertInstallation = `INSERT INTO channel_installation_events (interaction_id, guild_id, channel_id, actor_id, action, occurred_at)
VALUES ($1, $2, $3, $4,
  $5, $6)
ON CONFLICT DO NOTHING RETURNING interaction_id`
	qInstalledChannel = `SELECT installed_at IS NOT NULL AS enabled FROM channels WHERE id = $1`
	qSetInstallation  = `UPDATE channels
        SET installed_at = $1,
            installed_by = $2
        WHERE id = $3 AND (installed_at IS NOT NULL) <> $4 RETURNING id`
	qMarkInstallation = `UPDATE channel_installation_events SET changed = true WHERE interaction_id = $1`
	qReceipt          = `INSERT INTO journal_receipts VALUES ($1)
        ON CONFLICT DO NOTHING RETURNING id`
	qCommandReceived = `INSERT INTO command_log (
          interaction_id, guild_id, channel_id, actor_id, user_nickname, command_name, occurred_at, outcome, input_text
        ) VALUES ($1, $2, $3,
          $4, $5, $6, $7, 'received',
          $8)
          ON CONFLICT (interaction_id) DO NOTHING`
	qCommandResult = `UPDATE command_log SET outcome = $1, result_code = $2,
          completed_at = $3, reply_text = $4,
          reply_status = $5,
          setting_changed = $6,
          installed_after = $7
          WHERE interaction_id = $8 AND outcome = 'received'`
	qCommandReply = `UPDATE command_log SET reply_status = $1
          WHERE interaction_id = $2 AND reply_status = 'pending'`
	qSeenTurn        = `SELECT id, peer_pending FROM turns WHERE id = $1 __ROW_LOCK__`
	qEditPeerMessage = `UPDATE messages SET content = $1, reference_id = $2
            WHERE id = $3`
	qEditPeerTurn = `UPDATE turns SET peer_pending = false, trigger = $1,
            state = $2, installed_at_receipt = $3
            WHERE id = $4`
	qInsertTurn = `INSERT INTO turns (id, channel_id, epoch, adult, trigger, state, installed_at_receipt, peer_pending)
VALUES ($1, $2, $3,
        $4, $5, $6,
        $7, $8)
ON CONFLICT DO NOTHING RETURNING id`
	qThinkingStart  = `UPDATE turns SET thinking_started_at = now() WHERE id = $1`
	qThinkingPost   = `UPDATE turns SET thinking_id = $1 WHERE id = $2`
	qThinkingReject = `UPDATE turns SET thinking_started_at = NULL WHERE id = $1`
	qFinish         = `UPDATE turns SET state = CASE WHEN $1 OR thinking_started_at IS NOT NULL
          THEN 'ready' ELSE $2 END,
          reply = $3 WHERE id = $4 AND state = 'processing'`
	qTurnScope = `SELECT t.channel_id, c.guild_id, t.adult, t.epoch, c.observed_at, c.history_after
FROM turns t JOIN channels c ON c.id = t.channel_id WHERE t.id = $1`
	qDelivery = `UPDATE turns SET state = $1, response_id = $2
        WHERE id = $3 AND state IN ('ready', 'sending')`
	qRecoverInstallation = `UPDATE command_log c SET
        outcome = CASE WHEN e.changed THEN 'succeeded' ELSE 'no_change' END,
        result_code = CASE WHEN e.changed THEN 'settings_changed' ELSE 'settings_unchanged' END,
        setting_changed = e.changed, installed_after = e.action = 'install'
        FROM channel_installation_events e
        WHERE c.interaction_id = e.interaction_id AND c.outcome = 'received'`
	qRecoverCommandFailure = `UPDATE command_log SET outcome = 'interrupted', result_code = 'process_restarted'
        WHERE outcome = 'received' AND NOT EXISTS (
          SELECT 1 FROM manual_memories m WHERE m.interaction_id = command_log.interaction_id
        )`
	qRecoverMemory = `UPDATE command_log SET outcome = 'succeeded', result_code = 'memory_stored_recovered'
        WHERE outcome = 'received' AND command_name = 'remember' AND EXISTS (
          SELECT 1 FROM manual_memories m WHERE m.interaction_id = command_log.interaction_id
        )`
	qRecoverReplies    = `UPDATE command_log SET reply_status = 'unknown' WHERE reply_status = 'pending'`
	qRecoverProcessing = `UPDATE turns
        SET state = CASE WHEN (trigger = 'installed' OR EXISTS (
                           SELECT 1 FROM messages m WHERE m.id = turns.id AND m.author_is_bot)) AND thinking_started_at IS NULL
                         THEN 'interrupted' ELSE 'ready' END,
            reply = CASE WHEN (trigger = 'installed' OR EXISTS (
                           SELECT 1 FROM messages m WHERE m.id = turns.id AND m.author_is_bot)) AND thinking_started_at IS NULL
                         THEN NULL ELSE $1 END
        WHERE state = 'processing' RETURNING id`
	qTurn = `SELECT m.id, m.author_id, m.author_name, m.role, m.content, m.created_at, m.reference_id, m.ocr, m.author_is_bot,
  t.channel_id, t.epoch, t.adult, t.trigger, t.state, t.reply,
  t.send_started_at, t.send_attempts, t.thinking_id, t.thinking_started_at,
  c.guild_id, c.observed_at, c.history_after
FROM turns t JOIN channels c ON c.id = t.channel_id
JOIN messages m ON m.id = t.id WHERE t.id = $1`
	qScopeMatches = `SELECT
      (guild_id = $1 AND adult = $2 AND epoch = $3
        AND ($4::timestamptz IS NULL
          OR installed_at <= $5::timestamptz)) AS matches
      FROM channels WHERE id = $6`
	qStartSending = `UPDATE turns SET state = 'sending', send_started_at = COALESCE(send_started_at, now()),
  send_attempts = send_attempts + 1 WHERE id = $1 AND state IN ('ready', 'sending')
RETURNING send_started_at, send_attempts`
	qSendingLog = `UPDATE turn_log SET state = 'sending' WHERE message_id = $1`
	qSaveOCR    = `UPDATE messages SET ocr = $1 WHERE id = $2`
	qVectors    = `SELECT message_id FROM message_embeddings
      WHERE model_key = $1 AND message_id = ANY(__ID_LIST_2__)`
	qSaveVector = `INSERT INTO message_embeddings (message_id, model_key, embedding)
          VALUES ($1, $2, $3::__VECTOR_TYPE__)
          ON CONFLICT (message_id, model_key) DO UPDATE SET embedding = excluded.embedding`
	qLockCommand = `SELECT interaction_id FROM command_log
        WHERE interaction_id = $1 AND command_name = 'remember'
          AND guild_id IS NOT DISTINCT FROM $2
          AND ($3::text IS NULL OR channel_id = $4)
          AND actor_id = $5 __ROW_LOCK__`
	qCountMemory       = `SELECT chunk_index FROM manual_memories WHERE interaction_id = $1`
	qVerifyMemoryScope = `SELECT guild_id, adult, epoch FROM channels WHERE id = $1 __ROW_LOCK__`
	qInsertMemory      = `INSERT INTO manual_memories
          (interaction_id, chunk_index, channel_id, epoch, actor_id, user_nickname, content, model_key, embedding)
          VALUES ($1, $2, $3, $4, $5,
            $6, $7, $8, $9::__VECTOR_TYPE__)`
	qSearch = `WITH candidates AS MATERIALIZED (
  SELECT m.id, m.author_id, m.author_name, m.role, m.content, m.created_at, m.reference_id, m.ocr,
    m.author_is_bot, e.embedding, false AS knowledge
  FROM message_embeddings e JOIN messages m ON m.id = e.message_id
  WHERE m.channel_id = $1 AND m.epoch = $2
    AND m.id::__ID_TYPE__ < $3::__ID_TYPE__ AND NOT (m.id = ANY(__ID_LIST_4__))
    AND e.model_key = $5 AND __DIMENSIONS__(e.embedding) = $6
  UNION ALL
  SELECT 'knowledge:' || k.interaction_id || ':' || k.chunk_index, k.actor_id, k.user_nickname,
    'user', k.content, k.created_at, NULL::text, NULL::text, false, k.embedding, true
  FROM manual_memories k
  WHERE (k.channel_id IS NULL OR (k.channel_id = $7 AND k.epoch = $8))
    AND k.model_key = $9 AND __DIMENSIONS__(k.embedding) = $6
)
SELECT id, author_id, author_name, role, content, created_at, reference_id, ocr, author_is_bot, knowledge
FROM candidates WHERE 1 - (__DISTANCE__) >= $11
ORDER BY __DISTANCE__,
  knowledge DESC, CASE WHEN NOT knowledge THEN id::__ID_TYPE__ END DESC, created_at DESC, id DESC LIMIT $12`
	qSummary        = `SELECT summary, through_id, message_count FROM channel_summaries WHERE channel_id = $1 AND epoch = $2`
	qSummaryThrough = `SELECT through_id FROM channel_summaries WHERE channel_id = $1 AND epoch = $2`
	qSummaryCutoff  = `SELECT id FROM messages WHERE channel_id = $1 AND epoch = $2
        ORDER BY id::__ID_TYPE__ DESC LIMIT 1 OFFSET $3`
	qSummaryPending = `SELECT ` + messageColumns + ` FROM messages
        WHERE channel_id = $1 AND epoch = $2
          AND id::__ID_TYPE__ > $3::__ID_TYPE__ AND id::__ID_TYPE__ < $4::__ID_TYPE__
        ORDER BY id::__ID_TYPE__ LIMIT $5`
	qSaveSummary = `INSERT INTO channel_summaries (channel_id, epoch, summary, through_id, message_count, updated_at)
VALUES ($1, $2, $3, $4, $5, now())
ON CONFLICT (channel_id, epoch) DO UPDATE SET
  summary = excluded.summary, through_id = excluded.through_id,
  message_count = channel_summaries.message_count + excluded.message_count,
  updated_at = excluded.updated_at`
)
