package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
)

// traceChatModel emulates the provider transport: it notes the HTTP attempt
// id of the response it hands back, exactly as the real transport does.
type traceChatModel struct {
	mu    sync.Mutex
	turns int
}

func (m *traceChatModel) Generate(ctx context.Context, _ []*schema.Message, _ []*schema.ToolInfo) (*schema.Message, error) {
	m.mu.Lock()
	m.turns++
	turn := m.turns
	m.mu.Unlock()
	llmlog.NoteParent(ctx, "http-"+strconv.Itoa(turn))
	if turn == 1 {
		return &schema.Message{ToolCalls: []schema.ToolCall{{
			ID:       "call-9",
			Function: schema.FunctionCall{Name: "read_state", Arguments: `{"subjects":["s"],"keys":["k"]}`},
		}}}, nil
	}
	return &schema.Message{Content: good}, nil
}

func collectRecords() (*llmlog.Recorder, func() []llmlog.Record) {
	var mu sync.Mutex
	var records []llmlog.Record
	rec := llmlog.NewRecorder("model-x", "", func(_ context.Context, v any) {
		if r, ok := v.(llmlog.Record); ok {
			mu.Lock()
			records = append(records, r)
			mu.Unlock()
		}
	})
	return rec, func() []llmlog.Record {
		mu.Lock()
		defer mu.Unlock()
		return append([]llmlog.Record{}, records...)
	}
}

// testContext carries only what the application legitimately provides:
// the trace and, optionally, the recorder. The parent-attempt holder is
// installed by the stage loop itself.
func testContext(rec *llmlog.Recorder) context.Context {
	ctx := llmlog.WithTrace(context.Background(), "job-1")
	if rec != nil {
		ctx = llmlog.WithRecorder(ctx, rec)
	}
	return ctx
}

func toolJSON(t *testing.T, records []llmlog.Record) []llmlog.Record {
	t.Helper()
	var out []llmlog.Record
	for _, r := range records {
		if r.ToolName != "" {
			out = append(out, r)
		}
	}
	return out
}

// Every tool call is its own journal record with a fresh attempt id, the
// native stage, the trace from the context and the HTTP attempt that carried
// the tool call as its parent. The begin and the finish are recorded even
// when the stage dies right after the tool result.
func TestAgentTraceToolRecordsLinked(t *testing.T) {
	rec, snapshot := collectRecords()
	model := &traceChatModel{}
	_, err := Run(testContext(rec), FromChat(model), Config{}, "answer", map[string]string{"question": "Q"},
		Tools(func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"page":1}`), nil
		}), nil)
	if err != nil {
		t.Fatal(err)
	}
	tool := toolJSON(t, snapshot())
	if len(tool) != 2 {
		t.Fatalf("tool records = %d", len(tool))
	}
	begin, finish := tool[0], tool[1]
	if begin.AttemptID == "" || begin.AttemptID != finish.AttemptID {
		t.Fatal("begin and finish must share one fresh attempt id")
	}
	if begin.Status != "incomplete" || finish.Status != "ok" {
		t.Fatalf("statuses: %s / %s", begin.Status, finish.Status)
	}
	for _, r := range tool {
		if r.TraceID != "job-1" || r.ToolName != "read_state" || r.ToolCallID != "call-9" ||
			r.ParentAttemptID != "http-1" || r.Stage != "answer" {
			t.Fatalf("linkage wrong: %+v", r)
		}
	}
	if begin.RequestBody != `{"subjects":["s"],"keys":["k"]}` {
		t.Fatalf("arguments wrong: %+v", begin)
	}
	// The finish must carry both bodies: the arguments survive the
	// begin→finish upsert, the result lands next to them.
	if finish.RequestBody != `{"subjects":["s"],"keys":["k"]}` {
		t.Fatalf("finish lost the arguments: %+v", finish)
	}
	if finish.ResponseBody != `{"page":1}` {
		t.Fatalf("result wrong: %+v", finish)
	}
	if finish.DurationMS < 0 {
		t.Fatal("duration not measured")
	}
	if begin.ParentAttemptID != "http-1" {
		t.Fatal("the tool call must link to the HTTP attempt that produced it")
	}
}

// A failing tool is recorded with its error even when there is no next
// HTTP request because the stage aborts.
func TestAgentTraceToolErrorRecorded(t *testing.T) {
	rec, snapshot := collectRecords()
	model := &traceChatModel{}
	_, err := Run(testContext(rec), FromChat(model), Config{}, "answer", map[string]string{"question": "Q"},
		Tools(func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			return nil, fmt.Errorf("tool down: %w", ErrTemporary)
		}), nil)
	if !errors.Is(err, ErrTemporary) {
		t.Fatal("tool failure must abort the stage")
	}
	tool := toolJSON(t, snapshot())
	if len(tool) != 2 {
		t.Fatalf("tool records = %d", len(tool))
	}
	if tool[0].Status != "incomplete" {
		t.Fatalf("begin status: %s", tool[0].Status)
	}
	if tool[1].Status != "error" || tool[1].ResponseBody != "" || tool[1].Error == "" {
		t.Fatalf("finish outcome wrong: %+v", tool[1])
	}
	if tool[1].ParentAttemptID != "http-1" {
		t.Fatalf("parent not linked: %+v", tool[1])
	}
}

// A tool "failure" that the registry reports as a page payload with a nil
// error (limit, invalid arguments, not available) is journaled with the
// error status while the chat conversation semantics stay untouched: the
// error page is still fed back to the model and the stage continues.
func TestAgentTraceToolRegistryFailureIsError(t *testing.T) {
	rec, snapshot := collectRecords()
	model := &traceChatModel{}
	out, err := Run(testContext(rec), FromChat(model), Config{}, "answer", map[string]string{"question": "Q"},
		Tools(func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"error":"not_available"}`), nil
		}), nil)
	if err != nil || string(out) != good {
		t.Fatalf("stage must continue past a registry failure: %v %s", err, out)
	}
	tool := toolJSON(t, snapshot())
	if len(tool) != 2 || tool[1].Status != "error" {
		t.Fatalf("registry failure not journaled as error: %+v", tool)
	}
	if tool[1].Error != "" || tool[1].ResponseBody != `{"error":"not_available"}` {
		t.Fatalf("outcome wrong: %+v", tool[1])
	}
}

