package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	assets "github.com/Gary05CX/DiscordBigFatFish"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type dbQuery interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type Store struct {
	db   *sql.DB
	duck bool
}

func openStore(c databaseConfig) (*Store, error) {
	if c.Driver == "duckdb" {
		db, err := openDuck(c.Path)
		return &Store{db: db, duck: true}, err
	}
	cfg, err := pgx.ParseConfig(c.URL)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL configuration")
	}
	cfg.ConnectTimeout = 5 * time.Second
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(5)
	db.SetConnMaxIdleTime(30 * time.Second)
	return &Store{db: db}, nil
}
func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
func collect[T any](rows *sql.Rows, err error, scan func(*sql.Rows) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func stringRows(rows *sql.Rows, err error) ([]string, error) {
	return collect(rows, err, func(r *sql.Rows) (string, error) { var v string; err := r.Scan(&v); return v, err })
}
func versionRows(rows *sql.Rows, err error) ([]int, error) {
	return collect(rows, err, func(r *sql.Rows) (int, error) { var v int; err := r.Scan(&v); return v, err })
}
func scalarExists(r *sql.Row) (bool, error) {
	var v string
	err := r.Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
func exec(ctx context.Context, db dbQuery, q string, args ...any) error {
	_, err := db.ExecContext(ctx, q, args...)
	return err
}
func (s *Store) dialect(q string) string {
	typ, vec, lock, dimensions, distance := "numeric", "vector", "FOR UPDATE", "vector_dims", "embedding <=> $10::vector"
	list2, list4 := "ARRAY(SELECT jsonb_array_elements_text($2::text::jsonb))", "ARRAY(SELECT jsonb_array_elements_text($4::text::jsonb))"
	if s.duck {
		typ, vec, lock, dimensions, distance = "DECIMAL(20,0)", "DOUBLE[]", "", "len", "list_cosine_distance(embedding, $10::DOUBLE[])"
		list2, list4 = "$2::text[]", "$4::text[]"
	}
	return strings.NewReplacer("__ROW_LOCK__", lock, "__ID_TYPE__", typ, "__VECTOR_TYPE__", vec,
		"__DIMENSIONS__", dimensions, "__DISTANCE__", distance,
		"__ID_LIST_2__", list2, "__ID_LIST_4__", list4).Replace(q)
}
func (s *Store) versions() ([]fs.DirEntry, error) {
	if s.duck {
		return fs.ReadDir(assets.Migrations, "sql/duckdb")
	}
	return fs.ReadDir(assets.Migrations, "sql/migrations")
}
func validVersions(applied []int, latest int) error {
	for i, v := range applied {
		if v != i+1 || v > latest {
			return fmt.Errorf("unsupported database migration sequence %v (expected contiguous versions up to %03d)", applied, latest)
		}
	}
	return nil
}
func (s *Store) verify(ctx context.Context) error {
	files, err := s.versions()
	if err != nil {
		return err
	}
	if !s.duck {
		if err := exec(ctx, s.db, "SELECT 'vector'::regtype"); err != nil {
			return errors.New("PostgreSQL requires the vector extension")
		}
	}
	applied, err := versionRows(s.db.QueryContext(ctx, "SELECT version FROM bot_migrations ORDER BY version"))
	if err != nil {
		return fmt.Errorf("cannot verify bot migrations: %w", err)
	}
	if err := validVersions(applied, len(files)); err != nil {
		return err
	}
	if len(applied) != len(files) {
		return errors.New("run discord-bot db migrate before starting")
	}
	return nil
}
func (s *Store) migrate(ctx context.Context) error {
	files, err := s.versions()
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if !s.duck {
			if err := exec(ctx, tx, "SELECT pg_advisory_xact_lock(471938205)"); err != nil {
				return err
			}
			if err := exec(ctx, tx, "SELECT 'vector'::regtype"); err != nil {
				return errors.New("PostgreSQL requires the vector extension")
			}
		}
		if err := exec(ctx, tx, "CREATE TABLE IF NOT EXISTS bot_migrations (version integer PRIMARY KEY)"); err != nil {
			return err
		}
		applied, err := versionRows(tx.QueryContext(ctx, "SELECT version FROM bot_migrations ORDER BY version"))
		if err != nil {
			return err
		}
		if err := validVersions(applied, len(files)); err != nil {
			return err
		}
		dir := "sql/migrations/"
		if s.duck {
			dir = "sql/duckdb/"
		}
		for i := len(applied); i < len(files); i++ {
			p := dir + files[i].Name()
			body, err := assets.Migrations.ReadFile(p)
			if err != nil {
				return err
			}
			if s.duck {
				err = exec(ctx, tx, string(body))
			} else {
				err = exec(ctx, tx, string(body), pgx.QueryExecModeSimpleProtocol)
			}
			if err != nil {
				return fmt.Errorf("migration %s: %w", files[i].Name(), err)
			}
			if err := exec(ctx, tx, "INSERT INTO bot_migrations (version) VALUES ($1)", i+1); err != nil {
				return err
			}
		}
		return nil
	})
}

