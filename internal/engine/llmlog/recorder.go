// Package llmlog: the journal sink used by the engine process. Records are
// published on the closed NATS subject ai.v1.llmlog; a recording failure is
// diagnosed locally and never retried against the model.
package llmlog

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Sink receives journal payloads: a Record or body Chunks for oversized
// attempts. The engine wires it to NATS; tests collect into a slice.
type Sink func(context.Context, any)

// Recorder turns raw transport observations into journal records. Safe for
// concurrent stages: each attempt is independent. Secrets holds literal
// values (the provider API key) redacted from every body before a record
// leaves the process — labeled keys alone do not catch a bare key echoed in
// an error message.
type Recorder struct {
	Model   string
	Sink    Sink
	Secrets []string

	mu sync.Mutex
}

// redact applies the labeled-key pass and every literal secret.
func (r *Recorder) redact(body string) string {
	body = Redact(body)
	for _, s := range r.Secrets {
		if len(s) >= 8 {
			body = strings.ReplaceAll(body, s, "[redacted]")
		}
	}
	return body
}

// NewRecorder builds a recorder for one model. The literal API key is a
// secret even without a JSON label, so it is redacted from every body.
func NewRecorder(model, key string, sink Sink) *Recorder {
	rec := &Recorder{Model: model, Sink: sink}
	if key != "" {
		rec.Secrets = []string{key}
	}
	return rec
}

// Begin marks a starting attempt: an unpaired record stays incomplete until
// Finish records the outcome.
func (r *Recorder) Begin(ctx context.Context, stage, requestBody string) string {
	return r.begin(ctx, stage, requestBody, Record{})
}

func (r *Recorder) begin(ctx context.Context, stage, requestBody string, extra Record) string {
	if r == nil || r.Sink == nil {
		return ""
	}
	id := NewID()
	start := time.Now()
	extra.AttemptID = id
	extra.StartedAt = start
	extra.Model = r.Model
	extra.Stage = StageOf(Record{Stage: stage})
	extra.Task = TaskOf(stage)
	extra.Status = "incomplete"
	extra.RequestBody = r.redact(requestBody)
	extra.TraceID = TraceOf(ctx)
	r.Sink(ctx, extra)
	return id
}

// Finish closes an attempt. Redaction is applied before the record leaves the
// engine process; a sink failure is diagnosed without touching the model.
func (r *Recorder) Finish(ctx context.Context, id, stage, status string, httpStatus int, responseBody, errMsg string, tokensIn, tokensOut int, cost *float64, started time.Time, requestBody string) {
	r.finish(ctx, id, stage, status, httpStatus, responseBody, errMsg, tokensIn, tokensOut, cost, started, requestBody, Record{})
}

func (r *Recorder) finish(ctx context.Context, id, stage, status string, httpStatus int, responseBody, errMsg string, tokensIn, tokensOut int, cost *float64, started time.Time, requestBody string, extra Record) {
	if r == nil || r.Sink == nil || id == "" {
		return
	}
	now := time.Now()
	extra.AttemptID = id
	extra.StartedAt = started
	extra.FinishedAt = &now
	extra.Model = r.Model
	extra.Stage = StageOf(Record{Stage: stage})
	extra.Task = TaskOf(stage)
	extra.Status = status
	extra.HTTPStatus = httpStatus
	extra.RequestBody = r.redact(requestBody)
	extra.ResponseBody = r.redact(responseBody)
	extra.Error = Limit(r.redact(errMsg), 4096)
	extra.TokensIn = tokensIn
	extra.TokensOut = tokensOut
	extra.CostUSD = cost
	extra.DurationMS = int(now.Sub(started) / time.Millisecond)
	extra.TraceID = TraceOf(ctx)
	r.Sink(ctx, extra)
}

// redactMeta strips literal secrets from journal metadata (the tool call id
// comes from the model and could echo a key); identifiers otherwise stay
// intact.
func (r *Recorder) redactMeta(s string) string {
	if r == nil {
		return s
	}
	for _, secret := range r.Secrets {
		if len(secret) >= 8 {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}

// BeginTool opens a tool-call record: its own attempt id, the native stage of
// the run, the tool identity and the HTTP attempt whose response carried the
// tool call. A missing recorder returns "" and never blocks the stage.
func (r *Recorder) BeginTool(ctx context.Context, stage, toolName, toolCallID, parentAttempt, args string) string {
	return r.begin(ctx, stage, args, Record{
		ToolName: r.redactMeta(toolName), ToolCallID: r.redactMeta(toolCallID),
		ParentAttemptID: parentAttempt,
	})
}

// FinishTool closes a tool-call record with the actual arguments and result
// or error. The finish upserts the begin record, so it must carry the
// arguments again — otherwise the terminal row would lose them. The status
// is the journal vocabulary: ok, error or timeout.
func (r *Recorder) FinishTool(ctx context.Context, id, stage, toolName, toolCallID, parentAttempt, status, args, result, errMsg string, dur time.Duration) {
	now := time.Now()
	r.finish(ctx, id, stage, status, 0, result, errMsg, 0, 0, nil, now.Add(-dur), args, Record{
		ToolName: r.redactMeta(toolName), ToolCallID: r.redactMeta(toolCallID),
		ParentAttemptID: parentAttempt,
	})
}

// Noop is a sink that discards records (tests without a journal).
func Noop(context.Context, Record) {}

// LogFailure reports a recording problem without secrets.
func LogFailure(err error) {
	slog.Warn("llmlog_write_failed", "code", "llmlog.unavailable")
	_ = err
}
