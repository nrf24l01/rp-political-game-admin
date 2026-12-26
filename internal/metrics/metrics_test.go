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
	RecordCost("battle", 1000, 500, 0.0123, 0, 0)
	RecordCost("extract", 2000, 100, 0, 1, 2)
	Error("telegram", "rejected")
	Error("bad-component", "bad-code")
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body, _ := io.ReadAll(rec.Result().Body)
	text := string(body)
	for _, want := range []string{
		"rp_admin_projection_head 7", "rp_admin_projection_ready 5", "rp_admin_projection_lag 2",
		`rp_admin_jobs{kind="extract",status="pending"} 2`, "rp_admin_npc_slots{status=\"waiting\"} 3",
		"rp_admin_telegram_updates_total", "rp_admin_llm_calls_total",
		`rp_admin_llm_cost_usd_total{kind="battle",stage="battle"} 0.0123`,
		`rp_admin_errors_total{code="rejected",component="telegram"} 1`,
		`rp_admin_errors_total{code="internal",component="other"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("metrics output misses %q:\n%s", want, text)
		}
	}
}
