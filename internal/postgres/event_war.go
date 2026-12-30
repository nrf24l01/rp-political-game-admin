package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Хелстеры согласования заявок войны с веб-действиями над событиями
// (редактирование и удаление заявки из панели ведущего).

// WarPostThread возвращает топик конфликта, к которому привязано
// опубликованное сообщение, и признак такой привязки. Сообщения вне
// конфликтов синхронизация заявок не касается вовсе.
func (r *Repo) WarPostThread(ctx context.Context, tx pgx.Tx, msg int64) (int64, bool, error) {
	var thread int64
	err := tx.QueryRow(ctx, `select thread_id from war_post where msg_id=$1`, msg).Scan(&thread)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return thread, true, nil
}

// HasBattleInput сообщает, есть ли у сообщения вводная в текущем раунде
// открытой войны. Заявка, не попавшая в расчёт (например, отказанная на
// время заморозки), синхронизации не подлежит: создавать её задним числом
// веб-действие не должно.
func (r *Repo) HasBattleInput(ctx context.Context, tx pgx.Tx, thread, round, msg int64) (bool, error) {
	var has bool
	err := tx.QueryRow(ctx, `select exists(select 1 from battle_input
		where game_id=1 and thread_id=$1 and round_no=$2 and msg_id=$3)`, thread, round, msg).Scan(&has)
	return has, err
}
