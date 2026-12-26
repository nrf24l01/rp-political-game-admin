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
	"google.golang.org/protobuf/proto"
)

func applyExtraction(t *testing.T, g *Game, msg int64, effects []map[string]any) {
	t.Helper()
	ctx := t.Context()
	var wire, metaRaw []byte
	var gen int64
	err := g.DB.QueryRow(ctx, `select wire,meta,generation from job where kind='extract' and (meta->>'Msg')::bigint=$1 and status='pending' order by generation desc limit 1`, msg).Scan(&wire, &metaRaw, &gen)
	testkit.Must(t, err)
	r := &Run{Generation: gen, Job: new(pb.Job)}
	testkit.Must(t, proto.Unmarshal(wire, r.Job))
	testkit.Must(t, json.Unmarshal(metaRaw, &r.Meta))
	pbEffects := make([]*pb.Effect, 0, len(effects))
	for _, e := range effects {
		pbEffects = append(pbEffects, &pb.Effect{Subject: e["subject"].(string), Key: e["key"].(string), Op: e["op"].(string), Value: e["value"].(string), Quote: e["quote"].(string)})
	}
	res := &pb.PublicResult{
		JobId: r.Job.JobId, AttemptId: r.Job.JobId, ResultId: r.Job.JobId,
		Bound: r.Job.Expected, BundleVersion: bus.Bundle,
		Result: &pb.PublicResult_Extraction{Extraction: &pb.Extraction{Effects: pbEffects}},
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.apply(ctx, tx, r, res)
		return err
	}))
}

func baseEffect(value, quote string) []map[string]any {
	return []map[string]any{{"subject": "unit42", "key": "personnel", "op": "set", "value": value, "quote": quote}}
}

func TestT05RebuildOrder(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 1, User: 101, Body: "В unit42 осталось 100 человек.", Origin: "player", Sent: now}); err != nil {
			return err
		}
		return g.appendPost(ctx, tx, Post{ID: 2, User: 102, Body: "unit42 потеряла 10 человек.", Origin: "player", Sent: now.Add(time.Second)})
	}))
	applyExtraction(t, g, 1, baseEffect("100", "В unit42 осталось 100 человек."))
	applyExtraction(t, g, 2, []map[string]any{{"subject": "unit42", "key": "personnel", "op": "add", "value": "-10", "quote": "unit42 потеряла 10 человек."}})
	var value string
	testkit.Must(t, g.DB.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and coalesce(f->>'until','')=''`).Scan(&value))
	if value != "90" {
		t.Fatalf("before edit %q", value)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.appendPost(ctx, tx, Post{ID: 1, User: 101, Body: "В unit42 осталось 80 человек.", Origin: "player", Sent: now, Edited: now.Add(2 * time.Second)})
	}))
	var gen int64
	var jobs int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*),max(generation) from job where kind='extract' and status='pending'`).Scan(&jobs, &gen))
	if jobs != 2 || gen != 2 {
		t.Fatalf("rebuild jobs=%d gen=%d", jobs, gen)
	}
	applyExtraction(t, g, 1, baseEffect("80", "В unit42 осталось 80 человек."))
	applyExtraction(t, g, 2, []map[string]any{{"subject": "unit42", "key": "personnel", "op": "add", "value": "-10", "quote": "unit42 потеряла 10 человек."}})
	var head, ready int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,ready from game`).Scan(&head, &ready))
	testkit.Must(t, g.DB.QueryRow(ctx, `select f->>'value' from jsonb_array_elements((select facts->'facts' from snapshot where game_id=1 order by seq desc limit 1)) f
		where f->>'subject'='unit42' and coalesce(f->>'until','')=''`).Scan(&value))
	if head != 3 || ready != 3 || value != "70" {
		t.Fatalf("head=%d ready=%d value=%q", head, ready, value)
	}
}
