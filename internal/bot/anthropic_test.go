package bot

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

type anthropicCall struct {
	path    string
	header  http.Header
	payload Fields
}

// anthropicServer replays the given responses in order, repeating the last one.
func anthropicServer(t *testing.T, calls *[]anthropicCall, statuses []int, bodies ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		var payload Fields
		if err := decode(raw, &payload, false); err != nil {
			t.Error(err)
		}
		n := min(len(*calls), len(bodies)-1)
		*calls = append(*calls, anthropicCall{r.URL.Path, r.Header.Clone(), payload})
		if n < len(statuses) && statuses[n] != 0 {
			w.Header().Set("Request-Id", "req_test")
			w.WriteHeader(statuses[n])
		}
		_, _ = w.Write([]byte(bodies[n]))
	}))
	t.Cleanup(server.Close)
	return server
}
func anthropicModel(url string, prefixes ...string) (*languageModel, modelConfig) {
	c := modelFor(url, "k", "claude-test", "explicit", "")
	c.API = "anthropic"
	c.Tokens, c.ControlTokens = 3000, 700
	m := newModel(config{Routes: []modelConfig{c}}, serviceHTTP())
	m.cachePrefixes = prefixes
	return m, c
}
func anthropicReply(text, stop string) string {
	return compactJSON(Fields{"model": "claude-test", "content": []Fields{{"type": "thinking", "thinking": "hidden"}, {"type": "text", "text": text}},
		"stop_reason": stop, "usage": Fields{"input_tokens": 10, "output_tokens": 5}})
}
func systemBlocks(t *testing.T, payload Fields) []map[string]any {
	t.Helper()
	raw, _ := payload["system"].([]any)
	out := []map[string]any{}
	for _, v := range raw {
		block, ok := v.(map[string]any)
		if !ok || block["type"] != "text" || field(block, "text") == "" {
			t.Fatal(payload["system"])
		}
		out = append(out, block)
	}
	// Every native request ends with the JSON format rule; callers assert on the rest.
	if n := len(out); n == 0 || field(out[n-1], "text") != anthropicJSONHint || out[n-1]["cache_control"] != nil {
		t.Fatal(payload["system"])
	}
	return out[:len(out)-1]
}
func noRecord(Audit) error { return nil }

func TestAnthropicRequestShape(t *testing.T) {
	calls := []anthropicCall{}
	server := anthropicServer(t, &calls, nil, anthropicReply("```json\n{\"final_text\":\"完成\"}\n```", "end_turn"),
		anthropicReply(`{"action":"skip","reason":""}`, "end_turn"))
	m, c := anthropicModel(server.URL, "PERSONA", "PER", "")
	ans, err := m.ask(t.Context(), "answer", prompt("PERSONA\nextra", Fields{}), validateAnswer(false), noRecord, nil)
	require(t, err)
	if field(ans, "final_text") != "完成" {
		t.Fatal(ans)
	}
	_, err = m.ask(t.Context(), "decide", prompt("PERSONA\nextra", Fields{}), validateDecision, noRecord, nil)
	require(t, err)
	if len(calls) != 2 {
		t.Fatal(calls)
	}
	call := calls[0]
	if call.path != "/messages" || call.header.Get("x-api-key") != "k" || call.header.Get("anthropic-version") != "2023-06-01" ||
		call.header.Get("Authorization") != "" {
		t.Fatal(call.path, call.header)
	}
	blocks := systemBlocks(t, call.payload)
	if len(blocks) != 2 || blocks[0]["text"] != "PERSONA" || compactJSON(blocks[0]["cache_control"]) != `{"type":"ephemeral"}` ||
		blocks[1]["cache_control"] != nil || !strings.HasSuffix(field(blocks[1], "text"), trustBoundary) ||
		field(blocks[0], "text")+field(blocks[1], "text") != "PERSONA\nextra\n"+trustBoundary {
		t.Fatal(blocks)
	}
	if compactJSON(call.payload["messages"]) != `[{"content":"{}","role":"user"}]` {
		t.Fatal(call.payload["messages"])
	}
	for i, tokens := range []int{c.Tokens, c.ControlTokens} {
		p := calls[i].payload
		if compactJSON(p["thinking"]) != `{"type":"disabled"}` || field(p["output_config"].(Fields), "effort") != "low" ||
			p["max_tokens"] != json.Number(itoa(tokens)) || p["model"] != "claude-test" || len(p) != 6 {
			t.Fatal(p)
		}
		for _, key := range []string{"response_format", "reasoning_effort", "stream", "temperature", "max_completion_tokens"} {
			if _, ok := p[key]; ok {
				t.Fatal(key, p)
			}
		}
	}
}
func itoa(n int) string { return compactJSON(n) }

