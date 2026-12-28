//go:build integration

package game

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
	"google.golang.org/protobuf/proto"
)

// applyUnresolved pushes an unresolved-only extraction through the ordinary
// apply path: the model answered, but no fact could be extracted.
func applyUnresolved(t *testing.T, g *Game, msg int64, quotes ...string) {
	t.Helper()
	ctx := t.Context()
	var wire, metaRaw []byte
	var gen int64
	err := g.DB.QueryRow(ctx, `select wire,meta,generation from job where kind='extract' and (meta->>'Msg')::bigint=$1 and status='pending' order by generation desc limit 1`, msg).
		Scan(&wire, &metaRaw, &gen)
	testkit.Must(t, err)
	r := &Run{Generation: gen, Job: new(pb.Job)}
	testkit.Must(t, proto.Unmarshal(wire, r.Job))
	testkit.Must(t, json.Unmarshal(metaRaw, &r.Meta))
	res := &pb.PublicResult{
		JobId: r.Job.JobId, AttemptId: r.Job.JobId, ResultId: r.Job.JobId,
		Bound: r.Job.Expected, BundleVersion: bus.Bundle,
		Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{Unresolved: quotes}},
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.apply(ctx, tx, r, res)
		return err
	}))
}

// applyPendingJobToDrive runs one pending extract job of a message with the
// given effects, exactly like the engine would deliver the result.
func applyPendingJobToDrive(t *testing.T, g *Game, msg int64, effects []map[string]any) {
	t.Helper()
	applyExtraction(t, g, msg, effects)
}

