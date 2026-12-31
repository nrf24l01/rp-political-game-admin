package game

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// RestoreWarEvent queues one legacy public message for extraction. Only a
// single unedited, unsplit player post can be recovered without guessing.
func (g *Game) RestoreWarEvent(ctx context.Context, thread, msg int64) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		p := Post{ID: msg, Origin: "player", Silent: true}
		var edited *time.Time
		err := tx.QueryRow(ctx, `select i.author_id,i.body,i.sent_at,i.edited_at,
				coalesce(i.sender_tag,''),i.update_id,
				case i.side when 'A' then b.party_a else b.party_b end
			from battle_input i join battle b using(game_id,thread_id,round_no)
			join game g on g.id=i.game_id and i.source_chat=g.tg_chat
			where i.game_id=1 and i.thread_id=$1 and i.msg_id=$2 and i.msg_id>0
			  and b.status='open' and g.ready=g.head and i.side in ('A','B')
			  and not i.explicit_side and i.part_no=0 and i.rev=1
			  and (select count(*) from battle_input x where x.game_id=i.game_id and x.msg_id=i.msg_id)=1
			  and not exists(select from pub_revision p where p.game_id=i.game_id and p.msg_id=i.msg_id)
			  and not exists(select from war_post w where w.msg_id=i.msg_id)`, thread, msg).
			Scan(&p.User, &p.Body, &p.Sent, &edited, &p.SenderTag, &p.Update, &p.Country)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("нет одиночного сообщения для восстановления в открытой войне или обработка ещё идёт")
		}
		if err != nil {
			return err
		}
		// Read the historical tag without reassigning the player's current country.
		code, err := g.repo.ManualBinding(ctx, tx, p.User, p.SenderTag)
		if err != nil {
			return err
		}
		if code == "" && p.SenderTag != "" {
			code, err = g.repo.TitleByTag(ctx, tx, p.SenderTag)
			if err != nil {
				return err
			}
			if code == "" {
				code, _ = dictionaryCountry(strings.TrimPrefix(strings.TrimSpace(p.SenderTag), "@"))
			}
		}
		if code == "" || code != p.Country {
			return errors.New("страна по исходному тегу не подтверждает сторону сообщения; проверьте привязку")
		}
		if edited != nil {
			p.Edited = *edited
		}
		if g.IsAdmin(p.User) {
			p.Origin = "admin"
		}
		if err := g.appendPost(ctx, tx, p); err != nil {
			return err
		}
		return g.repo.LinkWarPost(ctx, tx, thread, msg)
	})
}
