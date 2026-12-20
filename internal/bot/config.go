package bot

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type modelTuning struct {
	Effort           *string `json:"effort"`
	ControlEffort    *string `json:"controlEffort"`
	ReviewEffort     *string `json:"reviewEffort"`
	MaxOutputTokens  *int    `json:"maxOutputTokens"`
	ControlMaxTokens *int    `json:"controlMaxTokens"`
	ReviewMaxTokens  *int    `json:"reviewMaxTokens"`
	RequestTimeoutMs *int    `json:"requestTimeoutMs"`
	MaxAttempts      *int    `json:"maxAttempts"`
	TokenParameter   *string `json:"tokenParameter"`
	JSONMode         *bool   `json:"jsonMode"`
}
type routeConfig struct {
	modelTuning
	ID       string `json:"id"`
	Provider string `json:"provider"`
	BaseURL  string `json:"baseUrl"`
	KeyEnv   string `json:"apiKeyEnv"`
	Model    string `json:"model"`
	API      string `json:"api"`
}
type catchupConfig struct {
	Enabled                  bool   `json:"enabled"`
	MaxHours                 int    `json:"maxHours"`
	MinMessages              int    `json:"minMessages"`
	MaxMessages              int    `json:"maxMessages"`
	PageCap                  int    `json:"pageCap"`
	SinglePassChars          int    `json:"singlePassChars"`
	MaxChunks                int    `json:"maxChunks"`
	MaxReplyChars            int    `json:"maxReplyChars"`
	IncludePeerBots          bool   `json:"includePeerBots"`
	PersistFetched           bool   `json:"persistFetched"`
	CooldownSeconds          int    `json:"cooldownSeconds"`
	MaxConcurrent            int    `json:"maxConcurrent"`
	MaxRunsPerChannelPerHour int    `json:"maxRunsPerChannelPerHour"`
	Timezone                 string `json:"timezone"`
}

func defaultCatchup() catchupConfig {
	return catchupConfig{true, 12, 5, 600, 10, 20000, 4, 1900, true, true, 120, 2, 12, "Asia/Hong_Kong"}
}
func (c catchupConfig) validate() error {
	for _, v := range []struct{ n, lo, hi int }{
		{c.MaxHours, 1, 24}, {c.MinMessages, 1, 50}, {c.MaxMessages, 50, 2000},
		{c.PageCap, 1, 30}, {c.SinglePassChars, 4000, 60000}, {c.MaxChunks, 1, 8},
		{c.MaxReplyChars, 500, 1990}, {c.CooldownSeconds, 0, 3600}, {c.MaxConcurrent, 1, 8},
		{c.MaxRunsPerChannelPerHour, 1, 120},
	} {
		if v.n < v.lo || v.n > v.hi {
			return errors.New("catchup configuration value out of range")
		}
	}
	if c.Timezone == "" {
		return errors.New("invalid catchup timezone")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return errors.New("invalid catchup timezone")
	}
	return nil
}

type fileConfig struct {
	Catchup  catchupConfig `json:"catchup"`
	Allowed  []string      `json:"rememberAllowedUserIds"`
	Routes   []routeConfig `json:"llmProviders"`
	Defaults modelTuning   `json:"modelDefaults"`
	Failover struct {
		Quota   *int `json:"quotaCooldownSeconds"`
		Failure *int `json:"failureCooldownSeconds"`
	} `json:"failover"`
	Conversation struct {
		History        *int  `json:"historyMessages"`
		Memory         *int  `json:"memoryResults"`
		OCR            *int  `json:"ocrAttachments"`
		Summary        *bool `json:"summary"`
		SummaryTrigger *int  `json:"summaryTriggerMessages"`
	} `json:"conversation"`
}
type modelConfig struct {
	RouteID, BaseURL, Key, Model, TokenParameter  string
	Effort, ControlEffort, ReviewEffort           string
	Tokens, ControlTokens, ReviewTokens, Attempts int
	Timeout                                       time.Duration
	JSONMode                                      bool
	API                                           string
}
type preset struct{ URL, Key, Token string }

