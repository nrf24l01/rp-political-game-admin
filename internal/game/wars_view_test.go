//go:build integration

package game

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5"
	"strings"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// TestWarsViewListAndDetail proves the read-only wars screen: the list shows
// the bound conflict with its parties, round and the state of the last
// calculation; the detail lists the round inputs, the pinned frozen inputs
// and the parsed answer of the latest ok attempt; after the finish the final
// result event shows up as the war result.
func TestWarsViewListAndDetail(t *testing.T) {
	g, fm, _, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// Заявка ведущего со стороной A.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 11, Chat: -100, Thread: 20, User: 900, Text: "[A] Резерв введён: 150 человек.", Sent: time.Now()}}))

	// List: the bound conflict with the resolved sides.
	out, err := g.Wars(ctx)
	testkit.Must(t, err)
	wars := out.(map[string]any)["wars"].([]web.WarRow)
	if len(wars) != 1 {
		t.Fatalf("expected one war, got %d", len(wars))
	}
	w := wars[0]
	if w.Thread != 20 || w.Status != "open" || w.Title != "Японо-китайский конфликт" {
		t.Fatalf("war row wrong: %+v", w)
	}
	if w.PartyA == "" || w.PartyB == "" {
		t.Fatalf("parties not resolved from the topic title: %+v", w)
	}
	if w.CalcStatus != "" || w.Result != "" {
		t.Fatalf("no calc and no result expected yet: %+v", w)
	}

	// Detail: the round inputs — both buffered заявки replayed by the bind
	// and the host's live one; nothing frozen yet.
	detail, err := g.War(ctx, 20)
	testkit.Must(t, err)
	d := detail.(*web.WarDetail)
	if len(d.Inputs) != 3 || d.Inputs[0].Msg != 5 || d.Inputs[0].Side != "A" ||
		d.Inputs[1].Msg != 6 || d.Inputs[1].Side != "B" ||
		d.Inputs[2].Msg != 11 || d.Inputs[2].Side != "A" || len(d.Frozen) != 0 {
		t.Fatalf("detail inputs wrong: %+v / frozen %+v", d.Inputs, d.Frozen)
	}
	if d.Calc != nil || d.CalcStatus != "" {
		t.Fatalf("unexpected calculation: %+v", d)
	}

	// The host resolves the round: a frozen snapshot with pinned inputs.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.runAction(ctx, tx, client.Update{CallbackID: "c1",
			Callback: fmt.Sprintf("battle:%d:resolve", w.No),
			Message:  client.Message{ID: 0, Chat: -100, User: 900}}, fmt.Sprintf("battle:%d:resolve", w.No))
		return err
	}))
	detail, err = g.War(ctx, 20)
	testkit.Must(t, err)
	d = detail.(*web.WarDetail)
	if d.CalcDay != "1936-06-02" || len(d.Frozen) != 3 {
		t.Fatalf("frozen snapshot wrong: day=%q frozen=%+v", d.CalcDay, d.Frozen)
	}
	// The calculation job is in flight: the list must report running.
	out, err = g.Wars(ctx)
	testkit.Must(t, err)
	wars = out.(map[string]any)["wars"].([]web.WarRow)
	if wars[0].CalcStatus != "running" {
		t.Fatalf("calc status must be running, got %q", wars[0].CalcStatus)
	}

	// The engine answers: the accepted battle draft is journaled as the ok
	// battle attempt of this job's trace, exactly like the real transport.
	var jobID string
	testkit.Must(t, db.QueryRow(ctx, `select id::text from job where kind='battle'
		order by created_at desc limit 1`).Scan(&jobID))
	battleJSON := `{"outcome":"A","summary":"Прорыв обороны","sides":[],"damage":[],"changes":[],"caveats":[]}`
	now := time.Now()
	// The accepted battle job ends terminal, like the real state machine.
	if _, err := db.Exec(ctx, `update job set status='done' where id=$1::uuid and kind='battle'`, jobID); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreLLMCall(ctx, tx, "22222222-2222-2222-2222-222222222222", now, &now, "m", "battle", "battle",
			"ok", 200, `{}`, battleJSON, "", 10, 5, nil, 100, 0, 0, jobID, "", "", "")
	}))
	detail, err = g.War(ctx, 20)
	testkit.Must(t, err)
	d = detail.(*web.WarDetail)
	if d.CalcStatus != "ready" || d.Calc == nil || d.Calc["outcome"] != "A" {
		t.Fatalf("parsed calc wrong: status=%q calc=%v", d.CalcStatus, d.Calc)
	}

	// Finishing the war publishes one final result for both parties.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.finishWar(ctx, tx, 900, 20, "Стороны согласовали мир.")
	}))
	out, err = g.Wars(ctx)
	testkit.Must(t, err)
	wars = out.(map[string]any)["wars"].([]web.WarRow)
	if wars[0].Status != "closed" || wars[0].Result == "" {
		t.Fatalf("closed war must carry the result: %+v", wars[0])
	}
	// The wars view itself never sends anything: the only Telegram traffic
	// came from the bind wizard.
	if len(fm.sent) == 0 {
		t.Fatal("fixture broken: the bind wizard must answer")
	}
}

