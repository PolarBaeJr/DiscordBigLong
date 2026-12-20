package bot

import "testing"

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
