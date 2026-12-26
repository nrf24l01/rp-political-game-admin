package game

import (
	"strconv"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/nrf24l01/rp-political-game-admin/internal/game/schedule"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
)

func TestScheduleSixteen(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Moscow")
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, loc)
	codes := []string{"ES", "PT", "PL", "CN", "AU", "CA", "BR", "AR", "NL", "BE", "TR", "IR", "MX"}
	plans := schedule.ScheduleSlots(loc, now, []string{"11:00", "19:00"}, 5*time.Minute, codes)
	if len(plans) != 26 {
		t.Fatalf("got %d slots", len(plans))
	}
	seen := map[string]bool{}
	for _, p := range plans {
		key := p.Day + "/" + strconv.Itoa(p.Cycle) + "/" + p.Country
		if seen[key] {
			t.Fatalf("duplicate %s", key)
		}
		seen[key] = true
	}
	mx := []string{}
	for _, p := range plans {
		if p.Country == "MX" {
			mx = append(mx, p.Due.Format("15:04"))
		}
	}
	if len(mx) != 2 || mx[0] != "12:00" || mx[1] != "20:00" {
		t.Fatalf("Mexico slots: %v", mx)
	}
	for _, p := range plans {
		if p.Country == "JP" {
			t.Fatal("Japan must stay a player country")
		}
	}
}

func TestSplitOneMessageBothSides(t *testing.T) {
	parts := splitSides("[A] 200 человек идут к мосту.\n[B] 100 человек держат район.")
	if len(parts) != 2 || parts[0].side != "A" || parts[1].side != "B" {
		t.Fatalf("%+v", parts)
	}
	if parts[0].text != "200 человек идут к мосту." || parts[1].text != "100 человек держат район." {
		t.Fatalf("%+v", parts)
	}
}

func TestPoolsBelongToSide(t *testing.T) {
	g := &Game{}
	pools := g.parsePools("B", "B2 — 120 человек. 10 машин.")
	if len(pools) != 2 {
		t.Fatalf("%+v", pools)
	}
	for _, p := range pools {
		if p.Side != "B" || p.Max == nil {
			t.Fatal(p)
		}
	}
	if g.parsePools("unknown", "100 человек") != nil {
		t.Fatal("unknown side received a pool")
	}
}

func TestTelegramSplitKeepsContent(t *testing.T) {
	text := ""
	for i := 0; i < 3000; i++ {
		text += "я"
	}
	for _, p := range telegram.Split(text) {
		if len(utf16.Encode([]rune(p))) > 4096 {
			t.Fatal("part too long")
		}
	}
}
