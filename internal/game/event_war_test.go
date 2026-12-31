//go:build integration

package game

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// snapshotSides снимает текущие вводные войны через тот же WarEvents, что
// видит экран и получает расчёт: (msg, side, день, текст) последней ревизии
// каждого сообщения, без подстановки даты.
func snapshotSides(t *testing.T, g *Game, _ string) map[int64]postgres.WarInput {
	t.Helper()
	var out map[int64]postgres.WarInput
	testkit.Must(t, g.transaction(t.Context(), func(tx pgx.Tx) error {
		parts, err := g.repo.WarEvents(t.Context(), tx, 20)
		if err != nil {
			return err
		}
		out = map[int64]postgres.WarInput{}
		for _, p := range parts {
			out[p.Msg] = p
		}
		return nil
	}))
	return out
}

// acceptAllExtracts принимает все необработанные extract текущего поколения
// в порядке позиций: только чистая очередь даёт веб-действию право на правку.
func acceptAllExtracts(t *testing.T, g *Game, refs ...string) {
	t.Helper()
	for _, ref := range refs {
		acceptExtract(t, g, ref, nil)
	}
}

// pendingExtracts возвращает число необработанных extract и их dedup'ы.
func pendingExtracts(t *testing.T, g *Game, gen int64) (int, []string) {
	t.Helper()
	rows, err := g.DB.Query(t.Context(), `select dedup from job where kind='extract' and status='pending' and generation=$1 order by created_at,dedup`, gen)
	testkit.Must(t, err)
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var d string
		testkit.Must(t, rows.Scan(&d))
		refs = append(refs, d)
	}
	testkit.Must(t, rows.Err())
	return len(refs), refs
}

