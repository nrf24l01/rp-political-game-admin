//go:build integration

package game

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

type effectListRow struct {
	Msg, Rev, Generation       int64
	Day, Country, Origin, Body string
	Effects                    []domain.Effect
	Unresolved                 []string
}

// listPage returns the raw page including the optimistic version token.
func listPage(t *testing.T, g *Game, f web.KnowledgeFilter) (rows []effectListRow, version int64) {
	t.Helper()
	out, err := g.KnowledgeEffects(t.Context(), f)
	testkit.Must(t, err)
	data, err := json.Marshal(out)
	testkit.Must(t, err)
	var page struct {
		Effects []effectListRow `json:"effects"`
		Version int64           `json:"version"`
	}
	testkit.Must(t, json.Unmarshal(data, &page))
	return page.Effects, page.Version
}

func latestSet(t *testing.T, g *Game, msg, rev int64) ([]domain.Effect, []string, int64) {
	t.Helper()
	var raw, unresolved []byte
	var gen int64
	testkit.Must(t, g.transaction(t.Context(), func(tx pgx.Tx) error {
		var e error
		raw, unresolved, gen, _, e = g.repo.LatestEffects(t.Context(), tx, msg, rev)
		return e
	}))
	var effects []domain.Effect
	testkit.Must(t, json.Unmarshal(raw, &effects))
	var unres []string
	testkit.Must(t, json.Unmarshal(unresolved, &unres))
	return effects, unres, gen
}

func storeEffects(t *testing.T, g *Game, msg, rev, gen int64, effects, unresolved string) {
	t.Helper()
	testkit.Must(t, g.transaction(t.Context(), func(tx pgx.Tx) error {
		return g.repo.InsertEffectSet(t.Context(), tx, msg, rev, gen, postgres.EffectSet{
			InputHash: "test", Bundle: "test", Effects: []byte(effects), Unresolved: []byte(unresolved),
		})
	}))
}

func readinessEffect(value, quote string) []map[string]any {
	return []map[string]any{{"subject": "unit42", "key": "readiness", "op": "set", "value": value, "quote": quote}}
}