var presets = map[string]preset{
	"openai":     {"https://api.openai.com/v1", "OPENAI_API_KEY", "max_completion_tokens"},
	"openrouter": {"https://openrouter.ai/api/v1", "OPENROUTER_API_KEY", ""},
	"deepseek":   {"https://api.deepseek.com", "DEEPSEEK_API_KEY", ""},
	"gemini":     {"https://generativelanguage.googleapis.com/v1beta/openai", "GEMINI_API_KEY", ""},
	"groq":       {"https://api.groq.com/openai/v1", "GROQ_API_KEY", "max_completion_tokens"},
	"mistral":    {"https://api.mistral.ai/v1", "MISTRAL_API_KEY", ""},
	"together":   {"https://api.together.ai/v1", "TOGETHER_API_KEY", ""},
	"fireworks":  {"https://api.fireworks.ai/inference/v1", "FIREWORKS_API_KEY", ""},
	"xai":        {"https://api.x.ai/v1", "XAI_API_KEY", ""},
	"wafer":      {"https://pass.wafer.ai/v1", "WAFER_API_KEY", ""},
	"anthropic":  {"https://api.anthropic.com/v1", "ANTHROPIC_API_KEY", ""},
	"ollama":     {"http://127.0.0.1:11434/v1", "", ""},
	"lmstudio":   {"http://127.0.0.1:1234/v1", "", ""},
	"vllm":       {"http://127.0.0.1:8000/v1", "", ""},
}

type Environment func(string) string
type Credentials struct{ Token, ApplicationID, TestGuildID string }
type databaseConfig struct{ Driver, URL, Path string }
type peerPolicy struct {
	IDs                   map[string]bool
	Max, Cooldown, Window int
}
type config struct {
	Catchup catchupConfig
	Credentials
	DB                                       databaseConfig
	Routes                                   []modelConfig
	Embed                                    *modelConfig
	Allowed                                  map[string]bool
	Peers                                    peerPolicy
	SearchURL, PrivacyURL, SpoolDir, Profile string
	Concurrency, History, Memory, Images     int
	SummaryTrigger                           int
	QuotaCooldown, FailureCooldown           time.Duration
	Similarity                               float64
	OCR, Summary                             bool
}

var snowflakePattern = regexp.MustCompile(`^[0-9]{17,20}$`)
var routePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)
var envPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

