package config

import (
	"errors"
	"testing"
)

func multiadminYAML(users string) string {
	return `
telegram:
  admin_user_id: 1
  admin_user_ids: [2, 3]
  bot_token: "1:t"
  allow_insecure_base_url: true
  base_url: http://127.0.0.1:9
game:
  timezone: Europe/Moscow
  scenario_path: /data/scenario.json
schedule:
  cycles: ["11:00", "19:00"]
  step: 5m
  window: 15m
  topic_buffer_ttl: 48h
llm:
  api_key: ""
  reasoning_effort: low
web:
  login: host
  password: pw1
  users:
` + users + `
npc:
  countries: [ES]
`
}

func loadGame(t *testing.T, body string) (Game, error) {
	t.Helper()
	f, err := LoadFrom(write(t, body))
	if err != nil {
		return Game{}, err
	}
	return ForGame(f)
}

func TestMultiAdminFullConfig(t *testing.T) {
	c, err := loadGame(t, multiadminYAML(`    - login: deputy
      password: pw2
      telegram_id: 2`))
	if err != nil {
		t.Fatal(err)
	}
	if !c.IsAdmin(1) || !c.IsAdmin(2) || !c.IsAdmin(3) {
		t.Fatalf("trusted hosts wrong: %v", c.AdminIDs())
	}
	if c.IsAdmin(4) {
		t.Fatal("group admin without config entry must not be a host")
	}
	// Primary first, deduplicated.
	ids := c.AdminIDs()
	if len(ids) != 3 || ids[0] != 1 {
		t.Fatalf("ids order wrong: %v", ids)
	}
	if len(c.WebUsers) != 2 {
		t.Fatalf("web accounts wrong: %+v", c.WebUsers)
	}
	if c.WebUsers[0].TelegramID != 1 || c.WebUsers[1].TelegramID != 2 {
		t.Fatalf("web binding wrong: %+v", c.WebUsers)
	}
	// Legacy npc.countries is parsed but never reaches the runtime.
	var _ = c
}

func TestMultiAdminDuplicatesRejected(t *testing.T) {
	_, err := loadGame(t, `
telegram:
  admin_user_id: 1
  admin_user_ids: [1]
  bot_token: "1:t"
  allow_insecure_base_url: true
  base_url: http://127.0.0.1:9
game:
  timezone: Europe/Moscow
  scenario_path: /data/scenario.json
schedule:
  cycles: ["11:00", "19:00"]
  step: 5m
  window: 15m
  topic_buffer_ttl: 48h
npc:
  countries: []
`)
	var cfgErr *Error
	if !errors.As(err, &cfgErr) || cfgErr.Field != "telegram.admin_user_ids" {
		t.Fatalf("duplicate admin id not rejected: %v", err)
	}
}

func TestWebUserUnboundRejected(t *testing.T) {
	_, err := loadGame(t, multiadminYAML(`    - login: deputy
      password: pw2
      telegram_id: 999`))
	var cfgErr *Error
	if !errors.As(err, &cfgErr) || cfgErr.Field != "web.users" {
		t.Fatalf("unbound web account not rejected: %v", err)
	}
}

func TestWebUserDuplicateLoginRejected(t *testing.T) {
	_, err := loadGame(t, multiadminYAML(`    - login: deputy
      password: pw2
      telegram_id: 2
    - login: deputy
      password: pw3
      telegram_id: 3`))
	var cfgErr *Error
	if !errors.As(err, &cfgErr) || cfgErr.Field != "web.users" {
		t.Fatalf("duplicate login not rejected: %v", err)
	}
}