// TestEventWarEditDeleteSnapshot доказывает: веб-редактирование и удаление
// заявки войны меняют вводные только для следующего расчёта открытой войны —
// новая ревизия вводной с сохранённым авторством, тегом и стороной, свежая
// дата в снимке; удалённая (voided) вводная в снимок не попадает; готовые
// строки и ревизии не трогаются; правка порождает ровно один extract новой
// ревизии без реакций; итог войны заявкой не считается; во время расчёта и
// при отставшей ревизии ведущий получает осмысленный отказ.
func TestEventWarEditDeleteSnapshot(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	fm := g.Messenger.(*fakeMessenger)
	g.dateProbe = func(ctx context.Context, text string) (string, error) { return "1936-06-02", nil }
	db := g.DB
	// Буфер конфликта до bind: заявки обеих сторон.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 5, Message: client.Message{ID: 5, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 701, Tag: "@япония", AuthorName: "Япония", Text: "Готовим наступление: 200 человек у границы", Sent: time.Now()}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 6, Message: client.Message{ID: 6, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 702, Tag: "@китай", AuthorName: "Китай", Text: "Оборона готова: 100 человек в городе", Sent: time.Now()}}))
	// Bind: buffered заявки обеих сторон — 5 (Япония, A), 6 (Китай, B).
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 7, Message: client.Message{ID: 7, Chat: -100, Thread: 20, Topic: "Японо-китайский конфликт", User: 900, Text: "/bind_war", Sent: time.Now()}}))
	// Живая заявка ведущего с явной пометкой стороны.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 8, Message: client.Message{ID: 11, Chat: -100, Thread: 20, User: 900, Text: "[A] Резерв введён: 150 человек.", Sent: time.Now()}}))
	// Очередь чиста до первой правки: позиции 5, 6, 11 в порядке seq.
	acceptAllExtracts(t, g, "E5.1", "E6.1", "E11.1")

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
	// Ровно один extract новой ревизии, без реакций в Telegram.
	n, refs := pendingExtracts(t, g, gen+1)
	if n != 1 || refs[0] != "E5.2" {
		t.Fatalf("edit must queue exactly E5.2, got %v", refs)
	}
	if len(fm.sent) != sent0 {
		t.Fatalf("edit reacted in Telegram: %+v", fm.sent[sent0:])
	}
	var meta Meta
	var metaRaw []byte
	testkit.Must(t, db.QueryRow(ctx, `select meta from job where kind='extract' and dedup='E5.2' and generation=$1`, gen+1).Scan(&metaRaw))
	testkit.Must(t, json.Unmarshal(metaRaw, &meta))
	if meta.Msg != 5 || meta.Rev != 2 || meta.Notify {
		t.Fatalf("extract meta wrong: %+v", meta)
	}
	// Очередь чиста до следующей правки.
	acceptAllExtracts(t, g, "E5.2")

	// Редактирование заявки ведущего с переменой помеченной стороны.
	if _, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 11, Rev: 1, Version: gameGeneration(t, g),
		Body: "[B] Резерв брошен на помощь Китаю: 150 человек."}); err != nil {
		t.Fatal(err)
	}
	acceptAllExtracts(t, g, "E11.2")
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
	var cnt int64
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from pub_revision where msg_id=6 and rev=2 and voided`).Scan(&cnt))
	if cnt != 1 {
		t.Fatalf("delete did not void the publication")
	}
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=6 and body=$1 and side='B'`, body6).Scan(&cnt))
	if cnt != 1 {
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
		and body=$1 and side='A'`, body5).Scan(&cnt))
	if cnt != 1 {
		t.Fatalf("old input revision was rewritten")
	}

	// Замороженный раунд: осмысленный отказ без понятия раунда.
	if _, err := db.Exec(ctx, `update battle set status='frozen' where thread_id=20 and round_no=1`); err != nil {
		t.Fatal(err)
	}
	_, err := g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 5, Rev: 2, Version: gameGeneration(t, g),
		Body: "Ещё правка."})
	if err == nil || err.Error() != "идёт расчёт войны: дождитесь его завершения и повторите правку" {
		t.Fatalf("frozen round must refuse with a meaningful error, got %v", err)
	}
	if _, err := db.Exec(ctx, `update battle set status='open' where thread_id=20 and round_no=1`); err != nil {
		t.Fatal(err)
	}

	// Отставшая ревизия: заморозка пропускает вводную телеграм-редакции
	// (событие стоит, вводная нет), pub_revision уходит вперёд; после
	// расчёта веб-правка даты заявки стала бы неверной — отказ.
	if _, err := db.Exec(ctx, `update battle set status='frozen' where thread_id=20 and round_no=1`); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 9, Message: client.Message{ID: 5, Chat: -100, Thread: 20, User: 701, Tag: "@япония", Text: "Наступление отменено совсем. 6 июня 1936 г.", Sent: time.Now(), Edited: time.Now()}}))
	acceptAllExtracts(t, g, "E5.3")
	if _, err := db.Exec(ctx, `update battle set status='open' where thread_id=20 and round_no=1`); err != nil {
		t.Fatal(err)
	}
	var lag, hasIn3 bool
	var inMax int64
	testkit.Must(t, db.QueryRow(ctx, `select exists(select 1 from pub_revision where msg_id=5 and rev=3),
		exists(select 1 from battle_input where msg_id=5 and rev=3),
		coalesce((select max(rev) from battle_input where msg_id=5),0)`).Scan(&lag, &hasIn3, &inMax))
	if !lag || hasIn3 || inMax != 2 {
		t.Fatalf("fixture broken: frozen edit must skip the вводная (pub3=%v in3=%v inmax=%d)", lag, hasIn3, inMax)
	}
	sent1 := len(fm.sent)
	_, err = g.EventAction(ctx, web.EventActionRequest{Action: "edit", MsgID: 5, Rev: 3, Version: gameGeneration(t, g),
		Body: "Наступление отменено совсем."})
	if err == nil || err.Error() != "во время прошлого расчёта пост изменился, а заявка осталась прежней. Удалите событие из хроники и попросите автора отправить исправленный пост с игровой датой в тот же топик" {
		t.Fatalf("lagging input must refuse with a meaningful error, got %v", err)
	}
	if len(fm.sent) != sent1 {
		t.Fatalf("refused edit reacted in Telegram")
	}

	// Итог войны — не заявка: syncEventWar не создаёт вводную.
	if _, err := db.Exec(ctx, `insert into war_post(thread_id,msg_id) values(20,-1)`); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.syncEventWar(ctx, tx, "edit", -1)
	}))
	testkit.Must(t, db.QueryRow(ctx, `select count(*) from battle_input where msg_id=-1`).Scan(&cnt))
	if cnt != 0 {
		t.Fatalf("war result became an input")
	}
	// Панель молчит: ни одного нового сообщения в Telegram от действий.
	if len(fm.sent) != sent1 {
		t.Fatalf("web actions sent Telegram output: %+v", fm.sent[sent1:])
	}
}