func TestKnowledgeEffectsWebListFixDelete(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 1, User: 101, Body: "Дивизия unit42 отступила, боеготовность низкая.", Origin: "player", Sent: now}); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{ID: 2, User: 900, Body: "Комендатура сообщает о потерях unit42.", Origin: "admin", Sent: now.Add(time.Second)})
	}))
	applyExtraction(t, g, 1, readinessEffect("low", "Дивизия unit42 отступила"))

	rows, version := listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 1 || rows[0].Msg != 1 || rows[0].Generation != 1 || len(rows[0].Effects) != 1 {
		t.Fatalf("wrong extract list: %+v", rows)
	}
	if version <= 0 {
		t.Fatalf("missing optimistic version: %d", version)
	}

	_, unres, gen := latestSet(t, g, 1, 1)
	if len(unres) != 0 || gen != 1 {
		t.Fatalf("wrong initial set: %v %d", unres, gen)
	}

	// A stale version is rejected: another correction may have landed.
	stale := web.KnowledgeChange{MsgID: 1, Rev: 1, Generation: gen, Version: version + 100,
		Subject: "unit42", Key: "readiness", Op: "set", Value: "high", Quote: "Дивизия unit42 отступила"}
	if _, err := g.KnowledgeFix(ctx, stale); err == nil {
		t.Fatal("stale version accepted")
	}

	// Fix the value: transaction, version check, correction, rebuild.
	fix := stale
	fix.Version = version
	if _, err := g.KnowledgeFix(ctx, fix); err != nil {
		t.Fatal(err)
	}
	// The fix itself bumped the game generation: the old version is stale now.
	if _, err := g.KnowledgeFix(ctx, fix); err == nil {
		t.Fatal("the same version accepted twice")
	}
	// The correction is stored; the corrected set lands on the next replay.
	var corrections int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from correction where msg_id=1 and rev=1`).Scan(&corrections))
	if corrections != 1 {
		t.Fatalf("corrections=%d, want 1", corrections)
	}

	// History: the rebuild replays the ORIGINAL model output, but the
	// correction overrides it — the new generation carries the corrected
	// value and the old generation row stays verbatim.
	applyExtraction(t, g, 1, readinessEffect("low", "Дивизия unit42 отступила"))
	// Post 2 holds the last projection position: its apply publishes the
	// snapshot for the whole rebuild.
	applyExtraction(t, g, 2, nil)
	var newGen int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select max(generation) from effect_set where game_id=1 and msg_id=1 and rev=1`).Scan(&newGen))
	if newGen != gen+1 {
		t.Fatalf("history lost: old=%d new=%d", gen, newGen)
	}
	effects, _, _ := latestSet(t, g, 1, 1)
	if effects[0].Value != "high" {
		t.Fatalf("correction did not survive replay: %v", effects[0])
	}
	var old string
	testkit.Must(t, g.DB.QueryRow(ctx, `select e.effects->0->>'value' from effect_set e where game_id=1 and msg_id=1 and rev=1 and generation=$1`, gen).Scan(&old))
	if old != "low" {
		t.Fatalf("history overwritten: %q", old)
	}
	// The projection fact is really corrected.
	var fact string
	testkit.Must(t, g.DB.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and f->>'key'='readiness' and f->>'ref'='E1.1'`).Scan(&fact))
	if fact != "high" {
		t.Fatalf("projection fact %q, want high", fact)
	}

	// Delete the erroneous fact: the effect disappears, the source post and
	// unresolved quotes stay, history grows by one generation.
	_, version = listPage(t, g, web.KnowledgeFilter{})
	del := web.KnowledgeChange{MsgID: 1, Rev: 1, Generation: gen + 1, Version: version,
		Subject: "unit42", Key: "readiness", Op: "set", Value: "high", Quote: "Дивизия unit42 отступила"}
	if _, err := g.KnowledgeDeleteFact(ctx, del); err != nil {
		t.Fatal(err)
	}
	// Replay: the correction removes the effect from the new generation.
	applyExtraction(t, g, 1, readinessEffect("high", "Дивизия unit42 отступила"))
	applyExtraction(t, g, 2, nil)
	if effects, _, _ = latestSet(t, g, 1, 1); len(effects) != 0 {
		t.Fatalf("effect not deleted: %v", effects)
	}
	var gens int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where game_id=1 and msg_id=1 and rev=1`).Scan(&gens))
	if gens != 3 {
		t.Fatalf("history rows=%d, want 3", gens)
	}
	// The deleted fact left the projection too.
	var facts int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and f->>'key'='readiness' and f->>'ref'='E1.1'`).Scan(&facts))
	if facts != 0 {
		t.Fatalf("deleted fact stayed in projection: %d", facts)
	}
	var body string
	testkit.Must(t, g.DB.QueryRow(ctx, `select body from pub_revision where game_id=1 and msg_id=1 and rev=1`).Scan(&body))
	if body != "Дивизия unit42 отступила, боеготовность низкая." {
		t.Fatal("source post was destroyed")
	}

	// Zero effects with unresolved quotes still shows up in the list. The
	// insert must carry the CURRENT game generation: the list only serves
	// the live generation, so the game is bumped first to give the
	// hand-inserted set its own generation row.
	quote := "Комендатура сообщает о потерях unit42."
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, e := g.repo.BumpGeneration(ctx, tx)
		return e
	}))
	var gameGen int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gameGen))
	storeEffects(t, g, 2, 1, gameGen, "[]", `["`+quote+`"]`)
	rows, _ = listPage(t, g, web.KnowledgeFilter{Unresolved: true})
	if len(rows) != 1 || rows[0].Msg != 2 || len(rows[0].Unresolved) != 1 {
		t.Fatalf("unresolved-only row missing: %+v", rows)
	}
	// Text filter matches the source body.
	if rows, _ = listPage(t, g, web.KnowledgeFilter{Query: "потерях"}); len(rows) != 1 {
		t.Fatal("source text filter failed")
	}
	if rows, _ = listPage(t, g, web.KnowledgeFilter{Query: "отсутствует"}); len(rows) != 0 {
		t.Fatal("query filter leaked")
	}
	// The text filter also matches effect values and subjects, not just the
	// source body. The deleted readiness fact is gone from the live
	// generation, so first reinsert it at the new current generation.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, e := g.repo.BumpGeneration(ctx, tx)
		return e
	}))
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gameGen))
	storeEffects(t, g, 1, 1, gameGen, `[{"subject":"unit42","key":"readiness","op":"set","value":"high","quote":"Дивизия unit42 отступила"}]`, `[]`)
	storeEffects(t, g, 2, 1, gameGen, "[]", `["Комендатура сообщает о потерях unit42."]`)
	if rows, _ = listPage(t, g, web.KnowledgeFilter{Query: "high"}); len(rows) != 1 {
		t.Fatal("value search failed")
	}
	if rows, _ = listPage(t, g, web.KnowledgeFilter{Query: "unit42"}); len(rows) != 2 {
		t.Fatal("subject search failed")
	}
}

func TestKnowledgeEffectsGenerationAndRevisionBinding(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: -5, User: 101, Body: "Дивизия unit42 отступила.", Origin: "player", Sent: now})
	}))
	// A web post (negative msg_id) is fixable end to end and appears in the
	// list: negative ids are the normal web-source posts.
	applyExtraction(t, g, -5, readinessEffect("low", "Дивизия unit42 отступила"))
	rows, version := listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 1 || rows[0].Msg != -5 {
		t.Fatalf("web post missing from list: %+v", rows)
	}
	fix := web.KnowledgeChange{MsgID: -5, Rev: 1, Generation: rows[0].Generation, Version: version,
		Subject: "unit42", Key: "readiness", Op: "set", Value: "high", Quote: "Дивизия unit42 отступила"}
	if _, err := g.KnowledgeFix(ctx, fix); err != nil {
		t.Fatal(err)
	}
	// The list is bound to the current generation: right after the fix (new
	// generation, replay pending) the stale extract row is hidden...
	rows, version = listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 0 {
		t.Fatalf("superseded generation listed: %+v", rows)
	}
	// ...and LatestEffects refuses the stale generation instead of serving it.
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		_, _, _, _, e := g.repo.LatestEffects(ctx, tx, -5, 1)
		return e
	}); err == nil {
		t.Fatal("stale generation served by LatestEffects")
	}
	// A correction bumps the generation once more; the replay lands on the
	// new current generation and the corrected value becomes visible again.
	applyExtraction(t, g, -5, readinessEffect("low", "Дивизия unit42 отступила"))
	rows, _ = listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 1 || len(rows[0].Effects) != 1 || rows[0].Effects[0].Value != "high" {
		t.Fatalf("corrected web-post extract not listed: %+v", rows)
	}

	// A newer revision wins: the extract of rev 2 (an edit) replaces rev 1 in
	// the list, and a voided latest revision removes the post entirely.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: -5, User: 101, Body: "Дивизия unit42 отступила. Итог уточнён.", Origin: "player", Sent: now.Add(time.Minute), Edited: now.Add(time.Minute)})
	}))
	applyExtraction(t, g, -5, readinessEffect("low", "Дивизия unit42 отступила"))
	rows, _ = listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 1 || rows[0].Rev != 2 {
		t.Fatalf("latest revision not selected: %+v", rows)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `update pub_revision set voided=true where game_id=1 and msg_id=-5 and rev=2`)
		return e
	}))
	if rows, _ = listPage(t, g, web.KnowledgeFilter{}); len(rows) != 0 {
		t.Fatalf("voided revision still listed: %+v", rows)
	}
}

func TestKnowledgeEffectsCountryFilter(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 7, User: 101, Body: "Отчёт unit42.", Origin: "player", Sent: now, Country: "GB"}); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{ID: 8, User: 900, Body: "Заметка unit42 для Германии.", Origin: "admin", Sent: now.Add(time.Second)})
	}))
	applyExtraction(t, g, 7, readinessEffect("low", "Отчёт unit42"))
	applyExtraction(t, g, 8, readinessEffect("medium", "Заметка unit42"))
	// Post 8 carries no author country but is bound to Germany through the
	// post_country table: the country filter must find it too.
	// The affected-country binding is set through SetPostCountries: the
	// manual insert here just registers a host-scoped binding.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.SetPostCountries(ctx, tx, 8, 1, map[string]string{"DE": "host"})
	}))
	if rows, _ := listPage(t, g, web.KnowledgeFilter{Country: "GB"}); len(rows) != 1 || rows[0].Msg != 7 {
		t.Fatalf("author country filter failed: %+v", rows)
	}
	if rows, _ := listPage(t, g, web.KnowledgeFilter{Country: "DE"}); len(rows) != 1 || rows[0].Msg != 8 {
		t.Fatalf("post_country filter failed: %+v", rows)
	}
}

func TestKnowledgeFixDuplicateIndexSelection(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	quote := "Порт закрыт для судов. unit42 не готова."
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,author_id,origin,body)
			values(1,4,1,4,now(),'1936-06-01',101,'player','Порт закрыт для судов. unit42 не готова.')`)
		return e
	}))
	var gameGen int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gameGen))
	storeEffects(t, g, 4, 1, gameGen,
		`[{"subject":"unit42","key":"readiness","op":"set","value":"low","quote":"`+quote+`"},
		  {"subject":"unit42","key":"readiness","op":"set","value":"critical","quote":"`+quote+`"}]`, `[]`)
	_, version := listPage(t, g, web.KnowledgeFilter{})

	dup := web.KnowledgeChange{MsgID: 4, Rev: 1, Generation: gameGen, Version: version,
		Subject: "unit42", Key: "readiness", Op: "set", Quote: quote, Value: "high"}
	// Two identical candidates: without Index the change is refused, without
	// any write taking place.
	if _, err := g.KnowledgeFix(ctx, dup); err == nil {
		t.Fatal("ambiguous effect accepted without index")
	}
	var corr int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from correction where msg_id=4`).Scan(&corr))
	if corr != 0 {
		t.Fatal("rejected ambiguous fix left a correction")
	}
	// Index out of range and an index pointing at a foreign subject are both
	// refused: no first-match guessing and no blind array access.
	five := 5
	if _, err := g.KnowledgeFix(ctx, withIndex(dup, five)); err == nil {
		t.Fatal("out-of-range index accepted")
	}
	wrong := dup
	wrong.Subject = "unit99"
	zero := 0
	if _, err := g.KnowledgeFix(ctx, withIndex(wrong, zero)); err == nil {
		t.Fatal("index pointing at a foreign effect accepted")
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from correction where msg_id=4`).Scan(&corr))
	if corr != 0 {
		t.Fatal("a rejected indexed fix left a correction")
	}
	// Index 1 pins the second effect exactly.
	one := 1
	if _, err := g.KnowledgeFix(ctx, withIndex(dup, one)); err != nil {
		t.Fatal(err)
	}
	// The fix bumped the generation: replay the revision (the correction
	// overrides the model output) to bring the corrected set to the live
	// generation.
	applyExtraction(t, g, 4, nil)
	var rows []effectListRow
	rows, version = listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 1 || len(rows[0].Effects) != 2 || rows[0].Effects[1].Value != "high" {
		t.Fatalf("indexed fix landed on the wrong effect: %+v", rows)
	}
	dup.Generation = rows[0].Generation
	dup.Version = version
	// Delete by index: the second duplicate disappears, the first stays.
	if _, err := g.KnowledgeDeleteFact(ctx, withIndex(dup, one)); err != nil {
		t.Fatal(err)
	}
	applyExtraction(t, g, 4, nil)
	rows, _ = listPage(t, g, web.KnowledgeFilter{})
	if len(rows) != 1 || len(rows[0].Effects) != 1 || rows[0].Effects[0].Value != "low" {
		t.Fatalf("wrong effects after index delete: %+v", rows)
	}
}

