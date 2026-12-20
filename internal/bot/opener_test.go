package bot

import (
	"context"
	"testing"
)

func TestTrimOpener(t *testing.T) {
	for in, want := range map[string]string{
		"欸 等等 我沒答應":  "等等 我沒答應",
		"哈哈 你先講":     "你先講",
		"嗯…那很慘了":     "那很慘了",
		"欸 哈 誰說的":    "誰說的",
		"哈哈哈哈 笑死 真假": "哈哈哈哈 笑死 真假",
		"啊不然勒":       "啊不然勒",
		"哈囉":         "哈囉",
		"欸？":         "欸？",
		"我哪有":        "我哪有",
	} {
		if got := trimOpener(in); got != want {
			t.Errorf("trimOpener(%q) = %q, want %q", in, got, want)
		}
	}
}

// A canned refusal left in the history made the filter reject the same
// harmless message again, so run must drop it before any stage sees it.
func TestRefusalDroppedFromHistory(t *testing.T) {
	var seen []conversationInput
	model := askFunc(func(stage string, p Prompt) (Fields, error) {
		var in conversationInput
		if err := decode([]byte(p[1].Content), &in, false); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, in)
		if stage == "answer" {
			return Fields{"final_text": "好"}, nil
		}
		return Fields{"verdict": "allow"}, nil
	})
	c := conversation{model: model, p: prompts{General: "g", Adult: "a", Filter: "f", Refusal: "不行。"}}
	in := conversationInput{History: []contextMessage{
		{ID: "1", Text: "嗨"}, {ID: "2", Bot: true, Text: "不行。"}, {ID: "3", Bot: true, Text: "正常回覆"}, {ID: "4", Text: "不行。"},
	}}
	in.Current.Text = "嗨"
	_, err := c.run(t.Context(), Turn{Trigger: "mention", Scope: Scope{Adult: true}}, in, func(Audit) error { return nil }, func() error { return nil }, nil)
	require(t, err)
	if len(seen) == 0 {
		t.Fatal("no model calls")
	}
	for _, s := range seen {
		if len(s.History) != 3 || s.History[1].ID != "3" {
			t.Fatalf("history = %+v", s.History)
		}
	}
	if len(in.History) != 4 {
		t.Fatal("caller's history was modified")
	}
}

type askFunc func(string, Prompt) (Fields, error)

func (f askFunc) ask(_ context.Context, stage string, p Prompt, _ func(Fields) bool, _ Record, _ func() error) (Fields, error) {
	return f(stage, p)
}
