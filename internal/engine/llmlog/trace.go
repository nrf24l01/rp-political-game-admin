// Agent-timeline context: the trace of one task, the journal recorder and
// the parent HTTP attempt of the current response. All values travel down
// through the context only; none of them changes a model or Generator
// signature, and a missing value degrades to no journal entry.
package llmlog

import (
	"context"
	"sync/atomic"
)

type traceKey struct{}
type recorderKey struct{}
type parentKey struct{}

// WithTrace pins the task identifier of the current workflow run to the
// context: every attempt and tool record of the run carries it.
func WithTrace(ctx context.Context, traceID string) context.Context {
	return context.WithValue(ctx, traceKey{}, traceID)
}

// TraceOf returns the task identifier or "".
func TraceOf(ctx context.Context) string {
	id, _ := ctx.Value(traceKey{}).(string)
	return id
}

// WithRecorder makes the journal recorder available to the stage loop for
// tool-call records. A nil recorder is stored as absent.
func WithRecorder(ctx context.Context, rec *Recorder) context.Context {
	if rec == nil {
		return ctx
	}
	return context.WithValue(ctx, recorderKey{}, rec)
}

// RecorderOf returns the recorder of this run or nil.
func RecorderOf(ctx context.Context) *Recorder {
	rec, _ := ctx.Value(recorderKey{}).(*Recorder)
	return rec
}

// WithParent installs the holder that the HTTP transport notes its attempt
// id into. The holder travels down with the request context, so the stage
// loop can read the attempt id of the response it is currently consuming.
func WithParent(ctx context.Context) context.Context {
	return context.WithValue(ctx, parentKey{}, new(atomic.Value))
}

// NoteParent records the HTTP attempt id of the response currently returned.
// Calls without a holder are silently ignored.
func NoteParent(ctx context.Context, attemptID string) {
	if holder, ok := ctx.Value(parentKey{}).(*atomic.Value); ok {
		holder.Store(attemptID)
	}
}

// ParentOf returns the HTTP attempt id of the most recent response in this
// call chain, or "".
func ParentOf(ctx context.Context) string {
	if holder, ok := ctx.Value(parentKey{}).(*atomic.Value); ok {
		id, _ := holder.Load().(string)
		return id
	}
	return ""
}
