package bot

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type chatDiscord interface {
	inspect(context.Context, Scope) (*Observation, error)
	history(context.Context, string, string, int) ([]Message, error)
	send(context.Context, string, string, string) (Message, error)
	edit(context.Context, string, string, string) (Message, error)
	findThinking(context.Context, string, string, time.Time) (string, error)
	discardThinking(context.Context, string, string) (bool, error)
}
type rejectedDelivery struct{ code string }

func (e *rejectedDelivery) Error() string { return e.code }

var errScopeChanged = errors.New("channel scope changed")

const nonceWindow = 60 * time.Second
const maxSendAttempts = 2

type turnWorker struct {
	store        *Store
	journal      *Journal
	discord      chatDiscord
	context      *contextBuilder
	conversation *conversation
	peers        peerPolicy
	summarize    func(Turn)
}

func (w *turnWorker) audit(ctx context.Context, id string) Record {
	return func(a Audit) error { return w.journal.commit(ctx, Entry{Kind: "audit", TurnID: id, Event: &a}) }
}
func (w *turnWorker) current(ctx context.Context, t Turn) (bool, error) {
	var at *string
	if !t.direct() {
		at = &t.Message.CreatedAt
	}
	matches, err := w.store.channelMatches(ctx, t.Scope, at)
	if err != nil || !matches {
		return false, err
	}
	observed, err := w.discord.inspect(ctx, t.Scope)
	if err != nil || observed == nil {
		return false, err
	}
	if observed.Adult != t.Scope.Adult {
		return false, w.journal.commit(ctx, Entry{Kind: "channel", Channel: observed})
	}
	return w.store.channelMatches(ctx, t.Scope, at)
}
func (w *turnWorker) generate(ctx context.Context, t Turn) error {
	record := w.audit(ctx, t.ID)
	guard := func() error {
		if err := record(Audit{Stage: "channel_scope", Outcome: "started"}); err != nil {
			return err
		}
		ok, err := w.current(ctx, t)
		if err != nil {
			return err
		}
		if !ok {
			return errScopeChanged
		}
		return record(Audit{Stage: "channel_scope", Outcome: "confirmed"})
	}
	acknowledged := false
	show := func() error {
		ack, err := w.show(ctx, t)
		acknowledged = ack
		return err
	}
	run := func() (outcome, error) {
		if err := guard(); err != nil {
			return outcome{}, err
		}
		if t.Message.Bot {
			res, err := w.store.claimPeer(ctx, t, w.peers)
			if err != nil {
				return outcome{}, err
			}
			status := "blocked"
			if res.Allowed {
				status = "allowed"
			}
			if err := record(Audit{Stage: "peer_gate", Outcome: status, Data: res}); err != nil {
				return outcome{}, err
			}
			if !res.Allowed {
				err := record(Audit{Stage: "decision", Outcome: "skip", Data: Fields{"reason": res.Reason}})
				if err != nil {
					return outcome{}, err
				}
				err = w.journal.commit(ctx, Entry{Kind: "finish", TurnID: t.ID, Outcome: "skipped", Data: Fields{"reason": res.Reason}})
				return outcome{}, err
			}
		}
		var onReply func() error
		if t.direct() {
			if err := show(); err != nil {
				return outcome{}, err
			}
		} else {
			onReply = func() error {
				if err := guard(); err != nil {
					return err
				}
				return show()
			}
		}
		input, err := w.context.build(ctx, t, record)
		if err != nil {
			return outcome{}, err
		}
		return w.conversation.run(ctx, t, input, record, guard, onReply)
	}
	result, err := run()
	event := Entry{Kind: "finish", TurnID: t.ID, Outcome: result.State, Reply: result.Reply}
	if err != nil {
		var journal *journalError
		if errors.As(err, &journal) || ctx.Err() != nil {
			return err
		}
		reason := "context_or_platform_failure"
		if errors.Is(err, errScopeChanged) {
			reason = "scope_or_installation_changed"
		}
		var me *modelError
		if errors.As(err, &me) {
			reason = me.stage
		}
		event.Outcome = "failed"
		if !errors.Is(err, errScopeChanged) && (t.direct() || acknowledged) {
			event.Reply = ptr(temporaryError)
		}
		event.Data = Fields{"reason": reason}
	}
	if event.Outcome == "" {
		return nil
	}
	return w.journal.commit(ctx, event)
}
func (w *turnWorker) show(ctx context.Context, t Turn) (bool, error) {
	e := Entry{Kind: "thinking", TurnID: t.ID, Outcome: "started"}
	if err := w.journal.commit(ctx, e); err != nil {
		return false, err
	}
	m, err := w.discord.send(ctx, t.Scope.ChannelID, t.ID, thinkingText)
	if err != nil {
		var rejected *rejectedDelivery
		e.Outcome = "uncertain"
		if _, limited := rateLimitDelay(err); limited || errors.As(err, &rejected) {
			e.Outcome = "rejected"
		}
		return e.Outcome != "rejected", w.journal.commit(ctx, e)
	}
	e.Outcome, e.MessageID = "posted", m.ID
	return true, w.journal.commit(ctx, e)
}
func (w *turnWorker) thinking(ctx context.Context, t Turn) (string, error) {
	if t.ThinkingID != nil || t.ThinkingStarted == nil {
		return val(t.ThinkingID), nil
	}
	id, err := w.discord.findThinking(ctx, t.Scope.ChannelID, t.ID, *t.ThinkingStarted)
	if err != nil {
		return "", w.audit(ctx, t.ID)(Audit{Stage: "thinking", Outcome: "lookup_failed"})
	}
	if id != "" {
		err = w.journal.commit(ctx, Entry{Kind: "thinking", TurnID: t.ID, Outcome: "posted", MessageID: id})
	}
	return id, err
}
func expired(t *time.Time) bool { return t != nil && time.Since(*t) >= nonceWindow }

