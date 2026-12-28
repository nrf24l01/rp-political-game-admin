//go:build integration

package game

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// The prepared battle input must carry the real serialized context: the
// country catalog (including the host-registered ATLANTIDA) survives the
// public-context swap, and the merged entity map keeps both the catalog
// title and the old scenario aliases.
func TestPreparedBattleInputKeepsCountriesAndAliases(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) (err error) {
		if err := g.repo.UpsertTitleCode(ctx, tx, "ATLANTIDA", "Атлантида", true); err != nil {
			return fmt.Errorf("UpsertTitleCode: %w", err)
		}
		if err := g.repo.EnsureCountryRow(ctx, tx, "ATLANTIDA", "Атлантида"); err != nil {
			return fmt.Errorf("EnsureCountryRow: %w", err)
		}
		thread, err := g.registerThread(ctx, tx, 20, "GB", "DE")
		if err != nil {
			return fmt.Errorf("registerThread: %w", err)
		}
		if _, err := tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
			values(1,$1,1,1,1,-100,'A','бой за участок R7',now(),1,900)`, thread.Thread); err != nil {
			return fmt.Errorf("battle_input insert: %w", err)
		}
		raw, _ := json.Marshal([]map[string]any{{"Msg": 1, "Rev": 1, "Side": "A"}})
		frozen := uuid.NewString()
		if _, err := tx.Exec(ctx, `insert into frozen values($1,20,$2,$3,'1936-06-02','scenario')`,
			frozen, thread.Round, raw); err != nil {
			return err
		}
		head, _, _, err := g.repo.Revisions(ctx, tx)
		if err != nil {
			return fmt.Errorf("revisions: %w", err)
		}
		// A snapshot must exist for the public context to build.
		facts, merr := json.Marshal(g.Scenario.Initial())
		if merr != nil {
			return fmt.Errorf("marshal snapshot: %w", merr)
		}
		if _, err := tx.Exec(ctx, `insert into snapshot(game_id,seq,game_day,facts,plans,source_map)
			values(1,$1,'1936-06-02',$2,'[]','{}') on conflict (game_id,seq) do nothing`, head, facts); err != nil {
			return fmt.Errorf("snapshot insert: %w", err)
		}
		job, err := g.enqueue(ctx, tx, bus.Battle, "battle-dyn", 1, &pb.Versions{Snapshot: uint64(head)},
			Meta{Msg: 900, Rev: 1, Position: 1, Thread: thread.Thread, Round: 1, Day: "1936-06-02"}, time.Now().Add(time.Hour))
		if err != nil {
			return fmt.Errorf("enqueue: %w", err)
		}
		run, err := g.Jobs.Load(ctx, tx, job.JobId)
		if err != nil {
			return fmt.Errorf("Jobs.Load: %w", err)
		}
		run.Attempt = uuid.NewString()
		run.Status = "active"
		run.Job.InputId = frozen
		raw, err = g.prepare(ctx, tx, run)
		if err != nil {
			return fmt.Errorf("prepare: %w", err)
		}
		var in domain.Input
		if err := json.Unmarshal(raw, &in); err != nil {
			return fmt.Errorf("unmarshal: %w", err)
		}
		// The serialized input carries the country codes, sorted.
		var found bool
		for i, c := range in.Countries {
			if c == "ATLANTIDA" {
				found = true
			}
			if i > 0 && in.Countries[i-1] > c {
				t.Fatalf("country codes not sorted: %v", in.Countries)
			}
		}
		if !found {
			t.Fatalf("prepared battle input lost ATLANTIDA: %v", in.Countries)
		}
		// The dynamic country resolves with its title and aliases.
		if names := in.Entities["ATLANTIDA"]; len(names) == 0 || !contains(names, "Атлантида") {
			t.Fatalf("ATLANTIDA missing from prepared entities: %v", names)
		}
		// Old scenario aliases survive the catalog merge.
		for _, code := range []string{"GB", "DE"} {
			for _, alias := range g.Scenario.Entities[code] {
				if !contains(in.Entities[code], alias) {
					t.Fatalf("scenario alias %q of %s lost in prepared entities: %v", alias, code, in.Entities[code])
				}
			}
		}
		return nil
	}))
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
