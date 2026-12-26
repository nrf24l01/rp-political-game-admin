package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestCostTransportRecordsProviderCost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"{\"ok\":true}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"cost":0.0042}}`)
	}))
	defer server.Close()
	m, err := New(server.URL, "test-key", "test-model", 10_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	ctx := metrics.WithStage(context.Background(), "battle")
	if _, err := m.Generate(ctx, []*schema.Message{schema.UserMessage("hi")}, nil); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(metrics.LLMCost.WithLabelValues("battle", "battle")); got != 0.0042 {
		t.Fatalf("stage cost = %v", got)
	}
	if got := testutil.ToFloat64(metrics.LLMCostOverall); got < 0.0042 {
		t.Fatalf("overall cost = %v", got)
	}
	if got := testutil.ToFloat64(metrics.LLMCostSource.WithLabelValues("provider")); got < 1 {
		t.Fatalf("cost source = %v", got)
	}
}