func (w *turnWorker) deliver(ctx context.Context, t Turn) (retry time.Duration, err error) {
	record := w.audit(ctx, t.ID)
	thinking, err := w.thinking(ctx, t)
	if err != nil {
		return 0, err
	}
	failure := "delivery_failed"
	if t.State == "sending" || (t.ThinkingStarted != nil && thinking == "") {
		failure = "delivery_unknown"
	}
	fail := func(reason string, extras Fields) (time.Duration, error) {
		if thinking != "" {
			status := "discard_not_needed"
			switch deleted, err := w.discord.discardThinking(ctx, t.Scope.ChannelID, thinking); {
			case err != nil:
				status = "discard_failed"
			case deleted:
				status = "discarded"
			}
			if err := record(Audit{Stage: "thinking", Outcome: status, Data: Fields{"messageId": thinking}}); err != nil {
				return 0, err
			}
		}
		if extras == nil {
			extras = Fields{}
		}
		extras["reason"] = reason
		return 0, w.journal.commit(ctx, Entry{Kind: "delivery", TurnID: t.ID, Outcome: failure, Data: extras})
	}
	nonceExpired := func() bool { return thinking == "" && (expired(t.ThinkingStarted) || expired(t.SendStarted)) }
	if t.Attempts >= maxSendAttempts || nonceExpired() {
		return fail("nonce_retry_expired_or_exhausted", nil)
	}
	if val(t.Reply) == "" {
		return fail("missing_reply", nil)
	}
	started, attempt, err := w.store.startSending(ctx, t.ID)
	if err != nil {
		return 0, err
	}
	stage := "discord_send"
	if thinking != "" {
		stage = "discord_edit"
	}
	if err := record(Audit{Stage: stage, Outcome: "started", Data: Fields{"nonce": t.ID, "messageId": optional(thinking), "attempts": attempt}}); err != nil {
		return 0, err
	}
	ok, err := w.current(ctx, t)
	if err != nil {
		var j *journalError
		if errors.As(err, &j) || ctx.Err() != nil {
			return 0, err
		}
		if err := record(Audit{Stage: "delivery_scope", Outcome: "failed"}); err != nil {
			return 0, err
		}
	}
	if !ok || (thinking == "" && (expired(&started) || nonceExpired())) {
		return fail("scope_or_nonce_changed_before_send", nil)
	}
	var m Message
	if thinking == "" {
		m, err = w.discord.send(ctx, t.Scope.ChannelID, t.ID, *t.Reply)
		if err == nil && t.ThinkingStarted != nil && m.Text == thinkingText {
			thinking = m.ID
			if err := w.journal.commit(ctx, Entry{Kind: "thinking", TurnID: t.ID, Outcome: "posted", MessageID: thinking}); err != nil {
				return 0, err
			}
			stage = "discord_edit"
			if err := record(Audit{Stage: stage, Outcome: "started", Data: Fields{"messageId": thinking, "attempts": attempt}}); err != nil {
				return 0, err
			}
		}
	}
	if err == nil && thinking != "" {
		m, err = w.discord.edit(ctx, t.Scope.ChannelID, thinking, *t.Reply)
	}
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if wait, limited := rateLimitDelay(err); limited {
			fields := Fields{"attempts": attempt, "retryAfterMs": wait.Milliseconds()}
			if err := record(Audit{Stage: stage, Outcome: "rate_limited", Data: fields}); err != nil {
				return 0, err
			}
			if attempt < maxSendAttempts && time.Now().Add(wait).Before(started.Add(nonceWindow)) {
				return wait, nil
			}
			return fail("discord_rate_limit_exhausted", fields)
		}
		var r *rejectedDelivery
		if errors.As(err, &r) {
			return fail("discord_rejected", Fields{"code": r.code, "attempts": attempt})
		}
		return 150 * time.Millisecond, record(Audit{Stage: stage, Outcome: "uncertain", Data: Fields{"attempts": attempt}})
	}
	return 0, w.journal.commit(ctx, Entry{Kind: "delivery", TurnID: t.ID, Outcome: "sent", Message: &m})
}
func (w *turnWorker) process(ctx context.Context, t Turn) error {
	err := w.processTurn(ctx, t)
	if err == nil && w.summarize != nil && ctx.Err() == nil {
		w.summarize(t)
	}
	return err
}
func (w *turnWorker) processTurn(ctx context.Context, t Turn) error {
	id := t.ID
	if t.State == "processing" {
		if err := w.generate(ctx, t); err != nil {
			return err
		}
		var err error
		t, err = w.store.loadTurn(ctx, w.store.db, id)
		if err != nil {
			return err
		}
	}
	for t.State == "ready" || t.State == "sending" {
		retry, err := w.deliver(ctx, t)
		if err != nil || retry == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
		t, err = w.store.loadTurn(ctx, w.store.db, id)
		if err != nil {
			return err
		}
	}
	return nil
}