func withIndex(req web.KnowledgeChange, i int) web.KnowledgeChange {
	req.Index = &i
	return req
}

func TestKnowledgeFixBlocksOnConcurrentEdit(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	quote := "Порт закрыт для судов. unit42 не готова."
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,author_id,origin,body)
			values(1,5,1,5,now(),'1936-06-01',101,'player','Порт закрыт для судов. unit42 не готова.')`)
		return e
	}))
	var gameGen int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select generation from game where id=1`).Scan(&gameGen))
	storeEffects(t, g, 5, 1, gameGen,
		`[{"subject":"unit42","key":"readiness","op":"set","value":"low","quote":"`+quote+`"}]`, `[]`)
	_, version := listPage(t, g, web.KnowledgeFilter{})
	req := web.KnowledgeChange{MsgID: 5, Rev: 1, Generation: gameGen, Version: version,
		Subject: "unit42", Key: "readiness", Op: "set", Value: "high", Quote: quote}

	// Another transaction holds the game row lock (like a concurrent fix in
	// flight): KnowledgeFix must wait for it, not interleave. With a short
	// deadline the fix reports the deadline, never a success.
	conn, err := g.DB.Acquire(ctx)
	testkit.Must(t, err)
	defer conn.Release()
	blocker, err := conn.Begin(ctx)
	testkit.Must(t, err)
	_, err = blocker.Exec(ctx, `select id from game where id=1 for update`)
	testkit.Must(t, err)
	fixCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := g.KnowledgeFix(fixCtx, req); err == nil || ctx.Err() != nil {
		t.Fatalf("fix did not block on the game lock: %v", err)
	}
	testkit.Must(t, blocker.Rollback(ctx))
	// After the lock is released the fix goes through normally.
	if _, err := g.KnowledgeFix(ctx, req); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeFixValidation(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	quote := "Порт закрыт для судов. unit42 не готова."
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,author_id,origin,body)
			values(1,3,1,3,now(),'1936-06-01',101,'player','Порт закрыт для судов. unit42 не готова.')`)
		return e
	}))
	storeEffects(t, g, 3, 1, 1,
		`[{"subject":"unit42","key":"personnel","op":"set","value":"100","quote":"`+quote+`"}]`, `[]`)
	_, version := listPage(t, g, web.KnowledgeFilter{})
	// A nonsense value must be rejected by the domain rules before anything
	// is written.
	if _, err := g.KnowledgeFix(ctx, web.KnowledgeChange{MsgID: 3, Rev: 1, Generation: 1, Version: version,
		Subject: "unit42", Key: "personnel", Op: "set", Value: "не число", Quote: quote}); err == nil {
		t.Fatal("invalid value accepted")
	}
	// A new quote must stay an exact substring of the source post.
	if _, err := g.KnowledgeFix(ctx, web.KnowledgeChange{MsgID: 3, Rev: 1, Generation: 1, Version: version,
		Subject: "unit42", Key: "personnel", Op: "set", Value: "100", Quote: quote, NewQuote: "выдуманная цитата"}); err == nil {
		t.Fatal("invented quote accepted")
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from correction`).Scan(&n))
	if n != 0 {
		t.Fatal("rejected correction left a trace")
	}
}
