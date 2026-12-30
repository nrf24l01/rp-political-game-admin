//go:build integration

package game

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// capost is one dated chronicle post of the event-action tests.
type capost struct {
	ID   int64
	Body string
}

// chroniclePosts stores dated posts the event-action tests work on.
func chroniclePosts(t *testing.T, g *Game, posts ...capost) {
	t.Helper()
	now := time.Now()
	testkit.Must(t, g.transaction(t.Context(), func(tx pgx.Tx) error {
		for i, p := range posts {
			if err := g.appendPost(t.Context(), tx, Post{ID: p.ID, User: 101, Body: p.Body,
				Origin: "player", Sent: now.Add(time.Duration(i) * time.Second),
				Dated: true, Day: "1936-06-01"}); err != nil {
				return err
			}
		}
		return nil
	}))
}

// acceptExtract runs the whole extract attempt of the newest job with the
// given dedup through the real state machine: begin, then the accepted result.
func acceptExtract(t *testing.T, g *Game, dedup string, effects []map[string]any, unresolved ...string) {
	t.Helper()
	ctx := t.Context()
	var wire, metaRaw []byte
	testkit.Must(t, g.DB.QueryRow(ctx, `select wire,meta from job where kind='extract' and dedup=$1
		order by generation desc limit 1`, dedup).Scan(&wire, &metaRaw))
	j := new(pb.Job)
	testkit.Must(t, bus.Decode(bus.JobSubject[bus.Extract], wire, j))
	attempt := uuid.NewString()
	scope := g.start(ctx, &pb.Begin{JobId: j.JobId, Job: j, AttemptId: attempt,
		StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1})
	if scope.Code != bus.OK {
		t.Fatalf("begin %s: %v", dedup, scope.Code)
	}
	pbe := make([]*pb.Effect, 0, len(effects))
	for _, e := range effects {
		pbe = append(pbe, &pb.Effect{Subject: e["subject"].(string), Key: e["key"].(string),
			Op: e["op"].(string), Value: e["value"].(string), Quote: e["quote"].(string)})
	}
	testkit.Must(t, g.accept(ctx, &pb.PublicResult{JobId: j.JobId, AttemptId: attempt,
		ResultId: uuid.NewString(), Bound: j.Expected, BundleVersion: bus.Bundle,
		Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{Effects: pbe, Unresolved: unresolved}}}))
	var st, code string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status,coalesce(error_code,'') from job where id=$1`, j.JobId).Scan(&st, &code))
	if st != "accepted" {
		var metaRaw []byte
		testkit.Must(t, g.DB.QueryRow(ctx, `select meta from job where id=$1`, j.JobId).Scan(&metaRaw))
		r := &Run{Generation: gameGeneration(t, g), Job: j}
		testkit.Must(t, json.Unmarshal(metaRaw, &r.Meta))
		testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
			// Fine-grained replication to surface the masked error.
			var state projection
			raw, err := g.repo.ProjectionState(ctx, tx, r.Generation, r.Meta.Position-1)
			if err != nil {
				t.Fatalf("state: %v", err)
			}
			testkit.Must(t, json.Unmarshal(raw, &state))
			src, err := g.source(ctx, tx, r.Meta)
			if err != nil {
				t.Fatalf("source: %v", err)
			}
			x := domain.Extraction{Unresolved: append([]string{}, unresolved...)}
			for _, e := range pbe {
				x.Effects = append(x.Effects, domain.Effect{Subject: e.Subject, Key: e.Key, Value: e.Value, Op: e.Op, At: e.At, Quote: e.Quote})
			}
			entities := g.Scenario.Entities
			err = state.World.Apply(src, x, entities, nil)
			t.Logf("world apply: src=%+v x=%+v err=%v", src, x, err)
			t.Fatalf("accept %s: job %s code %q", dedup, st, code)
			return nil
		}))
	}
}

// failExtract runs the whole extract attempt to a terminal provider failure.
func failExtract(t *testing.T, g *Game, dedup string) {
	t.Helper()
	ctx := t.Context()
	var wire []byte
	testkit.Must(t, g.DB.QueryRow(ctx, `select wire from job where kind='extract' and dedup=$1
		order by generation desc limit 1`, dedup).Scan(&wire))
	j := new(pb.Job)
	testkit.Must(t, bus.Decode(bus.JobSubject[bus.Extract], wire, j))
	attempt := uuid.NewString()
	scope := g.start(ctx, &pb.Begin{JobId: j.JobId, Job: j, AttemptId: attempt,
		StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1})
	if scope.Code != bus.OK {
		t.Fatalf("begin %s: %v", dedup, scope.Code)
	}
	if r := g.receipt(ctx, j.JobId, attempt, "invalid", nil); r.Code != bus.Rejected {
		t.Fatalf("invalid must be terminal, got %v", r.Code)
	}
}

func gameGeneration(t *testing.T, g *Game) int64 {
	t.Helper()
	var gen int64
	testkit.Must(t, g.DB.QueryRow(t.Context(), `select generation from game where id=1`).Scan(&gen))
	return gen
}

func unit42Value(t *testing.T, g *Game, seq int64) string {
	t.Helper()
	var value string
	testkit.Must(t, g.DB.QueryRow(t.Context(), `select f->>'value' from jsonb_array_elements(
		(select facts->'facts' from snapshot where game_id=1 and seq=$1)) f
		where f->>'subject'='unit42' and coalesce(f->>'until','')=''`, seq).Scan(&value))
	return value
}

// TestEventActionListVersionProcessing proves the events feed carries the
// action contract: an optimistic version (the game generation), a processing
// flag for the revision currently in the queue, the stored extraction error
// and the msg_id jump filter.
func TestEventActionListVersionProcessing(t *testing.T) {
	g, _ := setup(t)
	chroniclePosts(t, g,
		capost{200, "В unit42 осталось 100 человек."},
		capost{201, "Правительство объявило: в unit42 осталось 100 человек."},
		capost{202, "unit42 потеряла 10 человек за неделю."})
	acceptExtract(t, g, "E200.1", nil)
	failExtract(t, g, "E201.1")

	out, err := g.Events(t.Context(), web.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	rows := out.(map[string]any)["events"].([]web.EventRow)
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows, got %d", len(rows))
	}
	gen := gameGeneration(t, g)
	byMsg := map[int64]web.EventRow{}
	for _, r := range rows {
		byMsg[r.MsgID] = r
		if r.Version != gen {
			t.Fatalf("E%d: version %d != generation %d", r.MsgID, r.Version, gen)
		}
	}
	if r := byMsg[201]; !r.ExtractFailed || r.ExtractError != "invalid" || r.Processing {
		t.Fatalf("E201 meta wrong: failed=%v err=%q processing=%v", r.ExtractFailed, r.ExtractError, r.Processing)
	}
	if r := byMsg[202]; !r.Processing || r.ExtractError != "" {
		t.Fatalf("E202 must be processing without error: %+v", r)
	}
	if r := byMsg[200]; r.Processing || r.ExtractFailed || r.ExtractError != "" {
		t.Fatalf("E200 must be clean: %+v", r)
	}
	// The msg_id filter jumps to one event.
	out, err = g.Events(t.Context(), web.EventFilter{MsgID: 200})
	if err != nil {
		t.Fatal(err)
	}
	if rows = out.(map[string]any)["events"].([]web.EventRow); len(rows) != 1 || rows[0].MsgID != 200 {
		t.Fatalf("msg_id filter returned %d rows", len(rows))
	}
}

// TestEventActionReprocessMidHistory proves the reprocess of an accepted post
// in the middle of the chronicle: only the selected revision is re-extracted,
// the tail replays from cached parses, the previous snapshot stays readable
// until the new one is published, no second revision is created and no
// Telegram notification is armed.
func TestEventActionReprocessMidHistory(t *testing.T) {
	g, _ := setup(t)
	chroniclePosts(t, g,
		capost{200, "В unit42 осталось 100 человек."},
		capost{201, "Правительство объявило: в unit42 осталось 100 человек."},
		capost{202, "unit42 потеряла 10 человек за неделю."})
	acceptExtract(t, g, "E200.1", nil)
	acceptExtract(t, g, "E201.1", baseEffect("100", "в unit42 осталось 100 человек"))
	acceptExtract(t, g, "E202.1", []map[string]any{{"subject": "unit42", "key": "personnel", "op": "add", "value": "-10", "quote": "unit42 потеряла 10 человек"}})
	ctx := t.Context()
	var head, ready int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 3 || ready != 3 || unit42Value(t, g, head) != "90" {
		t.Fatalf("setup wrong: head=%d ready=%d", head, ready)
	}
	gen0 := gameGeneration(t, g)

	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "reprocess", MsgID: 201, Rev: 1, Version: gen0}); err != nil {
		t.Fatal(err)
	}
	gen1 := gameGeneration(t, g)
	if gen1 != gen0+1 {
		t.Fatalf("reprocess did not bump the generation: %d -> %d", gen0, gen1)
	}
	// Exactly one pending extract: the selected revision only.
	var n int
	var metaRaw string
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*), min(meta::text) from job
		where kind='extract' and status='pending' and generation=$1`, gen1).Scan(&n, &metaRaw))
	if n != 1 {
		t.Fatalf("expected 1 queued extract, got %d", n)
	}
	var meta Meta
	testkit.Must(t, json.Unmarshal([]byte(metaRaw), &meta))
	if meta.Msg != 201 || meta.Rev != 1 || meta.Notify {
		t.Fatalf("requeued meta wrong: %+v", meta)
	}
	// The neighbours are terminal at the old generation: no new job is
	// queued for them, the head and the published snapshot are untouched.
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract'
		and dedup in ('E200.1','E202.1') and generation=$1`, gen1).Scan(&n))
	if n != 0 {
		t.Fatalf("neighbours re-queued by the reprocess: %d", n)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 4 || ready != 3 {
		t.Fatalf("reprocess head/ready wrong: %d/%d", head, ready)
	}
	if v := unit42Value(t, g, 3); v != "90" {
		t.Fatalf("previous snapshot changed: %q", v)
	}
	// A repeated click is a stale version, not a second queue entry.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "reprocess", MsgID: 201, Rev: 1, Version: gen0}); err == nil {
		t.Fatal("second click must fail on the stale version")
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract'
		and status='pending' and generation=$1`, gen1).Scan(&n))
	if n != 1 {
		t.Fatalf("second click queued a job: %d", n)
	}

	// The new parse applies and the cached tail folds in the same flow: one
	// snapshot at the same head, no second revision, no reaction armed.
	// The re-run of the same text yields a partial parse this time: no effects,
	// one unresolved quote — the previous accepted result is replaced only
	// after the check, and the cached tail still folds behind it.
	acceptExtract(t, g, "E201.1", nil, "объявило")
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 4 || ready != 4 {
		t.Fatalf("head/ready wrong after accept: %d/%d", head, ready)
	}
	var fx, unres string
	testkit.Must(t, g.DB.QueryRow(ctx, `select effects::text,unresolved::text from effect_set
		where msg_id=201 and rev=1 and generation=$1`, gen1).Scan(&fx, &unres))
	if fx != "[]" || unres != `["объявило"]` {
		t.Fatalf("new parse not applied: %s %s", fx, unres)
	}
	// The cached tail of the reprocessed post folded behind it.
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where msg_id=202 and rev=1 and generation=$1`, gen1).Scan(&n))
	if n != 1 {
		t.Fatalf("cached tail not replayed: %d", n)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where msg_id=201`).Scan(&n))
	if n != 1 {
		t.Fatalf("reprocess created a second revision: %d", n)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where msg_id=201 and rev=1 and generation=$1`, gen1).Scan(&n))
	if n != 1 {
		t.Fatalf("new parse not stored at the new generation: %d", n)
	}
	if fm, ok := g.Messenger.(*fakeMessenger); ok && len(fm.sent) != 0 {
		t.Fatalf("web reprocess sent Telegram output: %+v", fm.sent)
	}
}

// TestEventActionEditDeleteStale proves edit (a new revision with the manual
// country bindings preserved) and delete (a void revision) through the web
// action, plus the stale guards: unknown event, old revision, old version,
// double click, day change rules and the competing-queue refusal.
func TestEventActionEditDeleteStale(t *testing.T) {
	g, _ := setup(t)
	chroniclePosts(t, g,
		capost{200, "В unit42 осталось 100 человек."},
		capost{201, "Правительство объявило: в unit42 осталось 100 человек."})
	acceptExtract(t, g, "E200.1", nil)
	acceptExtract(t, g, "E201.1", baseEffect("100", "в unit42 осталось 100 человек"))
	ctx := t.Context()
	// A manual country binding of the first revision must survive the edit.
	_, err := g.DB.Exec(ctx, `insert into post_country(game_id,msg_id,rev,code,source) values(1,200,1,'GB','host')`)
	testkit.Must(t, err)
	gen0 := gameGeneration(t, g)

	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 200, Rev: 1, Version: gen0, Body: "В unit42 осталось 90 человек."}); err != nil {
		t.Fatal(err)
	}
	gen1 := gameGeneration(t, g)
	if gen1 != gen0+1 {
		t.Fatalf("edit did not bump the generation: %d -> %d", gen0, gen1)
	}
	var body, origin string
	var author int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select body,origin,coalesce(author_id,0) from pub_revision where msg_id=200 and rev=2`).Scan(&body, &origin, &author))
	if body != "В unit42 осталось 90 человек." || origin != "admin" || author != 101 {
		t.Fatalf("new revision wrong: %q %q %d", body, origin, author)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from post_country where msg_id=200 and rev=2 and code='GB' and source='host'`).Scan(&author))
	if author != 1 {
		t.Fatalf("manual country binding lost by the edit")
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and status='pending' and generation=$1`, gen1).Scan(&n))
	if n != 1 {
		t.Fatalf("edit must queue exactly the new revision, got %d", n)
	}
	// No-change edit is refused, not silently duplicated.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 200, Rev: 2, Version: gen1, Body: "В unit42 осталось 90 человек."}); err == nil {
		t.Fatal("no-change edit must fail")
	}
	// Stale version, stale revision, unknown event, empty body, bad day.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 200, Rev: 2, Version: gen0, Body: "x"}); err == nil {
		t.Fatal("stale version must fail")
	}
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 200, Rev: 1, Version: gen1, Body: "x"}); err == nil {
		t.Fatal("stale revision must fail")
	}
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 999, Rev: 1, Version: gen1, Body: "x"}); err == nil {
		t.Fatal("unknown event must fail")
	}
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 200, Rev: 2, Version: gen1, Body: "  "}); err == nil {
		t.Fatal("empty body must fail")
	}
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 200, Rev: 2, Version: gen1, Body: "x", Day: "завтра"}); err == nil {
		t.Fatal("bad day format must fail")
	}
	// A competing queue run blocks the reprocess.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "reprocess", MsgID: 201, Rev: 1, Version: gen1}); err == nil {
		t.Fatal("reprocess must wait for the pending queue")
	}
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "burn", MsgID: 200, Rev: 2, Version: gen1}); err == nil {
		t.Fatal("unknown action must fail")
	}

	// Delete voids the latest revision and removes the event from the feed.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "delete", MsgID: 201, Rev: 1, Version: gameGeneration(t, g)}); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where msg_id=201 and rev=2 and voided`).Scan(&n))
	if n != 1 {
		t.Fatalf("delete did not store a void revision")
	}
	out, err := g.Events(ctx, web.EventFilter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range out.(map[string]any)["events"].([]web.EventRow) {
		if r.MsgID == 201 {
			t.Fatal("deleted event still listed")
		}
	}
	// The double click is refused: the generation moved and the event is gone.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "delete", MsgID: 201, Rev: 1, Version: gen1}); err == nil {
		t.Fatal("double delete must fail")
	}
	if fm, ok := g.Messenger.(*fakeMessenger); ok && len(fm.sent) != 0 {
		t.Fatalf("web actions sent Telegram output: %+v", fm.sent)
	}
}
