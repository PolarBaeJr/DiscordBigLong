package bot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func fixtureDatabaseConfig(t *testing.T, driver string) databaseConfig {
	t.Helper()
	ctx := context.Background()
	cfg := databaseConfig{Driver: driver, Path: filepath.Join(t.TempDir(), "資料庫 fixture.duckdb")}
	if driver == "postgres" {
		addr := os.Getenv("DISCORD_GO_TEST_POSTGRES")
		if addr == "" {
			t.Skip("set DISCORD_GO_TEST_POSTGRES to a disposable PostgreSQL database with pgvector")
		}
		target, err := url.Parse(addr)
		require(t, err)
		query := target.Query()
		host := query.Get("host")
		if host == "" {
			host = target.Hostname()
		}
		if (host != "localhost" && host != "127.0.0.1" && host != "::1" && !strings.HasPrefix(host, "/")) || query.Has("hostaddr") {
			t.Fatal("integration tests require a loopback PostgreSQL URL or local Unix socket")
		}
		admin, err := openStore(databaseConfig{Driver: "postgres", URL: addr})
		require(t, err)
		schema := "fixture_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		require(t, exec(ctx, admin.db, "CREATE SCHEMA "+schema))
		t.Cleanup(func() {
			if err := exec(ctx, admin.db, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
				t.Error(err)
			}
			require(t, admin.db.Close())
		})
		query.Set("search_path", schema+",public")
		target.RawQuery = query.Encode()
		cfg.URL = target.String()
	}
	return cfg
}
func fixtureDB(t *testing.T, driver string, tables bool) *Store {
	t.Helper()
	ctx := context.Background()
	cfg := fixtureDatabaseConfig(t, driver)
	db, err := openStore(cfg)
	if driver == "duckdb" && err != nil && strings.Contains(err.Error(), "PostgreSQL-only") {
		t.Skip("postgresonly build")
	}
	require(t, err)
	t.Cleanup(func() { require(t, db.db.Close()) })
	if tables {
		require(t, db.migrate(ctx))
		require(t, db.verify(ctx))
	}
	return db
}

const guildID = "1200000000000000001"
const roomID = "1200000000000000002"
const userID = "1200000000000000003"

