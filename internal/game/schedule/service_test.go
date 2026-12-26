package schedule

import (
	"testing"
	"time"
)

func TestScheduleTwentySixSlots(t *testing.T) {
	loc, _ := time.LoadLocation("Europe/Moscow")
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, loc)
	codes := []string{"ES", "PT", "PL", "CN", "AU", "CA", "BR", "AR", "NL", "BE", "TR", "IR", "MX"}
	plans := ScheduleSlots(loc, now, []string{"11:00", "19:00"}, 5*time.Minute, codes)
	if len(plans) != 26 {
		t.Fatalf("slots=%d", len(plans))
	}
	var mx []string
	for _, p := range plans {
		if p.Country == "MX" {
			mx = append(mx, p.Due.Format("15:04"))
		}
	}
	if len(mx) != 2 || mx[0] != "12:00" || mx[1] != "20:00" {
		t.Fatalf("MX=%v", mx)
	}
}