type scanner interface{ Scan(...any) error }

func readScope(r scanner) (Scope, error) {
	var s Scope
	var observed time.Time
	var after *time.Time
	err := r.Scan(&s.ChannelID, &s.GuildID, &s.Adult, &s.Epoch, &observed, &after)
	if err != nil {
		return s, err
	}
	s.ObservedAt = iso(observed)
	if after != nil {
		s.HistoryAfter = ptr(iso(*after))
	}
	return s, nil
}
func observe(ctx context.Context, db dbQuery, o Observation, boundary string) (Scope, error) {
	return readScope(db.QueryRowContext(ctx, qObserve, o.ChannelID, o.GuildID, o.Adult, o.ObservedAt, first(boundary, o.ObservedAt)))
}
func addMessage(ctx context.Context, db dbQuery, scope Scope, m Message) error {
	inserted, err := scalarExists(db.QueryRowContext(ctx, qAddMessage, m.ID, scope.ChannelID, scope.Epoch, m.AuthorID, m.Author, m.Role,
		m.Text, m.CreatedAt, m.ReferenceID, m.OCR, m.Bot || m.Role == "assistant"))
	if err != nil || !inserted {
		return err
	}
	for i, a := range m.Attachments {
		if err := exec(ctx, db, qAddAttachment, m.ID, i+1, a.ID, a.Filename, a.URL, a.ContentType, a.Bytes, a.Width, a.Height); err != nil {
			return err
		}
	}
	return nil
}
func (s *Store) audit(ctx context.Context, db dbQuery, id, turn, command string, a Audit) error {
	if err := exec(ctx, db, qAddAudit, id, optional(turn), optional(command), a.Stage, a.Outcome, optional(a.RouteID), optional(a.RequestedModel)); err != nil {
		return err
	}
	if a.Data != nil {
		raw, err := jsonBytes(a.Data)
		if err != nil {
			return err
		}
		if string(raw) != "null" {
			if s.duck {
				err = exec(ctx, db, qDuckFields, string(raw), a.Stage, id)
			} else {
				err = exec(ctx, db, qPgFields, id, a.Stage, string(raw))
			}
			if err != nil {
				return err
			}
		}
	}
	if !s.duck && turn != "" && slices.Contains([]string{"trigger", "turn", "delivery"}, a.Stage) {
		return exec(ctx, db, qRefresh, turn)
	}
	return nil
}
func (s *Store) installed(ctx context.Context) ([]string, error) {
	return stringRows(s.db.QueryContext(ctx, qInstalled))
}
func (s *Store) changeInstallation(ctx context.Context, o Observation, action string, i Invocation) (v Installation, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := observe(ctx, tx, o, ""); err != nil {
			return err
		}
		inserted, err := scalarExists(tx.QueryRowContext(ctx, qInsertInstallation, i.ID, o.GuildID, o.ChannelID, i.ActorID, action, i.At))
		if err != nil {
			return err
		}
		if !inserted {
			return tx.QueryRowContext(ctx, qInstalledChannel, o.ChannelID).Scan(&v.Enabled)
		}
		v.Enabled = action == "install"
		var at, actor *string
		if v.Enabled {
			at, actor = &i.At, &i.ActorID
		}
		v.Changed, err = scalarExists(tx.QueryRowContext(ctx, qSetInstallation, at, actor, o.ChannelID, v.Enabled))
		if err != nil || !v.Changed {
			return err
		}
		return exec(ctx, tx, qMarkInstallation, i.ID)
	})
	return
}

