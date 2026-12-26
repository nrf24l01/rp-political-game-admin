// Package game owns the Telegram boundary and all changes to persistent game state.
package game

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/nrf24l01/rp-political-game-admin/internal/config"
)

type Config struct {
	Admin, Chat, BotID          int64
	TZ                          string
	Cycles                      []string
	Step, Window, Buffer        time.Duration
	Scenario, BaseURL, LogLevel string
	Reactions                   bool
	NPCCountries                []string // nil = all scenario NPC countries; empty = none
}

// LoadConfig reads application settings from config.yml (CONFIG_PATH overrides
// the path) and only secrets/deployment values from the environment.
func LoadConfig() (Config, error) {
	var c Config
	invalid := errors.New("invalid_game_config")
	f, err := config.Load()
	if err != nil {
		return c, err
	}
	c.Admin = f.Telegram.AdminUserID
	c.BaseURL = f.Telegram.BaseURL
	c.Reactions = f.Telegram.Reactions
	c.TZ = f.Game.Timezone
	c.Scenario = f.Game.ScenarioPath
	c.Cycles = f.Schedule.Cycles
	c.Step = f.Schedule.Step.Std()
	c.Window = f.Schedule.Window.Std()
	c.Buffer = f.Schedule.TopicBufferTTL.Std()
	c.LogLevel = f.Logging.Level
	if f.NPC.Countries != nil {
		c.NPCCountries = append([]string{}, f.NPC.Countries...)
	}
	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		token = f.Telegram.BotToken
	}

	id, key, _ := strings.Cut(token, ":")
	c.BotID, _ = strconv.ParseInt(id, 10, 64)
	if c.BotID <= 0 || key == "" {
		return c, errors.New("missing_telegram_bot_token (set telegram.bot_token in config.yml or TELEGRAM_BOT_TOKEN)")
	}
	if c.Admin <= 0 {
		return c, invalid
	}
	return c, nil
}
