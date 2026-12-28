package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration accepts values such as "5m" in YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) Std() time.Duration { return time.Duration(d) }

type Telegram struct {
	AdminUserID int64 `yaml:"admin_user_id"`
	// AdminUserIDs lists additional trusted hosts. The primary owner
	// (admin_user_id) is always included implicitly.
	AdminUserIDs         []int64 `yaml:"admin_user_ids"`
	BotToken             Secret  `yaml:"bot_token"`
	BaseURL              string  `yaml:"base_url"`
	Reactions            bool    `yaml:"reactions"`
	AllowInsecureBaseURL bool    `yaml:"allow_insecure_base_url"`
	// GameChatID is no longer used. It is detected only to emit a migration hint.
	GameChatID int64 `yaml:"game_chat_id"`
}

type Scenario struct {
	Timezone     string `yaml:"timezone"`
	ScenarioPath string `yaml:"scenario_path"`
}

type Schedule struct {
	Cycles         []string `yaml:"cycles"`
	Step           Duration `yaml:"step"`
	Window         Duration `yaml:"window"`
	TopicBufferTTL Duration `yaml:"topic_buffer_ttl"`
}

type LLM struct {
	BaseURL         string              `yaml:"base_url"`
	Model           string              `yaml:"model"`
	APIKey          Secret              `yaml:"api_key"`
	Timeout         Duration            `yaml:"timeout"`
	ReasoningEffort string              `yaml:"reasoning_effort"`
	CostInputPer1M  float64             `yaml:"cost_input_per_1m"`
	CostOutputPer1M float64             `yaml:"cost_output_per_1m"`
	StageDeadlines  map[string]Duration `yaml:"stage_deadlines"`
}

type Logging struct {
	Level string `yaml:"level"`
}

type NPC struct {
	Countries []string `yaml:"countries"`
}

// WebUser is one extra panel account bound to a trusted Telegram host for
// audit. The single web.login/web.password stays compatible.
type WebUser struct {
	Login      string `yaml:"login"`
	Password   Secret `yaml:"password"`
	TelegramID int64  `yaml:"telegram_id"`
}

// Web is the host-side admin UI. It is enabled only when credentials are
// set; otherwise the game binary starts without the web listener.
type Web struct {
	Login      string    `yaml:"login"`
	Password   Secret    `yaml:"password"`
	Users      []WebUser `yaml:"users"`
	Addr       string    `yaml:"addr"`
	SessionTTL Duration  `yaml:"session_ttl"`
}

// File is the raw structure of config.yml after normalization.
type File struct {
	Telegram Telegram `yaml:"telegram"`
	Game     Scenario `yaml:"game"`
	Schedule Schedule `yaml:"schedule"`
	LLM      LLM      `yaml:"llm"`
	Logging  Logging  `yaml:"logging"`
	NPC      NPC      `yaml:"npc"`
	Web      Web      `yaml:"web"`
}

const maxConfigSize = 1 << 20

// Path returns the process-visible configuration path.
func Path() string {
	if p := os.Getenv("CONFIG_PATH"); p != "" {
		return p
	}
	return "config.yml"
}

// Load reads the path from CONFIG_PATH.
func Load() (*File, error) { return LoadFrom(Path()) }

// LoadFrom reads, normalizes and validates config.yml without applying
// role-specific requirements. Role constructors (ForGame, ForEngine) add them.
func LoadFrom(path string) (*File, error) {
	f, err := read(path)
	if err != nil {
		return nil, err
	}
	normalize(f)
	if err := validateStructure(f); err != nil {
		return nil, err
	}
	return f, nil
}

func read(path string) (*File, error) {
	fh, err := os.Open(path)
	if err != nil {
		code := "config.unreadable"
		if errors.Is(err, os.ErrNotExist) {
			code = "config.required"
		}
		return nil, &Error{Code: code, Field: "config file", Hint: "copy config.yml.example to " + path, err: err}
	}
	defer func() { _ = fh.Close() }()

	raw, err := io.ReadAll(io.LimitReader(fh, maxConfigSize+1))
	if err != nil {
		return nil, &Error{Code: "config.unreadable", Field: "config file", err: err}
	}
	if len(raw) > maxConfigSize {
		return nil, &Error{Code: "config.too_large", Field: "config file", Hint: "limit is 1 MiB"}
	}

	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var f File
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &Error{Code: "config.required", Field: "config file", Hint: "file is empty"}
		}
		return nil, syntaxError(err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err == nil {
		return nil, &Error{Code: "config.syntax", Field: "config file", Hint: "only one YAML document is supported"}
	} else if !errors.Is(err, io.EOF) {
		return nil, syntaxError(err)
	}
	return &f, nil
}

