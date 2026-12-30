//go:build integration

package game

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// snapshotSides снимает текущие вводные раунда через настоящий снимок
// расчёта: (msg, side, день, текст) последней ревизии каждого сообщения.
func snapshotSides(t *testing.T, g *Game, day string) map[int64]postgres.BattleSnapshotPart {
	t.Helper()
	var out map[int64]postgres.BattleSnapshotPart
	testkit.Must(t, g.transaction(t.Context(), func(tx pgx.Tx) error {
		parts, err := g.repo.BattleInputSnapshot(t.Context(), tx, 20, 1, day)
		if err != nil {
			return err
		}
		out = map[int64]postgres.BattleSnapshotPart{}
		for _, p := range parts {
			out[p.Msg] = p
		}
		return nil
	}))
	return out
}

// TestEventWarEditDeleteSnapshot доказывает: веб-редактирование и удаление
// заявки войны меняют вводные только для следующего расчёта открытой войны —
// новая ревизия вводной с сохранённым авторством, тегом и стороной, свежая
// дата в снимке; удалённая (voided) вводная в снимок не попадает; готовые
// строки и ревизии не трогаются; итог войны заявкой не считается; во время
// расчёта ведущий получает осмысленный отказ.
func TestEventWarEditDeleteSnapshot(t *testing.T) {
	g, fm, _, ctx := warFixture(t, "1936-06-02")
	db := g.DB
	// Bind: buffered заявки обеих сторон — 5 (Япония, A), 6 (Китай, B).
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// Живая заявка ведущего с явной пометкой стороны.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 11, Chat: -100, Thread: 20, User: 900, Text: "[A] Резерв введён: 150 человек.", Sent: time.Now()}}))

	before := snapshotSides(t, g, "1936-06-02")
	if len(before) != 3 || before[5].Side != "A" || before[6].Side != "B" || before[11].Side != "A" {
		t.Fatalf("snapshot before wrong: %+v", before)
	}
	for msg := range map[int64]bool{5: true, 6: true, 11: true} {
		if before[msg].Day != "1936-06-02" {
			t.Fatalf("msg %d day=%q", msg, before[msg].Day)
		}
	}
	body5, body6 := before[5].Body, before[6].Body
	sent0 := len(fm.sent)

	// Редактирование заявки игрока: новый текст и новая игровая дата.
	gen := gameGeneration(t, g)
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 5, Rev: 1, Version: gen,
		Body: "Наступление отложено: 120 человек у границы.", Day: "1936-06-04"}); err != nil {
		t.Fatal(err)
	}
	// Редактирование заявки ведущего с переменой помеченной стороны.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 11, Rev: 1, Version: gameGeneration(t, g),
		Body: "[B] Резерв брошен на помощь Китаю: 150 человек."}); err != nil {
		t.Fatal(err)
	}
	afterEdit := snapshotSides(t, g, "1936-06-02")
	if p := afterEdit[5]; p.Side != "A" || p.Day != "1936-06-04" || p.Body != "Наступление отложено: 120 человек у границы." {
		t.Fatalf("edited player input wrong: %+v", p)
	}
	if p := afterEdit[6]; p.Side != "B" || p.Day != "1936-06-02" || p.Body != body6 {
		t.Fatalf("untouched input changed: %+v want %s", p, body6)
	}
	if p := afterEdit[11]; p.Side != "B" || p.Body != "Резерв брошен на помощь Китаю: 150 человек." {
		t.Fatalf("edited host input wrong: %+v", p)
	}
	// Ревизия вводной следует за pub_revision.
	var rev5, pr5 int64
	testkit.Must(t, db.QueryRow(ctx, `select max(rev) from battle_input where msg_id=5`).Scan(&rev5))
	testkit.Must(t, db.QueryRow(ctx, `select max(rev) from pub_revision where msg_id=5`).Scan(&pr5))
	if rev5 != pr5 {
		t.Fatalf("input rev %d != pub rev %d", rev5, pr5)
	}
	// Авторство и исторический тег сохранены (как в исходной ревизии).
	var author int64
	var tag, tag1 string
	testkit.Must(t, db.QueryRow(ctx, `select author_id,sender_tag from battle_input where msg_id=5 and rev=$1`, rev5).Scan(&author, &tag))
	testkit.Must(t, db.QueryRow(ctx, `select sender_tag from battle_input where msg_id=5 and rev=1`).Scan(&tag1))
	if author != 701 || tag != tag1 {
		t.Fatalf("attribution lost: author=%d tag=%q (was %q)", author, tag, tag1)
	}

	// Удаление заявки игрока: voided ревизия публикации, вводная выпадает
	// из снимка, прошлые строки нетронуты.
	gen = gameGeneration(t, g)
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "delete", MsgID: 6, Rev: 1, Version: gen}); err != nil {
		t.Fatal(err)
	}
	var n int64
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=6 and rev=2 and voided`).Scan(&n))
	if n != 1 {
		t.Fatalf("delete did not void the publication")
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=6 and body=$1 and side='B'`, body6).Scan(&n))
	if n != 1 {
		t.Fatalf("old input row was touched")
	}
	afterDelete := snapshotSides(t, g, "1936-06-02")
	if _, ok := afterDelete[6]; ok {
		t.Fatalf("voided input still in the snapshot: %+v", afterDelete[6])
	}
	if p := afterDelete[5]; p.Side != "A" || p.Day != "1936-06-04" {
		t.Fatalf("delete touched a live input: %+v", p)
	}

	// Готовые снимки: прошлые ревизии вводных остались прежними.
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=5 and rev=1
		and body=$1 and side='A'`, body5).Scan(&n))
	if n != 1 {
		t.Fatalf("old input revision was rewritten")
	}

	// Замороженный раунд: осмысленный отказ, ничего не меняется.
	if _, err := db.Exec(ctx, `update battle set status='frozen' where thread_id=20 and round_no=1`); err != nil {
		t.Fatal(err)
	}
	_, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 5, Rev: 2, Version: gameGeneration(t, g),
		Body: "Ещё правка."})
	if err == nil || err.Error() != "идёт расчёт войны: заявки этого раунда менять нельзя, дождитесь завершения расчёта" {
		t.Fatalf("frozen round must refuse with a meaningful error, got %v", err)
	}
	if _, err := db.Exec(ctx, `update battle set status='open' where thread_id=20 and round_no=1`); err != nil {
		t.Fatal(err)
	}

	// Итог войны — не заявка: syncEventWar не создаёт вводную.
	if _, err := db.Exec(ctx, `insert into war_post(thread_id,msg_id) values(20,-1)`); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.syncEventWar(ctx, tx, "edit", -1)
	}))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=-1`).Scan(&n))
	if n != 0 {
		t.Fatalf("war result became an input")
	}
	// Панель молчит: ни одного нового сообщения в Telegram.
	if len(fm.sent) != sent0 {
		t.Fatalf("web actions sent Telegram output: %+v", fm.sent[sent0:])
	}
}
