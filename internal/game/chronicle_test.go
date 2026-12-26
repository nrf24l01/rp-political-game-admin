//go:build integration

package game

import (
	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"testing"
	"time"
)

func TestRevisions11(t *testing.T) {
	ctx := t.Context()
	p, _ := testkit.Database(t)
	g, err := New(p, nil, Config{Admin: 1, TZ: "UTC", Scenario: "../../data/scenario.json"})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.Init(ctx))
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		post := Post{ID: 101, Body: "На участке R7 граница оставлена полностью, охраны нет.", Sent: time.Now(), Origin: "player"}
		for _, origin := range []string{"player", "import"} {
			post.Origin = origin
			if err := g.appendPost(ctx, tx, post); err != nil {
				return err
			}
		}
		post.Origin = "player"
		post.Body = "Отведены основные силы"
		post.Edited = post.Sent.Add(time.Minute)
		if err := g.appendPost(ctx, tx, post); err != nil {
			return err
		}
		post.Edited = post.Sent.Add(time.Second)
		post.Body = "older"
		return g.appendPost(ctx, tx, post)
	}))
	var n int
	testkit.Must(t, p.QueryRow(ctx, `select count(*) from pub_revision`).Scan(&n))
	if n != 2 {
		t.Fatal(n)
	}
	var s domain.Source
	testkit.Must(t, p.QueryRow(ctx, `select body from pub_revision where rev=2`).Scan(&s.Text))
	if s.Text != "Отведены основные силы" {
		t.Fatal(s)
	}
}
