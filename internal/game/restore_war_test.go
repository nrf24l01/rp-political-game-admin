//go:build integration

package game

import (
	"testing"
	"time"

	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func TestRestoreWarEvent(t *testing.T) {
	g, _, _, ctx := warFixture(t, "1936-06-02")
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	acceptAllExtracts(t, g, "E3.1", "E4.1", "E5.1", "E6.1")
	_, err := g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,sender_tag,explicit_side,sent_at,update_id,author_id)
		select game_id,thread_id,round_no,9,1,source_chat,0,side,'Резерв прибыл',sender_tag,false,sent_at,9,author_id from battle_input where msg_id=6`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `update battle_input set sender_tag='Япония' where msg_id=9`)
	testkit.Must(t, err)
	if err := g.RestoreWarEvent(ctx, 20, 9); err == nil {
		t.Fatal("restored a post for the opponent of the tagged country")
	}
	_, err = g.DB.Exec(ctx, `update battle_input set sender_tag='Китай' where msg_id=9`)
	testkit.Must(t, err)
	testkit.Must(t, g.RestoreWarEvent(ctx, 20, 9))
	if err := g.RestoreWarEvent(ctx, 20, 9); err == nil {
		t.Fatal("duplicate restore accepted")
	}
	var count int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from war_post w join pub_revision p using(msg_id)
		join battle b using(thread_id) join battle_input i using(thread_id,msg_id)
		where w.msg_id=9 and not p.dated and p.country=b.party_b and p.body=i.body and p.author_id=i.author_id`).Scan(&count))
	n, refs := pendingExtracts(t, g, gameGeneration(t, g))
	if count != 1 || n != 1 || refs[0] != "E9.1" {
		t.Fatalf("restored=%d extracts=%v", count, refs)
	}
}
