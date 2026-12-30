//go:build integration

package game

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

const agentJobID = "33333333-3333-3333-3333-333333333333"

// insertAgentJob stores one accepted extract job so the journal rows can be
// joined with their job status and, for extract, the message id of the input.
// The input id is the question input key (a random UUID); the event
// reference E<msg>.<rev> lives in the dedup column and may carry negative
// Telegram message ids.
func insertAgentJob(t *testing.T, db *pgxpool.Pool) {
	t.Helper()
	_, err := db.Exec(context.Background(), `insert into job(id,game_id,kind,dedup,input_id,expected,status,bundle_version,expires_at,generation,meta,wire)
		values($1,1,'extract','E-77.3','aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee','{}','accepted','1936.v1',now()+interval '1 day',1,'{}','\x')`, agentJobID)
	if err != nil {
		t.Fatal(err)
	}
}

// The agent-timeline columns: trace and tool linkage are stored, listed and
// returned in the detail view. The job status and the extract message id are
// joined from the job table when the trace resolves to a job. The list never
// carries bodies; the filter accepts trace_id, stage and status.
func TestAgentTraceJournal(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	b, _ := aclServerGame(t)
	g, err := New(db, b, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	insertAgentJob(t, db)

	start := time.Now().Add(-time.Minute)
	fin := start.Add(time.Second)
	cost := 0.01
	trace := agentJobID
	parent := "44444444-4444-4444-4444-444444444444"

	store := func(rec llmlog.Record) {
		testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
			return g.repo.StoreLLMCall(ctx, tx, rec.AttemptID, rec.StartedAt, rec.FinishedAt,
				rec.Model, rec.Stage, rec.Task, rec.Status, rec.HTTPStatus,
				llmlog.Redact(rec.RequestBody), llmlog.Redact(rec.ResponseBody), rec.Error,
				rec.TokensIn, rec.TokensOut, rec.CostUSD, rec.DurationMS,
				rec.RequestParts, rec.ResponseParts,
				rec.TraceID, rec.ToolCallID, rec.ToolName, rec.ParentAttemptID)
		}))
	}
	httpRec := llmlog.Record{
		AttemptID: parent, StartedAt: start, FinishedAt: &fin,
		Model: "m", Stage: "answer", Task: "answer", Status: "ok", HTTPStatus: 200,
		RequestBody: `{"messages":[]}`, ResponseBody: `{"choices":[]}`,
		TokensIn: 10, TokensOut: 5, CostUSD: &cost, DurationMS: 900,
		TraceID: trace,
	}
	toolStart := fin
	toolFin := toolStart.Add(80 * time.Millisecond)
	toolRec := llmlog.Record{
		AttemptID: "55555555-5555-5555-5555-555555555555", StartedAt: toolStart, FinishedAt: &toolFin,
		Model: "m", Stage: "answer", Task: "answer", Status: "ok",
		RequestBody: `{"keys":["k"]}`, ResponseBody: `{"page":1}`, DurationMS: 80,
		TraceID: trace, ToolCallID: "call-9", ToolName: "read_state", ParentAttemptID: parent,
	}
	store(httpRec)
	store(toolRec)

	// The trace filter returns the whole task in order: HTTP attempt first,
	// its tool call second, with the job status and the extract message id.
	out, err := g.LLMCalls(ctx, web.LLMCallFilter{TraceID: trace})
	testkit.Must(t, err)
	rows := out.(map[string]any)["calls"].([]postgres.LLMCallRow)
	if len(rows) != 2 {
		t.Fatalf("rows = %d", len(rows))
	}
	toolRow, httpRow := rows[0], rows[1]
	if toolRow.TraceID != trace || toolRow.ToolName != "read_state" || toolRow.ToolCallID != "call-9" ||
		toolRow.ParentAttemptID != parent || toolRow.JobStatus != "accepted" {
		t.Fatalf("tool row wrong: %+v", toolRow)
	}
	if toolRow.MsgID == nil || *toolRow.MsgID != -77 {
		t.Fatalf("extract msg id not joined: %+v", toolRow.MsgID)
	}
	if httpRow.ToolName != "" || httpRow.ParentAttemptID != "" || httpRow.TraceID != trace ||
		httpRow.JobStatus != "accepted" {
		t.Fatalf("http row wrong: %+v", httpRow)
	}

	// Stage, status and unknown-trace filters behave as documented.
	out, err = g.LLMCalls(ctx, web.LLMCallFilter{TraceID: trace, Stage: "answer", Status: "ok"})
	testkit.Must(t, err)
	if n := len(out.(map[string]any)["calls"].([]postgres.LLMCallRow)); n != 2 {
		t.Fatalf("stage/status filter rows = %d", n)
	}
	out, err = g.LLMCalls(ctx, web.LLMCallFilter{TraceID: trace, Status: "error"})
	testkit.Must(t, err)
	if n := len(out.(map[string]any)["calls"].([]postgres.LLMCallRow)); n != 0 {
		t.Fatalf("status filter rows = %d", n)
	}
	out, err = g.LLMCalls(ctx, web.LLMCallFilter{TraceID: "88888888-8888-8888-8888-888888888888"})
	testkit.Must(t, err)
	if n := len(out.(map[string]any)["calls"].([]postgres.LLMCallRow)); n != 0 {
		t.Fatalf("unknown trace rows = %d", n)
	}

	// The detail view carries the tool linkage and the full bodies.
	full, err := g.LLMCall(ctx, toolRec.AttemptID)
	testkit.Must(t, err)
	toolFull := full.(postgres.LLMCallFull)
	if toolFull.RequestBody != `{"keys":["k"]}` || toolFull.ResponseBody != `{"page":1}` ||
		toolFull.ToolName != "read_state" || toolFull.TraceID != trace || toolFull.JobStatus != "accepted" {
		t.Fatalf("detail wrong: %+v", toolFull)
	}
}
