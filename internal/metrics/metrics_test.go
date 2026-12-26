package metrics

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProjectMetricsExposition(t *testing.T) {
	RegisterProjectStats(func(context.Context) (ProjectStats, error) {
		return ProjectStats{Head: 7, Ready: 5, Jobs: []JobStat{{Kind: "extract", Status: "pending", Count: 2, OldestSeconds: 4}}, Slots: []SlotStat{{Status: "waiting", Count: 3}}}, nil
	})
	TelegramUpdates.WithLabelValues("applied").Inc()
	LLMCalls.WithLabelValues("battle", "ok").Inc()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Result().Body)
	text := string(body)
	for _, want := range []string{
		"world1936_projection_head 7", "world1936_projection_ready 5", "world1936_projection_lag 2",
		`world1936_jobs{kind="extract",status="pending"} 2`, "world1936_npc_slots{status=\"waiting\"} 3",
		"world1936_telegram_updates_total", "world1936_llm_calls_total",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("metrics output misses %q:\n%s", want, text)
		}
	}
}
