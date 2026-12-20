package bot

import "testing"

func TestUnfence(t *testing.T) {
	for in, want := range map[string]string{
		"```json\n{\"final_text\":\"hi\"}\n```": `{"final_text":"hi"}`,
		"```\n{\"a\":1}\n```\n":                 `{"a":1}`,
		`{"a":1}`:                               `{"a":1}`,
		"```":                                   "```",
		"text ```code``` more":                  "text ```code``` more",
	} {
		if got := unfence(in); got != want {
			t.Errorf("unfence(%q) = %q, want %q", in, got, want)
		}
	}
}
