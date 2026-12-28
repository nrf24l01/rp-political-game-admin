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

// Begin marks a starting attempt: an unpaired record stays incomplete until
// Finish records the outcome.
func (r *Recorder) Begin(ctx context.Context, stage, requestBody string) string {
	if r == nil || r.Sink == nil {
		return ""
	}
	id := NewID()
	start := time.Now()
	r.Sink(ctx, Record{
		AttemptID:   id,
		StartedAt:   start,
		Model:       r.Model,
		Stage:       StageOf(Record{Stage: stage}),
		Task:        TaskOf(stage),
		Status:      "incomplete",
		RequestBody: r.redact(requestBody),
	})
	return id
}

// Finish closes an attempt. Redaction is applied before the record leaves the
// engine process; a sink failure is diagnosed without touching the model.
func (r *Recorder) Finish(ctx context.Context, id, stage, status string, httpStatus int, responseBody, errMsg string, tokensIn, tokensOut int, cost *float64, started time.Time, requestBody string) {
	if r == nil || r.Sink == nil || id == "" {
		return
	}
	now := time.Now()
	r.Sink(ctx, Record{
		AttemptID:    id,
		StartedAt:    started,
		FinishedAt:   &now,
		Model:        r.Model,
		Stage:        StageOf(Record{Stage: stage}),
		Task:         TaskOf(stage),
		Status:       status,
		HTTPStatus:   httpStatus,
		RequestBody:  r.redact(requestBody),
		ResponseBody: r.redact(responseBody),
		Error:        Limit(errMsg, 4096),
		TokensIn:     tokensIn,
		TokensOut:    tokensOut,
		CostUSD:      cost,
		DurationMS:   int(now.Sub(started) / time.Millisecond),
	})
}

// Noop is a sink that discards records (tests without a journal).
func Noop(context.Context, Record) {}

// LogFailure reports a recording problem without secrets.
func LogFailure(err error) {
	slog.Warn("llmlog_write_failed", "code", "llmlog.unavailable")
	_ = err
}
