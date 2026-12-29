package game

// Завершение конфликта (spec 2026-12-29-war-chronicle-design.md, «Завершение»):
// ведущий отправляет боту окончательный текст, бот делает одну синтетическую
// запись в общей хронике и закрывает конфликт. История сохраняется —
// промежуточные события архивируются voided ревизиями, а не удаляются.

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// finishWar закрывает войну в одной транзакции вызывающего (game-строка
// заблокирована):
//  1. права: только доверенный хост завершает конфликт;
//  2. статус: война должна существовать и быть открытой — повторное
//     завершение запрещено;
//  3. итог: непустой текст, утверждённый ведущим;
//  4. архив: все активные pub_revision топика получают voided ревизии, N
//     значений seq резервируются атомарно через game.head — без коллизий
//     с последующим итогом; уже voided пропускаются; старые записи и
//     corrections остаются нетронутыми;
//  5. единственная свертка replayChronicle: если итоговый dated append
//     сам попадает на replay-путь (out-of-order), свертку делает
//     AppendPost и отдельный вызов не нужен — лишняя superseded задача
//     не создаётся; иначе свертка вызывается ровно один раз до итога и
//     обычный путь AppendPost остаётся единственным источником extract
//     задачи итога;
//  6. один синтетический итог: отрицательный id через NextWebEventID,
//     Dated:true, в теле имя темы, обе страны и период; биндинги обеих
//     стран — через SetPostCountries, как у WebEvent; без Telegram и
//     реакций; итог уходит на extract;
//  7. статус войны closed.
func (g *Game) finishWar(ctx context.Context, tx pgx.Tx, user, thread int64, text string) error {
	// Права.
	if !g.IsAdmin(user) {
		return ErrForbidden
	}
	// Статус: конфликт обязан существовать и быть открытым.
	w, err := g.repo.WarByThread(ctx, tx, thread)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNoBattle
	}
	if err != nil {
		return err
	}
	if w.Status != "open" {
		return ErrRoundFrozen
	}
	// Итог не может быть пустым.
	if strings.TrimSpace(text) == "" {
		return ErrInvalid
	}
	// Активные посты топика дают период конфликта.
	posts, err := g.repo.WarPosts(ctx, tx, thread)
	if err != nil {
		return err
	}
	today, err := g.repo.GameDay(ctx, tx)
	if err != nil {
		return err
	}
	from, until := today, today
	for _, p := range posts {
		if from == "" || p.Day < from {
			from = p.Day
		}
		if p.Day > until {
			until = p.Day
		}
	}
	// Архив: voided ревизии всех активных постов, seq из резерва game.head.
	head, err := g.repo.VoidWarPosts(ctx, tx, thread)
	if err != nil {
		return err
	}
	// Параметры итога фиксируются заранее: предсказание пути AppendPost
	// (HasLaterPost) обязано совпасть с его собственным решением.
	id, err := g.repo.NextWebEventID(ctx, tx)
	if err != nil {
		return err
	}
	sent := g.Now()
	outOfOrder, err := g.repo.HasLaterPost(ctx, tx, today, sent, id)
	if err != nil {
		return err
	}
	// Единственная свертка хроники — только когда AppendPost её сам не
	// сделает: заархивированные посты уходят из проекции без ИИ.
	if !outOfOrder && len(posts) > 0 {
		if err := g.chronicle.Replay(ctx, tx, head); err != nil {
			return err
		}
	}
	// Имя темы: бот показывает название, при отсутствии — страны.
	title, _ := g.repo.ThreadTitle(ctx, tx, thread)
	if title == "" {
		title = w.PartyA + " — " + w.PartyB
	}
	// Один синтетический итог: id уходит ниже нуля, реакции исключены
	// (notify=false для синтетических id), Dated:true ставит событие на
	// текущий игровой день. Тело несёт название, обе страны и период.
	body := "Итог «" + title + "» (" + w.PartyA + " — " + w.PartyB + ", " + from + " — " + until + "): " + text
	if err := g.appendPost(ctx, tx, Post{
		ID: id, User: user, Body: body, Origin: "admin", Dated: true, Sent: sent,
	}); err != nil {
		return err
	}
	// Итог связывается с топиком: архив охватывает и его, а read_battles
	// находит итог по явной отрицательной связи.
	if _, err := tx.Exec(ctx, `insert into war_post(thread_id,msg_id) values($1,$2) on conflict (msg_id) do nothing`, thread, id); err != nil {
		return err
	}
	// Биндинги обеих стран — как у WebEvent: каждая страна своей строкой,
	// фильтры WebEvents работают по каждой из них.
	rev, err := g.repo.LatestRevision(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := g.repo.SetPostCountries(ctx, tx, id, rev, map[string]string{
		w.PartyA: "host", w.PartyB: "host",
	}); err != nil {
		return err
	}
	// Статус войны closed — в той же транзакции, что и архив.
	return g.repo.SetWarClosed(ctx, tx, thread)
}