func (s *Store) apply(ctx context.Context, id string, e Entry) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		inserted, err := scalarExists(tx.QueryRowContext(ctx, qReceipt, id))
		if err != nil || !inserted {
			return err
		}
		switch e.Kind {
		case "channel":
			if e.Channel == nil {
				return errors.New("missing journal channel")
			}
			_, err := observe(ctx, tx, *e.Channel, "")
			return err
		case "command_received":
			if e.Invocation == nil {
				return errors.New("missing journal invocation")
			}
			i := *e.Invocation
			return exec(ctx, tx, qCommandReceived, i.ID, i.GuildID, i.ChannelID, i.ActorID, i.Nickname, i.Name, i.At, i.Input)
		case "command_result":
			if e.Result == nil {
				return errors.New("missing journal command result")
			}
			r := *e.Result
			var status *string
			var changed, enabled *bool
			if r.Reply != nil {
				status = ptr("pending")
			}
			if r.Installation != nil {
				changed = &r.Installation.Changed
				enabled = &r.Installation.Enabled
			}
			return exec(ctx, tx, qCommandResult, r.Outcome, r.Code, e.CompletedAt, r.Reply, status, changed, enabled, e.InteractionID)
		case "command_reply":
			return exec(ctx, tx, qCommandReply, e.Status, e.InteractionID)
		case "command_audit", "audit":
			if e.Event == nil {
				return errors.New("missing journal audit")
			}
			return s.audit(ctx, tx, id, e.TurnID, e.InteractionID, *e.Event)
		case "incoming":
			return s.applyIncoming(ctx, tx, id, e)
		case "thinking":
			d := Fields(nil)
			switch e.Outcome {
			case "started":
				err = exec(ctx, tx, qThinkingStart, e.TurnID)
			case "posted":
				err = exec(ctx, tx, qThinkingPost, e.MessageID, e.TurnID)
				d = Fields{"messageId": e.MessageID, "text": thinkingText}
			case "rejected":
				err = exec(ctx, tx, qThinkingReject, e.TurnID)
			case "uncertain":
			default:
				return errors.New("invalid journal thinking outcome")
			}
			if err != nil {
				return err
			}
			return s.audit(ctx, tx, id, e.TurnID, "", Audit{Stage: "thinking", Outcome: e.Outcome, Data: d})
		case "finish":
			if err := exec(ctx, tx, qFinish, e.Reply != nil, e.Outcome, e.Reply, e.TurnID); err != nil {
				return err
			}
			return s.audit(ctx, tx, id, e.TurnID, "", Audit{Stage: "turn", Outcome: e.Outcome, Data: Fields{"reply": e.Reply, "detail": e.Data}})
		case "delivery":
			var response *string
			if e.Message != nil {
				scope, err := readScope(tx.QueryRowContext(ctx, qTurnScope, e.TurnID))
				if err != nil {
					return err
				}
				if err := addMessage(ctx, tx, scope, *e.Message); err != nil {
					return err
				}
				response = &e.Message.ID
			}
			if err := exec(ctx, tx, qDelivery, e.Outcome, response, e.TurnID); err != nil {
				return err
			}
			return s.audit(ctx, tx, id, e.TurnID, "", Audit{Stage: "delivery", Outcome: e.Outcome, Data: Fields{"responseId": response, "detail": e.Data}})
		default:
			return fmt.Errorf("unknown journal kind %q", e.Kind)
		}
	})
}
func (s *Store) applyIncoming(ctx context.Context, tx *sql.Tx, id string, e Entry) error {
	if e.Channel == nil {
		return errors.New("missing incoming channel")
	}
	var seen string
	var peerPending bool
	err := tx.QueryRowContext(ctx, s.dialect(qSeenTurn), e.MessageID).Scan(&seen, &peerPending)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	revision := seen != "" && peerPending && e.PeerFinal && e.Message != nil && e.Message.Bot
	if seen != "" && !revision {
		return nil
	}
	var boundary string
	if e.Message != nil {
		boundary = e.Message.CreatedAt
	}
	scope, err := observe(ctx, tx, *e.Channel, boundary)
	if err != nil {
		return err
	}
	stale := scope.Adult != e.Channel.Adult || (boundary != "" && scope.HistoryAfter != nil && boundary < *scope.HistoryAfter)
	status, outcome := "skipped", "skipped"
	if e.Trigger != "" && e.Message != nil && !stale && !e.PeerPending {
		status, outcome = "queued", e.Trigger
	}
	if revision {
		if err := exec(ctx, tx, qEditPeerMessage, e.Message.Text, e.Message.ReferenceID, e.MessageID); err != nil {
			return err
		}
		if err := exec(ctx, tx, qEditPeerTurn, optional(e.Trigger), status, e.Installed, e.MessageID); err != nil {
			return err
		}
		return s.audit(ctx, tx, id, e.MessageID, "", Audit{Stage: "trigger", Outcome: outcome,
			Data: Fields{"reason": optional(e.IntakeReason), "peerFinal": true, "text": e.Message.Text, "stale": stale}})
	}
	if e.Message != nil {
		msgScope := scope
		if stale {
			msgScope.Epoch = -1
		}
		if err := addMessage(ctx, tx, msgScope, *e.Message); err != nil {
			return err
		}
	}
	installed := e.Installed
	if installed == nil && e.Trigger == "installed" {
		installed = ptr(true)
	}
	added, err := scalarExists(tx.QueryRowContext(ctx, qInsertTurn, e.MessageID, scope.ChannelID, scope.Epoch, scope.Adult, optional(e.Trigger), status, installed, e.PeerPending))
	if err != nil || !added {
		return err
	}
	data := Fields{"stale": stale, "referenceLookupFailed": e.LookupFailed, "reason": optional(e.IntakeReason), "peerPending": e.PeerPending}
	if e.DependencyID != "" {
		data["replyDependencyId"] = e.DependencyID
	}
	return s.audit(ctx, tx, id, e.MessageID, "", Audit{Stage: "trigger", Outcome: outcome, Data: data})
}
func (s *Store) recover(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		ids, err := stringRows(tx.QueryContext(ctx, qRecoverProcessing, temporaryError))
		if err != nil {
			return err
		}
		for _, id := range ids {
			if err := s.audit(ctx, tx, uuid.NewString(), id, "", Audit{Stage: "turn", Outcome: "interrupted", Data: Fields{"reason": "process_restarted"}}); err != nil {
				return err
			}
		}
		for _, q := range []string{qRecoverInstallation, qRecoverCommandFailure, qRecoverMemory, qRecoverReplies} {
			if err := exec(ctx, tx, q); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Store) channelMatches(ctx context.Context, scope Scope, at *string) (bool, error) {
	var ok *bool
	err := s.db.QueryRowContext(ctx, qScopeMatches, scope.GuildID, scope.Adult, scope.Epoch, at, at, scope.ChannelID).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return val(ok), err
}
func (s *Store) startSending(ctx context.Context, id string) (at time.Time, attempts int, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, qStartSending, id).Scan(&at, &attempts); err != nil {
			return err
		}
		if !s.duck {
			return exec(ctx, tx, qSendingLog, id)
		}
		return nil
	})
	return
}