type workResult struct {
	id  string
	err error
}
type turnClaimer interface {
	claim(context.Context, []string, bool, bool, bool) (*Turn, error)
}

// The dispatcher is the only owner of runnable work. Workers retain their
// slot through delivery retries as well as model calls.
func schedule(ctx context.Context, workerCtx context.Context, n int, store turnClaimer, process func(context.Context, Turn) error) error {
	completed := make(chan workResult, n)
	active := map[string]bool{} // value is true for background work
	streak := 0
	poll := time.NewTicker(150 * time.Millisecond)
	defer poll.Stop()
	var terminal error
	for {
		if ctx.Err() == nil && terminal == nil {
			for len(active) < n && ctx.Err() == nil {
				owned := make([]string, 0, len(active))
				background := false
				for id, b := range active {
					owned = append(owned, id)
					background = background || b
				}
				t, err := store.claim(workerCtx, owned, !background, n == 1, streak >= 8)
				if err != nil {
					report("queue_claim_failed", err)
					break
				}
				if t == nil {
					break
				}
				active[t.ID] = !t.direct()
				if t.direct() {
					streak = min(streak+1, 8)
				} else {
					streak = 0
				}
				go func(t Turn) { completed <- workResult{t.ID, process(workerCtx, t)} }(*t)
			}
		}
		if ctx.Err() != nil || terminal != nil {
			for len(active) > 0 {
				res := <-completed
				delete(active, res.id)
				if res.err != nil && !errors.Is(res.err, context.Canceled) && terminal == nil {
					terminal = res.err
				}
			}
			return terminal
		}
		select {
		case res := <-completed:
			delete(active, res.id)
			if res.err != nil && workerCtx.Err() == nil {
				terminal = fmt.Errorf("turn interrupted: %w", res.err)
			}
		case <-poll.C:
		case <-ctx.Done():
		}
	}
}