func ReadEnvironment() (Environment, error) {
	mode := first(os.Getenv("BUN_ENV"), os.Getenv("NODE_ENV"), "development")
	files := []string{".env." + mode + ".local"}
	if mode != "test" {
		files = append(files, ".env.local")
	}
	files = append(files, ".env."+mode, ".env")
	values := make(map[string]string)
	for _, name := range files {
		data, err := godotenv.Read(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("cannot parse %s", name)
		}
		for k, v := range data {
			if _, ok := values[k]; !ok {
				values[k] = v
			}
		}
	}
	return func(k string) string {
		if v, ok := os.LookupEnv(k); ok {
			return strings.TrimSpace(v)
		}
		return strings.TrimSpace(values[k])
	}, nil
}
func first(strs ...string) string {
	for _, s := range strs {
		if s != "" {
			return s
		}
	}
	return ""
}
func HTTPRoot(v string) bool {
	u, err := url.Parse(v)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && !u.ForceQuery && u.RawQuery == "" && !strings.Contains(v, "#")
}
func credentials(env Environment) (Credentials, error) {
	c := Credentials{env("DISCORD_TOKEN"), env("DISCORD_APPLICATION_ID"), env("DISCORD_TEST_GUILD_ID")}
	if c.Token == "" {
		return c, errors.New("Set DISCORD_TOKEN")
	}
	if c.ApplicationID != "" && !snowflakePattern.MatchString(c.ApplicationID) {
		return c, errors.New("Set a valid DISCORD_APPLICATION_ID")
	}
	if c.TestGuildID != "" && !snowflakePattern.MatchString(c.TestGuildID) {
		return c, errors.New("Set a valid DISCORD_TEST_GUILD_ID")
	}
	return c, nil
}
func readDatabase(env Environment) (databaseConfig, error) {
	c := databaseConfig{Driver: env("DATABASE_DRIVER"), URL: env("DATABASE_URL")}
	if c.Driver == "" {
		c.Driver = "duckdb"
		if c.URL != "" {
			c.Driver = "postgres"
		}
	}
	switch c.Driver {
	case "postgres":
		u, err := url.Parse(c.URL)
		if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
			!strings.Contains(c.URL, "://") || len(u.Path) < 2 || strings.Contains(c.URL, "#") {
			return c, errors.New("Set DATABASE_URL to a PostgreSQL URL with a database name")
		}
	case "duckdb":
		c.Path = first(env("DUCKDB_PATH"), filepath.Join(filepath.Dir(spoolDirectory(env)), "bot.duckdb"))
		if c.Path == ":memory:" || strings.ContainsRune(c.Path, 0) {
			return c, errors.New("Set DUCKDB_PATH to a persistent local file")
		}
	default:
		return c, errors.New("Set a valid DATABASE_DRIVER")
	}
	return c, nil
}
func spoolDirectory(env Environment) string {
	return first(env("SPOOL_DIR"), filepath.Join(".state", "inbox"))
}
func readNumber(env Environment, key string, fallback, low, high int) (int, error) {
	s := env(key)
	if s == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < low || v > high {
		return 0, fmt.Errorf("Set a valid %s (%d–%d)", key, low, high)
	}
	return v, nil
}
func modelFor(baseURL, key, model, provider, token string) modelConfig {
	c := modelConfig{BaseURL: baseURL, Key: key, Model: model, TokenParameter: first(token, "max_tokens"),
		Effort: "low", ControlEffort: "none", ReviewEffort: "low", Tokens: 4096, ControlTokens: 1024, ReviewTokens: 2048,
		Timeout: 90 * time.Second, Attempts: 2, JSONMode: true}
	if provider != "" {
		c.Effort, c.ControlEffort, c.ReviewEffort = "provider", "provider", "provider"
	}
	return c
}
func (t modelTuning) apply(c *modelConfig) error {
	for _, f := range []struct {
		src  *string
		dest *string
	}{{t.Effort, &c.Effort}, {t.ControlEffort, &c.ControlEffort}, {t.ReviewEffort, &c.ReviewEffort}, {t.TokenParameter, &c.TokenParameter}} {
		if f.src != nil {
			v := strings.TrimSpace(*f.src)
			if v == "" {
				return errors.New("empty model tuning setting")
			}
			*f.dest = v
		}
	}
	if c.TokenParameter != "max_tokens" && c.TokenParameter != "max_completion_tokens" {
		return errors.New("invalid tokenParameter")
	}
	timeout := int(c.Timeout / time.Millisecond)
	for _, f := range []struct {
		src       *int
		dest      *int
		low, high int
	}{
		{t.MaxOutputTokens, &c.Tokens, 128, 16384}, {t.ControlMaxTokens, &c.ControlTokens, 128, 8192},
		{t.ReviewMaxTokens, &c.ReviewTokens, 128, 8192}, {t.MaxAttempts, &c.Attempts, 1, 2}, {t.RequestTimeoutMs, &timeout, 5000, 300000},
	} {
		if f.src == nil {
			continue
		}
		if *f.src < f.low || *f.src > f.high {
			return errors.New("model tuning value out of range")
		}
		*f.dest = *f.src
	}
	c.Timeout = time.Duration(timeout) * time.Millisecond
	if t.JSONMode != nil {
		c.JSONMode = *t.JSONMode
	}
	return nil
}
func knownPreset(name string) (preset, error) {
	p, ok := presets[name]
	if name != "" && !ok {
		return p, errors.New("unknown provider preset")
	}
	return p, nil
}
func forEnvironment(env Environment, prefix string) (*modelConfig, error) {
	provider := env(prefix + "_PROVIDER")
	p, err := knownPreset(provider)
	if err != nil || (provider == "anthropic" && prefix != "LLM") {
		return nil, fmt.Errorf("Set a valid %s_PROVIDER", prefix)
	}
	base := first(env(prefix+"_BASE_URL"), p.URL)
	key, model, effort := env(prefix+"_API_KEY"), env(prefix+"_MODEL"), env(prefix+"_EFFORT")
	if strings.TrimRight(base, "/") == p.URL && p.Key != "" {
		key = first(key, env(p.Key))
		if key == "" {
			return nil, fmt.Errorf("Set %s_API_KEY or %s", prefix, p.Key)
		}
	}
	if base == "" && key == "" && model == "" && effort == "" {
		return nil, nil
	}
	if !HTTPRoot(base) || model == "" {
		return nil, fmt.Errorf("Set %s_MODEL and a valid %s_PROVIDER or %s_BASE_URL", prefix, prefix, prefix)
	}
	c := modelFor(base, key, model, provider, p.Token)
	c.Effort = first(effort, c.Effort)
	if prefix != "LLM" {
		return &c, nil
	}
	c.RouteID = first(provider, "legacy")
	if provider == "anthropic" {
		c.API = "anthropic"
	}
	c.ControlEffort = first(env("LLM_CONTROL_EFFORT"), c.ControlEffort)
	c.ReviewEffort = first(env("LLM_REVIEW_EFFORT"), c.ReviewEffort)
	timeout := int(c.Timeout / time.Millisecond)
	for _, f := range []struct {
		key       string
		value     *int
		low, high int
	}{
		{"LLM_MAX_OUTPUT_TOKENS", &c.Tokens, 128, 16384}, {"LLM_CONTROL_MAX_TOKENS", &c.ControlTokens, 128, 8192},
		{"LLM_REVIEW_MAX_TOKENS", &c.ReviewTokens, 128, 8192}, {"LLM_TIMEOUT_MS", &timeout, 5000, 300000}, {"LLM_MAX_ATTEMPTS", &c.Attempts, 1, 2},
	} {
		v, err := readNumber(env, f.key, *f.value, f.low, f.high)
		if err != nil {
			return nil, err
		}
		*f.value = v
	}
	c.Timeout = time.Duration(timeout) * time.Millisecond
	return &c, nil
}
func readFileConfig(env Environment) (fileConfig, error) {
	path := first(env("BOT_CONFIG_PATH"), "config.json")
	f := fileConfig{Catchup: defaultCatchup()}
	raw, err := os.ReadFile(path)
	if err == nil {
		if err := decode(raw, &f, true); err != nil || string(rawTrim(raw)) == "null" {
			return f, errors.New("invalid config.json")
		}
	} else if env("BOT_CONFIG_PATH") != "" || !errors.Is(err, os.ErrNotExist) {
		return f, errors.New("cannot read bot configuration file")
	}
	return f, f.Catchup.validate()
}
func loadConfig(env Environment) (config, error) {
	var c config
	f, err := readFileConfig(env)
	if err != nil {
		return c, err
	}
	c.Catchup = f.Catchup
	c.Credentials, err = credentials(env)
	if err != nil {
		return c, err
	}
	c.DB, err = readDatabase(env)
	if err != nil {
		return c, err
	}
	c.SpoolDir = spoolDirectory(env)
	c.Profile, err = readProfile(env)
	if err != nil {
		return c, err
	}
	if len(f.Routes) > 5 {
		return c, errors.New("llmProviders supports at most five routes")
	}
	if len(f.Routes) == 0 {
		m, err := forEnvironment(env, "LLM")
		if err != nil {
			return c, err
		}
		if m == nil {
			return c, errors.New("Set LLM_MODEL and LLM_PROVIDER or configure llmProviders")
		}
		if err := f.Defaults.apply(m); err != nil {
			return c, err
		}
		c.Routes = []modelConfig{*m}
	}
	seen := map[string]bool{}
	for _, spec := range f.Routes {
		p, err := knownPreset(spec.Provider)
		base, model := first(spec.BaseURL, p.URL), strings.TrimSpace(spec.Model)
		if err != nil || !HTTPRoot(base) || model == "" || seen[spec.ID] || !routePattern.MatchString(spec.ID) ||
			(spec.KeyEnv != "" && !envPattern.MatchString(spec.KeyEnv)) ||
			(spec.API != "" && spec.API != "openai" && spec.API != "anthropic") {
			return c, errors.New("invalid llmProviders route")
		}
		seen[spec.ID] = true
		keyName := spec.KeyEnv
		if keyName == "" && strings.TrimRight(base, "/") == p.URL {
			keyName = p.Key
		}
		key := env(keyName)
		if keyName != "" && key == "" {
			return c, fmt.Errorf("Set %s for llmProviders route %s", keyName, spec.ID)
		}
		m := modelFor(base, key, model, "explicit", p.Token)
		m.RouteID = spec.ID
		if spec.API == "anthropic" || (spec.API == "" && spec.Provider == "anthropic") {
			m.API = "anthropic"
		}
		if err := f.Defaults.apply(&m); err != nil {
			return c, err
		}
		if err := spec.modelTuning.apply(&m); err != nil {
			return c, err
		}
		c.Routes = append(c.Routes, m)
	}
	c.Embed, err = forEnvironment(env, "EMBEDDING")
	if err != nil {
		return c, err
	}
	c.Allowed = map[string]bool{}
	for _, id := range f.Allowed {
		if !snowflakePattern.MatchString(id) {
			return c, errors.New("invalid rememberAllowedUserIds")
		}
		c.Allowed[id] = true
	}
	c.Peers.IDs = map[string]bool{}
	for _, id := range strings.Split(env("PEER_BOT_IDS"), ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !snowflakePattern.MatchString(id) {
			return c, errors.New("invalid PEER_BOT_IDS")
		}
		c.Peers.IDs[id] = true
	}
	for _, v := range []struct {
		key              string
		dest             *int
		fallback, lo, hi int
	}{
		{"BOT_MAX_CONCURRENT_TURNS", &c.Concurrency, 8, 1, 8},
		{"PEER_MAX_TURNS_PER_HUMAN", &c.Peers.Max, 1, 0, 3},
		{"PEER_COOLDOWN_SECONDS", &c.Peers.Cooldown, 60, 1, 3600},
		{"PEER_HUMAN_WINDOW_SECONDS", &c.Peers.Window, 120, 1, 600},
	} {
		n, err := readNumber(env, v.key, v.fallback, v.lo, v.hi)
		if err != nil {
			return c, err
		}
		*v.dest = n
	}
	quota, failure := 300, 30
	c.History, c.Memory, c.Images = 20, 5, 2
	for _, v := range []struct {
		src  *int
		dest *int
		max  int
	}{
		{f.Conversation.History, &c.History, 100}, {f.Conversation.Memory, &c.Memory, 15}, {f.Conversation.OCR, &c.Images, 5},
		{f.Failover.Quota, &quota, 86400}, {f.Failover.Failure, &failure, 3600},
	} {
		if v.src != nil {
			if *v.src < 1 || *v.src > v.max {
				return c, errors.New("configuration value out of range")
			}
			*v.dest = *v.src
		}
	}
	c.Summary, c.SummaryTrigger = true, 50
	if f.Conversation.Summary != nil {
		c.Summary = *f.Conversation.Summary
	}
	if v := f.Conversation.SummaryTrigger; v != nil {
		if *v < 20 || *v > 500 {
			return c, errors.New("configuration value out of range")
		}
		c.SummaryTrigger = *v
	}
	c.QuotaCooldown, c.FailureCooldown = time.Duration(quota)*time.Second, time.Duration(failure)*time.Second
	c.Similarity, err = strconv.ParseFloat(first(env("MEMORY_MIN_SIMILARITY"), "0.7"), 64)
	if err != nil || !(c.Similarity >= 0 && c.Similarity <= 1) {
		return c, errors.New("Set a valid MEMORY_MIN_SIMILARITY")
	}
	c.SearchURL, c.PrivacyURL = env("SEARXNG_URL"), env("PRIVACY_POLICY_URL")
	for _, u := range []string{c.SearchURL, c.PrivacyURL} {
		if u != "" && !HTTPRoot(u) {
			return c, errors.New("Set valid SEARXNG_URL and PRIVACY_POLICY_URL")
		}
	}
	switch env("OCR_ENABLED") {
	case "false":
		c.OCR = false
	case "true", "":
		c.OCR = true
	default:
		return c, errors.New("Set a valid OCR_ENABLED")
	}
	return c, nil
}
func rawTrim(b []byte) []byte { return []byte(strings.TrimSpace(string(b))) }