// syntaxError maps a decoder error to a stable code without echoing values.
func syntaxError(err error) *Error {
	msg := err.Error()
	code := "config.invalid"
	field := ""
	switch {
	case strings.Contains(msg, "field ") && strings.Contains(msg, "not found"):
		// field Foo not found in type config.File
		start := strings.Index(msg, "field ")
		end := strings.Index(msg, " not found")
		if start >= 0 && end > start {
			field = strings.TrimSpace(msg[start+len("field ") : end])
		}
		code = "config.invalid"
	case strings.Contains(msg, "already defined"):
		code = "config.syntax"
	case strings.Contains(msg, "cannot unmarshal"):
		code = "config.invalid"
		if i := strings.Index(msg, "into "); i >= 0 {
			field = strings.TrimSpace(msg[i+len("into "):])
			if j := strings.Index(field, " "); j > 0 {
				field = field[:j]
			}
		}
	default:
		code = "config.syntax"
	}
	return &Error{Code: code, Field: field, Hint: "compare with config.yml.example; YAML values must keep their type and indentation", err: err}
}

func normalize(f *File) {
	f.Telegram.BaseURL = strings.TrimRight(strings.TrimSpace(f.Telegram.BaseURL), "/")
	if f.Telegram.BaseURL == "" {
		f.Telegram.BaseURL = "https://api.telegram.org"
	}
	f.Game.Timezone = strings.TrimSpace(f.Game.Timezone)
	f.Game.ScenarioPath = strings.TrimSpace(f.Game.ScenarioPath)
	f.LLM.BaseURL = strings.TrimRight(strings.TrimSpace(f.LLM.BaseURL), "/")
	if f.LLM.BaseURL == "" {
		f.LLM.BaseURL = "https://cla.de.bober.cc/v1"
	}
	f.LLM.Model = strings.TrimSpace(f.LLM.Model)
	if f.LLM.Model == "" {
		f.LLM.Model = "deepseek-v4.1-flash"
	}
	f.LLM.ReasoningEffort = strings.ToLower(strings.TrimSpace(f.LLM.ReasoningEffort))
	if f.LLM.ReasoningEffort == "" {
		f.LLM.ReasoningEffort = "low"
	}
	if f.LLM.Timeout.Std() == 0 {
		f.LLM.Timeout = Duration(240 * time.Second)
	}
	f.Logging.Level = strings.ToLower(strings.TrimSpace(f.Logging.Level))
	if f.Logging.Level == "" {
		f.Logging.Level = "info"
	}
	// A non-empty environment value outranks the file; an empty one never erases it.
	if v := os.Getenv("TELEGRAM_BOT_TOKEN"); v != "" {
		f.Telegram.BotToken = Secret(v)
	}
	if v := os.Getenv("LLM_API_KEY"); v != "" {
		f.LLM.APIKey = Secret(v)
	}
	if v := os.Getenv("WEB_ADDR"); v != "" {
		f.Web.Addr = v
	}
	if f.NPC.Countries != nil {
		for i, c := range f.NPC.Countries {
			f.NPC.Countries[i] = strings.ToUpper(strings.TrimSpace(c))
		}
	}
}

func validateStructure(f *File) error {
	if f.Telegram.GameChatID != 0 {
		return &Error{Code: "config.deprecated", Field: "telegram.game_chat_id",
			Hint: "remove it and register the group with /reg inside the Events topic"}
	}
	switch f.Logging.Level {
	case "debug", "info", "warn", "error":
	default:
		return &Error{Code: "config.invalid", Field: "logging.level", Hint: "use debug, info, warn or error"}
	}
	if err := validateNPC(f.NPC); err != nil {
		return err
	}
	if f.LLM.CostInputPer1M < 0 || f.LLM.CostOutputPer1M < 0 {
		return &Error{Code: "config.invalid", Field: "llm.cost_*_per_1m", Hint: "availability tariffs are non-negative"}
	}
	known := map[string]bool{
		"npc_plan": true, "npc_select": true, "npc_write": true, "extract": true,
		"battle": true, "answer": true, "review": true,
	}
	for stage, d := range f.LLM.StageDeadlines {
		if !known[stage] {
			// Do not echo unknown stage names; they may be arbitrary input.
			return &Error{Code: "config.invalid", Field: "llm.stage_deadlines", Hint: "unknown stage; allowed: npc_plan, npc_select, npc_write, extract, battle, answer, review"}
		}
		if d.Std() <= 0 {
			return &Error{Code: "config.invalid", Field: "llm.stage_deadlines." + stage, Hint: "must be positive"}
		}
	}
	return nil
}

// BotParts splits a token into its numeric bot id and secret part.
func BotParts(token Secret) (int64, string, bool) {
	id, key, ok := strings.Cut(token.Reveal(), ":")
	if !ok {
		return 0, "", false
	}
	botID, err := strconv.ParseInt(id, 10, 64)
	if err != nil || botID <= 0 || key == "" || strings.ContainsAny(token.Reveal(), " \t\r\n") {
		return 0, "", false
	}
	return botID, key, true
}

// Describe returns a safe one-line summary for logs. It never includes secrets.
func Describe(f *File) string {
	return fmt.Sprintf("timezone=%s model=%s log=%s", f.Game.Timezone, f.LLM.Model, f.Logging.Level)
}
