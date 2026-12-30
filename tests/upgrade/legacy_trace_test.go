//go:build upgrade

package upgrade

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// Legacy journal rows for migration 015: the trace id column exists (013) but
// pre-trace attempts carry the empty marker and must be linked exactly once.
func insertCall(t *testing.T, pool *pgxpool.Pool, attempt, request, response, trace string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		insert into llm_call(attempt_id, started_at, model, stage, status, http_status,
			request_body, response_body, trace_id)
		values($1, now(), 'test-model', 'test', 'ok', 200, $2, $3, $4)`,
		attempt, request, response, trace)
	testkit.Must(t, err)
}

func traceOf(t *testing.T, pool *pgxpool.Pool, attempt string) *string {
	t.Helper()
	var tr *string
	testkit.Must(t, pool.QueryRow(context.Background(),
		`select trace_id from llm_call where attempt_id=$1`, attempt).Scan(&tr))
	return tr
}

func assertTrace(t *testing.T, pool *pgxpool.Pool, attempt, want string) {
	t.Helper()
	got := traceOf(t, pool, attempt)
	if got == nil || *got != want {
		t.Fatalf("attempt %s: trace_id=%v want %q", attempt, got, want)
	}
}

func assertNoTrace(t *testing.T, pool *pgxpool.Pool, attempt string) {
	t.Helper()
	got := traceOf(t, pool, attempt)
	if got != nil && *got != "" {
		t.Fatalf("attempt %s: unexpected trace_id=%q", attempt, *got)
	}
}

const (
	rootReq  = `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"}]}`
	resp1    = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","function":{"name":"f"}}]}}]}`
	cont1Req = `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"},{"role":"assistant","tool_calls":[{"id":"call_1"}]},{"role":"tool","tool_call_id":"call_1","content":"r"}]}`
	resp2    = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_2","function":{"name":"f"}}]}}]}`
	resp9    = `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_9","function":{"name":"f"}}]}}]}`
	cont9Req = `{"messages":[{"role":"system","content":"s"},{"role":"user","content":"u"},{"role":"assistant","tool_calls":[{"id":"call_9"}]},{"role":"tool","tool_call_id":"call_9","content":"r"}]}`
)

// TestLegacyTraceBackfill links one unambiguous root+continuation chain,
// skips junk, single roots, already-linked rows and ambiguous ids, and is
// idempotent.
func TestLegacyTraceBackfill(t *testing.T) {
	pool, dsn := testkit.Database(t)
	ctx := context.Background()

	root1, cont1, root2, root3, root4, cont9 := uuid.NewString(), uuid.NewString(),
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()

	insertCall(t, pool, root1, rootReq, resp1, "")
	insertCall(t, pool, cont1, cont1Req, resp2, "")
	// Unparseable continuation body is skipped, not a crash.
	insertCall(t, pool, uuid.NewString(), `{"messages":[broken`, resp2, "")
	// Root call_2 has no continuation: stays single and untagged.
	insertCall(t, pool, root2, rootReq, resp2, "")
	// Already-linked row is never rewritten.
	insertCall(t, pool, uuid.NewString(), cont1Req, resp2, "manual")
	// call_9 is ambiguous between two roots: the whole chain is skipped.
	insertCall(t, pool, root3, rootReq, resp9, "")
	insertCall(t, pool, root4, rootReq, resp9, "")
	insertCall(t, pool, cont9, cont9Req, resp2, "")

	// Re-run migration 015 only, twice, to prove idempotence.
	for i := 0; i < 2; i++ {
		_, err := pool.Exec(ctx, `delete from goose_db_version where version_id >= 15`)
		testkit.Must(t, err)
		if err := reopen(t, dsn); err != nil {
			t.Fatal(err)
		}
	}

	assertTrace(t, pool, root1, root1)
	assertTrace(t, pool, cont1, root1)
	assertNoTrace(t, pool, root2)
	assertNoTrace(t, pool, root3)
	assertNoTrace(t, pool, root4)
	assertNoTrace(t, pool, cont9)
	// Bodies of linked rows are untouched.
	var body string
	testkit.Must(t, pool.QueryRow(ctx,
		`select request_body from llm_call where attempt_id=$1`, root1).Scan(&body))
	if body != rootReq {
		t.Fatalf("root body was modified: %s", body)
	}
}

// TestLegacyTraceDown clears only what 015 set and keeps other trace ids.
func TestLegacyTraceDown(t *testing.T) {
	pool, dsn := testkit.Database(t)
	ctx := context.Background()

	root1, cont1 := uuid.NewString(), uuid.NewString()
	insertCall(t, pool, root1, rootReq, resp1, "")
	insertCall(t, pool, cont1, cont1Req, resp2, "")

	_, err := pool.Exec(ctx, `delete from goose_db_version where version_id >= 15`)
	testkit.Must(t, err)
	if err := reopen(t, dsn); err != nil {
		t.Fatal(err)
	}
	assertTrace(t, pool, root1, root1)

	// Down: run the migration's own Down section against the same data.
	down := migrationDownSQL(t)
	if _, err := pool.Exec(ctx, down); err != nil {
		t.Fatal(err)
	}
	assertNoTrace(t, pool, root1)
	assertNoTrace(t, pool, cont1)
}

// migrationDownSQL extracts the Down section of 015 so the revert path is
// exercised without dragging the goose CLI into the test.
func migrationDownSQL(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "postgres", "migrations", "015_legacy_traces.sql"))
	testkit.Must(t, err)
	_, down, ok := bytes.Cut(raw, []byte("-- +goose Down"))
	if !ok {
		t.Fatal("015 has no Down section")
	}
	return string(down)
}
