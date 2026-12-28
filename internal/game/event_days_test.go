//go:build integration

package game

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// The chronicle section of the event-date design: dates come from the posts,
// the calendar follows the maximum accepted dated day, late insertions and
// edits keep their own day, and the model is never asked again for accepted
// revisions — cached extractions are replayed instead.

func datedPost(id int64, body, day string, sent time.Time) Post {
	return Post{ID: id, User: 100 + id, Body: body, Origin: "player", Sent: sent, Day: day, Dated: true}
}

func gameDay(t *testing.T, g *Game) string {
	t.Helper()
	var day string
	testkit.Must(t, g.DB.QueryRow(t.Context(), `select game_day::text from game where id=1`).Scan(&day))
	return day
}

func TestT06DatedFirstPostReplacesManualDay(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		// Legacy undated path: the manual calendar is untouched.
		if err := g.appendPost(ctx, tx, Post{ID: 1, User: 101, Body: "В unit42 осталось 100 человек.", Origin: "player", Sent: now}); err != nil {
			return err
		}
		if gameDay(t, g) != "1936-06-02" {
			t.Fatalf("manual day changed early: %s", gameDay(t, g))
		}
		// The first accepted dated post replaces the manual date once.
		return g.appendPost(ctx, tx, datedPost(2, "unit42 потеряла 10 человек.", "1936-01-12", now.Add(time.Second)))
	}))
	if day := gameDay(t, g); day != "1936-01-12" {
		t.Fatalf("first dated post must set the day: %s", day)
	}
	var n int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from pub_revision where dated`).Scan(&n))
	if n != 1 {
		t.Fatalf("dated revisions=%d", n)
	}
}

func TestT06LateDatedPostKeepsOwnDay(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, datedPost(1, "В unit42 осталось 100 человек.", "1936-01-13", now)); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, datedPost(2, "unit42 потеряла 10 человек.", "1936-01-15", now.Add(time.Second)))
	}))
	applyExtraction(t, g, 1, baseEffect("100", "В unit42 осталось 100 человек."))
	applyExtraction(t, g, 2, []map[string]any{{"subject": "unit42", "key": "personnel", "op": "add", "value": "-10", "quote": "unit42 потеряла 10 человек."}})
	if day := gameDay(t, g); day != "1936-01-15" {
		t.Fatalf("day=%s", day)
	}
	var head, ready int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 2 || ready != 2 {
		t.Fatalf("head=%d ready=%d", head, ready)
	}
	// Late insertion behind the head: the post keeps the 12th, the current
	// day stays the 15th, and no model call is scheduled for old revisions.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, datedPost(3, "12 января в unit42 осталось 50 человек.", "1936-01-12", now.Add(2*time.Second)))
	}))
	if day := gameDay(t, g); day != "1936-01-15" {
		t.Fatalf("late post must not move the day: %s", day)
	}
	var revDay string
	testkit.Must(t, g.DB.QueryRow(ctx, `select game_day::text from pub_revision where msg_id=3`).Scan(&revDay))
	if revDay != "1936-01-12" {
		t.Fatalf("late post day=%s", revDay)
	}
	var jobs int
	var gen int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*),coalesce(max(generation),0) from job where kind='extract' and status='pending'`).Scan(&jobs, &gen))
	if jobs != 1 || gen != 2 {
		t.Fatalf("pending=%d gen=%d: old revisions must not be re-queued", jobs, gen)
	}
	var superseded int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and status='superseded' and generation=1`).Scan(&superseded))
	if superseded < 2 {
		t.Fatalf("old jobs must be superseded, got %d", superseded)
	}
	// The new post opens the chronicle order; the cached tail follows as refs.
	applyExtraction(t, g, 3, baseEffect("50", "12 января в unit42 осталось 50 человек."))
	var sets int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from effect_set where generation=2`).Scan(&sets))
	if sets != 3 {
		t.Fatalf("cached tail must be replayed, effect_set=%d", sets)
	}
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 3 || ready != 3 {
		t.Fatalf("after apply head=%d ready=%d", head, ready)
	}
	// The replay preserves the accepted effects: the loss add of the 15th is
	// the last personnel statement, so the interval opens at 90 on the 15th.
	var value string
	testkit.Must(t, g.DB.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and f->>'since'='1936-01-15'`).Scan(&value))
	if value != "90" {
		t.Fatalf("replayed effects lost: value=%q", value)
	}
}

func TestT06DatedEditShiftsDay(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, datedPost(1, "В unit42 осталось 100 человек.", "1936-01-13", now)); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, datedPost(2, "unit42 потеряла 10 человек.", "1936-01-15", now.Add(time.Second)))
	}))
	applyExtraction(t, g, 1, baseEffect("100", "В unit42 осталось 100 человек."))
	applyExtraction(t, g, 2, []map[string]any{{"subject": "unit42", "key": "personnel", "op": "add", "value": "-10", "quote": "unit42 потеряла 10 человек."}})
	// Edit of a dated post with a date shift: allowed, the revision moves to
	// the recognised day and only the edited revision is queued.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		p := datedPost(2, "12 января в unit42 осталось 70 человек.", "1936-01-12", now.Add(time.Second))
		p.Edited = now.Add(time.Minute)
		return g.appendPost(ctx, tx, p)
	}))
	var rev int
	var revDay string
	testkit.Must(t, g.DB.QueryRow(ctx, `select rev,game_day::text from pub_revision where msg_id=2 order by rev desc limit 1`).Scan(&rev, &revDay))
	if rev != 2 || revDay != "1936-01-12" {
		t.Fatalf("rev=%d day=%s", rev, revDay)
	}
	if day := gameDay(t, g); day != "1936-01-13" {
		t.Fatalf("calendar must follow the maximum accepted day: %s", day)
	}
	var jobs int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and status='pending'`).Scan(&jobs))
	if jobs != 1 {
		t.Fatalf("pending=%d: the old revision must keep its stored extraction", jobs)
	}
	applyExtraction(t, g, 2, []map[string]any{{"subject": "unit42", "key": "personnel", "op": "set", "value": "70", "quote": "12 января в unit42 осталось 70 человек."}})
	var head, ready int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 3 || ready != 3 {
		t.Fatalf("after apply head=%d ready=%d", head, ready)
	}
	// The edited revision lands on the 12th; the cached set of msg1 (13th) is
	// replayed after it and stays the latest accepted value.
	var value string
	testkit.Must(t, g.DB.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and coalesce(f->>'until','')=''`).Scan(&value))
	if value != "100" {
		t.Fatalf("replay must restore the later accepted value: %q", value)
	}
}

func TestT06VoidDatedPostReturnsCalendar(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		// A post of the 15th and a late post of the 12th.
		if err := g.appendPost(ctx, tx, datedPost(1, "В unit42 осталось 100 человек.", "1936-01-15", now)); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, datedPost(2, "12 января в unit42 осталось 50 человек.", "1936-01-12", now.Add(time.Second)))
	}))
	// Chronicle order: the 12th post is position 1, the 15th is position 2 —
	// results must be applied in that order, a later position needs the
	// projection of the previous one.
	applyExtraction(t, g, 2, baseEffect("50", "12 января в unit42 осталось 50 человек."))
	applyExtraction(t, g, 1, baseEffect("100", "В unit42 осталось 100 человек."))
	if day := gameDay(t, g); day != "1936-01-15" {
		t.Fatalf("day=%s", day)
	} // Voiding the 15th post: the calendar returns to the maximum remaining
	// accepted day, and a voided post does not resurrect its own older
	// revisions through distinct-on. The replay uses the cached extraction
	// of the surviving 12th post — the model is not asked again.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 1, User: 101, Origin: "admin", Void: true})
	}))
	if day := gameDay(t, g); day != "1936-01-12" {
		t.Fatalf("after void day=%s, want 1936-01-12", day)
	}
	var jobs int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='extract' and status='pending'`).Scan(&jobs))
	if jobs != 0 {
		t.Fatalf("pending=%d: void of a dated post must not re-ask the model", jobs)
	}
	var head, ready int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	if head != 3 || ready != 3 {
		t.Fatalf("after void head=%d ready=%d", head, ready)
	}
	var active int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from (
			select distinct on(msg_id) voided from pub_revision order by msg_id, rev desc) a where not voided`).Scan(&active))
	if active != 1 {
		t.Fatalf("active=%d", active)
	}
}
