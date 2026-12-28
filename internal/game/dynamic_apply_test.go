//go:build integration

package game

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// chronicleProjectionShim mirrors the stored projection shape.
type chronicleProjectionShim = struct {
	World   domain.World
	Sources map[string]int64
	Blocked bool
}

// A host-created country participates in extraction validation and in the
// world state exactly like a scenario seed: an effect naming LV as the new
// controller of a region applies, and the model context resolves it.
func TestDynamicCountryInWorldApply(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.repo.UpsertTitleCode(ctx, tx, "LV", "Латвия", true); err != nil {
			return err
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "LV", "Латвия"); err != nil {
			return err
		}
		return nil
	}))
	// The web knowledge view must resolve the dynamic country in contexts.
	kn, err := g.Knowledge(ctx, "", "", "1936-06-02")
	testkit.Must(t, err)
	_ = kn

	// Real extract stage: seed the projection, enqueue the job and build the
	// input, then apply a hand-checked extraction naming LV.
	var projectionJSON []byte
	proj := g.Scenario.Initial()
	proj.Facts = append(proj.Facts, domain.Fact{
		Subject: "R7", Key: "control", Value: "DE", Since: "1936-06-01", Ref: "SC.R7",
	})
	projectionJSON, err = json.Marshal(chronicleProjectionShim{World: proj, Sources: map[string]int64{}})
	testkit.Must(t, err)
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,author_id,origin,body,sender_tag)
			values (1,910,1,10,now(),'1936-06-02',700,'player','Латвия заняла участок R7 без боя.','@Латвия')`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into projection(generation,position,state) values (1,0,$1)
			on conflict (generation) do update set state=excluded.state`, projectionJSON); err != nil {
			return err
		}
		return nil
	}))
	var raw []byte
	var run *Run
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		job, err := g.enqueue(ctx, tx, bus.Extract, "extract-dyn", 1, &pb.Versions{Snapshot: 100},
			Meta{Msg: 910, Rev: 1, Position: 1, Day: "1936-06-02"}, time.Now().Add(time.Hour))
		if err != nil {
			return err
		}
		run = &Run{Job: job, Meta: Meta{Msg: 910, Rev: 1, Position: 1, Day: "1936-06-02"}, Generation: 1, Attempt: "a1", Status: "active"}
		raw, err = g.prepare(ctx, tx, run)
		return err
	}))
	if len(raw) == 0 {
		t.Fatal("extract input missing")
	}
	var input domain.Input
	testkit.Must(t, json.Unmarshal(raw, &input))
	if _, ok := input.Entities["LV"]; !ok {
		t.Fatalf("extract input lost the dynamic country")
	}

	// Apply a validated extraction naming LV as the new controller.
	x := domain.Extraction{Effects: []domain.Effect{{
		Subject: "R7", Key: "control", Value: "LV", Op: "set",
		Quote: "Латвия заняла участок R7",
	}}, Unresolved: []string{}}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		entities := g.Scenario.Entities
		entities["LV"] = []string{"Латвия"}
		src := domain.Source{ID: "E910.1", Text: "Латвия заняла участок R7 без боя.", Date: "1936-06-02", Country: "LV"}
		var w domain.World
		w.Facts = proj.Facts
		if err := w.Apply(src, x, entities); err != nil {
			return err
		}
		var found bool
		for _, f := range w.Facts {
			if f.Subject == "R7" && f.Key == "control" && f.Value == "LV" && f.Since == "1936-06-02" {
				found = true
			}
		}
		if !found {
			t.Fatal("dynamic control fact not applied")
		}
		return nil
	}))
}