type peerReservation struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason"`
	HumanID string `json:"humanId,omitempty"`
}

func (s *Store) claimPeer(ctx context.Context, t Turn, p peerPolicy) (r peerReservation, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if !s.duck {
			if err := exec(ctx, tx, qLockPeer, t.Scope.ChannelID); err != nil {
				return err
			}
		}
		if !t.Message.Bot || !p.IDs[t.Message.AuthorID] || p.Max == 0 {
			r.Reason = "peer_disabled"
			return nil
		}
		var active *bool
		err := tx.QueryRowContext(ctx, qChannelActive, t.Message.CreatedAt, t.Scope.Epoch, t.Scope.ChannelID).Scan(&active)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if !val(active) {
			r.Reason = "peer_not_installed"
			return nil
		}
		err = tx.QueryRowContext(ctx, s.dialect(qPeerHuman), t.Scope.ChannelID, t.Scope.Epoch, t.ID, p.Window).Scan(&r.HumanID)
		if errors.Is(err, sql.ErrNoRows) {
			r.Reason = "peer_no_recent_human"
			return nil
		}
		if err != nil {
			return err
		}
		var used int
		var cooling bool
		if err := tx.QueryRowContext(ctx, qPeerBudget, t.Scope.ChannelID, t.Scope.Epoch, r.HumanID, t.Scope.ChannelID, p.Cooldown).Scan(&used, &cooling); err != nil {
			return err
		}
		if used >= p.Max {
			r.Reason = "peer_turn_limit"
			return nil
		}
		if cooling {
			r.Reason = "peer_cooldown"
			return nil
		}
		r.Allowed, err = scalarExists(tx.QueryRowContext(ctx, qReservePeer, t.ID, t.Scope.ChannelID, t.Scope.Epoch, r.HumanID))
		r.Reason = "peer_duplicate"
		if r.Allowed {
			r.Reason = "peer_reserved"
		}
		return err
	})
	return
}