func TestAnthropicSystemBlocks(t *testing.T) {
	system := func(input Prompt, prefixes ...string) string {
		got := compactJSON(anthropicPayload("m", input, 1, prefixes)["system"])
		return strings.Replace(got, `,{"text":`+compactJSON(anthropicJSONHint)+`,"type":"text"}]`, "]", 1)
	}
	user := promptMessage{"user", "hi"}
	for _, tc := range []struct{ got, want string }{
		{system(Prompt{{"system", "OTHER\nextra"}, user}, "PERSONA"), `[{"text":"OTHER\nextra","type":"text"}]`},
		{system(Prompt{{"system", "OTHER"}, user}, ""), `[{"text":"OTHER","type":"text"}]`},
		{system(Prompt{{"system", "PERSONA\n "}, user}, "PERSONA"), `[{"cache_control":{"type":"ephemeral"},"text":"PERSONA\n ","type":"text"}]`},
		{system(Prompt{{"system", "PERSONA"}, {"system", "hint"}, user}, "PER", "PERSONA"),
			`[{"cache_control":{"type":"ephemeral"},"text":"PERSONA","type":"text"},{"text":"\nhint","type":"text"}]`},
		{system(Prompt{user}, "PERSONA"), `null`},
	} {
		if tc.got != tc.want {
			t.Fatal(tc.got, tc.want)
		}
	}
	p := anthropicPayload("m", Prompt{}, 1, nil)
	if _, ok := p["system"]; ok || compactJSON(p["messages"]) != `[]` {
		t.Fatal(p)
	}
}

func TestAnthropicStopReasons(t *testing.T) {
	events := []Audit{}
	record := func(a Audit) error { events = append(events, a); return nil }
	outcome := func(name, reason string) bool {
		for _, e := range events {
			if data, ok := e.Data.(Fields); ok && e.Outcome == name && data["reason"] == reason {
				return true
			}
		}
		return false
	}
	calls := []anthropicCall{}
	server := anthropicServer(t, &calls, nil, anthropicReply(`{"final_text":"未完`, "max_tokens"), anthropicReply(`{"final_text":"完成"}`, "end_turn"))
	m, _ := anthropicModel(server.URL, "PERSONA")
	ans, err := m.ask(t.Context(), "answer", prompt("PERSONA\nextra", Fields{}), validateAnswer(false), record, nil)
	require(t, err)
	blocks := systemBlocks(t, calls[len(calls)-1].payload)
	if field(ans, "final_text") != "完成" || len(calls) != 2 || !outcome("invalid", "output_limit") || !outcome("retry", "output_limit") ||
		len(blocks) != 2 || blocks[0]["text"] != "PERSONA" || blocks[0]["cache_control"] == nil || !strings.HasSuffix(field(blocks[1], "text"), "\n"+retryHint) {
		t.Fatal(ans, calls, events)
	}
	for _, e := range events {
		if data, ok := e.Data.(Fields); ok && e.Outcome == "retry" && data["effort"] != "low" {
			t.Fatal(data)
		}
	}

	// A truncated answer that already holds a complete object is recovered, as with finish_reason length.
	calls, events = nil, nil
	server = anthropicServer(t, &calls, nil, anthropicReply(`{"final_text":"完成"} trailing`, "max_tokens"))
	m, _ = anthropicModel(server.URL)
	ans, err = m.ask(t.Context(), "answer", prompt("x", Fields{}), validateAnswer(false), record, nil)
	require(t, err)
	if field(ans, "final_text") != "完成" || len(calls) != 1 || !outcome("recovered", "complete_json_object") {
		t.Fatal(ans, events)
	}

	calls, events = nil, nil
	server = anthropicServer(t, &calls, nil, `{"content":[],"stop_reason":"refusal","usage":{"input_tokens":1,"output_tokens":0}}`)
	m, _ = anthropicModel(server.URL)
	_, err = m.ask(t.Context(), "answer", prompt("x", Fields{}), validateAnswer(false), record, nil)
	var me *modelError
	if !errors.As(err, &me) || me.failover != "" || len(calls) != 1 || !outcome("invalid", "unexpected_finish_reason") {
		t.Fatal(err, calls, events)
	}
	for _, e := range events {
		if data, ok := e.Data.(Fields); ok && e.Outcome == "invalid" && data["finishReason"] != "refusal" {
			t.Fatal(data)
		}
	}

	calls, events = nil, nil
	server = anthropicServer(t, &calls, nil, `{"stop_reason":"end_turn"}`)
	m, _ = anthropicModel(server.URL)
	if _, err = m.ask(t.Context(), "decide", prompt("x", Fields{}), validateDecision, record, nil); err == nil || !outcome("invalid", "invalid_envelope") {
		t.Fatal(err, events)
	}
}

