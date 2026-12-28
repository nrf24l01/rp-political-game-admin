//go:build live

package live

import (
	"context"
	"testing"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/engine/workflows"
)

// TestLiveEventDate checks the real DeepSeek date extraction on synthetic
// post texts: numeric and verbal signature dates in several formats, an
// explicit absence, and a date buried in the narrative only. It never
// publishes anything to the game group.
func TestLiveEventDate(t *testing.T) {
	m, _ := providerFor(t)
	svc := &workflows.Service{Model: m}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	cases := []struct {
		name string
		text string
		day  string
	}{
		{"numeric_dot", "Армия перешла границу на рассвете.\n\n13.01.1936", "1936-01-13"},
		{"iso", "Гарнизон поднят по тревоге.\n\n1936-01-13", "1936-01-13"},
		{"verbal", "Правительство объявило мобилизацию.\n\n13 января 1936 года", "1936-01-13"},
		{"verbal_january_first", "Приказ вступил в силу в полночь.\n\nДата: 1 января 1936 г.", "1936-01-01"},
		{"absent", "Командование обсуждает план весенней кампании.", ""},
		{"narrative_only", "13 января 1936 началась атака, войска вошли в предместья. Дальнейших известий нет.", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			day, quote, err := svc.EventDate(ctx, c.text)
			if err != nil {
				t.Fatalf("event date: %v", err)
			}
			if day != c.day {
				t.Fatalf("day = %q, want %q (quote %q)", day, c.day, quote)
			}
			if day == "" && quote != "" {
				t.Fatalf("absent day must come with an empty quote, got %q", quote)
			}
			if day != "" && quote == "" {
				t.Fatalf("day %q must come with a quote", day)
			}
		})
	}
}