type usageTotals struct{ Matched, Uncached, Cached, Output float64 }

func (s *Store) usage(ctx context.Context, m modelConfig, legacy bool) (u usageTotals, err error) {
	err = s.db.QueryRowContext(ctx, qUsage, m.Model, optional(m.RouteID), optional(m.RouteID), legacy).Scan(&u.Matched, &u.Uncached, &u.Cached, &u.Output)
	return
}

const messageColumns = "id, author_id, author_name, role, content, created_at, reference_id, ocr, author_is_bot"

func scanMessage(r *sql.Rows, knowledge bool) (m Message, err error) {
	var at time.Time
	fields := []any{&m.ID, &m.AuthorID, &m.Author, &m.Role, &m.Text, &at, &m.ReferenceID, &m.OCR, &m.Bot}
	if knowledge {
		fields = append(fields, &m.Knowledge)
	}
	err = r.Scan(fields...)
	m.CreatedAt = iso(at)
	m.Attachments = []Attachment{}
	return
}
func (s *Store) idList(ids []string) any {
	if ids == nil {
		ids = []string{}
	}
	if s.duck {
		return ids
	}
	return compactJSON(ids)
}
func (s *Store) attachments(ctx context.Context, db dbQuery, messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	ids := make([]string, len(messages))
	index := make(map[string]int, len(messages))
	for i, m := range messages {
		ids[i] = m.ID
		index[m.ID] = i
	}
	param := "ARRAY(SELECT jsonb_array_elements_text($1::text::jsonb))"
	if s.duck {
		param = "$1::text[]"
	}
	rows, err := db.QueryContext(ctx, "SELECT message_id,id,filename,url,content_type,bytes,width,height FROM message_attachments WHERE message_id = ANY("+param+") ORDER BY message_id,position", s.idList(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a Attachment
		if err := rows.Scan(&id, &a.ID, &a.Filename, &a.URL, &a.ContentType, &a.Bytes, &a.Width, &a.Height); err != nil {
			return err
		}
		i := index[id]
		messages[i].Attachments = append(messages[i].Attachments, a)
	}
	return rows.Err()
}
func (s *Store) loadTurn(ctx context.Context, db dbQuery, id string) (Turn, error) {
	var t Turn
	var m Message
	var created, observed time.Time
	var after *time.Time
	err := db.QueryRowContext(ctx, qTurn, id).Scan(&m.ID, &m.AuthorID, &m.Author, &m.Role, &m.Text, &created, &m.ReferenceID, &m.OCR, &m.Bot,
		&t.Scope.ChannelID, &t.Scope.Epoch, &t.Scope.Adult, &t.Trigger, &t.State, &t.Reply,
		&t.SendStarted, &t.Attempts, &t.ThinkingID, &t.ThinkingStarted, &t.Scope.GuildID, &observed, &after)
	if err != nil {
		return t, err
	}
	t.ID = m.ID
	t.Scope.ObservedAt = iso(observed)
	if after != nil {
		t.Scope.HistoryAfter = ptr(iso(*after))
	}
	m.CreatedAt = iso(created)
	m.Attachments = []Attachment{}
	ms := []Message{m}
	err = s.attachments(ctx, db, ms)
	t.Message = ms[0]
	return t, err
}

const pendingCandidates = `
	SELECT t.id, t.state, COALESCE(dep.id, '')
	FROM turns t JOIN messages m ON m.id = t.id
	LEFT JOIN LATERAL (
		SELECT d.id,d.state FROM turns d
		WHERE m.reference_id IS NOT NULL AND d.channel_id=t.channel_id
		  AND d.id::__ID_TYPE__ < t.id::__ID_TYPE__
		  AND (d.id=m.reference_id OR d.thinking_id=m.reference_id OR d.response_id=m.reference_id
		    OR d.id = (SELECT f.text_value FROM audit_events v JOIN audit_event_fields f ON f.event_id=v.id
		               WHERE v.turn_id=t.id AND v.stage='trigger' AND f.path=ARRAY['replyDependencyId']
		               ORDER BY v.sequence DESC LIMIT 1))
		ORDER BY d.id::__ID_TYPE__ DESC LIMIT 1
	) dep ON true
	WHERE t.state IN ('queued','ready','sending') AND NOT (t.id=ANY(__ID_LIST_4__))
	  AND ($1 OR (NOT m.author_is_bot AND t.trigger IN ('mention','reply')))
	  AND (dep.id IS NULL OR dep.state NOT IN ('queued','processing','ready','sending'))
	  AND NOT EXISTS (
		SELECT 1 FROM turns older JOIN messages author ON author.id=older.id
		WHERE NOT $2 AND NOT m.author_is_bot AND t.trigger IN ('mention','reply')
		  AND older.channel_id=t.channel_id AND older.id::__ID_TYPE__ < t.id::__ID_TYPE__
		  AND older.state IN ('queued','processing','ready','sending')
		  AND NOT author.author_is_bot AND older.trigger IN ('mention','reply') AND author.author_id=m.author_id
	  )
	ORDER BY CASE WHEN $2 THEN 0
		WHEN (NOT m.author_is_bot AND t.trigger IN ('mention','reply')) = $3 THEN 1 ELSE 0 END,
		t.id::__ID_TYPE__
	LIMIT 1`

func (s *Store) claim(ctx context.Context, owned []string, allowBackground, fifo, preferBackground bool) (result *Turn, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		q := s.dialect(pendingCandidates)
		if !s.duck {
			q += " FOR UPDATE OF t SKIP LOCKED"
		}
		var id, state, dependency string
		err := tx.QueryRowContext(ctx, q, allowBackground, fifo, preferBackground, s.idList(owned)).Scan(&id, &state, &dependency)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if state == "queued" {
			if err := exec(ctx, tx, "UPDATE turns SET state='processing' WHERE id=$1", id); err != nil {
				return err
			}
			if err := s.audit(ctx, tx, uuid.NewString(), id, "", Audit{Stage: "turn", Outcome: "started"}); err != nil {
				return err
			}
		}
		t, err := s.loadTurn(ctx, tx, id)
		if err != nil {
			return err
		}
		if !fifo {
			t.DependencyID = dependency
		}
		result = &t
		return nil
	})
	return
}
func (s *Store) recent(ctx context.Context, t Turn, limit int) ([]Message, error) {
	q := s.dialect("SELECT " + messageColumns + " FROM messages WHERE channel_id=$1 AND epoch=$2 AND id::__ID_TYPE__ < $3::__ID_TYPE__ ORDER BY id::__ID_TYPE__ DESC LIMIT $4")
	rows, err := s.db.QueryContext(ctx, q, t.Scope.ChannelID, t.Scope.Epoch, t.ID, limit)
	ms, err := collect(rows, err, func(r *sql.Rows) (Message, error) { return scanMessage(r, false) })
	if err != nil {
		return nil, err
	}
	return ms, s.attachments(ctx, s.db, ms)
}