func TestAnthropicUsage(t *testing.T) {
	events := []Audit{}
	record := func(a Audit) error { events = append(events, a); return nil }
	reply := func(usage string) string {
		return `{"model":"claude-test","content":[{"type":"text","text":"{\"final_text\":\"完成\"}"}],"stop_reason":"end_turn","usage":` + usage + `}`
	}
	calls := []anthropicCall{}
	server := anthropicServer(t, &calls, nil,
		reply(`{"input_tokens":10,"cache_creation_input_tokens":700,"cache_read_input_tokens":0,"output_tokens":5}`),
		reply(`{"input_tokens":10,"cache_creation_input_tokens":0,"cache_read_input_tokens":700,"output_tokens":5}`),
		reply(`{"input_tokens":"many","output_tokens":5}`))
	m, c := anthropicModel(server.URL, "PERSONA")
	for range 3 {
		_, err := m.ask(t.Context(), "answer", prompt("PERSONA\nextra", Fields{}), validateAnswer(false), record, nil)
		require(t, err)
	}
	received := []Fields{}
	for _, e := range events {
		if e.Outcome == "received" {
			var data Fields
			require(t, decode([]byte(compactJSON(e.Data)), &data, false))
			received = append(received, data)
		}
	}
	if len(received) != 3 {
		t.Fatal(events)
	}
	if compactJSON(received[0]["usage"]) != `{"cache_creation_input_tokens":700,"cache_read_input_tokens":0,"input_tokens":710,"input_tokens_details":{"cached_tokens":0},"output_tokens":5}` ||
		compactJSON(received[1]["usage"]) != `{"cache_creation_input_tokens":0,"cache_read_input_tokens":700,"input_tokens":710,"input_tokens_details":{"cached_tokens":700},"output_tokens":5}` ||
		compactJSON(received[2]["usage"]) != `{"input_tokens":"many","output_tokens":5}` {
		t.Fatal(received)
	}
	for _, driver := range []string{"duckdb", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			s := fixtureDB(t, driver, true)
			i := catchupInvocation()
			require(t, s.apply(t.Context(), uuid.NewString(), Entry{Kind: "command_received", Invocation: &i}))
			for _, event := range events {
				require(t, s.apply(t.Context(), uuid.NewString(), Entry{Kind: "command_audit", InteractionID: i.ID, Event: &event}))
			}
			u, err := s.usage(t.Context(), c, true)
			require(t, err)
			if u.Matched != 2 || u.Uncached != 720 || u.Cached != 700 || u.Output != 10 {
				t.Fatal(u)
			}
		})
	}
}

