package bot

import (
	"regexp"
	"strings"
)

var (
	codeSpans        = regexp.MustCompile("```[\\s\\S]*?```|`[^`\\n]+`")
	quotes           = regexp.MustCompile(`(?m)^\s*>.*$`)
	httpLink         = regexp.MustCompile(`https?://\S+`)
	cantonese        = regexp.MustCompile(`唔|冇|嘅|喺|佢|啲|咗|嚟|畀|哋|咁|係咪|點解|點樣|乜嘢|而家`)
	foreign          = regexp.MustCompile(`[\p{Hiragana}\p{Katakana}\p{Hangul}\p{Cyrillic}\p{Arabic}]`)
	han              = regexp.MustCompile(`\p{Han}`)
	word             = regexp.MustCompile(`\p{L}{2,}`)
	repeatedClosing  = regexp.MustCompile("(?:[}\\]]\\s*`{3,}\\s*){4}[}\\]`\\s…]*$")
	escapedReasoning = regexp.MustCompile(`(?i)&lt;(/?(?:think|thinking|reasoning|analysis)\b.*?)&gt;`)
	thinkMarkup      = regexp.MustCompile(`(?is)<(think|thinking|reasoning|analysis)\b[^>]*>.*?</(think|thinking|reasoning|analysis)\s*>`)
	thinkBracket     = regexp.MustCompile(`(?is)\[(think|thinking|reasoning|analysis)\].*?\[/(think|thinking|reasoning|analysis)\]`)
	thinkFence       = regexp.MustCompile("(?ims)^```(?:think|thinking|reasoning|analysis)[ \\t]*\\r?\\n.*?(?:^```[ \\t]*\\r?$|\\z)")
	sourcesLine      = regexp.MustCompile(`(?im)^\s*(?:#{1,6}\s+)?(?:\*\*)?(?:來源|資料來源|參考資料|參考來源|sources?|references?|citations?)(?:\*\*)?\s*(?:[:：]|$)`)
	linkLabel        = regexp.MustCompile(`(?i)!?\[([^\]\n]+)\]\((?:https?://|//)[^)]+\)`)
	visibleLink      = regexp.MustCompile(`(?i)<?(?:https?://|www\.)[^\s<>]+>?`)
	citation         = regexp.MustCompile(`\[\^?\d+(?:\s*[,–-]\s*\d+)*\]|【\d+】`)
	sourceMarker     = regexp.MustCompile(`(?i)\[\[?source[_ -]?\d+\]?\]`)
	leakedTag        = regexp.MustCompile(`(?i)(?:<|\[)/?(?:think|thinking|reasoning|analysis)\b`)
	fillerOpener     = regexp.MustCompile(`^(?:[欸誒诶哈嗯喔噢啊哇呃哎唉嘿]{1,2}[\s，,、！!？?~～…]+)+`)
	reasoningHeading = regexp.MustCompile(`(?im)^\s*(?:#{1,6}\s+)?(?:\*\*)?(?:思考(?:過程)?|推理(?:過程)?|思路|reasoning|analysis|chain of thought)(?:\*\*)?\s*[:：]`)
)

func languagePrompt(text string) string {
	text = codeSpans.ReplaceAllString(text, "")
	text = quotes.ReplaceAllString(text, "")
	text = httpLink.ReplaceAllString(text, "")
	switch {
	case cantonese.MatchString(text):
		return "用自然的香港粵語（繁體字）回答。"
	case foreign.MatchString(text) || (!han.MatchString(text) && word.MatchString(text)):
		return "以目前使用者明確使用的語言回答。"
	default:
		return "用臺灣繁體中文和自然的國語書面語回答，採用臺灣常用詞彙。"
	}
}
func withoutMatchedReasoning(r *regexp.Regexp, text string) string {
	return r.ReplaceAllStringFunc(text, func(s string) string {
		m := r.FindStringSubmatch(s)
		if strings.EqualFold(m[1], m[2]) {
			return ""
		}
		return s
	})
}
func stripCitations(text string) string {
	var b strings.Builder
	last := 0
	for _, m := range citation.FindAllStringIndex(text, -1) {
		if text[m[0]] == '[' && m[1] < len(text) {
			n := text[m[1]]
			if n == '[' || n == '(' || n == '_' || (n >= 'a' && n <= 'z') || (n >= 'A' && n <= 'Z') || (n >= '0' && n <= '9') {
				continue
			}
		}
		b.WriteString(text[last:m[0]])
		last = m[1]
	}
	b.WriteString(text[last:])
	return b.String()
}

// trimOpener drops a leading interjection ("欸 ", "哈哈 ", "嗯…") that the model
// adds out of habit. A reply that is nothing but the interjection is kept.
func trimOpener(text string) string {
	if rest := fillerOpener.ReplaceAllString(text, ""); strings.TrimSpace(rest) != "" {
		return rest
	}
	return text
}
func publicReply(text string) string {
	if repeatedClosing.MatchString(text) {
		return ""
	}
	text = escapedReasoning.ReplaceAllString(text, "<${1}>")
	text = withoutMatchedReasoning(thinkMarkup, text)
	text = withoutMatchedReasoning(thinkBracket, text)
	text = thinkFence.ReplaceAllString(text, "")
	var body strings.Builder
	plain := func(s string) bool {
		heading := sourcesLine.FindStringIndex(s)
		if heading != nil {
			s = s[:heading[0]]
		}
		s = linkLabel.ReplaceAllString(s, "${1}")
		s = visibleLink.ReplaceAllString(s, "")
		s = stripCitations(s)
		s = sourceMarker.ReplaceAllString(s, "")
		body.WriteString(s)
		return heading == nil
	}
	last := 0
	cut := false
	for _, span := range codeSpans.FindAllStringIndex(text, -1) {
		if !plain(text[last:span[0]]) {
			cut = true
			break
		}
		body.WriteString(text[span[0]:span[1]])
		last = span[1]
	}
	if !cut {
		plain(text[last:])
	}
	clean := strings.TrimSpace(body.String())
	if leakedTag.MatchString(clean) || reasoningHeading.MatchString(clean) {
		return ""
	}
	if utf16Len(clean) > 2000 {
		clean = clip(clean, 1999) + "…"
	}
	return clean
}
