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
	var seq, delivery int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select wire,meta,last_sequence,last_delivery from job where kind='extract' and dedup=$1
		order by generation desc limit 1`, dedup).Scan(&wire, &metaRaw, &seq, &delivery))
	j := new(pb.Job)
	testkit.Must(t, bus.Decode(bus.JobSubject[bus.Extract], wire, j))
	attempt := uuid.NewString()
	scope := g.start(ctx, &pb.Begin{JobId: j.JobId, Job: j, AttemptId: attempt,
		StreamName: bus.Jobs, StreamSequence: uint64(seq), DeliveryNo: uint64(delivery) + 1})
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
	var seq, delivery int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select wire,last_sequence,last_delivery from job where kind='extract' and dedup=$1
		order by generation desc limit 1`, dedup).Scan(&wire, &seq, &delivery))
	j := new(pb.Job)
	testkit.Must(t, bus.Decode(bus.JobSubject[bus.Extract], wire, j))
	attempt := uuid.NewString()
	scope := g.start(ctx, &pb.Begin{JobId: j.JobId, Job: j, AttemptId: attempt,
		StreamName: bus.Jobs, StreamSequence: uint64(seq), DeliveryNo: uint64(delivery) + 1})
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
	const hintInvalid = "разбор не принят: проверьте текст события и нажмите «Обработать заново»"
	if r := byMsg[201]; !r.ExtractFailed || r.ExtractError != hintInvalid || r.Processing {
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
	// A manual host binding and a stale effect binding of the selected
	// revision: the re-run must keep the host one and clear the effect one.
	_, err := g.DB.Exec(ctx, `insert into post_country(game_id,msg_id,rev,code,source) values(1,201,1,'GB','host'),(1,201,1,'DE','effect')`)
	testkit.Must(t, err)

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
	// The cached tail follows the job as refs and publishes the snapshot.
	if len(meta.Refs) != 1 || meta.Refs[0].Msg != 202 || !meta.Refs[0].Target || meta.Target != 4 {
		t.Fatalf("refs of the cached tail lost: %+v target=%d", meta.Refs, meta.Target)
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

	// The re-run fails on the provider: the previous published snapshot
	// stays readable and the failed attempt is visible in the feed.
	failExtract(t, g, "E201.1")
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 4 || ready != 3 {
		t.Fatalf("head/ready moved by the failed re-run: %d/%d", head, ready)
	}
	if v := unit42Value(t, g, 3); v != "90" {
		t.Fatalf("previous snapshot unreadable after the failure: %q", v)
	}
	out, err := g.Events(ctx, web.EventFilter{MsgID: 201})
	if err != nil {
		t.Fatal(err)
	}
	failed := out.(map[string]any)["events"].([]web.EventRow)
	if len(failed) != 1 || !failed[0].ExtractFailed || failed[0].ExtractError == "" {
		t.Fatalf("failed re-run not reported: %+v", failed)
	}
	// The repeated click requeues the same job in its stored position: the
	// refs of the cached tail survive and no reaction is armed.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "reprocess", MsgID: 201, Rev: 1, Version: gen1}); err != nil {
		t.Fatal(err)
	}
	var jobID string
	testkit.Must(t, g.DB.QueryRow(ctx, `select id::text from job
		where kind='extract' and dedup='E201.1' and generation=$1 and status='pending'`, gen1).Scan(&jobID))
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract'
		and status='pending' and generation=$1`, gen1).Scan(&n))
	if n != 1 {
		t.Fatalf("requeue created extra jobs: %d", n)
	}
	var notify string
	var refsRaw int
	testkit.Must(t, g.DB.QueryRow(ctx, `select meta->>'Notify', jsonb_array_length(meta->'Refs')
		from job where id=$1`, jobID).Scan(&notify, &refsRaw))
	if notify != "false" {
		t.Fatalf("requeued failed job arms a reaction: %v", notify)
	}
	if refsRaw != 1 {
		t.Fatalf("refs lost by the requeue: %d", refsRaw)
	}

	// The requeued parse applies and the cached tail folds in the same flow.
	// The re-run of the same text yields a partial parse this time: no
	// effects, one unresolved quote — the previous accepted result is
	// replaced only after the check, and the cached tail still folds behind.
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
	// The empty re-run clears the stale effect binding but the manual host
	// binding survives the recompute.
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from post_country where msg_id=201 and rev=1 and code='DE'`).Scan(&n))
	if n != 0 {
		t.Fatalf("stale effect binding survived the empty re-run")
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from post_country where msg_id=201 and rev=1 and code='GB' and source='host'`).Scan(&n))
	if n != 1 {
		t.Fatalf("host binding lost by the re-run")
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where msg_id=201`).Scan(&n))
	if n != 1 {
		t.Fatalf("reprocess created a second revision: %d", n)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where msg_id=201 and rev=1 and generation=$1`, gen1).Scan(&n))
	if n != 1 {
		t.Fatalf("new parse not stored at the new generation: %d", n)
	}
	// No chronicle output for the web operations: the only Telegram message
	// allowed is the pre-existing job-failure alert to the admin DM, which
	// the state machine sends for any failed extract, web or Telegram.
	if fm, ok := g.Messenger.(*fakeMessenger); ok {
		for _, m := range fm.sent {
			if m.Text != "Задание не выполнено. Код: invalid." {
				t.Fatalf("web reprocess sent Telegram output: %+v", m)
			}
		}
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

	// The delete waits for the competing queue: the edit's new revision is
	// still unprocessed, deleting in parallel would race the rebuild.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "delete", MsgID: 201, Rev: 1, Version: gen1}); err == nil {
		t.Fatal("delete must wait for the pending queue")
	}
	// The queue finishes: the edited revision applies and the cached
	// neighbour folds behind it.
	acceptExtract(t, g, "E200.2", baseEffect("90", "В unit42 осталось 90 человек."))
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

// TestEventActionAddEventDated proves the manual event form honours the day
// field the client always sends: an explicit date makes the event dated (it
// owns its calendar day), a bad date is refused, an empty one keeps the
// compatibility path on the current game day.
func TestEventActionAddEventDated(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	var day string
	var dated bool
	if _, err := g.AddEvent(ctx, web.AddEventRequest{Text: "Граница на R7 усилена.", Source: "штаб", Day: "1936-06-05"}); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text, dated from pub_revision
		where origin='admin' order by seq desc limit 1`).Scan(&day, &dated))
	if day != "1936-06-05" || !dated {
		t.Fatalf("manual event ignored its day: %q dated=%v", day, dated)
	}
	// A bad date is refused before anything is stored.
	if _, err := g.AddEvent(ctx, web.AddEventRequest{Text: "x", Day: "завтра"}); err == nil {
		t.Fatal("bad day must fail")
	}
	// An empty day keeps the compatibility path: not dated, current game day.
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day))
	if _, err := g.AddEvent(ctx, web.AddEventRequest{Text: "Обычная запись без даты."}); err != nil {
		t.Fatal(err)
	}
	var evDay string
	var datedNew bool
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text, dated from pub_revision
		where origin='admin' order by seq desc limit 1`).Scan(&evDay, &datedNew))
	if datedNew || evDay != day {
		t.Fatalf("empty day must keep the compatibility path: %q dated=%v", evDay, datedNew)
	}
}

// TestEventActionEditDateOnly proves a date-only fix creates a revision (no
// false success), an explicit day change turns a non-dated post into a dated
// one, a no-change day keeps dated=false, and an imported post is editable.
func TestEventActionEditDateOnly(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 210, User: 101, Body: "В unit42 осталось 100 человек.",
			Origin: "player", Sent: now, Dated: true, Day: "1936-06-01"}); err != nil {
			return err
		}
		if err := g.appendPost(ctx, tx, Post{ID: 211, User: 102, Body: "Пополнение прибыло в unit42.",
			Origin: "player", Sent: now.Add(time.Second)}); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{ID: 212, User: 103, Body: "Импортированная запись про unit42.",
			Origin: "import", Sent: now.Add(2 * time.Second)})
	}))
	acceptExtract(t, g, "E210.1", nil)
	acceptExtract(t, g, "E211.1", nil)
	acceptExtract(t, g, "E212.1", nil)
	gen := gameGeneration(t, g)

	// A date-only fix on a dated post: the same body, a new day — a real
	// revision, not a false success.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 210, Rev: 1,
		Version: gen, Body: "В unit42 осталось 100 человек.", Day: "1936-06-03"}); err != nil {
		t.Fatal(err)
	}
	var day string
	var dated bool
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text, dated from pub_revision where msg_id=210 and rev=2`).Scan(&day, &dated))
	if day != "1936-06-03" || !dated {
		t.Fatalf("date-only fix not stored: %q dated=%v", day, dated)
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day))
	if day != "1936-06-03" {
		t.Fatalf("calendar not moved by the date-only fix: %q", day)
	}

	// The queue of the date-only fix finishes: the empty parse applies and
	// the cached neighbours fold behind it.
	acceptExtract(t, g, "E210.2", nil)

	// An explicit day change of a non-dated post makes it dated.
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from pub_revision where msg_id=211 and rev=1`).Scan(&day))
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 211, Rev: 1,
		Version: gameGeneration(t, g), Body: "Пополнение прибыло в unit42.", Day: "1936-06-05"}); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text, dated from pub_revision where msg_id=211 and rev=2`).Scan(&day, &dated))
	if day != "1936-06-05" || !dated {
		t.Fatalf("day change of a non-dated post ignored: %q dated=%v", day, dated)
	}
	acceptExtract(t, g, "E211.2", nil)
	// A no-change day of a non-dated post keeps it non-dated: a fresh post
	// edited with its own day and a new body.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 213, User: 104, Body: "Первичная запись 213.",
			Origin: "player", Sent: now.Add(3 * time.Second)})
	}))
	acceptExtract(t, g, "E213.1", nil)
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from pub_revision where msg_id=213 and rev=1`).Scan(&day))
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 213, Rev: 1,
		Version: gameGeneration(t, g), Body: "Исправленная запись 213.", Day: day}); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text, dated from pub_revision where msg_id=213 and rev=2`).Scan(&day, &dated))
	if dated {
		t.Fatalf("no-change day must not make the post dated")
	}
	acceptExtract(t, g, "E213.2", nil)
	// An imported post is editable: the web correction creates a revision.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 212, Rev: 1,
		Version: gameGeneration(t, g), Body: "Исправленная импортированная запись."}); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where msg_id=212 and rev=2`).Scan(&n))
	if n != 1 {
		t.Fatalf("imported post not editable: %d", n)
	}
	// The silent non-dated edit replays from the cache, not a full rebuild:
	// only the edited revision is queued, the accepted neighbours fold from
	// their stored parses.
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and status='pending'`).Scan(&n))
	if n != 1 {
		t.Fatalf("silent edit must queue only the edited revision, got %d", n)
	}
}