type channelSummary struct {
	Text, ThroughID string
	Count           int
}

func (s *Store) summary(ctx context.Context, scope Scope) (v channelSummary, err error) {
	err = s.db.QueryRowContext(ctx, qSummary, scope.ChannelID, scope.Epoch).Scan(&v.Text, &v.ThroughID, &v.Count)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return
}

// summaryPending lists recorded messages after the watermark that are older
// than the newest keep messages of the channel.
func (s *Store) summaryPending(ctx context.Context, scope Scope, after string, keep, limit int) ([]Message, error) {
	var cutoff string
	err := s.db.QueryRowContext(ctx, s.dialect(qSummaryCutoff), scope.ChannelID, scope.Epoch, keep-1).Scan(&cutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return []Message{}, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, s.dialect(qSummaryPending), scope.ChannelID, scope.Epoch, first(after, "0"), cutoff, limit)
	return collect(rows, err, func(r *sql.Rows) (Message, error) { return scanMessage(r, false) })
}
func (s *Store) saveSummary(ctx context.Context, scope Scope, previous string, next channelSummary) (saved bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var guild, current string
		var adult bool
		var epoch int
		err := tx.QueryRowContext(ctx, s.dialect(qVerifyMemoryScope), scope.ChannelID).Scan(&guild, &adult, &epoch)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (guild != scope.GuildID || adult != scope.Adult || epoch != scope.Epoch)) {
			return nil
		}
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, qSummaryThrough, scope.ChannelID, scope.Epoch).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if current != previous || !beforeID(current, next.ThroughID) {
			return nil
		}
		saved = true
		return exec(ctx, tx, qSaveSummary, scope.ChannelID, scope.Epoch, next.Text, next.ThroughID, next.Count)
	})
	return saved && err == nil, err
}
func (s *Store) dependency(ctx context.Context, t Turn) (*Message, error) {
	if t.DependencyID == "" {
		return nil, nil
	}
	q := "SELECT m." + strings.ReplaceAll(messageColumns, ", ", ", m.") + `
	 FROM turns d JOIN messages m ON m.id=d.response_id
	 WHERE d.id=$1 AND d.channel_id=$2 AND d.epoch=$3 AND d.adult=$4 AND d.state='sent'
	 AND m.channel_id=d.channel_id AND m.epoch=d.epoch AND m.role='assistant'`
	rows, err := s.db.QueryContext(ctx, q, t.DependencyID, t.Scope.ChannelID, t.Scope.Epoch, t.Scope.Adult)
	ms, err := collect(rows, err, func(r *sql.Rows) (Message, error) { return scanMessage(r, false) })
	if err != nil || len(ms) == 0 {
		return nil, err
	}
	return &ms[0], s.attachments(ctx, s.db, ms)
}
func (s *Store) saveContext(ctx context.Context, t Turn, messages []Message) error {
	if len(messages) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		// All writers take message rows in the same order when snapshots overlap.
		messages = slices.Clone(messages)
		slices.SortFunc(messages, func(a, b Message) int { return strings.Compare(a.ID, b.ID) })
		for _, m := range messages {
			if err := addMessage(ctx, tx, t.Scope, m); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Store) saveOCR(ctx context.Context, id, ocr string) error {
	return exec(ctx, s.db, qSaveOCR, ocr, id)
}
func (s *Store) missingVectors(ctx context.Context, key string, ids []string) (map[string]bool, error) {
	result := map[string]bool{}
	if len(ids) == 0 {
		return result, nil
	}
	known, err := stringRows(s.db.QueryContext(ctx, s.dialect(qVectors), key, s.idList(ids)))
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		result[id] = true
	}
	for _, id := range known {
		delete(result, id)
	}
	return result, nil
}
func (s *Store) saveVectors(ctx context.Context, key string, ids []string, vec [][]float64) error {
	order := make([]int, len(ids))
	for i := range ids {
		order[i] = i
	}
	slices.SortFunc(order, func(i, j int) int { return strings.Compare(ids[i], ids[j]) })
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, i := range order {
			if err := exec(ctx, tx, s.dialect(qSaveVector), ids[i], key, compactJSON(vec[i])); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Store) memoryScope(ctx context.Context, o Observation) (scope Scope, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error { scope, err = observe(ctx, tx, o, ""); return err })
	return
}
func (s *Store) remember(ctx context.Context, scope *Scope, i Invocation, key string, chunks []string, vectors [][]float64) (n *int, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var guild, channel *string
		var epoch *int
		if scope != nil {
			guild, channel, epoch = &scope.GuildID, &scope.ChannelID, &scope.Epoch
		}
		added, err := scalarExists(tx.QueryRowContext(ctx, s.dialect(qLockCommand), i.ID, guild, channel, channel, i.ActorID))
		if err != nil || !added {
			return err
		}
		existing, err := versionRows(tx.QueryContext(ctx, qCountMemory, i.ID))
		if err != nil {
			return err
		}
		if len(existing) > 0 {
			n = ptr(len(existing))
			return nil
		}
		if scope != nil {
			var g string
			var adult bool
			var e int
			err := tx.QueryRowContext(ctx, s.dialect(qVerifyMemoryScope), *channel).Scan(&g, &adult, &e)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if g != *guild || adult != scope.Adult || e != *epoch {
				return nil
			}
		}
		for p, c := range chunks {
			err := exec(ctx, tx, s.dialect(qInsertMemory), i.ID, p, channel, epoch, i.ActorID, i.Nickname, c, key, compactJSON(vectors[p]))
			if err != nil {
				return err
			}
		}
		n = ptr(len(chunks))
		return nil
	})
	return
}
func (s *Store) search(ctx context.Context, t Turn, key string, vector []float64, before string, exclude []string, similarity float64, limit int) ([]Message, error) {
	ch, epoch := t.Scope.ChannelID, t.Scope.Epoch
	rows, err := s.db.QueryContext(ctx, s.dialect(qSearch), ch, epoch, before, s.idList(exclude), key, len(vector), ch, epoch, key, compactJSON(vector), similarity, limit)
	ms, err := collect(rows, err, func(r *sql.Rows) (Message, error) { return scanMessage(r, true) })
	if err != nil {
		return nil, err
	}
	return ms, s.attachments(ctx, s.db, ms)
}
