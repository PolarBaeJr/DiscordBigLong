package bot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

const summaryTurnID = "1200000000000000999"

type summaryModel struct {
	t       *testing.T
	stages  []string
	systems []string
	inputs  []Fields
	before  func()
	after   func()
	fail    bool
}

func (m *summaryModel) ask(_ context.Context, stage string, p Prompt, valid func(Fields) bool, _ Record, guard func() error) (Fields, error) {
	var input Fields
	require(m.t, decode([]byte(p[1].Content), &input, false))
	m.stages = append(m.stages, stage)
	m.systems = append(m.systems, p[0].Content)
	m.inputs = append(m.inputs, input)
	if m.before != nil {
		m.before()
	}
	if err := guard(); err != nil {
		return nil, err
	}
	if m.after != nil {
		m.after()
	}
	if m.fail {
		return nil, modelFailure(stage)
	}
	answer := Fields{"summary": fmt.Sprintf(" 摘要 %d ", len(m.inputs))}
	switch stage {
	case "decide":
		answer = Fields{"action": "reply", "reason": "有提問"}
	case "answer":
		answer = Fields{"final_text": "答案"}
	}
	if !valid(answer) {
		m.t.Fatalf("%s rejected fixture %#v", stage, answer)
	}
	return answer, nil
}
func fixtureJournal(t *testing.T, db *Store) *Journal {
	t.Helper()
	j, err := openJournal(t.TempDir(), db.apply)
	require(t, err)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&application{journal: j, fatal: make(chan error, 1)}).flushLoop(ctx)
	}()
	t.Cleanup(func() { stop(); <-done; require(t, j.close()) })
	return j
}
func seedSummary(t *testing.T, db *Store, scope Scope, ids []string, edit func(int, *Message)) {
	t.Helper()
	messages := make([]Message, len(ids))
	for i, id := range ids {
		messages[i] = Message{ID: id, AuthorID: userID, Author: "小魚", Role: "user", Text: fmt.Sprintf("訊息 %d", i+1),
			CreatedAt: nowISO(), Attachments: []Attachment{}}
		if edit != nil {
			edit(i+1, &messages[i])
		}
	}
	require(t, db.saveContext(t.Context(), Turn{Scope: scope}, messages))
}
func testIDs(from, to int) []string {
	ids := []string{}
	for i := from; i <= to; i++ {
		ids = append(ids, nextTestID(i))
	}
	return ids
}

type summaryFixture struct {
	db    *Store
	model *summaryModel
	s     *summarizer
	turn  Turn
	clock time.Time
}