func fixtureObservation(ch string) Observation {
	return Observation{GuildID: guildID, ChannelID: ch, ObservedAt: nowISO()}
}
func fixtureInput(ctx context.Context, t *testing.T, s *Store, channel Observation, id, user, trigger string, reply *string, dependency string) {
	t.Helper()
	require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "incoming", MessageID: id, Channel: &channel, Installed: ptr(trigger == "installed"),
		Message: &Message{ID: id, AuthorID: user, Author: "測試使用者", Text: "問 " + id, Role: "user", CreatedAt: nowISO(),
			ReferenceID: reply, Attachments: []Attachment{{ID: "1200000000000000008", Filename: "sample.png", URL: "https://cdn.discordapp.com/attachments/a/b", Bytes: 9}}},
		Trigger: trigger, DependencyID: dependency}))
}
func TestStoreRoundTrip(t *testing.T) {
	for _, driver := range []string{"duckdb", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s := fixtureDB(t, driver, true)
			require(t, s.migrate(ctx))
			ch := fixtureObservation(roomID)
			before := iso(time.Now().Add(-time.Minute))
			status, err := s.changeInstallation(ctx, ch, "install", Invocation{ID: "1200000000000000004", ActorID: userID, At: before})
			require(t, err)
			if !status.Changed || !status.Enabled {
				t.Fatal(status)
			}
			inputID := "1200000000000000010"
			fixtureInput(ctx, t, s, ch, inputID, userID, "mention", nil, "")
			turn, err := s.claim(ctx, nil, true, false, false)
			require(t, err)
			if turn == nil || turn.ID != inputID || turn.State != "processing" || len(turn.Message.Attachments) != 1 {
				t.Fatalf("%+v", turn)
			}
			if ok, err := s.channelMatches(ctx, turn.Scope, ptr(nowISO())); err != nil || !ok {
				t.Fatalf("channel matched=%v, %v", ok, err)
			}
			peerID := "1200000000000000011"
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "incoming", MessageID: peerID, Channel: &ch,
				Message: &Message{ID: peerID, AuthorID: "peer", Bot: true, Role: "user", Text: "補充", CreatedAt: nowISO(), Attachments: []Attachment{}},
				Trigger: "installed", Installed: ptr(true)}))
			peer, err := s.claim(ctx, []string{inputID}, true, false, false)
			require(t, err)
			if peer == nil || peer.ID != peerID {
				t.Fatalf("expected peer turn, got %+v", peer)
			}
			policy := peerPolicy{IDs: map[string]bool{"peer": true}, Max: 1, Cooldown: 60, Window: 120}
			res, err := s.claimPeer(ctx, *peer, policy)
			require(t, err)
			if !res.Allowed || res.HumanID != inputID {
				t.Fatalf("unexpected peer result: %+v", res)
			}
			res, err = s.claimPeer(ctx, *peer, policy)
			require(t, err)
			if res.Allowed || res.Reason != "peer_turn_limit" {
				t.Fatalf("duplicate consumed budget: %+v", res)
			}
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "finish", TurnID: peer.ID, Outcome: "skipped"}))
			second := "1200000000000000013"
			fixtureInput(ctx, t, s, ch, second, "other", "mention", ptr(inputID), "")
			next, err := s.claim(ctx, []string{turn.ID}, true, false, false)
			require(t, err)
			if next != nil {
				t.Fatal("dependent reply ran before its parent")
			}
			require(t, s.saveOCR(ctx, inputID, "圖片文字"))
			require(t, s.saveVectors(ctx, "key", []string{inputID}, [][]float64{{1, 0}}))
			missing, err := s.missingVectors(ctx, "key", []string{inputID, second})
			require(t, err)
			if len(missing) != 1 || !missing[second] {
				t.Fatal(missing)
			}
			i := Invocation{ID: "dm:123", ActorID: userID, ChannelID: ptr("dm"), Nickname: "test", Name: "remember", At: nowISO(), Input: ptr("shared")}
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "command_received", Invocation: &i}))
			n, err := s.remember(ctx, nil, i, "key", []string{"shared"}, [][]float64{{1, 0}})
			require(t, err)
			if val(n) != 1 {
				t.Fatal(n)
			}
			ms, err := s.search(ctx, *turn, "key", []float64{1, 0}, second, []string{second}, 0.7, 5)
			require(t, err)
			if len(ms) != 2 || !slices.ContainsFunc(ms, func(m Message) bool { return m.ID == inputID && val(m.OCR) == "圖片文字" }) ||
				!slices.ContainsFunc(ms, func(m Message) bool { return m.Knowledge && m.Text == "shared" }) {
				t.Fatal(ms)
			}
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "audit", TurnID: inputID, Event: &Audit{Stage: "answer", Outcome: "received", RouteID: "mock", RequestedModel: "model", Data: Fields{
				"model": "reported", "usage": Fields{"prompt_tokens": 100, "completion_tokens": 7, "prompt_tokens_details": Fields{"cached_tokens": 20}},
			}}}))
			u, err := s.usage(ctx, modelConfig{RouteID: "mock", Model: "model"}, false)
			require(t, err)
			if u != (usageTotals{1, 80, 20, 7}) {
				t.Fatal(u)
			}
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "finish", TurnID: inputID, Outcome: "answered", Reply: ptr("答案")}))
			_, attempt, err := s.startSending(ctx, inputID)
			require(t, err)
			if attempt != 1 {
				t.Fatal(attempt)
			}
			answerID := "1200000000000000020"
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "delivery", TurnID: inputID, Outcome: "sent", Message: &Message{
				ID: answerID, AuthorID: userID, Author: "bot", Role: "assistant", Text: "答案", CreatedAt: nowISO(), ReferenceID: ptr(inputID), Attachments: []Attachment{},
			}}))
			next, err = s.claim(ctx, nil, true, false, false)
			require(t, err)
			if next == nil || next.ID != second || next.DependencyID != inputID {
				t.Fatalf("%+v", next)
			}
			parent, err := s.dependency(ctx, *next)
			require(t, err)
			if parent == nil || parent.ID != answerID || parent.Text != "答案" {
				t.Fatalf("%+v", parent)
			}
			recent, err := s.recent(ctx, *next, 20)
			require(t, err)
			if slices.ContainsFunc(recent, func(m Message) bool { return m.ID == answerID }) {
				t.Fatal("included future history")
			}
			var logged, reply string
			require(t, s.db.QueryRowContext(ctx, "SELECT state,delivered_reply FROM turn_log WHERE message_id=$1", inputID).Scan(&logged, &reply))
			if logged != "sent" || reply != "答案" {
				t.Fatal(logged, reply)
			}
			require(t, s.recover(ctx))
			next, err = s.claim(ctx, nil, true, false, false)
			require(t, err)
			if next == nil || next.ID != second || val(next.Reply) != temporaryError {
				t.Fatalf("%+v", next)
			}
		})
	}
}