// TestWarsWebCalculate proves the web calculate path: one call starts the
// same calculation the Telegram action runs, a second call refuses the
// duplicate, the undated events pass to the screen without a substituted
// day, and a finished job without a surviving trace still reports done —
// with the provider envelope unwrapped to choices[].message.content.
func TestWarsWebCalculate(t *testing.T) {
	g, fm, _, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// Заявка ведущего без игровой подписи: без даты — расчёт и экран
	// никогда не подставляют текущий день.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 11, Chat: -100, Thread: 20, User: 900, Text: "[A] Резерв введён: 150 человек.", Sent: time.Now()}}))
	// Легаси-вводная без pub_revision остаётся в составе войны.
	testkit.Must(t, ignoreTag(db.Exec(ctx, `insert into battle_input (game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,explicit_side,sent_at,update_id,author_id)
		values (1,20,1,777,1,-100,1,'B','Легаси вводная стороны B: 100 человек.',true,now(),0,702)`)))

	detail, err := g.War(ctx, 20)
	testkit.Must(t, err)
	d := detail.(*web.WarDetail)
	legacy := false
	for _, i := range d.Inputs {
		if i.Msg == 777 {
			legacy = i.Day == "" // no pub_revision: no substituted day
		}
	}
	if !legacy {
		t.Fatalf("war events must keep the legacy row undated: %+v", d.Inputs)
	}

	// The web calculate starts the job.
	out, err := g.WarCalculate(ctx, 20)
	testkit.Must(t, err)
	if m := out.(map[string]any); m["status"] != "running" {
		t.Fatalf("calculate result wrong: %v", out)
	}
	// A duplicate refuses while the job is in flight.
	if _, err := g.WarCalculate(ctx, 20); err == nil || err.Error() != "расчёт уже идёт: дождитесь завершения" {
		t.Fatalf("duplicate not refused: %v", err)
	}
	// The initiator is the web host (the fixture admin).
	var initiator int64
	testkit.Must(t, db.QueryRow(ctx, `select initiator from battle where thread_id=20 and round_no=1`).Scan(&initiator))
	if initiator != 900 {
		t.Fatalf("initiator wrong: %d", initiator)
	}

	// The job finishes without any llm_call trace: the status is done, the
	// answer empty.
	var jobID string
	testkit.Must(t, db.QueryRow(ctx, `select id::text from job where kind='battle' order by created_at desc limit 1`).Scan(&jobID))
	testkit.Must(t, ignoreTag(db.Exec(ctx, `update job set status='done' where id=$1::uuid`, jobID)))
	detail, err = g.War(ctx, 20)
	testkit.Must(t, err)
	d = detail.(*web.WarDetail)
	if d.CalcStatus != "done" || d.Calc != nil {
		t.Fatalf("done without trace wrong: status=%q calc=%v", d.CalcStatus, d.Calc)
	}

	// The provider answer travels as the raw envelope: the content is
	// unwrapped for the screen.
	battleJSON := `{"choices":[{"message":{"content":"{\"outcome\":\"A\",\"summary\":\"Прорыв\",\"sides\":[],\"damage\":[],\"changes\":[],\"caveats\":[]}"}}]}`
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.StoreLLMCall(ctx, tx, "33333333-3333-3333-3333-333333333333", now, &now, "m", "battle", "battle",
			"ok", 200, `{}`, battleJSON, "", 10, 5, nil, 100, 0, 0, jobID, "", "", "")
	}))
	detail, err = g.War(ctx, 20)
	testkit.Must(t, err)
	d = detail.(*web.WarDetail)
	if d.CalcStatus != "ready" || d.Calc == nil || d.Calc["outcome"] != "A" || strings.Contains(d.RawCalc, "choices") {
		t.Fatalf("envelope not unwrapped: status=%q raw=%.200s", d.CalcStatus, d.RawCalc)
	}
	// The calculation carries no date of its own: the events keep their
	// own (or empty) days — the legacy row never gained one.
	for _, i := range d.Inputs {
		if i.Msg == 777 && i.Day != "" {
			t.Fatalf("undated legacy event gained a day: %+v", i)
		}
	}
	_ = fm
}

// ignoreTag drops the command tag of an Exec for testkit.Must.
func ignoreTag(_ pgconn.CommandTag, err error) error { return err }
