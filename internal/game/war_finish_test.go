//go:build integration

package game

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// Хелпер: свежая игра с двумя постами в топике войны (через реальный
// appendPost — seq идут из head) и одним постом вне топика.
func setupWarFinish(t *testing.T) (*Game, int64) {
	t.Helper()
	ctx := t.Context()
	p, _ := testkit.Database(t)
	g, err := New(p, nil, Config{Admin: 1, TZ: "UTC", Scenario: "../../data/scenario.json"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Init(ctx); err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		return g.repo.InsertBattle(ctx, tx, 77, 1, 1, "ES", "PT", "open")
	}))
	now := time.Now()
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: 501, User: 700, Body: "Граница оставлена без охраны.", Origin: "player", Sent: now.Add(-3 * time.Second), Country: "ES"}); err != nil {
			return err
		}
		if err := g.appendPost(ctx, tx, Post{ID: 502, User: 701, Body: "Порт закрыт для судов.", Origin: "player", Sent: now.Add(-2 * time.Second), Country: "PT"}); err != nil {
			return err
		}
		if err := g.appendPost(ctx, tx, Post{ID: 999, User: 702, Body: "Не связан с войной.", Origin: "player", Sent: now.Add(-time.Second)}); err != nil {
			return err
		}
		for _, id := range []int64{501, 502} {
			if _, err := tx.Exec(ctx, `insert into war_post(thread_id,msg_id) values($1::bigint,$2::bigint)`, 77, id); err != nil {
				return err
			}
		}
		return nil
	}))
	return g, 77
}

