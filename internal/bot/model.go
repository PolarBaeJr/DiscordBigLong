package bot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type promptMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type Prompt []promptMessage
type modelError struct {
	stage, failover string
	retry           bool
	wait            time.Duration
}

func (e *modelError) Error() string   { return e.stage }
func modelFailure(stage string) error { return &modelError{stage: stage} }

type modelRoute struct {
	config modelConfig
	at     time.Time
	reason string
}
type languageModel struct {
	client         *http.Client
	routes         []modelRoute
	mu             sync.Mutex
	quota, failure time.Duration
	cachePrefixes  []string
}

func serviceHTTP() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func newModel(c config, client *http.Client) *languageModel {
	m := &languageModel{client: client, quota: c.QuotaCooldown, failure: c.FailureCooldown}
	for _, route := range c.Routes {
		m.routes = append(m.routes, modelRoute{config: route})
	}
	return m
}
func (m *languageModel) ask(ctx context.Context, stage string, messages Prompt, valid func(Fields) bool, audit Record, guard func() error) (Fields, error) {
	var last error = &modelError{stage: stage}
	for i := range m.routes {
		m.mu.Lock()
		route := m.routes[i]
		m.mu.Unlock()
		c := route.config
		if len(m.routes) > 1 && time.Now().Before(route.at) {
			if err := audit(Audit{Stage: stage, Outcome: "provider_skipped", RouteID: c.RouteID,
				Data: Fields{"reason": route.reason, "availableAt": iso(route.at)}}); err != nil {
				return nil, err
			}
			continue
		}
		record := func(a Audit) error {
			a.RouteID, a.RequestedModel = c.RouteID, c.Model
			return audit(a)
		}
		answer, err := m.askRoute(ctx, c, stage, messages, valid, record, guard)
		if err == nil {
			return answer, nil
		}
		var me *modelError
		if len(m.routes) == 1 || !errors.As(err, &me) || me.failover == "" {
			return nil, err
		}
		last = err
		data := Fields{"reason": me.failover}
		if me.failover != "format" {
			delay := m.failure
			if me.failover == "quota" || me.failover == "unavailable" {
				delay = m.quota
			}
			at := time.Now().Add(max(delay, me.wait))
			m.mu.Lock()
			if at.After(m.routes[i].at) {
				m.routes[i].at, m.routes[i].reason = at, me.failover
			}
			m.mu.Unlock()
			data["availableAt"] = iso(at)
		}
		if err := record(Audit{Stage: stage, Outcome: "provider_unavailable", Data: data}); err != nil {
			return nil, err
		}
	}
	return nil, last
}

const retryHint = "上次輸出未能通過格式驗證。請重新產生簡短且符合指定欄位的完整 JSON 物件；reason 最多 60 字。物件結束後立即停止，不輸出 Markdown、思考或其他文字。"

