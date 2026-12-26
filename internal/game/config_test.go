package game

import (
	"testing"
	"time"
)

func TestConfig(t *testing.T) {
	t.Setenv("GAME_CHAT_ID", "-100123")
	t.Setenv("ADMIN_USER_ID", "5")
	t.Setenv("TELEGRAM_BOT_TOKEN", "42:fake")
	t.Setenv("NPC_STEP", "")
	t.Setenv("TOPIC_BUFFER_TTL", "0")
	c, err := LoadConfig()
	if err != nil || c.Buffer != 0 || c.Step != 5*time.Minute || c.BotID != 42 {
		t.Fatalf("invalid config %v", err)
	}
	t.Setenv("NPC_CYCLE_STARTS", "25:20,01:00")
	if _, err = LoadConfig(); err == nil {
		t.Fatal("invalid cycle accepted")
	}
}