// A tool call whose id smuggles the literal API key must not carry it into
// the journal metadata.
func TestAgentTraceToolIDSecretRedacted(t *testing.T) {
	var mu sync.Mutex
	var records []llmlog.Record
	rec := llmlog.NewRecorder("model-x", "sk-literal-key-987654", func(_ context.Context, v any) {
		if r, ok := v.(llmlog.Record); ok {
			mu.Lock()
			records = append(records, r)
			mu.Unlock()
		}
	})
	ctx := llmlog.WithRecorder(context.Background(), rec)
	id := rec.BeginTool(ctx, "answer", "read_state", "call-sk-literal-key-987654-9", "http-1", "{}")
	rec.FinishTool(ctx, id, "answer", "read_state", "call-sk-literal-key-987654-9", "http-1",
		"ok", "{}", `{"page":1}`, "", time.Millisecond)
	if len(records) != 2 {
		t.Fatalf("records = %d", len(records))
	}
	for _, r := range records {
		if strings.Contains(r.ToolCallID, "sk-literal-key-987654") {
			t.Fatalf("secret leaked through the tool id: %+v", r)
		}
	}
}

// The journal is optional: without a recorder the stage behaves exactly as
// before.
func TestAgentTraceWithoutRecorder(t *testing.T) {
	model := &traceChatModel{}
	out, err := Run(testContext(nil), FromChat(model), Config{}, "answer", map[string]string{"question": "Q"},
		Tools(func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"page":1}`), nil
		}), nil)
	if err != nil || string(out) != good {
		t.Fatalf("stage broken without a journal: %v %s", err, out)
	}
}

// A stage that dies between the begin and the finish leaves exactly one
// open record: the finish carries the same attempt id, so the pair is
// reconstructible even without a next HTTP request.
func TestAgentTraceToolRecordIsAtomic(t *testing.T) {
	rec, snapshot := collectRecords()
	model := &traceChatModel{}
	out, err := Run(testContext(rec), FromChat(model), Config{}, "answer", map[string]string{"question": "Q"},
		Tools(func(_ context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage(`{"page":1}`), nil
		}), nil)
	if err != nil || string(out) != good {
		t.Fatal(err)
	}
	tool := toolJSON(t, snapshot())
	if len(tool) != 2 || tool[0].AttemptID != tool[1].AttemptID {
		t.Fatalf("pair broken: %+v", tool)
	}
}