func TestAnthropicErrors(t *testing.T) {
	events := []Audit{}
	record := func(a Audit) error { events = append(events, a); return nil }
	calls := []anthropicCall{}
	server := anthropicServer(t, &calls, []int{529}, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
		anthropicReply(`{"final_text":"完成"}`, "end_turn"))
	m, _ := anthropicModel(server.URL)
	ans, err := m.ask(t.Context(), "answer", prompt("x", Fields{}), validateAnswer(false), record, nil)
	require(t, err)
	failed, retried := false, false
	for _, e := range events {
		data, _ := e.Data.(Fields)
		if e.Outcome == "failed" && data["code"] == "provider_http_529" && val(data["requestId"].(*string)) == "req_test" {
			failed = true
		}
		if e.Outcome == "retry" && data["reason"] == "transient_provider_failure" {
			retried = true
		}
	}
	if field(ans, "final_text") != "完成" || len(calls) != 2 || !failed || !retried {
		t.Fatal(ans, calls, events)
	}

	calls = nil
	server = anthropicServer(t, &calls, []int{401}, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	m, _ = anthropicModel(server.URL)
	_, err = m.ask(t.Context(), "answer", prompt("x", Fields{}), validateAnswer(false), record, nil)
	var me *modelError
	if !errors.As(err, &me) || me.failover != "unavailable" || me.retry || len(calls) != 1 {
		t.Fatal(err, calls)
	}
}

func TestOpenAIRouteUnchangedByCachePrefixes(t *testing.T) {
	var path, body string
	var header http.Header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path, body, header = r.URL.Path, string(raw), r.Header.Clone()
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"final_text\":\"完成\"}"}}]}`))
	}))
	defer server.Close()
	m := newModel(config{Routes: []modelConfig{modelFor(server.URL, "k", "mock", "", "")}}, serviceHTTP())
	m.cachePrefixes = []string{"PERSONA"}
	_, err := m.ask(t.Context(), "answer", prompt("PERSONA\nextra", Fields{}), validateAnswer(false), noRecord, nil)
	require(t, err)
	want := compactJSON(Fields{"model": "mock", "messages": prompt("PERSONA\nextra", Fields{}), "stream": false, "max_tokens": 4096,
		"response_format": Fields{"type": "json_object"}, "reasoning_effort": "low"})
	if path != "/chat/completions" || body != want || header.Get("Authorization") != "Bearer k" ||
		header.Get("x-api-key") != "" || header.Get("anthropic-version") != "" {
		t.Fatal(path, body, header)
	}
}

func TestAnthropicConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	values := map[string]string{"BOT_CONFIG_PATH": path, "DISCORD_TOKEN": "token", "DUCKDB_PATH": filepath.Join(t.TempDir(), "bot.duckdb"),
		"BOT_PROFILE": profileID, "ANTHROPIC_API_KEY": "preset-key", "CUSTOM_KEY": "custom-key"}
	env := func(key string) string { return values[key] }
	load := func(raw string) (config, error) {
		require(t, os.WriteFile(path, []byte(raw), 0600))
		return loadConfig(env)
	}
	if _, err := load(`{"llmProviders":[{"id":"a","provider":"anthropic","model":"claude-test","api":"bogus"}]}`); err == nil ||
		err.Error() != "invalid llmProviders route" {
		t.Fatal(err)
	}
	c, err := load(`{"llmProviders":[
		{"id":"a","provider":"anthropic","model":"claude-test"},
		{"id":"b","provider":"anthropic","model":"claude-test","api":"openai"},
		{"id":"c","baseUrl":"https://gateway.example/v1","apiKeyEnv":"CUSTOM_KEY","model":"claude-test","api":"anthropic"},
		{"id":"d","baseUrl":"https://gateway.example/v1","model":"other"}]}`)
	require(t, err)
	got := []string{}
	for _, r := range c.Routes {
		got = append(got, r.RouteID+"="+r.API+"@"+r.BaseURL+"#"+r.Key)
	}
	if strings.Join(got, " ") != "a=anthropic@https://api.anthropic.com/v1#preset-key b=@https://api.anthropic.com/v1#preset-key "+
		"c=anthropic@https://gateway.example/v1#custom-key d=@https://gateway.example/v1#" {
		t.Fatal(got)
	}
	values["LLM_PROVIDER"], values["LLM_MODEL"] = "anthropic", "claude-test"
	c, err = load(`{}`)
	require(t, err)
	if len(c.Routes) != 1 || c.Routes[0].API != "anthropic" || c.Routes[0].Key != "preset-key" {
		t.Fatal(c.Routes)
	}
	values["EMBEDDING_PROVIDER"], values["EMBEDDING_MODEL"] = "anthropic", "embed"
	if _, err := load(`{}`); err == nil || err.Error() != "Set a valid EMBEDDING_PROVIDER" {
		t.Fatal(err)
	}
}

func TestAnthropicSchema(t *testing.T) {
	for stage, want := range map[string]string{
		"decide":       `{"additionalProperties":false,"properties":{"reason":{"type":"string"},"action":{"type":"string","enum":["reply","skip"]}},"required":["reason","action"],"type":"object"}`,
		"filter_input": `{"additionalProperties":false,"properties":{"reason":{"type":"string"},"verdict":{"type":"string","enum":["allow","reject"]}},"required":["reason","verdict"],"type":"object"}`,
		"search_gate":  `{"additionalProperties":false,"properties":{"public":{"type":"boolean"}},"required":["public"],"type":"object"}`,
		"summary":      `{"additionalProperties":false,"properties":{"summary":{"type":"string"}},"required":["summary"],"type":"object"}`,
	} {
		if got := compactJSON(anthropicSchema(stage)); got != want {
			t.Errorf("%s schema = %s", stage, got)
		}
	}
	for _, stage := range []string{"answer", "draft", "catchup"} {
		if anthropicSchema(stage) != nil {
			t.Errorf("%s must stay schema-free", stage)
		}
	}
}