func TestFinishWarArchivesAndCloses(t *testing.T) {
	g, thread := setupWarFinish(t)
	ctx := t.Context()
	// Посторонний не завершает войну.
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		return g.finishWar(ctx, tx, 42, thread, "самозваный итог")
	}); err == nil {
		t.Fatal("non-host must be rejected")
	}
	// Пустой итог отклоняется.
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		return g.finishWar(ctx, tx, 1, thread, "   ")
	}); err == nil {
		t.Fatal("empty text must be rejected")
	}
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		return g.finishWar(ctx, tx, 1, thread, "Стороны согласовали мир.")
	}); err != nil {
		t.Fatal(err)
	}
	// Посты топика получают voided ревизии, старые записи сохраняются.
	var voided, originals, active int
	if err := g.DB.QueryRow(ctx, `select count(*) from pub_revision where game_id=1 and msg_id in (501,502) and voided`).Scan(&voided); err != nil {
		t.Fatal(err)
	}
	if voided != 2 {
		t.Fatalf("voided = %d, want 2", voided)
	}
	if err := g.DB.QueryRow(ctx, `select count(*) from pub_revision where game_id=1 and msg_id in (501,502) and rev=1 and not voided`).Scan(&originals); err != nil {
		t.Fatal(err)
	}
	if originals != 2 {
		t.Fatalf("history deleted: %d", originals)
	}
	// Пост вне топика не заархивирован.
	if err := g.DB.QueryRow(ctx, `select count(*) from pub_revision where game_id=1 and msg_id=999 and not voided`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("unrelated post touched: %d", active)
	}
	// Один синтетический итог: отрицательный id, без дублей, в теле обе
	// страны и период.
	var settlement int64
	if err := g.DB.QueryRow(ctx, `select msg_id from pub_revision where game_id=1 and origin='admin' and body like 'Итог «%'`).Scan(&settlement); err != nil {
		t.Fatal(err)
	}
	if settlement >= 0 {
		t.Fatalf("settlement id = %d, want negative", settlement)
	}
	var body string
	if err := g.DB.QueryRow(ctx, `select body from pub_revision where game_id=1 and msg_id=$1`, settlement).Scan(&body); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ES", "PT", "1936-"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %q lacks %q", body, want)
		}
	}
	var dups int
	if err := g.DB.QueryRow(ctx, `select count(*) from pub_revision where game_id=1 and origin='admin' and body like 'Итог «%'`).Scan(&dups); err != nil {
		t.Fatal(err)
	}
	if dups != 1 {
		t.Fatalf("settlement duplicated: %d", dups)
	}
	// Статус войны closed.
	var status string
	if err := g.DB.QueryRow(ctx, `select status from battle where game_id=1 and thread_id=$1 order by round_no desc limit 1`, thread).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "closed" {
		t.Fatalf("status = %s, want closed", status)
	}
	// Календарь: dated итог датируется игровым днём.
	var day, settlementDay string
	if err := g.DB.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
		t.Fatal(err)
	}
	if err := g.DB.QueryRow(ctx, `select game_day::text from pub_revision where game_id=1 and msg_id=$1`, settlement).Scan(&settlementDay); err != nil {
		t.Fatal(err)
	}
	if settlementDay != day {
		t.Fatalf("settlement day %s != game day %s", settlementDay, day)
	}
	// Итог уходит на extract: применяем отложенные экстракции (сначала
	// пост вне топика, затем итог), после чего свертка публикует снимок
	// и читатели работают.
	applyExtraction(t, g, 999, nil)
	applyExtraction(t, g, settlement, nil)
	// WebEvents без фильтра: архивированные посты отсутствуют, итог есть.
	evs := warWebEvents(t, g, ctx, nil)
	found, stale := false, false
	for _, e := range evs {
		if e.MsgID == settlement {
			found = true
		}
		if e.MsgID == 501 || e.MsgID == 502 {
			stale = true
		}
	}
	if !found || stale {
		t.Fatalf("web events wrong: found=%v stale=%v", found, stale)
	}
	// Фильтр по каждой стране находит итог по биндингам.
	for _, code := range []string{"ES", "PT"} {
		inFilter := false
		for _, e := range warWebEvents(t, g, ctx, []string{code}) {
			if e.MsgID == settlement {
				inFilter = true
			}
		}
		if !inFilter {
			t.Fatalf("filter %s: settlement not shown", code)
		}
	}
	if _, err := g.Knowledge(ctx, "", "", day); err != nil {
		t.Fatal(err)
	}
	// read_battles: нейтральный текст итога находится по явной связи
	// war_post с отрицательным id; пост вне конфликта не попадает.
	var head int64
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select head from game where id=1`).Scan(&head)
	}); err != nil {
		t.Fatal(err)
	}
	outcomes := battleOutcomesOf(t, g, ctx, head, day)
	inOutcomes, unrelated := false, false
	for _, s := range outcomes {
		if s.ID == fmt.Sprintf("E%d.1", settlement) {
			inOutcomes = true
		}
		if s.ID == "E999.1" {
			unrelated = true
		}
	}
	if !inOutcomes {
		t.Fatalf("settlement not in battle outcomes: %v", outcomes)
	}
	if unrelated {
		t.Fatal("unrelated post leaked into battle outcomes")
	}
	// Повторное завершение запрещено.
	if err := g.transaction(ctx, func(tx pgx.Tx) error {
		return g.finishWar(ctx, tx, 1, thread, "второй итог")
	}); err == nil {
		t.Fatal("repeated finish must fail")
	}
}

func warWebEvents(t *testing.T, g *Game, ctx context.Context, codes []string) []webEventShim {
	t.Helper()
	var out []webEventShim
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := g.repo.WebEvents(ctx, tx, codes, "", time.Time{}, time.Time{}, 0, 100)
		if err != nil {
			return err
		}
		for _, r := range rows {
			out = append(out, webEventShim{MsgID: r.MsgID})
		}
		return nil
	}))
	return out
}

type webEventShim struct{ MsgID int64 }

func battleOutcomesOf(t *testing.T, g *Game, ctx context.Context, head int64, day string) []idShim {
	t.Helper()
	var out []idShim
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := g.repo.BattleOutcomeSources(ctx, tx, head, day, []string{"ES", "PT"}, 10)
		if err != nil {
			return err
		}
		for _, r := range rows {
			out = append(out, idShim{ID: r.ID})
		}
		return nil
	}))
	return out
}

type idShim struct{ ID string }
