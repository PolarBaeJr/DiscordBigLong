package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
)

type prompts struct{ General, Adult, Filter, Refusal, Style string }

var refusalText = regexp.MustCompile(`回覆固定為：「([^」]+)」`)

func loadPrompts() (p prompts, err error) {
	for _, f := range []struct {
		name  string
		value *string
	}{
		{"systemPrompt.md", &p.General}, {"system18Prompt.md", &p.Adult}, {"filterSystemPrompt.md", &p.Filter},
	} {
		data, err := os.ReadFile(f.name)
		if err != nil {
			return p, fmt.Errorf("cannot read %s", f.name)
		}
		*f.value = string(data)
	}
	r := refusalText.FindStringSubmatch(p.Filter)
	if strings.TrimSpace(p.General) == "" || strings.TrimSpace(p.Adult) == "" || len(r) != 2 {
		return p, errors.New("invalid system prompt files")
	}
	p.Refusal = r[1]
	// Optional: a short style reminder placed after every other reply
	// instruction, where it outweighs the much longer persona text.
	if data, err := os.ReadFile("replyStylePrompt.md"); err == nil {
		p.Style = strings.TrimSpace(string(data))
	}
	return p, nil
}
func prompt(system string, input any) Prompt {
	return Prompt{{"system", system + "\n" + trustBoundary}, {"user", compactJSON(input)}}
}
func field(o Fields, k string) string { s, _ := o[k].(string); return s }
func textLen(o Fields, k string, low, high int, trim bool) bool {
	s, ok := o[k].(string)
	if !ok {
		return false
	}
	if trim {
		s = strings.TrimSpace(s)
	}
	n := utf16Len(s)
	return n >= low && n <= high
}
func validateDecision(o Fields) bool {
	action := field(o, "action")
	return len(o) == 2 && (action == "reply" || action == "skip") && textLen(o, "reason", 0, 200, false)
}
func validateReview(o Fields) bool {
	action := field(o, "verdict")
	if action != "allow" && action != "reject" {
		return false
	}
	_, exists := o["reason"]
	return len(o) == 1 || (len(o) == 2 && exists && textLen(o, "reason", 1, 200, true))
}
func validateGate(o Fields) bool {
	_, ok := o["public"].(bool)
	return len(o) == 1 && ok
}
func validateDraft(memory, search bool) func(Fields) bool {
	return func(o Fields) bool {
		return len(o) == 1 && (textLen(o, "final_text", 1, 12000, false) ||
			(memory && textLen(o, "memory_query", 1, 240, true)) || (search && textLen(o, "search_query", 1, 160, false)))
	}
}
func indices(o Fields) ([]int, bool) {
	raw, ok := o["source_indices"].([]any)
	if !ok || len(raw) > 5 {
		return nil, false
	}
	result := []int{}
	for _, r := range raw {
		number, ok := r.(json.Number)
		if !ok {
			return nil, false
		}
		n, e := number.Int64()
		if e != nil {
			// Accept whole JSON numbers even when written with decimal notation.
			v, e := number.Float64()
			if e != nil || v != float64(int64(v)) {
				return nil, false
			}
			n = int64(v)
		}
		result = append(result, int(n))
	}
	return result, true
}
func validateAnswer(sourced bool) func(Fields) bool {
	return func(o Fields) bool {
		if !textLen(o, "final_text", 1, 12000, false) {
			return false
		}
		if len(o) == 1 {
			return true
		}
		_, ok := indices(o)
		return sourced && len(o) == 2 && ok
	}
}

type outcome struct {
	State string
	Reply *string
}
type modelAsker interface {
	ask(context.Context, string, Prompt, func(Fields) bool, Record, func() error) (Fields, error)
}
type conversation struct {
	model      modelAsker
	p          prompts
	memory     *contextBuilder
	searchRoot string
	client     *http.Client
}