// TestKnowledgeReextract proves the explicit host re-extraction: only the
// completely unsolved posts of the named country are re-queued, every other
// post is replayed from its stored extraction without a new model call, the
// sources and the whole effect_set history stay untouched, no correction and
// no reaction is produced, and the guards (version, head==ready, empty
// selection) hold.
func TestKnowledgeReextract(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 11, User: 101, Body: "В unit42 осталось 100 человек.", Origin: "player", Sent: now, Country: "GB"}); err != nil {
			return err
		}
		if err := g.appendPost(ctx, tx, Post{ID: 12, User: 102, Body: "unit42 потеряла 10 человек.", Origin: "player", Sent: now.Add(time.Second)}); err != nil {
			return err
		}
		// The unsolved GB post is the last of the chronicle: a valid tail.
		return g.appendPost(ctx, tx, Post{ID: 13, User: 103, Body: "Порт закрыт для судов, unit42 не готова, причина неясна.", Origin: "player", Sent: now.Add(2 * time.Second), Country: "GB"})
	}))
	applyExtraction(t, g, 11, baseEffect("100", "В unit42 осталось 100 человек."))
	applyExtraction(t, g, 12, []map[string]any{{"subject": "unit42", "key": "personnel", "op": "add", "value": "-10", "quote": "unit42 потеряла 10 человек."}})
	// Post 13: the model could extract nothing — the target of the reextract.
	applyUnresolved(t, g, 13, "причина неясна")

	var gen0 int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gen0))
	oldSet := func(msg int64) string {
		t.Helper()
		var raw string
		testkit.Must(t, g.DB.QueryRow(ctx, `select effects::text from effect_set where game_id=1 and msg_id=$1 and generation=$2`, msg, gen0).Scan(&raw))
		return raw
	}
	old12 := oldSet(12)

	// Guards: a stale version, an empty country and a country without
	// unsolved extracts are all refused without any write.
	if _, err := g.KnowledgeReextract(ctx, web.KnowledgeReextractRequest{Version: gen0 + 5, Country: "GB"}); err == nil {
		t.Fatal("stale version accepted")
	}
	if _, err := g.KnowledgeReextract(ctx, web.KnowledgeReextractRequest{Version: gen0}); err == nil {
		t.Fatal("empty country accepted")
	}
	if _, err := g.KnowledgeReextract(ctx, web.KnowledgeReextractRequest{Version: gen0, Country: "FR"}); err == nil {
		t.Fatal("country without unsolved extracts accepted")
	}
	var gen int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gen))
	if gen != gen0 {
		t.Fatal("a rejected call bumped the generation")
	}

	// The real run: exactly one job is queued for GB.
	out, err := g.KnowledgeReextract(ctx, web.KnowledgeReextractRequest{Version: gen0, Country: "GB"})
	if err != nil {
		t.Fatal(err)
	}
	queued := out.(map[string]any)["queued"].(int)
	if queued != 1 {
		t.Fatalf("queued=%d, want 1", queued)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gen))
	if gen != gen0+1 {
		t.Fatalf("generation=%d, want %d", gen, gen0+1)
	}

	// The head moved one step (like a correction), the ready gate is closed
	// until the queued job publishes the new snapshot; no correction appeared.
	var head, ready, corrections int
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready,(select count(*) from correction) from game where id=1`).
		Scan(&head, &ready, &corrections))
	if corrections != 0 {
		t.Fatalf("corrections=%d, want 0", corrections)
	}
	if head == ready {
		t.Fatalf("ready gate must be closed during the re-extraction: %d/%d", ready, head)
	}
	// The old effect_set rows are untouched; the replayed posts carry identical
	// copies in the new generation, the re-queued post has none yet.
	if now12 := oldSet(12); now12 != old12 {
		t.Fatalf("old generation row rewritten: %s", now12)
	}
	var same int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set e
		where e.generation=$1 and exists (select 1 from effect_set o where o.game_id=1 and o.msg_id=e.msg_id and o.rev=e.rev
			and o.generation=$2 and o.effects=e.effects and o.unresolved=e.unresolved)`, gen, gen0).Scan(&same))
	if same != 2 {
		t.Fatalf("replayed sets=%d, want 2 (posts 11 and 12)", same)
	}
	var newSets int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where game_id=1 and msg_id=13 and generation=$1`, gen).Scan(&newSets))
	if newSets != 0 {
		t.Fatalf("re-extracted post already has a set: %d", newSets)
	}

	// Exactly one pending extract job, in the position of post 13, without a
	// notification flag: no reaction may ever be sent.
	var metaRaw string
	var genJob int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select meta::text,generation from job where kind='extract' and status='pending' and dedup='E13.1'`).Scan(&metaRaw, &genJob))
	if genJob != gen {
		t.Fatalf("job generation=%d, want %d", genJob, gen)
	}
	var meta struct {
		Position int64 `json:"Position"`
		Target   int64 `json:"Target"`
		Notify   bool  `json:"Notify"`
	}
	testkit.Must(t, json.Unmarshal([]byte(metaRaw), &meta))
	if meta.Position != 3 || meta.Notify {
		t.Fatalf("job meta wrong: %s", metaRaw)
	}
	if meta.Target != int64(head) {
		t.Fatalf("last queued job must publish the snapshot: Target=%d head=%d", meta.Target, head)
	}
	var pending int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and status='pending'`).Scan(&pending))
	if pending != 1 {
		t.Fatalf("pending jobs=%d, want 1", pending)
	}

	// The new extraction of post 13 lands on the new generation and publishes
	// the snapshot for the whole rebuilt generation.
	applyPendingJobToDrive(t, g, 13, []map[string]any{{"subject": "unit42", "key": "readiness", "op": "set", "value": "low", "quote": "unit42 не готова"}})
	var sets12 int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where game_id=1 and msg_id=13 and generation=$1`, gen).Scan(&sets12))
	if sets12 != 1 {
		t.Fatalf("re-extract set missing: %d", sets12)
	}
	var fact string
	testkit.Must(t, g.DB.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and f->>'key'='readiness' and f->>'ref'='E13.1'`).Scan(&fact))
	if fact != "low" {
		t.Fatalf("snapshot fact %q, want low", fact)
	}
	// A second run right after the successful re-extraction finds nothing:
	// post 13 has effects now and the version has moved.
	if _, err := g.KnowledgeReextract(ctx, web.KnowledgeReextractRequest{Version: gen0, Country: "GB"}); err == nil {
		t.Fatal("stale second run accepted")
	}

	// A new unsolved GB post NOT at the end of the chronicle is refused:
	// the replay after a queued post is impossible without data loss.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 14, User: 104, Body: "unit42 покинула порт, детали неизвестны.", Origin: "player", Sent: now.Add(3 * time.Second), Country: "GB"}); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{ID: 15, User: 105, Body: "В unit42 осталось 90 человек.", Origin: "player", Sent: now.Add(4 * time.Second), Country: "GB"})
	}))
	applyUnresolved(t, g, 14, "детали неизвестны")
	applyExtraction(t, g, 15, baseEffect("90", "В unit42 осталось 90 человек."))
	var version int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&version))
	if _, err := g.KnowledgeReextract(ctx, web.KnowledgeReextractRequest{Version: version, Country: "GB"}); err == nil {
		t.Fatal("a mid-chronicle unsolved post must be refused")
	}
	var bumped int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&bumped))
	if bumped != version {
		t.Fatal("a refused tail check bumped the generation")
	}
	var pendingAfter int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and generation>$1`, version).Scan(&pendingAfter))
	if pendingAfter != 0 {
		t.Fatalf("a refused call queued jobs: %d", pendingAfter)
	}
}
