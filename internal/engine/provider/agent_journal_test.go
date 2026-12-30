//go:build integration

package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
)

// An end-to-end run on a real provider transport: one tool call turn and one
// final answer. The tool records arrive through the shared journal (trace and
// recorder via the context, exactly as workflows.Service installs them) and
// must carry the actual HTTP attempt id as their parent, the actual tool
// input as the request body and the tool output as the response body.
func TestAgentJournalTransport(t *testing.T) {
	const (
		toolArgs  = `{"subjects":["s"],"keys":["k"]}`
		toolPage  = `{"sources":[],"state":[]}`
		finalText = `{"status":"known","text":"done","refs":["src-1"]}`
	)
	var (
		mu      sync.Mutex
		records []llmlog.Record
	)
	sink := func(_ context.Context, v any) {
		mu.Lock()
		if r, ok := v.(llmlog.Record); ok {
			records = append(records, r)
		}
		mu.Unlock()
	}
	var calls int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		switch calls {
		case 1:
			// A tool call turn.
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"read_state","arguments":` + jsonString(t, toolArgs) + `}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		case 2:
			// The final answer.
			_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` + jsonString(t, finalText) + `}}],"usage":{"prompt_tokens":20,"completion_tokens":10}}`))
		default:
			t.Errorf("unexpected extra provider call")
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer s.Close()
	m, err := NewConfigured(s.URL+"/v1", "test-key", "game-test", 30*time.Second, "", 0, 0, sink)
	if err != nil {
		t.Fatal(err)
	}
	// The context carries only what the application legitimately provides:
	// the trace and the recorder from JournalOf, never a parent holder.
	ctx := llmlog.WithTrace(context.Background(), "job-1")
	ctx = llmlog.WithRecorder(ctx, JournalOf(m))
	out, err := runtime.Run(ctx, runtime.FromChat(m), runtime.DefaultConfig(), "answer",
		map[string]string{"question": "Q"},
		func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(toolPage), nil
		}, nil)
	if err != nil {
		t.Fatalf("stage failed: %v", err)
	}
	if string(out) != finalText {
		t.Fatalf("final answer wrong: %s", out)
	}

	mu.Lock()
	defer mu.Unlock()
	var (
		httpAttempt  string
		httpFinish   int
		toolBegin    *llmlog.Record
		toolFinish   *llmlog.Record
		otherBodies  bool
		toolAttempts int
	)
	for _, r := range records {
		switch {
		case r.ToolName == "" && r.FinishedAt == nil && httpAttempt == "":
			httpAttempt = r.AttemptID
		case r.ToolName == "" && r.FinishedAt != nil:
			httpFinish++
			if r.RequestBody == "" || !strings.Contains(r.RequestBody, `"model"`) {
				otherBodies = true
			}
		case r.ToolName == "read_state" && r.FinishedAt == nil:
			toolBegin = &r
			toolAttempts++
		case r.ToolName == "read_state" && r.FinishedAt != nil:
			toolFinish = &r
		}
	}
	if httpAttempt == "" || httpFinish != 2 {
		t.Fatalf("http attempts wrong: id=%q finished=%d (records=%d)", httpAttempt, httpFinish, len(records))
	}
	if toolAttempts != 1 || toolBegin == nil || toolFinish == nil {
		t.Fatalf("tool records wrong: begin=%+v finish=%+v", toolBegin, toolFinish)
	}
	if toolBegin.AttemptID == "" || toolBegin.AttemptID != toolFinish.AttemptID {
		t.Fatal("begin and finish must share one fresh attempt id")
	}
	if toolBegin.TraceID != "job-1" || toolFinish.TraceID != "job-1" {
		t.Fatalf("trace missing: %+v / %+v", toolBegin, toolFinish)
	}
	// The tool call must link to the HTTP attempt that carried it.
	if toolBegin.ParentAttemptID != httpAttempt {
		t.Fatalf("begin parent = %q, want the HTTP attempt %q", toolBegin.ParentAttemptID, httpAttempt)
	}
	if toolFinish.ParentAttemptID != httpAttempt {
		t.Fatalf("finish parent = %q, want the HTTP attempt %q", toolFinish.ParentAttemptID, httpAttempt)
	}
	// The finish carries the actual non-empty tool input and the tool output.
	if toolFinish.RequestBody == "" || toolFinish.RequestBody != toolBegin.RequestBody {
		t.Fatalf("finish lost the arguments: %q (begin %q)", toolFinish.RequestBody, toolBegin.RequestBody)
	}
	if !strings.Contains(toolFinish.RequestBody, "subjects") {
		t.Fatalf("tool input wrong: %q", toolFinish.RequestBody)
	}
	if toolFinish.ResponseBody != toolPage {
		t.Fatalf("tool output wrong: %q", toolFinish.ResponseBody)
	}
	if otherBodies {
		t.Fatal("an HTTP attempt lost its request body")
	}
}

// jsonString encodes s as one JSON string literal.
func jsonString(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