func (c *conversation) allow(ctx context.Context, stage string, input any, audit Record, guard func() error) (bool, error) {
	label := "輸入及前文"
	if stage == "output" {
		label = "候選回覆及其語境"
	}
	review, err := c.model.ask(ctx, "filter_"+stage, prompt(c.p.Filter+fmt.Sprintf(reviewPrompt, label), input), validateReview, audit, guard)
	if err != nil {
		return false, err
	}
	verdict := field(review, "verdict")
	reason := strings.TrimSpace(field(review, "reason"))
	if reason == "" && verdict == "reject" {
		reason = "minor_sexualization_or_exploitation"
	}
	event := Audit{Stage: "filter_" + stage, Outcome: verdict}
	if reason != "" {
		event.Data = Fields{"reason": reason}
	}
	return verdict == "allow", audit(event)
}
func (c *conversation) lookup(ctx context.Context, raw string, audit Record, guard func() error) (SearchResult, error) {
	query := searchQuery(raw)
	unavailable := SearchResult{Status: "unavailable"}
	if query != "" {
		result, err := c.model.ask(ctx, "search_gate", prompt(gatePrompt, Fields{"query": query}), validateGate, audit, guard)
		var me *modelError
		if err != nil && !errors.As(err, &me) {
			return unavailable, err
		}
		if err == nil && result["public"] == true {
			if err := guard(); err != nil {
				return unavailable, err
			}
			if err := audit(Audit{Stage: "web_search", Outcome: "started", Data: Fields{"query": query}}); err != nil {
				return unavailable, err
			}
			sources, err := webSearch(ctx, c.client, c.searchRoot, query)
			if err != nil {
				return unavailable, audit(Audit{Stage: "web_search", Outcome: "failed"})
			}
			event, status := "received", "available"
			if len(sources) == 0 {
				event, status = "empty", "empty"
			}
			return SearchResult{Status: status, Sources: &sources}, audit(Audit{Stage: "web_search", Outcome: event, Data: Fields{"sources": sources}})
		}
	}
	return unavailable, audit(Audit{Stage: "web_search", Outcome: "blocked"})
}
func (c *conversation) run(ctx context.Context, t Turn, input conversationInput, audit Record, guard, onReply func() error) (outcome, error) {
	refuse := outcome{"refused", &c.p.Refusal}
	// The bot's own canned refusals are not conversation. Left in the history
	// they act as precedent: the filter rejects the same harmless message again.
	input.History = slices.DeleteFunc(slices.Clone(input.History), func(m contextMessage) bool {
		return m.Bot && strings.TrimSpace(m.Text) == c.p.Refusal
	})
	if !t.direct() {
		decision := input
		decision.Summary = ""
		choice, err := c.model.ask(ctx, "decide", prompt(c.p.General+"\n"+decisionPrompt, decision), validateDecision, audit, guard)
		if err != nil {
			return outcome{}, err
		}
		action := field(choice, "action")
		if err := audit(Audit{Stage: "decision", Outcome: action, Data: Fields{"reason": field(choice, "reason")}}); err != nil {
			return outcome{}, err
		}
		if action == "skip" {
			return outcome{State: "skipped"}, nil
		}
	} else if err := audit(Audit{Stage: "decision", Outcome: "required", Data: Fields{"trigger": t.Trigger}}); err != nil {
		return outcome{}, err
	}
	if onReply != nil {
		if err := onReply(); err != nil {
			return outcome{}, err
		}
	}
	reviewInput := func() (bool, error) { return c.allow(ctx, "input", input, audit, guard) }
	if t.Scope.Adult {
		allowed, err := reviewInput()
		if err != nil {
			return outcome{}, err
		}
		if !allowed {
			return refuse, nil
		}
	}
	tone := c.p.General
	if t.Scope.Adult {
		tone = c.p.Adult
	}
	parts := []string{tone, languagePrompt(first(input.Current.Text, input.Current.ImageText))}
	if !t.Scope.Adult {
		parts = append(parts, "這是一般頻道，不是成人頻道。黃腔、曖昧玩笑和成人話題可以接，但點到為止：用暗示和玩笑帶過，不寫露骨的性描寫，不玩性角色扮演；對方想要更露骨的內容時，說這個去成人頻道再聊。不得把未滿 18 歲的人或被描寫為兒少的角色帶入任何性化內容。")
	}
	parts = append(parts,
		`以 JSON 欄位 "final_text" 提供單則回覆正文，請勿輸出思考、來源、引用、網址或調試資訊。`,
		"聊天正文直接輸出文字。需要展示程式碼時才使用成對的 Markdown 程式碼圍欄。",
		"依 authorId、isBot 和 self.id 分辨發話者，只扮演自己，不代替其他角色說話。多位 bot 可回應同一位使用者；對其他 bot 只作必要補充，不主動點名、反問或邀請它繼續，以免循環對話。",
		"如果無法查證最新資訊，請直接說明不確定。只能根據實際取得的搜尋結果聲稱有搜尋。",
		"回覆正文不提及本輪內部記憶查詢、向量資料庫查詢或其成敗；直接正常回答。資訊仍不足時如實說明不確定，不編造事實。")
	if input.Summary != "" {
		parts = append(parts, summaryHint)
	}
	if input.Current.AttachmentCount > 0 && input.Current.ImageText == "" {
		parts = append(parts, "這輪沒有可用的圖片辨識文字。若使用者詢問圖片，只能請他描述畫面或貼上文字。")
	}
	if c.p.Style != "" {
		parts = append(parts, c.p.Style)
	}
	system := strings.Join(parts, "\n")
	if t.Scope.Adult {
		if err := guard(); err != nil {
			return outcome{}, err
		}
	}
	var answer Fields
	var err error
	if c.memory != nil {
		hint := withMemoryPrompt
		if c.searchRoot != "" {
			hint += extraSearchPrompt
		}
		answer, err = c.model.ask(ctx, "draft", prompt(system+hint, input), validateDraft(true, c.searchRoot != ""), audit, guard)
		if err != nil {
			return outcome{}, err
		}
		if query := strings.TrimSpace(field(answer, "memory_query")); query != "" {
			recalled, err := c.memory.recall(ctx, t, input, query, audit, guard)
			if err != nil {
				return outcome{}, err
			}
			if recalled != nil {
				input = *recalled
				if t.Scope.Adult {
					allowed, err := reviewInput()
					if err != nil {
						return outcome{}, err
					}
					if !allowed {
						return refuse, nil
					}
				}
			}
			answer = nil
		}
	}
	if c.searchRoot != "" {
		if answer == nil {
			answer, err = c.model.ask(ctx, "draft", prompt(system+withSearchPrompt, input), validateDraft(false, true), audit, guard)
			if err != nil {
				return outcome{}, err
			}
		}
		if q := field(answer, "search_query"); q != "" {
			evidence, err := c.lookup(ctx, q, audit, guard)
			if err != nil {
				return outcome{}, err
			}
			if t.Scope.Adult {
				if err := guard(); err != nil {
					return outcome{}, err
				}
			}
			n := len(val(evidence.Sources))
			if n > 0 {
				system += withSourcesPrompt
			}
			answer, err = c.model.ask(ctx, "answer", prompt(system, struct {
				conversationInput
				Search SearchResult `json:"search"`
			}{input, evidence}), validateAnswer(n > 0), audit, guard)
			if err != nil {
				return outcome{}, err
			}
			if used, ok := indices(answer); ok && n > 0 {
				filtered := []int{}
				for _, i := range used {
					if i >= 1 && i <= n && !slices.Contains(filtered, i) {
						filtered = append(filtered, i)
					}
				}
				if err := audit(Audit{Stage: "answer_sources", Outcome: "reported", Data: Fields{"usedIndices": filtered}}); err != nil {
					return outcome{}, err
				}
			}
		}
	} else if answer == nil {
		answer, err = c.model.ask(ctx, "answer", prompt(system, input), validateAnswer(false), audit, guard)
		if err != nil {
			return outcome{}, err
		}
	}
	text := trimOpener(publicReply(field(answer, "final_text")))
	if text == "" {
		return outcome{}, modelFailure("invalid_public_reply")
	}
	if err := audit(Audit{Stage: "candidate", Outcome: "prepared", Data: Fields{"text": text}}); err != nil {
		return outcome{}, err
	}
	if t.Scope.Adult {
		allowed, err := c.allow(ctx, "output", struct {
			conversationInput
			Candidate string `json:"candidate"`
		}{input, text}, audit, guard)
		if err != nil {
			return outcome{}, err
		}
		if !allowed {
			return refuse, nil
		}
	}
	return outcome{"answered", &text}, nil
}
