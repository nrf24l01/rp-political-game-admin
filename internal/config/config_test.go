package config

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validYAML = `telegram:
  admin_user_id: 5
  bot_token: "42:yaml-secret"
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
  api_key: "sk-yaml"
  timeout: 30s
logging:
  level: info
npc:
  countries: [es, " gb "]
`

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadAndRoles(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("LLM_API_KEY", "")
	f, err := LoadFrom(write(t, validYAML))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.NPC.Countries, ","); got != "ES,GB" {
		t.Fatalf("npc normalization: %q", got)
	}
	g, err := ForGame(f)
	if err != nil {
		t.Fatal(err)
	}
	if g.BotID != 42 || g.Token.Reveal() != "42:yaml-secret" || g.Step.Minutes() != 5 {
		t.Fatalf("game config: %+v", g)
	}
	e, err := ForEngine(f)
	if err != nil {
		t.Fatal(err)
	}
	if e.LLM.APIKey.Reveal() != "sk-yaml" || e.LLM.Model != "test" {
		t.Fatalf("engine config: %+v", e)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestEnvironmentOverridesWin(t *testing.T) {
	f, err := LoadFrom(write(t, validYAML))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TELEGRAM_BOT_TOKEN", "99:env-secret")
	t.Setenv("LLM_API_KEY", "sk-env")
	f2, err := LoadFrom(write(t, validYAML))
	if err != nil {
		t.Fatal(err)
	}
	_ = f
	g, err := ForGame(f2)
	if err != nil {
		t.Fatal(err)
	}
	if g.BotID != 99 || g.Token.Reveal() != "99:env-secret" {
		t.Fatalf("env token did not win: %+v", g)
	}
	e, err := ForEngine(f2)
	if err != nil {
		t.Fatal(err)
	}
	if e.LLM.APIKey.Reveal() != "sk-env" {
		t.Fatal("env key did not win")
	}
}

func TestSecretsAreRedacted(t *testing.T) {
	s := Secret("42:super-secret")
	if s.String() != redacted {
		t.Fatalf("String=%q", s.String())
	}
	if s.GoString() != redacted {
		t.Fatal("GoString leaks")
	}
	b, _ := json.Marshal(struct{ S Secret }{s})
	if strings.Contains(string(b), "super-secret") {
		t.Fatal("JSON leaks")
	}
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "token", s)
	if strings.Contains(buf.String(), "super-secret") {
		t.Fatal("slog leaks")
	}
}

func TestDiagnostics(t *testing.T) {
	cases := map[string]string{
		"unknown field": `telegram:
  admin_user_id: 5
  nope: 1
`,
		"deprecated": `telegram:
  admin_user_id: 5
  game_chat_id: -100
`,
		"second document": validYAML + "\n---\nlogging:\n  level: debug\n",
		"duplicate key": `telegram:
  admin_user_id: 5
  admin_user_id: 6
`,
		"wrong type": `telegram:
  admin_user_id: "five"
`,
		"duplicate country": validYAML + "  countries_extra: x",
	}
	want := map[string]string{
		"unknown field":     "config.invalid",
		"deprecated":        "config.deprecated",
		"second document":   "config.syntax",
		"duplicate key":     "config.syntax",
		"wrong type":        "config.invalid",
		"duplicate country": "config.invalid",
	}
	for name, body := range cases {
		_, err := LoadFrom(write(t, body))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if code := CodeOf(err); code != want[name] {
			t.Errorf("%s: code=%s err=%v", name, code, err)
		}
		if strings.Contains(err.Error(), "super-secret") {
			t.Errorf("%s: error leaks value", name)
		}
	}
}

func TestUnreadable(t *testing.T) {
	_, err := LoadFrom(filepath.Join(t.TempDir(), "missing.yml"))
	if CodeOf(err) != "config.required" {
		t.Fatalf("%v", err)
	}
}

func TestRoleRequirements(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("LLM_API_KEY", "")
	f, err := LoadFrom(write(t, strings.Replace(validYAML, "  bot_token: \"42:yaml-secret\"\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ForGame(f); CodeOf(err) != "config.required" {
		t.Fatalf("missing token accepted: %v", err)
	}
	// A missing Telegram token must not prevent engine startup.
	if _, err := ForEngine(f); err != nil {
		t.Fatalf("engine depends on telegram: %v", err)
	}
}

func TestScheduleBoundaries(t *testing.T) {
	for _, cycles := range [][]string{{"00:00", "23:59"}, {"23:59", "00:00"}, {"11:00"}, {"11:00", "11:00"}} {
		s := Schedule{Cycles: cycles, Step: Duration(1), Window: Duration(1)}
		err := validateSchedule(s)
		ok := cycles[0] == "00:00"
		if ok && err != nil {
			t.Errorf("%v rejected: %v", cycles, err)
		}
		if !ok && err == nil {
			t.Errorf("%v accepted", cycles)
		}
	}
}

func TestDatabaseURLEscapes(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("POSTGRES_PASSWORD", "p@ss/word:x")
	t.Setenv("POSTGRES_HOST", "db")
	t.Setenv("POSTGRES_USER", "ga me")
	u, err := DatabaseURL()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(u, "p@ss") || strings.Contains(u, "ga me") {
		t.Fatalf("unescaped DSN: %s", u)
	}
	t.Setenv("DATABASE_URL", "postgres://explicit/db")
	if got, _ := DatabaseURL(); got != "postgres://explicit/db" {
		t.Fatal("explicit override lost")
	}
}

func TestTooLarge(t *testing.T) {
	path := write(t, strings.Repeat("#", maxConfigSize+10))
	if _, err := LoadFrom(path); CodeOf(err) != "config.too_large" {
		t.Fatalf("%v", err)
	}
}

func TestExitCodes(t *testing.T) {
	if ExitCode(&Error{Code: "config.invalid"}) != 2 {
		t.Fatal("user error must exit 2")
	}
	if ExitCode(nil) != 0 {
		t.Fatal("success must exit 0")
	}
}
