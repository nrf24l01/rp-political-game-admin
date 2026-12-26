// Package game owns the Telegram boundary and all changes to persistent game state.
package game

import (
	"errors"
	"github.com/nrf24l01/rp-political-game-admin/internal/app"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type Config struct {
	Admin, Chat, BotID   int64
	TZ                   string
	Cycles               []string
	Step, Buffer, Window time.Duration
	Scenario             string
}

func LoadConfig() (Config, error) {
	var c Config
	invalid := errors.New("invalid_game_config")
	c.Admin, _ = strconv.ParseInt(os.Getenv("ADMIN_USER_ID"), 10, 64)
	c.Chat, _ = strconv.ParseInt(os.Getenv("GAME_CHAT_ID"), 10, 64)
	id, key, _ := strings.Cut(os.Getenv("TELEGRAM_BOT_TOKEN"), ":")
	c.BotID, _ = strconv.ParseInt(id, 10, 64)
	if c.Admin <= 0 || c.Chat >= 0 || c.BotID <= 0 || key == "" {
		return c, invalid
	}
	c.TZ = app.Env("GAME_TZ", "Europe/Moscow")
	if _, err := time.LoadLocation(c.TZ); err != nil {
		return c, invalid
	}
	c.Scenario = app.Env("SCENARIO_PATH", "data/scenario.json")
	c.Cycles = strings.Split(app.Env("NPC_CYCLE_STARTS", "11:00,19:00"), ",")
	if len(c.Cycles) != 2 || c.Cycles[0] >= c.Cycles[1] {
		return c, invalid
	}
	for _, v := range c.Cycles {
		if _, err := time.Parse("15:04", v); err != nil {
			return c, invalid
		}
	}
	for key, d := range map[string]struct {
		target *time.Duration
		def    string
	}{
		"NPC_STEP": {&c.Step, "5m"}, "NPC_WINDOW": {&c.Window, "15m"}, "TOPIC_BUFFER_TTL": {&c.Buffer, "48h"},
	} {
		v, err := time.ParseDuration(app.Env(key, d.def))
		if err != nil || v < 0 || v == 0 && key != "TOPIC_BUFFER_TTL" {
			return c, invalid
		}
		*d.target = v
	}
	return c, nil
}