func (m *languageModel) askRoute(ctx context.Context, c modelConfig, stage string, messages Prompt, valid func(Fields) bool, audit Record, guard func() error) (Fields, error) {
	timeout, effort, tokens := c.Timeout, c.Effort, c.Tokens
	switch stage {
	case "filter_input", "filter_output":
		timeout, effort, tokens = min(timeout, 60*time.Second), c.ReviewEffort, c.ReviewTokens
	case "decide", "search_gate":
		timeout, effort, tokens = min(timeout, 30*time.Second), c.ControlEffort, c.ControlTokens
	}
	native := c.API == "anthropic"
	if native {
		effort = "low"
	}
	retryFormat := false
	for a := 1; a <= c.Attempts; a++ {
		if guard != nil {
			if err := guard(); err != nil {
				return nil, err
			}
		}
		input := messages
		if retryFormat {
			input = slices.Clone(messages)
			if len(input) > 0 && input[0].Role == "system" {
				input[0].Content += "\n" + retryHint
			} else {
				input = append(Prompt{{"system", retryHint}}, input...)
			}
		}
		endpoint, payload := "chat/completions", Fields{"model": c.Model, "messages": input, "stream": false, c.TokenParameter: tokens}
		if c.JSONMode {
			payload["response_format"] = Fields{"type": "json_object"}
		}
		if effort != "provider" {
			payload["reasoning_effort"] = effort
		}
		if native {
			endpoint, payload = "messages", anthropicPayload(c.Model, input, tokens, m.cachePrefixes)
			if schema := anthropicSchema(stage); schema != nil {
				payload["output_config"].(Fields)["format"] = Fields{"type": "json_schema", "schema": schema}
			}
		}
		raw, err := loggedRequest(ctx, m.client, c, endpoint, payload, timeout, stage, audit)
		if err != nil {
			var me *modelError
			if !errors.As(err, &me) || !me.retry || a == c.Attempts || me.wait > 5*time.Second {
				return nil, err
			}
			if err := audit(Audit{Stage: stage, Outcome: "retry", Data: Fields{"attempt": a + 1, "reason": "transient_provider_failure", "delayMs": me.wait.Milliseconds()}}); err != nil {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(me.wait):
			}
			continue
		}
		var envelope struct {
			Choices []struct {
				Finish  *string `json:"finish_reason"`
				Message *struct {
					Content *string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		finish, content := "", (*string)(nil)
		var finishField *string
		if native {
			finish, finishField, content = anthropicResult(raw)
		} else if decode(raw, &envelope, false) == nil && len(envelope.Choices) > 0 && envelope.Choices[0].Message != nil {
			choice := envelope.Choices[0]
			finish, finishField, content = val(choice.Finish), choice.Finish, choice.Message.Content
		}
		if content != nil {
			// Some models (Claude through the OpenAI-compatible endpoint, which has no
			// json_object mode) wrap the JSON in a Markdown code fence.
			unfenced := unfence(*content)
			content = &unfenced
		}
		normal := finish == "" || finish == "stop"
		var obj Fields
		syntaxOK := content != nil && decode([]byte(*content), &obj, false) == nil
		if normal && syntaxOK && valid(obj) {
			return obj, nil
		}
		if (stage == "draft" || stage == "answer") && (normal || finish == "length") && content != nil {
			trim := strings.TrimLeft(*content, " \r\n\t\uFEFF")
			var head json.RawMessage
			decoder := json.NewDecoder(strings.NewReader(trim))
			if strings.HasPrefix(trim, "{") && decoder.Decode(&head) == nil && decode(head, &obj, false) == nil && valid(obj) {
				if err := audit(Audit{Stage: stage, Outcome: "recovered", Data: Fields{"attempt": a, "finishReason": finishField,
					"reason": "complete_json_object", "discardedCharacters": utf16Len(trim) - utf16Len(string(head))}}); err != nil {
					return nil, err
				}
				return obj, nil
			}
		}
		reason := "invalid_json"
		switch {
		case finish == "length":
			reason = "output_limit"
		case !normal:
			reason = "unexpected_finish_reason"
		case content == nil:
			reason = "invalid_envelope"
		case syntaxOK || (content != nil && json.Valid([]byte(*content))):
			reason = "schema_mismatch"
		}
		info := Fields{"attempt": a, "reason": reason}
		if finishField != nil {
			info["finishReason"] = *finishField
		}
		if err := audit(Audit{Stage: stage, Outcome: "invalid", Data: info}); err != nil {
			return nil, err
		}
		if !normal && finish != "length" {
			return nil, modelFailure(stage)
		}
		if a == c.Attempts {
			return nil, &modelError{stage: stage, failover: "format"}
		}
		if !native && effort != "provider" {
			if stage == "decide" || stage == "search_gate" {
				effort = "none"
			} else if effort != "none" {
				effort = "low"
			}
		}
		retryFormat = true
		if err := audit(Audit{Stage: stage, Outcome: "retry", Data: Fields{"attempt": a + 1, "reason": reason, "maxTokens": tokens, "effort": effort}}); err != nil {
			return nil, err
		}
	}
	return nil, modelFailure(stage)
}

// anthropicSchema returns the JSON schema the API should enforce for a stage,
// or nil for stages whose shape is only checked by their validator. The
// Messages API has no json_object mode; without a schema the model sometimes
// answers in character with no JSON wrapper. Each
// distinct schema keeps its own prompt-cache entry. The reply stages (draft,
// answer) are left out on purpose: under a schema the model wrote much
// shorter explanations, so they keep the prompt hint and the format retry.
func anthropicSchema(stage string) Fields {
	text := Fields{"type": "string"}
	object := func(required []string, props Fields) Fields {
		return Fields{"type": "object", "properties": props, "required": required, "additionalProperties": false}
	}
	switch stage {
	case "decide":
		// reason comes first so the choice follows the reasoning; action-first
		// made the model reply noticeably more often.
		// Raw JSON, because a Go map would marshal "action" before "reason".
		return Fields{"type": "object", "required": []string{"reason", "action"}, "additionalProperties": false,
			"properties": json.RawMessage(`{"reason":{"type":"string"},"action":{"type":"string","enum":["reply","skip"]}}`)}
	case "filter_input", "filter_output":
		// reason is required and comes first so the verdict follows the
		// reasoning; verdict-first allowed a bare, unexplained "reject".
		return Fields{"type": "object", "required": []string{"reason", "verdict"}, "additionalProperties": false,
			"properties": json.RawMessage(`{"reason":{"type":"string"},"verdict":{"type":"string","enum":["allow","reject"]}}`)}
	case "search_gate":
		return object([]string{"public"}, Fields{"public": Fields{"type": "boolean"}})
	case "summary":
		return object([]string{"summary"}, Fields{"summary": text})
	}
	return nil
}

// anthropicPayload builds a native Messages request. The persona is sent as its
// own system block so the provider can cache it across stages and turns.
const anthropicJSONHint = "輸出格式：整則回覆只能是一個符合上述欄位的 JSON 物件，第一個字元是 {，最後一個字元是 }。不要先用角色語氣回話，不要加 Markdown、程式碼區塊或任何說明文字；角色語氣只寫在 JSON 的文字欄位裡。"

func anthropicPayload(model string, input Prompt, tokens int, prefixes []string) Fields {
	system, messages := []string{}, []Fields{}
	for _, m := range input {
		if m.Role == "system" {
			system = append(system, m.Content)
		} else {
			messages = append(messages, Fields{"role": m.Role, "content": m.Content})
		}
	}
	payload := Fields{"model": model, "max_tokens": tokens, "messages": messages,
		"thinking": Fields{"type": "disabled"}, "output_config": Fields{"effort": "low"}}
	text, prefix := strings.Join(system, "\n"), ""
	for _, p := range prefixes {
		if len(p) > len(prefix) && strings.HasPrefix(text, p) {
			prefix = p
		}
	}
	cache := Fields{"type": "ephemeral"}
	switch rest := text[len(prefix):]; {
	case text == "":
	case prefix == "":
		payload["system"] = []Fields{{"type": "text", "text": text}}
	case strings.TrimSpace(rest) == "":
		payload["system"] = []Fields{{"type": "text", "text": text, "cache_control": cache}}
	default:
		payload["system"] = []Fields{{"type": "text", "text": prefix, "cache_control": cache}, {"type": "text", "text": rest}}
	}
	if blocks, ok := payload["system"].([]Fields); ok {
		// The Messages API has no json_object mode, so the format rule goes last,
		// after the persona, where it is not part of the cached prefix.
		payload["system"] = append(blocks, Fields{"type": "text", "text": anthropicJSONHint})
	}
	return payload
}

// anthropicResult maps a Messages response onto the chat/completions envelope fields.
func anthropicResult(raw []byte) (finish string, finishField, content *string) {
	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Stop *string `json:"stop_reason"`
	}
	if decode(raw, &envelope, false) != nil || envelope.Content == nil {
		return "", nil, nil
	}
	text := ""
	for _, block := range envelope.Content {
		if block.Type == "text" {
			text += block.Text
		}
	}
	finish = val(envelope.Stop)
	switch finish {
	case "end_turn":
		finish = "stop"
	case "max_tokens":
		finish = "length"
	}
	return finish, envelope.Stop, &text
}

// anthropicUsage rewrites usage so input_tokens is the total input, including
// cache writes and reads, which is what the usage queries expect.
func anthropicUsage(fields map[string]any) bool {
	usage, ok := fields["usage"].(map[string]any)
	if !ok {
		return false
	}
	var n [3]int64
	for i, key := range []string{"input_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		v, ok := usage[key].(json.Number)
		if !ok {
			if i == 0 {
				return false
			}
			continue
		}
		parsed, err := v.Int64()
		if err != nil || parsed < 0 {
			if i == 0 {
				return false
			}
			continue
		}
		n[i] = parsed
	}
	usage["input_tokens"] = n[0] + n[1] + n[2]
	usage["input_tokens_details"] = Fields{"cached_tokens": n[2]}
	return true
}

var quotaCodes = []string{"insufficient_quota", "insufficient_balance", "insufficient_credits", "credit_balance_too_low", "quota_exceeded", "billing_hard_limit_reached", "billing_not_active"}
var policyCodes = []string{"content_filter", "content_policy_violation", "safety_violation", "policy_violation", "moderation_blocked"}

func responseCodes(v any) []string {
	f, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if embedded, exists := f["error"]; exists {
		f, _ = embedded.(map[string]any)
	}
	out := []string{}
	for _, key := range []string{"code", "type", "status"} {
		switch c := f[key].(type) {
		case string:
			out = append(out, strings.ToLower(c))
		case json.Number:
			out = append(out, string(c))
		}
	}
	return out
}
func retryAfter(h string) time.Duration {
	maximum := 24 * time.Hour
	if seconds, err := strconv.ParseFloat(h, 64); err == nil && seconds >= 0 {
		return time.Duration(min(seconds, maximum.Seconds()) * float64(time.Second))
	}
	if at, err := http.ParseTime(h); err == nil {
		return min(max(0, time.Until(at)), maximum)
	}
	return 250 * time.Millisecond
}
func loggedRequest(ctx context.Context, client *http.Client, c modelConfig, endpoint string, payload Fields, timeout time.Duration, stage string, audit Record) (json.RawMessage, error) {
	if err := audit(Audit{Stage: stage, Outcome: "started", Data: payload}); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := jsonBytes(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/"+endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, modelFailure(stage)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.API == "anthropic" {
		req.Header.Set("anthropic-version", "2023-06-01")
		if c.Key != "" {
			req.Header.Set("x-api-key", c.Key)
		}
	} else if c.Key != "" {
		req.Header.Set("Authorization", "Bearer "+c.Key)
	}
	resp, err := client.Do(req)
	var raw []byte
	if err == nil {
		defer resp.Body.Close()
		raw, err = io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		outcome, name := "failed", "TransportError"
		if errors.Is(err, context.DeadlineExceeded) {
			outcome, name = "timeout", "TimeoutError"
		}
		if e := audit(Audit{Stage: stage, Outcome: outcome, Data: Fields{"errorName": name}}); e != nil {
			return nil, e
		}
		return nil, &modelError{stage: stage, failover: "transient", retry: true, wait: 250 * time.Millisecond}
	}
	var decoded any
	valid := decode(raw, &decoded, false) == nil
	fields, _ := decoded.(map[string]any)
	_, choices := fields["choices"]
	_, embeddings := fields["data"]
	embedded := fields["error"] != nil && fields["error"] != false && !choices && !embeddings
	status := resp.StatusCode
	if status >= 200 && status < 300 && valid && !embedded {
		if c.API == "anthropic" && anthropicUsage(fields) {
			if normalised, err := jsonBytes(fields); err == nil {
				raw = normalised
			}
		}
		if err := audit(Audit{Stage: stage, Outcome: "received", Data: json.RawMessage(raw)}); err != nil {
			return nil, err
		}
		return raw, nil
	}
	codes := responseCodes(decoded)
	if embedded && status >= 200 && status < 300 {
		for _, code := range codes {
			n, _ := strconv.Atoi(code)
			if n >= 400 && n <= 599 {
				status = n
				break
			}
		}
	}
	if !valid {
		decoded = string(raw)
	}
	wait := retryAfter(resp.Header.Get("Retry-After"))
	code := fmt.Sprintf("provider_http_%d", status)
	if status == 200 {
		code = "provider_invalid_json"
	}
	if err := audit(Audit{Stage: stage, Outcome: "failed", Data: Fields{"code": code, "errorName": "ProviderError", "body": decoded,
		"requestId": optional(first(resp.Header.Get("X-Request-Id"), resp.Header.Get("Request-Id"))), "retryAfterMs": wait.Milliseconds()}}); err != nil {
		return nil, err
	}
	me := &modelError{stage: stage, wait: wait}
	switch {
	case slices.ContainsFunc(codes, func(c string) bool { return slices.Contains(policyCodes, c) }):
	case status == 402 || slices.ContainsFunc(codes, func(c string) bool { return slices.Contains(quotaCodes, c) }):
		me.failover = "quota"
	case status == 401 || status == 404:
		me.failover = "unavailable"
	case status == 200 || status == 408 || status == 429 || status >= 500:
		me.failover = "transient"
		me.retry = true
	}
	return nil, me
}

type embedder struct {
	config modelConfig
	client *http.Client
	key    string
}

func newEmbedder(c *modelConfig, client *http.Client) *embedder {
	if c == nil {
		return nil
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(compactJSON([]string{strings.TrimRight(c.BaseURL, "/"), c.Model}))))
	return &embedder{config: *c, client: client, key: key}
}
func (e *embedder) encode(ctx context.Context, text []string, audit Record) ([][]float64, error) {
	raw, err := loggedRequest(ctx, e.client, e.config, "embeddings",
		Fields{"model": e.config.Model, "input": text}, 12*time.Second, "embedding", audit)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			Index     *int      `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
	}
	vectors := make([][]float64, len(text))
	valid := decode(raw, &payload, false) == nil && len(payload.Data) == len(text)
	if valid {
		dimension := 0
		for _, v := range payload.Data {
			i := val(v.Index)
			if v.Index == nil || i < 0 || i >= len(vectors) || vectors[i] != nil || len(v.Embedding) == 0 || len(v.Embedding) > 16000 ||
				(dimension != 0 && dimension != len(v.Embedding)) || !slices.ContainsFunc(v.Embedding, func(n float64) bool { return n != 0 }) {
				valid = false
				break
			}
			dimension = len(v.Embedding)
			vectors[i] = v.Embedding
		}
	}
	if !valid {
		if err := audit(Audit{Stage: "embedding", Outcome: "invalid"}); err != nil {
			return nil, err
		}
		return nil, modelFailure("embedding")
	}
	return vectors, nil
}
func report(kind string, err error) {
	var m *modelError
	var j *journalError
	// Provider bodies, message text and credentials belong only in the private
	// audit, so the service log records the error class instead.
	switch {
	case errors.As(err, &m):
		slog.Error(kind, "stage", m.stage)
	case errors.As(err, &j):
		slog.Error(kind, "code", j.code)
	default:
		slog.Error(kind, "class", fmt.Sprintf("%T", err))
	}
}

// unfence strips a single Markdown code fence wrapped around a whole reply.
func unfence(s string) string {
	t := strings.TrimSpace(s)
	if !strings.HasPrefix(t, "```") || !strings.HasSuffix(t, "```") || len(t) < 6 {
		return s
	}
	nl := strings.IndexByte(t, '\n')
	if nl < 0 || nl > len(t)-3 {
		return s
	}
	return strings.TrimSpace(t[nl+1 : len(t)-3])
}
