package game

// Согласование заявок войны с веб-действиями над хроникой (spec
// 2026-12-30-agent-log-and-event-actions-design.md): исправленная или
// удалённая заявка учитывается в следующем расчёте открытой войны; готовые
// immutable снимки расчётов и прошлые строки не меняются; Telegram ничего
// не отправляется. Итог войны — не заявка: он никогда не получает вводную.

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// errWarCalcRunning — отказ ведущему, когда раунд заморожен и расчёт в
// работе: менять вводные в этот момент нельзя, снимок уже собран.
const errWarCalcRunning = errUser("идёт расчёт войны: заявки этого раунда менять нельзя, дождитесь завершения расчёта")

// syncEventWar приводит вводные открытой войны в соответствие с одним
// веб-действием над событием (edit или delete). Вызывается ровно один раз
// из EventAction после записи новой ревизии публикации.
//
//   - edit: новая ревизия вводной — тем же автором, с тем же историческим
//     тегом; стороны заново разрешает appendPart по splitSides нового тела
//     (пометка автора сохраняется, у не-ведущего чужая пометка по-прежнему
//     отбрасывается); новая дата приезжает через снимок: он соединяет
//     вводную с pub_revision того же номера ревизии.
//   - delete: вводная не удаляется и не переписывается — voided ревизия
//     публикации (rev ≥ rev вводной) исключает её из BattleInputSnapshot,
//     а все прошлые строки остаются нетронутыми.
//
// Сообщение вне конфликта, итог войны (отрицательный id, он никогда не был
// заявкой), конфликт без расчёта, закрытая война и сообщение без вводной в
// текущем раунде — безопасные no-op. Замороженный раунд — осмысленный отказ.
func (g *Game) syncEventWar(ctx context.Context, tx pgx.Tx, action string, msg int64) error {
	switch action {
	case "edit", "delete":
	default:
		return nil
	}
	// Итог войны — синтетическое сообщение с отрицательным id: заявкой
	// оно не считается и вводной не получает никогда.
	if msg < 0 {
		return nil
	}
	thread, linked, err := g.repo.WarPostThread(ctx, tx, msg)
	if err != nil || !linked {
		return err
	}
	b, err := g.battle(ctx, tx, thread)
	if err != nil {
		// Конфликт без расчётного топика: синхронизировать нечего.
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	switch b.Status {
	case "open":
		// Живой раунд: следующая заморозка соберёт свежие вводные.
	case "closed":
		return nil
	default:
		// Замороженный раунд: снимок уже собран, менять вводные поздно.
		return errWarCalcRunning
	}
	has, err := g.repo.HasBattleInput(ctx, tx, thread, b.Round, msg)
	if err != nil {
		return err
	}
	if !has {
		// Заявки в текущем раунде нет (например, вводная была отказана на
		// время прошлого расчёта): создавать её задним числом нельзя.
		return nil
	}
	if action == "delete" {
		// Voided ревизия публикации уже записана; снимок расчёта берёт
		// вводные только активных ревизий, прошлые строки не трогаем.
		return nil
	}
	// Свежая ревизия публикации: запись уже создана самим действием, и
	// вводная следует именно за ней — по тексту, авторству и дате.
	pub, err := g.repo.LastRevisionState(ctx, tx, msg)
	if err != nil {
		return err
	}
	// Новая ревизия вводной: авторство, исторический тег и время отправки
	// сохраняются, стороны разрешает тот же appendPart, что и живой приём.
	for i, part := range splitSides(pub.Body) {
		if err := g.appendPart(ctx, tx, thread, msg, pub.AuthorID, part.side, part.text,
			pub.Sent, g.Now(), 0, i, pub.SenderTag, g.IsAdmin(pub.AuthorID)); err != nil {
			if errors.Is(err, ErrRoundFrozen) {
				return errWarCalcRunning
			}
			return err
		}
	}
	return nil
}
