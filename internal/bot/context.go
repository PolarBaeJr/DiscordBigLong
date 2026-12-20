package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
)

type contextMessage struct {
	ID              string  `json:"id"`
	ReferenceID     *string `json:"referenceId"`
	Author          string  `json:"author"`
	AuthorID        string  `json:"authorId"`
	Bot             bool    `json:"isBot"`
	Role            string  `json:"role"`
	Text            string  `json:"text"`
	ImageText       string  `json:"imageText,omitempty"`
	AttachmentCount int     `json:"attachmentCount,omitempty"`
}
type conversationInput struct {
	Self struct {
		ID string `json:"id"`
	} `json:"self"`
	Current   contextMessage   `json:"current"`
	History   []contextMessage `json:"history"`
	Summary   string           `json:"summary,omitempty"`
	Knowledge []struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	} `json:"knowledge,omitempty"`
}
type contextBuilder struct {
	store                                 *Store
	discord                               chatDiscord
	botID                                 string
	embed                                 *embedder
	ocr                                   *imageReader
	historyLimit, memoryLimit, imageLimit int
	similarity                            float64
	summaries                             bool
}

func usableHistory(m Message) bool {
	return !(m.Bot || m.Role == "assistant") || (m.Text != thinkingText && !repeatedClosing.MatchString(m.Text))
}
func contextSnapshot(m Message, botID string, current bool) contextMessage {
	textLimit, ocrLimit := 700, 700
	if current {
		textLimit, ocrLimit = 4000, 2400
	}
	return contextMessage{ID: m.ID, ReferenceID: m.ReferenceID, Author: clip(m.Author, 100), AuthorID: m.AuthorID,
		Bot: m.Bot || m.Role == "assistant", Role: m.Role, Text: clip(withoutMention(m.Text, botID), textLimit),
		ImageText: clip(val(m.OCR), ocrLimit), AttachmentCount: len(m.Attachments)}
}
func forMemory(m Message, botID string) string {
	text, ocr := withoutMention(m.Text, botID), val(m.OCR)
	if text != "" && ocr != "" {
		text += "\n"
	}
	return clip(text+ocr, 2400)
}
func (b *contextBuilder) recognize(ctx context.Context, m Message, audit Record) (Message, error) {
	if m.OCR != nil || len(m.Attachments) == 0 {
		return m, nil
	}
	if b.ocr == nil {
		return m, audit(Audit{Stage: "ocr", Outcome: "disabled"})
	}
	count := 0
	extracted := []string{}
	failed := false
	for _, a := range m.Attachments {
		if !eligibleImage(a) {
			continue
		}
		count++
		d := Fields{"attachmentId": a.ID}
		if err := audit(Audit{Stage: "ocr", Outcome: "started", Data: d}); err != nil {
			return m, err
		}
		t, err := b.ocr.read(ctx, a)
		result := "empty"
		switch {
		case err != nil:
			failed = true
			result = "failed"
		case t != "":
			extracted = append(extracted, t)
			result = "received"
			d = Fields{"attachmentId": a.ID, "text": t}
		default:
			d = Fields{"attachmentId": a.ID, "text": ""}
		}
		if err := audit(Audit{Stage: "ocr", Outcome: result, Data: d}); err != nil {
			return m, err
		}
		if count == b.imageLimit {
			break
		}
	}
	if count == 0 {
		return m, audit(Audit{Stage: "ocr", Outcome: "unsupported"})
	}
	text := strings.Join(extracted, "\n")
	if text != "" || !failed {
		if err := b.store.saveOCR(ctx, m.ID, text); err != nil {
			return m, err
		}
	}
	if text != "" {
		m.OCR = &text
	}
	return m, nil
}
func (b *contextBuilder) build(ctx context.Context, t Turn, audit Record) (conversationInput, error) {
	var out conversationInput
	out.Self.ID = b.botID
	stored, err := b.store.recent(ctx, t, b.historyLimit)
	if err != nil {
		return out, err
	}
	stored = slices.DeleteFunc(stored, func(m Message) bool { return !usableHistory(m) })
	recent := stored
	if t.direct() || len(stored) < b.historyLimit {
		if err := audit(Audit{Stage: "discord_history", Outcome: "started"}); err != nil {
			return out, err
		}
		fetched, err := b.discord.history(ctx, t.Scope.ChannelID, t.ID, b.historyLimit)
		if err != nil {
			if err := audit(Audit{Stage: "discord_history", Outcome: "failed"}); err != nil {
				return out, err
			}
		} else {
			local, merged := map[string]bool{}, map[string]Message{}
			for _, m := range fetched {
				if usableHistory(m) && beforeID(m.ID, t.ID) && (t.Scope.HistoryAfter == nil || m.CreatedAt >= *t.Scope.HistoryAfter) {
					merged[m.ID] = m
				}
			}
			for _, m := range stored {
				local[m.ID] = true
				merged[m.ID] = m
			}
			recent = make([]Message, 0, len(merged))
			for _, m := range merged {
				recent = append(recent, m)
			}
			slices.SortFunc(recent, newer)
			recent = recent[:min(len(recent), b.historyLimit)]
			backfill := []Message{}
			used := []string{}
			for _, m := range recent {
				if !local[m.ID] {
					backfill = append(backfill, m)
					used = append(used, m.ID)
				}
			}
			if err := b.store.saveContext(ctx, t, backfill); err != nil {
				return out, err
			}
			if err := audit(Audit{Stage: "discord_history", Outcome: "received", Data: Fields{"usedIds": used, "returnedCount": len(fetched)}}); err != nil {
				return out, err
			}
		}
	}
	parent, err := b.store.dependency(ctx, t)
	if err != nil {
		return out, err
	}
	if parent != nil && usableHistory(*parent) && !slices.ContainsFunc(recent, func(m Message) bool { return m.ID == parent.ID }) {
		// Prioritize the explicitly referenced answer within the same history cap.
		if len(recent) == b.historyLimit {
			recent = recent[:len(recent)-1]
		}
		recent = append(recent, *parent)
		slices.SortFunc(recent, newer)
	}
	input, err := b.recognize(ctx, t.Message, audit)
	if err != nil {
		return out, err
	}
	for i, m := range recent {
		if m.ID == val(input.ReferenceID) {
			recent[i], err = b.recognize(ctx, m, audit)
			if err != nil {
				return out, err
			}
		}
	}
	if err := b.index(ctx, input, recent, audit); err != nil {
		return out, err
	}
	out.Current = contextSnapshot(input, b.botID, true)
	out.History = make([]contextMessage, len(recent))
	ids := make([]string, len(recent))
	for i, m := range recent {
		out.History[len(recent)-1-i] = contextSnapshot(m, b.botID, false)
		ids[i] = m.ID
	}
	data := Fields{"recentIds": ids, "memoryIds": []string{}, "history": out.History}
	if b.summaries && !t.Scope.Adult {
		// The summary is optional background; a failed read never fails the turn.
		v, err := b.store.summary(ctx, t.Scope)
		if err != nil {
			if ctx.Err() != nil {
				return out, err
			}
			if err := audit(Audit{Stage: "channel_summary", Outcome: "read_failed"}); err != nil {
				return out, err
			}
		} else if v.Text != "" && beforeID(v.ThroughID, t.ID) {
			out.Summary = v.Text
			data["summary"], data["summaryThroughId"] = v.Text, v.ThroughID
		}
	}
	err = audit(Audit{Stage: "context", Outcome: "assembled", Data: data})
	return out, err
}
func newer(a, b Message) int {
	if a.ID == b.ID {
		return 0
	}
	if beforeID(a.ID, b.ID) {
		return 1
	}
	return -1
}
func (b *contextBuilder) index(ctx context.Context, input Message, recent []Message, audit Record) error {
	if b.embed == nil {
		return nil
	}
	text := forMemory(input, b.botID)
	if text == "" {
		return nil
	}
	if err := audit(Audit{Stage: "memory_index", Outcome: "started"}); err != nil {
		return err
	}
	ids, contents := []string{}, []string{}
	for _, m := range recent {
		if v := forMemory(m, b.botID); v != "" {
			ids = append(ids, m.ID)
			contents = append(contents, v)
		}
	}
	missing, err := b.store.missingVectors(ctx, b.embed.key, ids)
	if err != nil {
		return err
	}
	batch := []string{text}
	indexIDs := []string{input.ID}
	for i, id := range ids {
		if missing[id] {
			batch = append(batch, contents[i])
			indexIDs = append(indexIDs, id)
		}
	}
	vectors, err := b.embed.encode(ctx, batch, audit)
	if err != nil {
		var me *modelError
		if !errors.As(err, &me) {
			return err
		}
		return audit(Audit{Stage: "memory_index", Outcome: "degraded"})
	}
	if err := b.store.saveVectors(ctx, b.embed.key, indexIDs, vectors); err != nil {
		return err
	}
	return audit(Audit{Stage: "memory_index", Outcome: "received", Data: Fields{"messageIds": indexIDs}})
}
func (b *contextBuilder) recall(ctx context.Context, t Turn, input conversationInput, query string, audit Record, guard func() error) (*conversationInput, error) {
	if err := guard(); err != nil {
		return nil, err
	}
	if err := audit(Audit{Stage: "memory", Outcome: "started", Data: Fields{"query": query, "minSimilarity": b.similarity}}); err != nil {
		return nil, err
	}
	vector, err := b.embed.encode(ctx, []string{query}, audit)
	if err != nil {
		var me *modelError
		if !errors.As(err, &me) {
			return nil, err
		}
		return nil, audit(Audit{Stage: "memory", Outcome: "degraded"})
	}
	if err := guard(); err != nil {
		return nil, err
	}
	before := t.ID
	ids := []string{}
	exclude := []string{t.ID}
	for _, m := range input.History {
		if beforeID(m.ID, before) {
			before = m.ID
		}
		exclude = append(exclude, m.ID)
		ids = append(ids, m.ID)
	}
	matches, err := b.store.search(ctx, t, b.embed.key, vector[0], before, exclude, b.similarity, b.memoryLimit)
	if err != nil {
		return nil, audit(Audit{Stage: "memory", Outcome: "failed"})
	}
	matches = slices.DeleteFunc(matches, func(m Message) bool { return !usableHistory(m) })
	matchIDs := make([]string, len(matches))
	for i, m := range matches {
		matchIDs[i] = m.ID
	}
	label := "received"
	if len(matches) == 0 {
		label = "empty"
	}
	if err := audit(Audit{Stage: "memory", Outcome: label, Data: Fields{"messageIds": matchIDs}}); err != nil {
		return nil, err
	}
	if len(matches) == 0 {
		return nil, nil
	}
	input.History = slices.Clone(input.History)
	for _, m := range matches {
		if m.Knowledge {
			input.Knowledge = append(input.Knowledge, struct {
				ID   string `json:"id"`
				Text string `json:"text"`
			}{m.ID, m.Text})
		} else {
			input.History = append(input.History, contextSnapshot(m, b.botID, false))
		}
	}
	slices.SortFunc(input.History, func(a, b contextMessage) int {
		if a.ID == b.ID {
			return 0
		}
		if beforeID(a.ID, b.ID) {
			return -1
		}
		return 1
	})
	data := Fields{"recentIds": ids, "memoryIds": matchIDs, "history": input.History}
	if len(input.Knowledge) > 0 {
		data["knowledge"] = input.Knowledge
	}
	return &input, audit(Audit{Stage: "context", Outcome: "assembled", Data: data})
}