func TestPostgresVersion007Upgrade(t *testing.T) {
	ctx := context.Background()
	s := fixtureDB(t, "postgres", false)
	require(t, exec(ctx, s.db, "CREATE TABLE bot_migrations (version int PRIMARY KEY)"))
	files, err := s.versions()
	require(t, err)
	for i, file := range files[:7] {
		filename := "sql/migrations/" + file.Name()
		path := filepath.Join("..", "..", filename)
		q, err := os.ReadFile(path)
		require(t, err)
		require(t, exec(ctx, s.db, string(q)))
		require(t, exec(ctx, s.db, "INSERT INTO bot_migrations VALUES ($1)", i+1))
	}
	ch := fixtureObservation(roomID)
	_, err = observe(ctx, s.db, ch, "")
	require(t, err)
	require(t, s.migrate(ctx))
	require(t, s.verify(ctx))
	var n int
	require(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM channels WHERE id=$1", ch.ChannelID).Scan(&n))
	if n != 1 {
		t.Fatal(n)
	}
	require(t, exec(ctx, s.db, "DELETE FROM bot_migrations WHERE version=8"))
	if err := s.migrate(ctx); err == nil || !strings.Contains(err.Error(), "unsupported database migration sequence") {
		t.Fatal(err)
	}
}

func TestDuckDBVersion001Upgrade(t *testing.T) {
	ctx := context.Background()
	s := fixtureDB(t, "duckdb", false)
	require(t, exec(ctx, s.db, "CREATE TABLE bot_migrations (version integer PRIMARY KEY)"))
	q, err := os.ReadFile(filepath.Join("..", "..", "sql", "duckdb", "001-initial.sql"))
	require(t, err)
	require(t, exec(ctx, s.db, string(q)))
	require(t, exec(ctx, s.db, "INSERT INTO bot_migrations VALUES (1)"))
	ch := fixtureObservation(roomID)
	_, err = observe(ctx, s.db, ch, "")
	require(t, err)
	if err := s.verify(ctx); err == nil {
		t.Fatal("version 1 passed verification")
	}
	require(t, s.migrate(ctx))
	require(t, s.verify(ctx))
	applied, err := versionRows(s.db.QueryContext(ctx, "SELECT version FROM bot_migrations ORDER BY version"))
	require(t, err)
	if !slices.Equal(applied, []int{1, 2}) {
		t.Fatal(applied)
	}
	var channels, summaries int
	require(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM channels WHERE id=$1", ch.ChannelID).Scan(&channels))
	require(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM channel_summaries").Scan(&summaries))
	if channels != 1 || summaries != 0 {
		t.Fatal(channels, summaries)
	}
}

func testQueueState(t *testing.T, db *Store, id string) string {
	t.Helper()
	var state string
	require(t, db.db.QueryRow("SELECT state FROM turns WHERE id=$1", id).Scan(&state))
	return state
}
func nextTestID(n int) string { return fmt.Sprintf("%019d", int64(1200000000000000100)+int64(n)) }
func TestReplyToThinkingUsesDurableHint(t *testing.T) {
	for _, driver := range []string{"duckdb", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s := fixtureDB(t, driver, true)
			input, followup := nextTestID(1), nextTestID(3)
			ch := fixtureObservation(roomID)
			fixtureInput(ctx, t, s, ch, input, userID, "mention", nil, "")
			_, err := s.claim(ctx, nil, true, false, false)
			require(t, err)
			fixtureInput(ctx, t, s, ch, followup, "other", "reply", ptr(nextTestID(2)), input)
			next, err := s.claim(ctx, []string{input}, true, false, false)
			require(t, err)
			if next != nil {
				t.Fatal("reply to uncommitted Thinking was runnable")
			}
		})
	}
}

var _ dbQuery = (*sql.DB)(nil)

func TestSpoolRetainsEntriesAcrossFailedDatabaseWrite(t *testing.T) {
	for _, driver := range []string{"postgres", "duckdb"} {
		t.Run(driver, func(t *testing.T) {
			s := fixtureDB(t, driver, true)
			ctx := t.Context()
			dir := t.TempDir()
			dbUnavailable := errors.New("simulated database connection failure")
			j, err := openJournal(dir, func(context.Context, string, Entry) error { return dbUnavailable })
			require(t, err)
			require(t, j.append(Entry{Kind: "channel", Channel: ptr(fixtureObservation(roomID))}))
			if err := j.flush(ctx); !errors.Is(err, dbUnavailable) {
				t.Fatalf("unexpected error: %v", err)
			}
			files, err := filepath.Glob(filepath.Join(dir, "*.json"))
			require(t, err)
			if len(files) != 1 {
				t.Fatal("failed write was not retained", files)
			}
			data, err := os.ReadFile(files[0])
			require(t, err)
			require(t, j.close())

			j, err = openJournal(dir, s.apply)
			require(t, err)
			require(t, j.flush(ctx))
			// Simulate interruption after the transaction commits, before removal.
			require(t, j.close())
			require(t, os.WriteFile(files[0], data, 0600))
			current, err := openJournal(dir, s.apply)
			require(t, err)
			defer current.close()
			require(t, current.flush(ctx))
			var receipts int
			require(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM journal_receipts").Scan(&receipts))
			if receipts != 1 {
				t.Fatalf("duplicate or missing receipt: %d", receipts)
			}
			var channels int
			require(t, s.db.QueryRowContext(ctx, "SELECT count(*) FROM channels WHERE id = $1", roomID).Scan(&channels))
			if channels != 1 {
				t.Fatalf("expected one channel, got %d", channels)
			}
		})
	}
}
