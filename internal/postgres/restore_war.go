package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

func (r *Repo) LegacyWarPost(ctx context.Context, tx pgx.Tx, thread, msg int64) (WarPost, string, error) {
	p := WarPost{Thread: thread, Msg: msg}
	var country string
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
		Scan(&p.User, &p.Body, &p.Sent, &edited, &p.Tag, &p.Update, &country)
	if edited != nil {
		p.Edited = *edited
	}
	return p, country, err
}