// newSummaryFixture leaves exactly pending messages older than the newest 20,
// counting the triggering turn among the newest.
func newSummaryFixture(t *testing.T, driver string, pending int, edit func(int, *Message)) *summaryFixture {
	t.Helper()
	ctx := t.Context()
	db := fixtureDB(t, driver, true)
	scope, err := db.memoryScope(ctx, fixtureObservation(roomID))
	require(t, err)
	seedSummary(t, db, scope, testIDs(1, pending+19), edit)
	fixtureInput(ctx, t, db, scope.Observation, summaryTurnID, userID, "mention", nil, "")
	f := &summaryFixture{db: db, model: &summaryModel{t: t}, turn: Turn{ID: summaryTurnID, Scope: scope},
		clock: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	f.s = &summarizer{store: db, model: f.model, journal: fixtureJournal(t, db), historyLimit: 20, trigger: 50, loc: time.UTC,
		botID: "test-bot", now: func() time.Time { return f.clock }, sem: make(chan struct{}, 1), next: map[string]time.Time{}}
	return f
}
func (f *summaryFixture) audits(t *testing.T) []string {
	t.Helper()
	out, err := stringRows(f.db.db.QueryContext(t.Context(),
		"SELECT outcome FROM audit_events WHERE turn_id = $1 AND stage = 'channel_summary' ORDER BY sequence", f.turn.ID))
	require(t, err)
	return out
}
func (f *summaryFixture) stored(t *testing.T) channelSummary {
	t.Helper()
	v, err := f.db.summary(t.Context(), f.turn.Scope)
	require(t, err)
	return v
}
func summaryLines(t *testing.T, input Fields) []catchupLine {
	t.Helper()
	var lines []catchupLine
	require(t, decode([]byte(compactJSON(input["messages"])), &lines, true))
	return lines
}

func TestSummaryConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	values := map[string]string{"BOT_CONFIG_PATH": path, "DISCORD_TOKEN": "token", "DUCKDB_PATH": filepath.Join(t.TempDir(), "bot.duckdb"),
		"BOT_PROFILE": profileID}
	env := func(key string) string { return values[key] }
	load := func(conversation string) (config, error) {
		raw := `{"llmProviders":[{"id":"a","baseUrl":"https://gateway.example/v1","model":"m"}],"conversation":` + conversation + `}`
		require(t, os.WriteFile(path, []byte(raw), 0600))
		return loadConfig(env)
	}
	c, err := load(`{}`)
	require(t, err)
	if !c.Summary || c.SummaryTrigger != 50 {
		t.Fatal(c.Summary, c.SummaryTrigger)
	}
	c, err = load(`{"summary":false,"summaryTriggerMessages":500}`)
	require(t, err)
	if c.Summary || c.SummaryTrigger != 500 {
		t.Fatal(c.Summary, c.SummaryTrigger)
	}
	if _, err = load(`{"summaryTriggerMessages":20}`); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"summaryTriggerMessages":19}`, `{"summaryTriggerMessages":501}`} {
		if _, err := load(raw); err == nil || err.Error() != "configuration value out of range" {
			t.Fatal(raw, err)
		}
	}
	for _, raw := range []string{`{"summaries":true}`, `{"summary":1}`} {
		if _, err := load(raw); err == nil || err.Error() != "invalid config.json" {
			t.Fatal(raw, err)
		}
	}
}

func TestValidateSummary(t *testing.T) {
	for _, ok := range []Fields{{"summary": ""}, {"summary": strings.Repeat("魚", summaryMax)}} {
		if !validateSummary(ok) {
			t.Fatal(ok)
		}
	}
	for _, bad := range []Fields{{}, {"summary": 1}, {"summary": "a", "extra": "b"}, {"text": "a"}, {"summary": strings.Repeat("魚", summaryMax+1)}} {
		if validateSummary(bad) {
			t.Fatal(bad)
		}
	}
	if s := summarySystem("你知唔知"); !strings.Contains(s, "香港粵語") || !strings.Contains(s, `{"summary":"更新後的摘要"}`) {
		t.Fatal(s)
	}
}

func TestSummaryStore(t *testing.T) {
	for _, driver := range []string{"duckdb", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			s := fixtureDB(t, driver, true)
			scope, err := s.memoryScope(ctx, fixtureObservation(roomID))
			require(t, err)
			if v, err := s.summary(ctx, scope); err != nil || v != (channelSummary{}) {
				t.Fatal(v, err)
			}
			seedSummary(t, s, scope, testIDs(1, 19), nil)
			if rows, err := s.summaryPending(ctx, scope, "", 20, 200); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}
			seedSummary(t, s, scope, testIDs(20, 80), nil)
			rows, err := s.summaryPending(ctx, scope, "", 20, 200)
			require(t, err)
			if len(rows) != 60 {
				t.Fatal(len(rows))
			}
			for i, m := range rows {
				if m.ID != nextTestID(i+1) || !strings.HasPrefix(m.Text, "訊息 ") || m.Author != "小魚" || m.Attachments == nil {
					t.Fatal(i, m)
				}
			}
			if rows, err = s.summaryPending(ctx, scope, "", 20, 7); err != nil || len(rows) != 7 || rows[6].ID != nextTestID(7) {
				t.Fatal(rows, err)
			}
			save := func(previous string, next channelSummary, want bool) {
				t.Helper()
				saved, err := s.saveSummary(ctx, scope, previous, next)
				require(t, err)
				if saved != want {
					t.Fatalf("saved=%v for %q -> %+v", saved, previous, next)
				}
			}
			save("", channelSummary{"第一份", nextTestID(55), 55}, true)
			if v, err := s.summary(ctx, scope); err != nil || v != (channelSummary{"第一份", nextTestID(55), 55}) {
				t.Fatal(v, err)
			}
			if rows, err = s.summaryPending(ctx, scope, nextTestID(55), 20, 200); err != nil || len(rows) != 5 || rows[0].ID != nextTestID(56) {
				t.Fatal(rows, err)
			}
			save("", channelSummary{"過期", nextTestID(60), 5}, false)
			save(nextTestID(55), channelSummary{"倒退", nextTestID(55), 5}, false)
			save(nextTestID(55), channelSummary{"", nextTestID(60), 5}, true)
			if v, err := s.summary(ctx, scope); err != nil || v != (channelSummary{"", nextTestID(60), 60}) {
				t.Fatal(v, err)
			}
			if rows, err = s.summaryPending(ctx, scope, nextTestID(60), 20, 200); err != nil || len(rows) != 0 {
				t.Fatal(rows, err)
			}

			// Message IDs are compared as numbers, not as text.
			other, err := s.memoryScope(ctx, fixtureObservation("1200000000000000007"))
			require(t, err)
			seedSummary(t, s, other, []string{"1000", "999", "1001"}, nil)
			rows, err = s.summaryPending(ctx, other, "", 1, 200)
			require(t, err)
			if len(rows) != 2 || rows[0].ID != "999" || rows[1].ID != "1000" {
				t.Fatal(rows)
			}
			if rows, err = s.summaryPending(ctx, other, "999", 1, 200); err != nil || len(rows) != 1 || rows[0].ID != "1000" {
				t.Fatal(rows, err)
			}
			if saved, err := s.saveSummary(ctx, other, "", channelSummary{"短", "999", 1}); err != nil || !saved {
				t.Fatal(saved, err)
			}
			if saved, err := s.saveSummary(ctx, other, "999", channelSummary{"長", "1000", 1}); err != nil || !saved {
				t.Fatal(saved, err)
			}

			flipped := other.Observation
			flipped.Adult, flipped.ObservedAt = true, iso(time.Now().Add(time.Second))
			now, err := s.memoryScope(ctx, flipped)
			require(t, err)
			if now.Epoch != other.Epoch+1 {
				t.Fatal(now)
			}
			if saved, err := s.saveSummary(ctx, other, "1000", channelSummary{"舊範圍", "1001", 1}); err != nil || saved {
				t.Fatal(saved, err)
			}
			if v, err := s.summary(ctx, now); err != nil || v != (channelSummary{}) {
				t.Fatal(v, err)
			}

			fixtureInput(ctx, t, s, scope.Observation, summaryTurnID, userID, "mention", nil, "")
			require(t, s.apply(ctx, uuid.NewString(), Entry{Kind: "audit", TurnID: summaryTurnID, Event: &Audit{Stage: "summary", Outcome: "received",
				RouteID: "mock", RequestedModel: "model", Data: Fields{"model": "reported",
					"usage": Fields{"prompt_tokens": 100, "completion_tokens": 7, "prompt_tokens_details": Fields{"cached_tokens": 20}}}}}))
			u, err := s.usage(ctx, modelConfig{RouteID: "mock", Model: "model"}, false)
			require(t, err)
			if u != (usageTotals{1, 80, 20, 7}) {
				t.Fatal(u)
			}
		})
	}
}

func TestSummarizer(t *testing.T) {
	for _, driver := range []string{"duckdb", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			t.Run("below threshold", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 49, nil)
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 0 || f.stored(t) != (channelSummary{}) || len(f.audits(t)) != 0 {
					t.Fatal(f.model.inputs, f.stored(t), f.audits(t))
				}
			})
			t.Run("threshold", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, func(i int, m *Message) {
					switch i {
					case 3:
						m.ReferenceID = ptr(nextTestID(2))
						m.Text = "<@test-bot> 回覆二"
					case 4:
						m.Role, m.Bot, m.Text = "assistant", true, thinkingText
					case 5:
						m.Text, m.OCR = "", ptr("圖片文字")
					case 6:
						m.Text = ""
					case 7:
						m.Role, m.Text = "assistant", "bot 答案"
						m.ReferenceID = ptr(nextTestID(4))
					}
				})
				f.s.run(t.Context(), f.turn)
				if !reflect.DeepEqual(f.model.stages, []string{"summary"}) || f.model.inputs[0]["previousSummary"] != "" {
					t.Fatal(f.model.stages, f.model.inputs)
				}
				if !strings.HasPrefix(f.model.systems[0], summarySystem("x")[:30]) || !strings.HasSuffix(f.model.systems[0], trustBoundary) {
					t.Fatal(f.model.systems[0])
				}
				lines := summaryLines(t, f.model.inputs[0])
				if len(lines) != 48 || lines[len(lines)-1].Text != "訊息 50" {
					t.Fatal(len(lines), lines[len(lines)-1])
				}
				want := []catchupLine{{1, lines[0].Time, "小魚", false, 0, "訊息 1"}, {2, lines[0].Time, "小魚", false, 0, "訊息 2"},
					{3, lines[0].Time, "小魚", false, 2, "回覆二"}, {4, lines[0].Time, "小魚", false, 0, "圖片文字"},
					{5, lines[0].Time, "小魚", true, 0, "bot 答案"}}
				if _, err := time.Parse("01/02 15:04", lines[0].Time); err != nil || !reflect.DeepEqual(lines[:5], want) {
					t.Fatal(err, lines[:5])
				}
				if got := f.stored(t); got != (channelSummary{"摘要 1", nextTestID(50), 50}) {
					t.Fatal(got)
				}
				if got := f.audits(t); !reflect.DeepEqual(got, []string{"started", "stored"}) {
					t.Fatal(got)
				}
				var text string
				require(t, f.db.db.QueryRowContext(t.Context(), `SELECT f.text_value FROM audit_events e JOIN audit_event_fields f ON f.event_id = e.id
					WHERE e.turn_id = $1 AND e.stage = 'channel_summary' AND e.outcome = 'stored' AND f.path = ARRAY['summary']`, f.turn.ID).Scan(&text))
				if text != "摘要 1" {
					t.Fatal(text)
				}
				// Nothing new is pending, and the channel is also inside its interval.
				f.s.run(t.Context(), f.turn)
				f.clock = f.clock.Add(summaryInterval)
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 1 {
					t.Fatal(len(f.model.inputs))
				}
			})
			t.Run("batches and previous summary", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 400, nil)
				f.s.run(t.Context(), f.turn)
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 1 {
					t.Fatal("ran inside the interval")
				}
				f.clock = f.clock.Add(summaryInterval)
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 2 || f.model.inputs[1]["previousSummary"] != "摘要 1" {
					t.Fatal(f.model.inputs)
				}
				for i, input := range f.model.inputs {
					lines := summaryLines(t, input)
					if len(lines) != summaryBatch || lines[0].Text != fmt.Sprintf("訊息 %d", i*summaryBatch+1) ||
						lines[summaryBatch-1].Text != fmt.Sprintf("訊息 %d", (i+1)*summaryBatch) {
						t.Fatal(i, len(lines), lines[0], lines[len(lines)-1])
					}
				}
				if got := f.stored(t); got != (channelSummary{"摘要 2", nextTestID(300), 300}) {
					t.Fatal(got)
				}
			})
			t.Run("trigger above batch", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 200, nil)
				f.s.trigger = 201
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 0 {
					t.Fatal("ran below the trigger")
				}
				f.s.trigger = 200
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 1 || len(summaryLines(t, f.model.inputs[0])) != summaryBatch || f.stored(t).ThroughID != nextTestID(150) {
					t.Fatal(f.model.inputs, f.stored(t))
				}
			})
			t.Run("size cap keeps the rest pending", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 100, func(_ int, m *Message) { m.Text += strings.Repeat("長", 500) })
				f.s.run(t.Context(), f.turn)
				lines := summaryLines(t, f.model.inputs[0])
				got := f.stored(t)
				if len(lines) == 0 || len(lines) >= 100 || utf16Len(compactJSON(lines)) > summaryChars ||
					utf16Len(lines[0].Text) != summaryLineChars || got.ThroughID != nextTestID(len(lines)) || got.Count != len(lines) {
					t.Fatal(len(lines), got)
				}
			})
			t.Run("nothing usable", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, func(_ int, m *Message) { m.Role, m.Bot, m.Text = "assistant", true, thinkingText })
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 0 || f.stored(t) != (channelSummary{"", nextTestID(50), 50}) ||
					!reflect.DeepEqual(f.audits(t), []string{"started", "empty"}) {
					t.Fatal(f.model.inputs, f.stored(t), f.audits(t))
				}
			})
			t.Run("model failure backs off", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, nil)
				f.model.fail = true
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 1 || f.stored(t) != (channelSummary{}) || !reflect.DeepEqual(f.audits(t), []string{"started", "failed"}) {
					t.Fatal(f.model.inputs, f.stored(t), f.audits(t))
				}
				f.model.fail = false
				f.s.run(t.Context(), f.turn)
				f.clock = f.clock.Add(summaryBackoff - time.Second)
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 1 {
					t.Fatal("retried during the backoff")
				}
				f.clock = f.clock.Add(time.Second)
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 2 || f.stored(t).ThroughID != nextTestID(50) {
					t.Fatal(f.model.inputs, f.stored(t))
				}
			})
			t.Run("adult scope", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, nil)
				f.turn.Scope.Adult = true
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 0 || len(f.audits(t)) != 0 {
					t.Fatal(f.model.inputs, f.audits(t))
				}
			})
			t.Run("cancelled", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, nil)
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				f.s.run(ctx, f.turn)
				if len(f.model.inputs) != 0 {
					t.Fatal(f.model.inputs)
				}
			})
			t.Run("scope changes during ask", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, nil)
				f.model.before = func() {
					o := f.turn.Scope.Observation
					o.Adult, o.ObservedAt = true, iso(time.Now().Add(time.Second))
					_, err := f.db.memoryScope(t.Context(), o)
					require(t, err)
				}
				f.s.run(t.Context(), f.turn)
				var reason string
				require(t, f.db.db.QueryRowContext(t.Context(), `SELECT f.text_value FROM audit_events e JOIN audit_event_fields f ON f.event_id = e.id
					WHERE e.turn_id = $1 AND e.stage = 'channel_summary' AND e.outcome = 'failed' AND f.path = ARRAY['reason']`, f.turn.ID).Scan(&reason))
				if len(f.model.inputs) != 1 || f.stored(t) != (channelSummary{}) || reason != "stale" {
					t.Fatal(f.model.inputs, f.stored(t), reason)
				}
			})
			t.Run("concurrent writer wins", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, nil)
				f.model.after = func() {
					saved, err := f.db.saveSummary(t.Context(), f.turn.Scope, "", channelSummary{"別人", nextTestID(10), 10})
					if err != nil || !saved {
						t.Fatal(saved, err)
					}
				}
				f.s.run(t.Context(), f.turn)
				if f.stored(t) != (channelSummary{"別人", nextTestID(10), 10}) || !reflect.DeepEqual(f.audits(t), []string{"started", "stale"}) {
					t.Fatal(f.stored(t), f.audits(t))
				}
			})
			t.Run("busy", func(t *testing.T) {
				f := newSummaryFixture(t, driver, 50, nil)
				f.s.sem <- struct{}{}
				f.s.run(t.Context(), f.turn)
				if len(f.model.inputs) != 0 || len(f.s.sem) != 1 {
					t.Fatal(f.model.inputs)
				}
			})
		})
	}
}

func TestContextSummary(t *testing.T) {
	for _, driver := range []string{"duckdb", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			ctx := t.Context()
			db := fixtureDB(t, driver, true)
			scope, err := db.memoryScope(ctx, fixtureObservation(roomID))
			require(t, err)
			seedSummary(t, db, scope, testIDs(1, 30), nil)
			fixtureInput(ctx, t, db, scope.Observation, summaryTurnID, userID, "mention", nil, "")
			turn, err := db.loadTurn(ctx, db.db, summaryTurnID)
			require(t, err)
			b := &contextBuilder{store: db, discord: &testDiscord{}, botID: "test-bot", historyLimit: 20, summaries: true}
			var events []Audit
			build := func(turn Turn) conversationInput {
				t.Helper()
				events = nil
				out, err := b.build(ctx, turn, func(a Audit) error { events = append(events, a); return nil })
				require(t, err)
				if len(out.History) != 20 {
					t.Fatal(len(out.History))
				}
				return out
			}
			assembled := func() Fields {
				t.Helper()
				for _, e := range events {
					if e.Stage == "context" && e.Outcome == "assembled" {
						return e.Data.(Fields)
					}
				}
				t.Fatal(events)
				return nil
			}
			if out := build(turn); out.Summary != "" || strings.Contains(compactJSON(out), `"summary"`) {
				t.Fatal(out.Summary)
			}
			if _, ok := assembled()["summary"]; ok {
				t.Fatal(events)
			}
			saved, err := db.saveSummary(ctx, scope, "", channelSummary{"較早的摘要", nextTestID(10), 10})
			if err != nil || !saved {
				t.Fatal(saved, err)
			}
			if out := build(turn); out.Summary != "較早的摘要" {
				t.Fatal(out.Summary)
			}
			if data := assembled(); data["summary"] != "較早的摘要" || data["summaryThroughId"] != nextTestID(10) {
				t.Fatal(data)
			}
			adult := turn
			adult.Scope.Adult = true
			if out := build(adult); out.Summary != "" {
				t.Fatal(out.Summary)
			}
			b.summaries = false
			if out := build(turn); out.Summary != "" {
				t.Fatal(out.Summary)
			}
			b.summaries = true
			saved, err = db.saveSummary(ctx, scope, nextTestID(10), channelSummary{"涵蓋本輪", summaryTurnID, 21})
			if err != nil || !saved {
				t.Fatal(saved, err)
			}
			if out := build(turn); out.Summary != "" {
				t.Fatal(out.Summary)
			}
		})
	}
}

func TestConversationSummary(t *testing.T) {
	input := conversationInput{Current: contextMessage{ID: "600", AuthorID: "40", Author: "小魚", Role: "user", Text: "之前說好的事呢？"},
		History: []contextMessage{}, Summary: "小魚答應週五交報告。"}
	m := &summaryModel{t: t}
	c := conversation{model: m, p: prompts{General: "你是測試 Bot。"}}
	result, err := c.run(t.Context(), Turn{Trigger: "installed"}, input, func(Audit) error { return nil }, func() error { return nil }, nil)
	require(t, err)
	if result.State != "answered" || !reflect.DeepEqual(m.stages, []string{"decide", "answer"}) {
		t.Fatal(result, m.stages)
	}
	if _, ok := m.inputs[0]["summary"]; ok || strings.Contains(m.systems[0], summaryHint) {
		t.Fatal(m.inputs[0], m.systems[0])
	}
	if m.inputs[1]["summary"] != input.Summary || !strings.Contains(m.systems[1], summaryHint) {
		t.Fatal(m.inputs[1], m.systems[1])
	}
	if input.Summary == "" {
		t.Fatal("caller input was modified")
	}
}

type skipModel struct{}

func (skipModel) ask(_ context.Context, stage string, _ Prompt, _ func(Fields) bool, _ Record, guard func() error) (Fields, error) {
	if stage != "decide" {
		return nil, errors.New("unexpected stage " + stage)
	}
	return Fields{"action": "skip", "reason": "閒聊"}, guard()
}
func TestWorkerSummaryHook(t *testing.T) {
	called := []string{}
	w := &turnWorker{summarize: func(t Turn) { called = append(called, t.ID) }}
	require(t, w.process(t.Context(), Turn{ID: "1", State: "sent"}))
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require(t, w.process(cancelled, Turn{ID: "2", State: "sent"}))
	if !reflect.DeepEqual(called, []string{"1"}) {
		t.Fatal(called)
	}
	require(t, (&turnWorker{}).process(t.Context(), Turn{ID: "3", State: "sent"}))

	ctx := t.Context()
	db := fixtureDB(t, "duckdb", true)
	ch := fixtureObservation(roomID)
	_, err := db.changeInstallation(ctx, ch, "install", Invocation{ID: "1200000000000000004", ActorID: userID, At: iso(time.Now().Add(-time.Minute))})
	require(t, err)
	fixtureInput(ctx, t, db, ch, summaryTurnID, userID, "installed", nil, "")
	turn, err := db.claim(ctx, nil, true, false, false)
	require(t, err)
	if turn == nil || turn.ID != summaryTurnID {
		t.Fatalf("%+v", turn)
	}
	d := &testDiscord{sent: map[string]Message{}}
	w = &turnWorker{store: db, journal: fixtureJournal(t, db), discord: d, summarize: w.summarize,
		context:      &contextBuilder{store: db, discord: d, botID: "test-bot", historyLimit: 20},
		conversation: &conversation{model: skipModel{}, p: prompts{General: "你是測試機器人。"}}}
	require(t, w.process(ctx, *turn))
	if testQueueState(t, db, summaryTurnID) != "skipped" || !reflect.DeepEqual(called, []string{"1", summaryTurnID}) {
		t.Fatal(testQueueState(t, db, summaryTurnID), called)
	}
}
