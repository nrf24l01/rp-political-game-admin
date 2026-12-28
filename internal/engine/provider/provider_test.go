package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

type completionRequest struct {
	Model    string
	Messages []struct {
		Role, Content string
		ToolCallID    string `json:"tool_call_id"`
	}
	Tools []struct {
		Function struct {
			Name       string
			Parameters json.RawMessage
		}
	}
	Format struct {
		Type   string
		Schema struct {
			Name   string
			Strict bool
			Schema json.RawMessage
		} `json:"json_schema"`
	} `json:"response_format"`
	MaxTokens int `json:"max_completion_tokens"`
	Store     *bool
}

func completionServer(t *testing.T, respond func(int, completionRequest, http.ResponseWriter)) (runtime.ChatModel, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req completionRequest
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" ||
			json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != "game-test" {
			t.Error("malformed chat completion")
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		respond(int(calls.Add(1)), req, w)
	}))
	t.Cleanup(s.Close)
	m, err := New(s.URL+"/v1", "test-key", "game-test")
	if err != nil {
		t.Fatal(err)
	}
	return m, &calls
}

func reply(t *testing.T, w http.ResponseWriter, content string, calls []any, usage map[string]any) {
	t.Helper()
	msg := map[string]any{"role": "assistant", "content": content, "tool_calls": calls}
	if err := json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"index": 0, "message": msg}}, "usage": usage,
	}); err != nil {
		t.Error(err)
	}
}

func tool(id, name, args string) any {
	return map[string]any{"type": "function", "id": id, "function": map[string]string{"name": name, "arguments": args}}
}

const answer = `{"status":"known","text":"Нет охраны","refs":["E1"]}`

func TestEinoToolsAndFreshStages(t *testing.T) {
	usage := map[string]any{"prompt_tokens": 400, "completion_tokens": 50}
	m, calls := completionServer(t, func(n int, req completionRequest, w http.ResponseWriter) {
		if req.Format.Type != "json_schema" || !req.Format.Schema.Strict ||
			strings.Contains(string(req.Format.Schema.Schema), "uniqueItems") || req.Store == nil || *req.Store {
			t.Error("expected provider-compatible strict schema and store=false")
		}
		switch n {
		case 1:
			if len(req.Tools) != 5 || req.MaxTokens != 3000 || req.Format.Schema.Name != "answer" {
				t.Error("missing ANSWER restrictions")
			}
			for _, fn := range req.Tools {
				switch fn.Function.Name {
				case "read_state", "read_map", "read_battles", "get_sources", "search_events":
				default:
					t.Error("forbidden tool advertised")
				}
				if !strings.Contains(string(fn.Function.Parameters), `"additionalProperties":false`) {
					t.Error("missing strict tool arguments")
				}
			}
			reply(t, w, "PRIVATE THOUGHT", []any{
				tool("one", "read_state", `{"subjects":["R7"],"keys":[]}`),
				tool("two", "read_state", `{ "keys": [], "subjects":["R7"] }`),
				tool("three", "read_map", `{"places":["R7"],"grant":"no"}`),
			}, usage)
		case 2:
			if len(req.Messages) != 6 || req.Messages[2].Content != "" || req.Messages[3].ToolCallID != "one" ||
				req.Messages[4].ToolCallID != "two" || !strings.Contains(req.Messages[3].Content, "E1") ||
				!strings.Contains(req.Messages[5].Content, "invalid_arguments") || req.MaxTokens != 2950 {
				t.Error("tool history or cumulative budget is incorrect")
			}
			reply(t, w, answer, nil, usage)
		case 3:
			if len(req.Messages) != 2 || len(req.Tools) != 0 || req.Format.Schema.Name != "extract" ||
				strings.Contains(req.Messages[1].Content, "E1") || req.MaxTokens != 8000 {
				t.Error("previous stage leaked into EXTRACT")
			}
			reply(t, w, `{"effects":[],"unresolved":[]}`, nil, usage)
		default:
			t.Error("unexpected generation")
		}
	})
	reads := 0
	tools := runtime.Tools(func(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		reads++
		if name != "read_state" {
			t.Fatal("invalid arguments reached tool")
		}
		return json.RawMessage(`{"items":[{"ref":"E1"}]}`), nil
	})
	if _, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "answer", map[string]string{"question": "R7?"}, tools, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "extract", map[string]any{"source": "new"}, tools, nil); err != nil {
		t.Fatal(err)
	}
	if reads != 1 || calls.Load() != 3 {
		t.Fatalf("reads=%d generations=%d", reads, calls.Load())
	}
}

func TestStructuredFallbackUsesGatheredFacts(t *testing.T) {
	m, calls := completionServer(t, func(n int, req completionRequest, w http.ResponseWriter) {
		switch n {
		case 1:
			reply(t, w, "", []any{tool("one", "get_sources", `{"ids":["E1"]}`)}, nil)
		case 2:
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"param":"response_format","message":"json_schema unsupported with tools"}}`)
		case 3:
			if req.Format.Type != "json_object" || len(req.Tools) != 0 || len(req.Messages) != 4 ||
				!strings.Contains(req.Messages[3].Content, "E1") || !strings.Contains(req.Messages[0].Content, `"refs"`) {
				t.Error("expected tool-free JSON final with evidence")
			}
			reply(t, w, answer, nil, nil)
		default:
			t.Error("unexpected additional fallback")
		}
	})
	tools := runtime.Tools(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"sources":[{"id":"E1"}]}`), nil
	})
	if _, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "answer", struct{}{}, tools, nil); err != nil || calls.Load() != 3 {
		t.Fatalf("calls=%d result=%v", calls.Load(), err)
	}
}

func TestProviderErrorAndUsageLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		usage  map[string]any
		want   error
	}{
		{"rate limit", 429, nil, runtime.ErrTemporary},
		{"bad auth", 401, nil, runtime.ErrInvalid},
		{"cost", 200, map[string]any{"cost": 2.5}, runtime.ErrInvalid},
		{"tokens", 200, map[string]any{"prompt_tokens": 10001}, runtime.ErrInvalid},
		{"negative", 200, map[string]any{"completion_tokens": -10}, runtime.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, calls := completionServer(t, func(n int, req completionRequest, w http.ResponseWriter) {
				w.WriteHeader(tc.status)
				if tc.status != 200 {
					fmt.Fprint(w, `{"error":{"message":"PRIVATE provider body"}}`)
					return
				}
				reply(t, w, answer, nil, tc.usage)
			})
			result, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "answer", struct{}{}, nil, nil)
			if result != nil || !errors.Is(err, tc.want) || strings.Contains(err.Error(), "PRIVATE") || calls.Load() != 1 {
				t.Fatalf("calls=%d error=%v", calls.Load(), err)
			}
		})
	}
}

func TestNoSecretToolOrStaleContinuation(t *testing.T) {
	for _, tt := range []struct {
		name       string
		dispatched int
		want       error
	}{
		{"read_secrets", 0, runtime.ErrInvalid},
		{"read_plans", 0, runtime.ErrInvalid},
		{"game.v1.knowledge.get", 0, runtime.ErrInvalid},
		{"get_sources", 1, runtime.ErrStale},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, calls := completionServer(t, func(_ int, _ completionRequest, w http.ResponseWriter) {
				reply(t, w, "", []any{tool("call", tt.name, `{"ids":["E1"]}`)}, nil)
			})
			dispatched := 0
			_, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "answer", struct{}{}, func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
				dispatched++
				return nil, fmt.Errorf("private reason: %w", runtime.ErrStale)
			}, nil)
			if err != tt.want || calls.Load() != 1 || dispatched != tt.dispatched {
				t.Fatalf("dispatched=%d calls=%d err=%v", dispatched, calls.Load(), err)
			}
		})
	}
}

func TestToolLimitForcesFinal(t *testing.T) {
	m, calls := completionServer(t, func(n int, req completionRequest, w http.ResponseWriter) {
		if n == 6 {
			if len(req.Tools) > 0 {
				t.Error("allowed tools past the budget")
			}
			reply(t, w, answer, nil, nil)
			return
		}
		reply(t, w, "", []any{tool(fmt.Sprint(n), "search_events", fmt.Sprintf(`{"query":"test","entities":[],"cursor":"cursor%d"}`, n))}, map[string]any{"prompt_tokens": 50, "completion_tokens": 12})
	})
	reads := 0
	_, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "answer", struct{}{}, func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		reads++
		return json.RawMessage(`{"next":"next"}`), nil
	}, nil)
	if reads != 5 || calls.Load() != 6 || err != nil {
		t.Fatalf("reads=%d calls=%d err=%v", reads, calls.Load(), err)
	}
}

func TestRepairSharesCostLimit(t *testing.T) {
	m, calls := completionServer(t, func(n int, req completionRequest, w http.ResponseWriter) {
		content := `{`
		if n == 2 {
			content = answer
			if len(req.Messages) != 2 || req.MaxTokens != 2950 {
				t.Error("unexpected repair history or limits")
			}
		}
		reply(t, w, content, nil, map[string]any{"cost": 0.06, "completion_tokens": 50, "prompt_tokens": 120})
	})
	out, err := runtime.Run(t.Context(), runtime.FromChat(m), runtime.Config{}, "answer", struct{}{}, nil, nil)
	if out != nil || err != runtime.ErrInvalid || calls.Load() != 2 {
		t.Fatalf("cost budget reset on repair: calls=%d err=%v", calls.Load(), err)
	}
}

func TestTariffPreventsUnfundedCall(t *testing.T) {
	m, calls := completionServer(t, func(_ int, _ completionRequest, _ http.ResponseWriter) { t.Error("unfunded call") })
	ctx := t.Context()
	cfg := runtime.Config{Pricing: runtime.Pricing{InputPerMillion: 1, OutputPerMillion: 2, MaxStageUSD: 0.000001}}
	if _, err := runtime.Run(ctx, runtime.FromChat(m), cfg, "answer", struct{}{}, nil, nil); err != runtime.ErrInvalid || calls.Load() != 0 {
		t.Fatalf("unfunded call: calls=%d err=%v", calls.Load(), err)
	}
}

// TestProviderCostMetric keeps the metric contract of the transport: a
// provider-reported cost is recorded once for the stage and once overall.
func TestProviderCostMetric(t *testing.T) {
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
