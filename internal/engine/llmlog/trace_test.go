package llmlog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTraceAndParentContext(t *testing.T) {
	ctx := context.Background()
	if TraceOf(ctx) != "" || ParentOf(ctx) != "" {
		t.Fatal("empty context must carry no trace or parent")
	}
	if RecorderOf(ctx) != nil {
		t.Fatal("no recorder expected on a bare context")
	}
	ctx = WithTrace(ctx, "job-1")
	if TraceOf(ctx) != "job-1" {
		t.Fatalf("trace lost: %q", TraceOf(ctx))
	}
	ctx = WithParent(ctx)
	NoteParent(ctx, "")
	if ParentOf(ctx) != "" {
		t.Fatal("empty note must keep the parent empty")
	}
	NoteParent(ctx, "http-1")
	NoteParent(ctx, "http-2")
	if ParentOf(ctx) != "http-2" {
		t.Fatalf("parent not updated: %q", ParentOf(ctx))
	}
	if TraceOf(context.WithoutCancel(ctx)) != "job-1" {
		t.Fatal("trace must survive the derived contexts")
	}
}

// The tool call is its own attempt: begin and finish carry the same new id,
// the trace from the context and the parent HTTP attempt, and both bodies
// are redacted before they leave the recorder.
func TestRecorderToolRecords(t *testing.T) {
	var records []Record
	rec := NewRecorder("model-x", "sk-secret-123456", func(_ context.Context, v any) {
		if r, ok := v.(Record); ok {
			records = append(records, r)
		}
	})
	ctx := WithTrace(WithParent(context.Background()), "job-1")
	NoteParent(ctx, "http-1")

	id := rec.BeginTool(ctx, "answer", "read_state", "call-9", ParentOf(ctx), `{"keys":["k"],"api_key":"sk-secret-123456"}`)
	if id == "" {
		t.Fatal("begin returned no id")
	}
	rec.FinishTool(ctx, id, "answer", "read_state", "call-9", ParentOf(ctx), "ok",
		`{"keys":["k"],"api_key":"sk-secret-123456"}`,
		`{"state":"ok","api_key":"sk-secret-123456"}`, "", 120*time.Millisecond)
	if len(records) != 2 {
		t.Fatalf("records = %d", len(records))
	}
	begin, finish := records[0], records[1]
	if begin.AttemptID != id || finish.AttemptID != id {
		t.Fatal("begin and finish must share the tool attempt id")
	}
	if begin.Status != "incomplete" || begin.FinishedAt != nil {
		t.Fatalf("begin not open: %+v", begin)
	}
	if begin.TraceID != "job-1" || begin.ToolName != "read_state" || begin.ToolCallID != "call-9" ||
		begin.ParentAttemptID != "http-1" || begin.Stage != "answer" || begin.Task != TaskOf("answer") {
		t.Fatalf("begin fields wrong: %+v", begin)
	}
	if begin.DurationMS != 0 {
		t.Fatal("begin carries no duration")
	}
	if finish.Status != "ok" || finish.FinishedAt == nil || finish.DurationMS < 120 {
		t.Fatalf("finish outcome wrong: %+v", finish)
	}
	// The finish upsert must not wipe the stored arguments.
	if finish.RequestBody != begin.RequestBody || finish.RequestBody == "" {
		t.Fatalf("finish lost the arguments: %+v", finish)
	}
	for _, r := range records {
		if !strings.Contains(r.RequestBody, "[redacted]") || strings.Contains(r.RequestBody, "sk-secret-123456") {
			t.Fatalf("arguments not redacted: %s", r.RequestBody)
		}
	}
	if !strings.Contains(finish.ResponseBody, "[redacted]") || strings.Contains(finish.ResponseBody, "sk-secret-123456") {
		t.Fatalf("result not redacted: %s", finish.ResponseBody)
	}
	if _, ok := Parse(mustJSON(t, finish)); !ok {
		t.Fatal("tool finish rejected by Parse")
	}
	if _, ok := Parse(mustJSON(t, begin)); !ok {
		t.Fatal("tool begin rejected by Parse")
	}
}

// A tool call id must not smuggle the literal API key into the metadata.
func TestRecorderToolIDSecretRedacted(t *testing.T) {
	var records []Record
	rec := NewRecorder("m", "sk-literal-key-987654", func(_ context.Context, v any) {
		if r, ok := v.(Record); ok {
			records = append(records, r)
		}
	})
	ctx := WithTrace(WithParent(context.Background()), "job-1")
	id := rec.BeginTool(ctx, "answer", "read_state", "call-sk-literal-key-987654-9", "", "{}")
	rec.FinishTool(ctx, id, "answer", "read_state", "call-sk-literal-key-987654-9", "",
		"ok", "{}", `{"page":1}`, "", time.Millisecond)
	if len(records) != 2 {
		t.Fatalf("records = %d", len(records))
	}
	for _, r := range records {
		if strings.Contains(r.ToolCallID, "sk-literal-key-987654") {
			t.Fatalf("secret leaked through the tool id: %+v", r)
		}
		if r.ToolCallID == "" {
			t.Fatalf("tool id lost entirely: %+v", r)
		}
	}
}

// A recorder without a sink or a missing recorder never blocks the caller.
func TestRecorderToolNoSink(t *testing.T) {
	var rec *Recorder
	id := rec.BeginTool(context.Background(), "answer", "read_state", "call-9", "", "{}")
	if id != "" {
		t.Fatal("nil recorder returned an id")
	}
	rec.FinishTool(context.Background(), "x", "answer", "read_state", "call-9", "", "ok", "{}", `{"page":1}`, "", time.Second)
	empty := NewRecorder("m", "", nil)
	if empty.BeginTool(context.Background(), "answer", "read_state", "call-9", "", "{}") != "" {
		t.Fatal("sinkless recorder returned an id")
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
