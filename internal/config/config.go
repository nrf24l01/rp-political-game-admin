// Package config loads the non-secret application configuration from config.yml.
// Environment variables are reserved for deployment endpoints, credentials and
// secrets: DATABASE_URL, NATS_URL/NATS_*_USER/PASSWORD, TELEGRAM_BOT_TOKEN,
// LLM_API_KEY, TEST_MODE, CONFIG_PATH.
package config

import (
	"errors"
	"os"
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
	AdminUserID int64  `yaml:"admin_user_id"`
	BotToken    string `yaml:"bot_token"` // optional: env TELEGRAM_BOT_TOKEN overrides
	BaseURL     string `yaml:"base_url"`
	Reactions   bool   `yaml:"reactions"`
}

type Game struct {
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
	APIKey          string              `yaml:"api_key"` // optional: env LLM_API_KEY overrides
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

type File struct {
	Telegram Telegram `yaml:"telegram"`
	Game     Game     `yaml:"game"`
	Schedule Schedule `yaml:"schedule"`
	LLM      LLM      `yaml:"llm"`
	Logging  Logging  `yaml:"logging"`
	NPC      NPC      `yaml:"npc"`
}

func Path() string {
	if p := os.Getenv("CONFIG_PATH"); p != "" {
		return p
	}
	return "config.yml"
}

func LoadFrom(path string) (File, error) {
	var f File
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return f, errors.New("config_file_not_found:" + path)
		}
		if errors.Is(err, os.ErrPermission) {
			return f, errors.New("config_file_permission_denied:" + path)
		}
		return f, errors.New("config_file_unreadable:" + path)
	}
	if len(raw) > 1<<20 {
		return f, errors.New("config_too_large")
	}
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return f, errors.New("invalid_yaml_config (check indentation and copy config.yml.example)")
	}
	if f.NPC.Countries != nil {
		for i, c := range f.NPC.Countries {
			f.NPC.Countries[i] = strings.ToUpper(strings.TrimSpace(c))
		}
	}
	if err := Validate(f); err != nil {
		return f, err
	}
	return f, nil
}

func Load() (File, error) { return LoadFrom(Path()) }

func Validate(f File) error {
	if f.Telegram.AdminUserID <= 0 {
		return errors.New("invalid_telegram_config")
	}
	if f.Telegram.BaseURL == "" {
		f.Telegram.BaseURL = "https://api.telegram.org"
	}
	if f.Game.Timezone == "" {
		return errors.New("missing_timezone")
	}
	if _, err := time.LoadLocation(f.Game.Timezone); err != nil {
		return errors.New("invalid_timezone")
	}
	if f.Game.ScenarioPath == "" {
		return errors.New("missing_scenario_path")
	}
	if len(f.Schedule.Cycles) != 2 || f.Schedule.Cycles[0] >= f.Schedule.Cycles[1] {
		return errors.New("invalid_cycles")
	}
	for _, c := range f.Schedule.Cycles {
		if _, err := time.Parse("15:04", c); err != nil {
			return errors.New("invalid_cycle_time")
		}
	}
	if f.Schedule.Step.Std() <= 0 || f.Schedule.Window.Std() <= 0 || f.Schedule.TopicBufferTTL.Std() < 0 {
		return errors.New("invalid_schedule_durations")
	}
	if f.LLM.BaseURL == "" || f.LLM.Model == "" || f.LLM.Timeout.Std() <= 0 {
		return errors.New("invalid_llm_config")
	}
	switch f.LLM.ReasoningEffort {
	case "", "low", "medium", "high":
	default:
		return errors.New("invalid_reasoning_effort")
	}
	if f.LLM.CostInputPer1M < 0 || f.LLM.CostOutputPer1M < 0 {
		return errors.New("invalid_cost_tariff")
	}
	for stage, d := range f.LLM.StageDeadlines {
		if d.Std() <= 0 {
			return errors.New("invalid_stage_deadline:" + stage)
		}
	}
	switch f.Logging.Level {
	case "", "debug", "info", "warn", "error":
	default:
		return errors.New("invalid_log_level")
	}
	seenNPC := map[string]bool{}
	for _, code := range f.NPC.Countries {
		if len(code) != 2 || code[0] < 'A' || code[0] > 'Z' || code[1] < 'A' || code[1] > 'Z' || seenNPC[code] {
			return errors.New("invalid_npc_country:" + code)
		}
		seenNPC[code] = true
	}
	return nil
}
