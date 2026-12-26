package game

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestConfig(t *testing.T, mutate func(string) string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	raw := `telegram:
  admin_user_id: 5
  base_url: https://api.telegram.org
game:
  timezone: UTC
  scenario_path: data/scenario.json
schedule:
  cycles: ["11:00", "19:00"]
  step: 5m
  window: 15m
  topic_buffer_ttl: 48h
llm:
  base_url: https://example.invalid/v1
  model: test
  timeout: 30s
logging:
  level: debug
`
	if mutate != nil {
		raw = mutate(raw)
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_PATH", path)
	return path
}

func TestConfigFromYAML(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "42:fake")
	writeTestConfig(t, nil)
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Admin != 5 || c.BotID != 42 || c.Step != 5*time.Minute || c.Window != 15*time.Minute ||
		c.Buffer != 48*time.Hour || c.Cycles[0] != "11:00" || c.TZ != "UTC" || c.LogLevel != "debug" {
		t.Fatalf("unexpected config: %+v", c)
	}
}

func TestConfigRejectsInvalidYAML(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "42:fake")
	writeTestConfig(t, func(s string) string {
		return replaceOnce(s, `cycles: ["11:00", "19:00"]`, `cycles: ["25:00", "20:00"]`)
	})
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid cycle accepted")
	}
	t.Setenv("TELEGRAM_BOT_TOKEN", "broken")
	writeTestConfig(t, nil)
	if _, err := LoadConfig(); err == nil {
		t.Fatal("missing bot token accepted")
	}
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}

func TestConfigBotTokenFromYAML(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	writeTestConfig(t, func(s string) string {
		return replaceOnce(s, `  admin_user_id: 5`, "  admin_user_id: 5\n  bot_token: \"77:from-yaml\"")
	})
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.BotID != 77 {
		t.Fatalf("bot id=%d", c.BotID)
	}
	if c.Token.Reveal() != "77:from-yaml" {
		t.Fatal("token was not resolved from YAML")
	}
}
