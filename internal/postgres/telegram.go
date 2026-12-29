package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"strconv"
)

// This file owns every SQL statement reachable from a Telegram update handler.
// Handlers call these methods; they never build SQL.

// State is the single game row needed for routing and menus.
type State struct {
	Chat, Events, AdminDM, Head, Ready, AccessRevision, ConfigRevision, Generation int64
	Day                                                                            string
	Enabled, Blocked                                                               bool
}

func (r *Repo) State(ctx context.Context, tx pgx.Tx) (State, error) {
	var s State
	err := tx.QueryRow(ctx, `select tg_chat,events_thread,coalesce(admin_dm,0),head,ready,
		access_revision,config_revision,generation,game_day::text,enabled_at is not null,blocked
		from game where id=1`).
		Scan(&s.Chat, &s.Events, &s.AdminDM, &s.Head, &s.Ready, &s.AccessRevision, &s.ConfigRevision, &s.Generation, &s.Day, &s.Enabled, &s.Blocked)
	return s, err
}

// PeekEventsPost reports, without a lock and without writing, whether one
// group message is a public post that must be dated before it is recorded:
// a post of the events topic that is not a battle input, or an ordinary
// post of a live (not closed) conflict topic. It gates the date probe
// only: the probe itself must run outside the game-locked transaction, so
// private, foreign, service, command and known-duplicate texts are
// filtered before anything leaves the process. A closed conflict accepts
// nothing and never reaches the probe.
func (r *Repo) PeekEventsPost(ctx context.Context, botID, chat, thread, update int64) (candidate, seen bool, err error) {
	err = r.pool.QueryRow(ctx, `select
			(events_thread <> 0 and $2=tg_chat and $3=events_thread
			and not exists(select 1 from battle where game_id=1 and thread_id=$3))
			or exists(select 1 from battle where game_id=1 and thread_id=$3 and status<>'closed' and $2=tg_chat),
			exists(select 1 from tg_seen where bot_id=$1 and update_id=$4)
			from game where id=1`,
		botID, chat, thread, update).Scan(&candidate, &seen)
	return candidate, seen, err
}

// Day returns only the game calendar day.
func (r *Repo) Day(ctx context.Context, tx pgx.Tx) (string, error) {
	var day string
	err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day)
	return day, err
}

func (r *Repo) ConfigRevision(ctx context.Context, tx pgx.Tx) (int64, error) {
	var v int64
	err := tx.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&v)
	return v, err
}

func (r *Repo) BumpConfig(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`)
	return err
}

func (r *Repo) BumpAccess(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `update game set access_revision=access_revision+1 where id=1`)
	return err
}

func (r *Repo) SetAdminDM(ctx context.Context, tx pgx.Tx, id int64) error {
	_, err := tx.Exec(ctx, `update game set admin_dm=$1 where id=1`, id)
	return err
}

// BindGroup writes the registered group and its events topic atomically. A
// repeated identical binding does not increase the revision.
func (r *Repo) BindGroup(ctx context.Context, tx pgx.Tx, chat, events int64) error {
	_, err := tx.Exec(ctx, `update game
		set tg_chat=$1,events_thread=$2,
		    config_revision=config_revision + (case when tg_chat=$1 and events_thread=$2 then 0 else 1 end)
		where id=1`, chat, events)
	return err
}

func (r *Repo) SetEventsThread(ctx context.Context, tx pgx.Tx, thread int64) error {
	_, err := tx.Exec(ctx, `update game set events_thread=$1,config_revision=config_revision+1 where id=1`, thread)
	return err
}

func (r *Repo) SetScheduleEnabled(ctx context.Context, tx pgx.Tx, enabled bool) error {
	if enabled {
		_, err := tx.Exec(ctx, `update game set enabled_at=now(),config_revision=config_revision+1 where id=1 and enabled_at is null`)
		return err
	}
	_, err := tx.Exec(ctx, `update game set enabled_at=null,config_revision=config_revision+1 where id=1`)
	return err
}

// AdvanceHead is used by history corrections.
func (r *Repo) AdvanceHead(ctx context.Context, tx pgx.Tx) (head, generation int64, err error) {
	err = tx.QueryRow(ctx, `update game set head=head+1 where id=1 returning head,generation`).Scan(&head, &generation)
	return head, generation, err
}

// MarkSeen records an update once. It returns false for a duplicate and aborts
// on any database failure, so the caller can distinguish the two.
func (r *Repo) MarkSeen(ctx context.Context, tx pgx.Tx, botID, updateID int64) (bool, error) {
	tag, err := tx.Exec(ctx, `insert into tg_seen(bot_id,update_id) values($1,$2) on conflict do nothing`, botID, updateID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (r *Repo) IsExcludedThread(ctx context.Context, tx pgx.Tx, thread int64) (bool, error) {
	var excluded bool
	err := tx.QueryRow(ctx, `select exists(select 1 from excluded_thread where thread_id=$1)`, thread).Scan(&excluded)
	return excluded, err
}

func (r *Repo) PutThreadName(ctx context.Context, tx pgx.Tx, thread int64, title string, overwrite bool) error {
	if overwrite {
		_, err := tx.Exec(ctx, `insert into thread_name(thread_id,title) values($1,$2)
			on conflict(thread_id) do update set title=excluded.title`, thread, title)
		return err
	}
	_, err := tx.Exec(ctx, `insert into thread_name(thread_id,title) values($1,$2) on conflict do nothing`, thread, title)
	return err
}

func (r *Repo) ThreadTitle(ctx context.Context, tx pgx.Tx, thread int64) (string, error) {
	var title string
	err := tx.QueryRow(ctx, `select coalesce((select title from thread_name where thread_id=$1),'')`, thread).Scan(&title)
	return title, err
}

// BufferedWarItems is one message held before a battle branch is registered.
type BufferItem struct {
	Msg, Author, Update int64
	Body                string
	Sent, Edited        time.Time
	// SenderTag is the historical tag Telegram reported on arrival. It
	// stays with the message: when the buffer is replayed into a bound
	// battle after /bind_war, the side is resolved from it, never from a
	// current getChatMember hint.
	SenderTag string
}

func (r *Repo) PutBuffer(ctx context.Context, tx pgx.Tx, thread, msg, author int64, tag, body string, sent time.Time, edited *time.Time, expires time.Time, updateID int64) error {
	// An out-of-date redelivery must never overwrite a newer edit the
	// buffer already kept: the stored body stays the newest one, so a
	// bind later replays the correction, not the stale original.
	_, err := tx.Exec(ctx, `insert into thread_buffer(game_id,thread_id,msg_id,author_id,body,sender_tag,sent_at,edited_at,expires_at,update_id)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9)
		on conflict(game_id,thread_id,msg_id) do update set body=excluded.body,sender_tag=excluded.sender_tag,edited_at=excluded.edited_at,update_id=excluded.update_id
		where excluded.edited_at is not null and (thread_buffer.edited_at is null or excluded.edited_at > thread_buffer.edited_at
			or (excluded.edited_at = thread_buffer.edited_at and excluded.update_id > thread_buffer.update_id))`,
		thread, msg, author, body, tag, sent, edited, expires, updateID)
	return err
}

func (r *Repo) BufferedMessages(ctx context.Context, tx pgx.Tx, thread int64) ([]BufferItem, error) {
	rows, err := tx.Query(ctx, `select msg_id,author_id,body,sender_tag,sent_at,coalesce(edited_at,sent_at),update_id from thread_buffer
		where game_id=1 and thread_id=$1 and expires_at>now() order by sent_at,msg_id`, thread)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (BufferItem, error) {
		var b BufferItem
		err := row.Scan(&b.Msg, &b.Author, &b.Body, &b.SenderTag, &b.Sent, &b.Edited, &b.Update)
		return b, err
	})
}

func (r *Repo) DeleteBuffered(ctx context.Context, tx pgx.Tx, thread int64) error {
	_, err := tx.Exec(ctx, `delete from thread_buffer where game_id=1 and thread_id=$1 and expires_at>now()`, thread)
	return err
}

func (r *Repo) LastRevision(ctx context.Context, tx pgx.Tx, msg int64) (int, error) {
	var rev int
	err := tx.QueryRow(ctx, `select coalesce(max(rev),0) from pub_revision where game_id=1 and msg_id=$1`, msg).Scan(&rev)
	return rev, err
}

func (r *Repo) EffectCounts(ctx context.Context, tx pgx.Tx, msg int64, rev int) (changes, unresolved int, err error) {
	err = tx.QueryRow(ctx, `select coalesce(jsonb_array_length(effects),0),coalesce(jsonb_array_length(unresolved),0)
		from effect_set where game_id=1 and msg_id=$1 and rev=$2 order by generation desc limit 1`, msg, rev).Scan(&changes, &unresolved)
	return changes, unresolved, err
}

func (r *Repo) PostBody(ctx context.Context, tx pgx.Tx, msg int64, rev int64) (string, error) {
	var body string
	err := tx.QueryRow(ctx, `select body from pub_revision where game_id=1 and msg_id=$1 and rev=$2`, msg, rev).Scan(&body)
	return body, err
}

func (r *Repo) AddCorrection(ctx context.Context, tx pgx.Tx, msg, rev, generation int64, data []byte) error {
	_, err := tx.Exec(ctx, `insert into correction(msg_id,rev,generation,data) values($1,$2,$3,$4)`, msg, rev, generation, data)
	return err
}

func (r *Repo) IsAssistant(ctx context.Context, tx pgx.Tx, user int64) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `select exists(select 1 from assistant where user_id=$1)`, user).Scan(&ok)
	return ok, err
}

func (r *Repo) AddAssistant(ctx context.Context, tx pgx.Tx, user int64) error {
	_, err := tx.Exec(ctx, `insert into assistant(user_id) values($1) on conflict do nothing`, user)
	return err
}

func (r *Repo) AddQuestion(ctx context.Context, tx pgx.Tx, id string, chat, thread, user int64, body string) error {
	_, err := tx.Exec(ctx, `insert into question_input(id,game_id,chat_id,thread_id,user_id,body,expires_at)
		values($1,1,$2,$3,$4,$5,now()+interval '1 hour')`, id, chat, thread, user, body)
	return err
}

// PlayerCountries returns the distinct player IDs owning any of the countries.
func (r *Repo) PlayerCountries(ctx context.Context, tx pgx.Tx, countries []string) ([]int64, error) {
	rows, err := tx.Query(ctx, `select distinct player_id from country where game_id=1 and code=any($1) and player_id is not null`, countries)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (int64, error) {
		var id int64
		err := row.Scan(&id)
		return id, err
	})
}

func (r *Repo) AddSecret(ctx context.Context, tx pgx.Tx, id, day string, end *string, audience []int64, countries []string, body string) error {
	_, err := tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,end_day,audience,country_scopes,body,parties)
		values(1,$1,1,$2,$3,$4,$5,$6,$7)`, id, day, end, audience, countries, body, countries)
	return err
}

func (r *Repo) AddNote(ctx context.Context, tx pgx.Tx, id, day string, audience []int64, body string, parties []string) error {
	_, err := tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,audience,country_scopes,body,parties,arbiter)
		values(1,$1,1,$2,$3,$4,$5,$6,true)`, id, day, audience, []string{}, body, parties)
	return err
}

func (r *Repo) BattleParties(ctx context.Context, tx pgx.Tx, no int64) (round int, a, b *string, err error) {
	err = tx.QueryRow(ctx, `select round_no,party_a,party_b from battle where game_id=1 and battle_no=$1 order by round_no desc limit 1`, no).Scan(&round, &a, &b)
	return round, a, b, err
}

// BattleHandle is the routing identity of the newest round of a battle.
type BattleHandle struct {
	Thread int64
	Status string
}

func (r *Repo) BattleHandle(ctx context.Context, tx pgx.Tx, no int64) (BattleHandle, error) {
	var h BattleHandle
	err := tx.QueryRow(ctx, `select thread_id,status from battle where game_id=1 and battle_no=$1 order by round_no desc limit 1`, no).Scan(&h.Thread, &h.Status)
	return h, err
}

// BattleListItem is one row of the battles menu.
type BattleListItem struct {
	No, Round, Inputs int64
	Status            string
}

func (r *Repo) BattleList(ctx context.Context, tx pgx.Tx, limit int) ([]BattleListItem, error) {
	rows, err := tx.Query(ctx, `select b.battle_no,b.round_no,b.status,
		(select count(*) from battle_input bi where bi.game_id=b.game_id and bi.thread_id=b.thread_id and bi.round_no=b.round_no)
		from battle b where b.game_id=1 order by b.battle_no desc, b.round_no desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (BattleListItem, error) {
		var b BattleListItem
		err := row.Scan(&b.No, &b.Round, &b.Status, &b.Inputs)
		return b, err
	})
}

// BattleDetail is the full private card of one battle.
type BattleDetail struct {
	Thread        int64
	Round, Inputs int64
	Status, A, B  string
}

func (r *Repo) BattleDetail(ctx context.Context, tx pgx.Tx, no int64) (BattleDetail, error) {
	var d BattleDetail
	err := tx.QueryRow(ctx, `select b.thread_id,b.round_no,b.status,coalesce(b.party_a,''),coalesce(b.party_b,''),
		(select count(*) from battle_input bi where bi.game_id=b.game_id and bi.thread_id=b.thread_id and bi.round_no=b.round_no)
		from battle b where b.game_id=1 and b.battle_no=$1 order by b.round_no desc limit 1`, no).
		Scan(&d.Thread, &d.Round, &d.Status, &d.A, &d.B, &d.Inputs)
	return d, err
}

// CountryListItem is one row of the players menu.
type CountryListItem struct {
	Code, Title string
	Player      int64
	Active, NPC bool
	NPCEnabled  bool
}

func (r *Repo) CountryList(ctx context.Context, tx pgx.Tx) ([]CountryListItem, error) {
	// NPC membership is the npc_enabled switch alone: dynamic countries have
	// no npc_order, so the order column is not a membership indicator.
	rows, err := tx.Query(ctx, `select code,title,coalesce(player_id,0),active,npc_enabled,npc_enabled
		from country where game_id=1 order by npc_order nulls last, code`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (CountryListItem, error) {
		var c CountryListItem
		err := row.Scan(&c.Code, &c.Title, &c.Player, &c.Active, &c.NPC, &c.NPCEnabled)
		return c, err
	})
}

func (r *Repo) CountryDetail(ctx context.Context, tx pgx.Tx, code string) (CountryListItem, error) {
	var c CountryListItem
	// NPC membership is presence in the schedule order, not scenario data:
	// any country without an owner can be enabled by the host.
	err := tx.QueryRow(ctx, `select code,title,coalesce(player_id,0),active,player_id is null,npc_enabled
		from country where game_id=1 and code=$1`, code).
		Scan(&c.Code, &c.Title, &c.Player, &c.Active, &c.NPC, &c.NPCEnabled)
	return c, err
}

func (r *Repo) SecretsCount(ctx context.Context, tx pgx.Tx) (int, error) {
	var n int
	err := tx.QueryRow(ctx, `select count(*) from restricted_note where game_id=1 and not disabled`).Scan(&n)
	return n, err
}

// SecretListItem is a preview row without the secret body.
type SecretListItem struct {
	ID, Parties, Until string
	Arbiter            bool
}

func (r *Repo) SecretList(ctx context.Context, tx pgx.Tx, limit int) ([]SecretListItem, error) {
	rows, err := tx.Query(ctx, `select left(id::text,8),coalesce(array_to_string(parties,', '),''),coalesce(end_day::text,''),arbiter
		from restricted_note where game_id=1 and not disabled order by start_day desc,id limit $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (SecretListItem, error) {
		var s SecretListItem
		err := row.Scan(&s.ID, &s.Parties, &s.Until, &s.Arbiter)
		return s, err
	})
}

func (r *Repo) EventsPreview(ctx context.Context, tx pgx.Tx, limit int) ([]string, error) {
	rows, err := tx.Query(ctx, `select body from (
		select distinct on (msg_id) msg_id,rev,body,seq,voided from pub_revision where game_id=1 order by msg_id,rev desc
	) r where not voided order by seq desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var body string
		err := row.Scan(&body)
		return body, err
	})
}

// MenuState is the compact state card.
type MenuState struct {
	Day         string
	Head, Ready int64
	FailedJobs  int
}

func (r *Repo) MenuState(ctx context.Context, tx pgx.Tx) (MenuState, error) {
	var s MenuState
	err := tx.QueryRow(ctx, `select game_day::text,head,ready,(select count(*) from job where status='failed') from game where id=1`).
		Scan(&s.Day, &s.Head, &s.Ready, &s.FailedJobs)
	return s, err
}

// Action is one opaque callback token binding.
type Action struct {
	Command string
	Version int64
}

func (r *Repo) AddAction(ctx context.Context, tx pgx.Tx, token string, user, chat, version int64, command string) error {
	_, err := tx.Exec(ctx, `insert into action(token,user_id,chat_id,version,expires_at,command)
		values($1,$2,$3,$4,now()+interval '1 hour',$5)`, token, user, chat, version, command)
	return err
}

// TakeAction consumes a token once. pgx.ErrNoRows means an unknown, expired or
// foreign token; any other error is a database failure.
func (r *Repo) TakeAction(ctx context.Context, tx pgx.Tx, token string, user, chat int64) (Action, error) {
	var a Action
	err := tx.QueryRow(ctx, `delete from action where token=$1::uuid and user_id=$2 and chat_id=$3 and expires_at>now()
		returning command,version`, token, user, chat).Scan(&a.Command, &a.Version)
	return a, err
}

// UIState is a persisted wizard step.
type UIState struct {
	Flow, Step string
	Data       []byte
	Expires    time.Time
}

func (r *Repo) SaveUI(ctx context.Context, tx pgx.Tx, user int64, flow, step string, data []byte) error {
	_, err := tx.Exec(ctx, `insert into ui_state(user_id,flow,step,data,expires_at,updated_at)
		values($1,$2,$3,$4,now()+interval '1 hour',now())
		on conflict(user_id) do update set flow=excluded.flow,step=excluded.step,data=excluded.data,expires_at=excluded.expires_at,updated_at=now()`,
		user, flow, step, data)
	return err
}

func (r *Repo) LoadUI(ctx context.Context, tx pgx.Tx, user int64) (UIState, error) {
	var s UIState
	err := tx.QueryRow(ctx, `select flow,step,data,expires_at from ui_state where user_id=$1`, user).Scan(&s.Flow, &s.Step, &s.Data, &s.Expires)
	return s, err
}

// ClearUIFlowThread drops the bind_war wizards of every user that point at
// one thread: a stale side-choice wizard never survives the decision.
func (r *Repo) ClearUIFlowThread(ctx context.Context, tx pgx.Tx, flow string, thread int64) error {
	_, err := tx.Exec(ctx, `delete from ui_state where flow=$1 and data->>'thread'=$2::text`, flow, strconv.FormatInt(thread, 10))
	return err
}

func (r *Repo) ClearUI(ctx context.Context, tx pgx.Tx, user int64) error {
	_, err := tx.Exec(ctx, `delete from ui_state where user_id=$1`, user)
	return err
}

// ReconcileSent marks the public post as delivered after an operator confirms
// that Telegram did receive it.
func (r *Repo) ReconcileSent(ctx context.Context, tx pgx.Tx, text string, thread int64) error {
	if _, err := tx.Exec(ctx, `update delivery set status='sent',sent_at=now()
		where status in ('sending','unknown') and public_text=$1 and job_id in (
			select j.id from job j join npc_slot s on s.job_id=j.id
			where (j.meta->>'Thread')::bigint=$2)`, text, thread); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `update npc_slot set status='sent' where job_id in (
		select job_id from delivery where status='sent' and public_text=$1)`, text); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `update job set status='done',updated_at=now() where id in (
		select job_id from delivery where status='sent' and public_text=$1)`, text)
	return err
}

// InputAuthorCountry resolves the country of a battle input author, used to
// assign a side when the message has no explicit marker.
func (r *Repo) InputAuthorCountry(ctx context.Context, tx pgx.Tx, author int64) (string, error) {
	var code string
	err := tx.QueryRow(ctx, `select coalesce(c.code,'') from country c where c.game_id=1 and c.player_id=$1 order by c.code limit 1`, author).Scan(&code)
	return code, err
}

func (r *Repo) NextBattleInputRev(ctx context.Context, tx pgx.Tx, thread int64, round int64, msg int64) (int64, error) {
	var rev int64
	err := tx.QueryRow(ctx, `select coalesce(max(rev),0)+1 from battle_input
		where game_id=1 and thread_id=$1 and round_no=$2 and msg_id=$3`, thread, round, msg).Scan(&rev)
	return rev, err
}

func (r *Repo) InsertBattlePart(ctx context.Context, tx pgx.Tx, thread, round, msg, rev, sourceChat int64, part int, side, body string, sent, edited time.Time, updateID, author int64, senderTag string, explicit bool) error {
	_, err := tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,sender_tag,explicit_side,sent_at,edited_at,update_id,author_id)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		thread, round, msg, rev, sourceChat, part, side, body, senderTag, explicit, sent, edited, updateID, author)
	return err
}

func (r *Repo) AdminDMLookup(ctx context.Context, tx pgx.Tx) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx, `select coalesce(admin_dm,0) from game where id=1`).Scan(&id)
	return id, err
}

// UpsertAdminHost registers a trusted host's DM chat. Each host keeps its own
// chat: a second host starting the bot never overwrites the first one's DM.
func (r *Repo) UpsertAdminHost(ctx context.Context, tx pgx.Tx, user, chat int64) error {
	_, err := tx.Exec(ctx, `insert into admin_host(user_id,dm_chat) values($1,$2)
		on conflict (user_id) do update set dm_chat=excluded.dm_chat`, user, chat)
	return err
}

// AdminHostDM returns the personal DM chat of one host, 0 when unknown.
func (r *Repo) AdminHostDM(ctx context.Context, tx pgx.Tx, user int64) (int64, error) {
	var chat int64
	err := tx.QueryRow(ctx, `select dm_chat from admin_host where user_id=$1`, user).Scan(&chat)
	if err != nil {
		return 0, err
	}
	return chat, nil
}

// AllAdminHostDMs returns the DM chats of every known host plus the legacy
// shared admin_dm, deduplicated. Notifications go to all of them.
func (r *Repo) AllAdminHostDMs(ctx context.Context, q Pool) ([]int64, error) {
	rows, err := q.Query(ctx, `select chat from (
		select dm_chat as chat from admin_host where dm_chat<>0
		union select coalesce(admin_dm,0) from game where id=1
	) d where d.chat<>0 order by chat`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var chat int64
		if err := rows.Scan(&chat); err != nil {
			return nil, err
		}
		out = append(out, chat)
	}
	return out, rows.Err()
}

// SetBattleInitiator records which host froze a round; the draft stays
// confidential to that host.
func (r *Repo) SetBattleInitiator(ctx context.Context, tx pgx.Tx, thread, round, user int64) error {
	_, err := tx.Exec(ctx, `update battle set initiator=$3 where game_id=1 and thread_id=$1 and round_no=$2`,
		thread, round, user)
	return err
}

// BattleInitiator returns the host who froze the round, 0 for legacy rows.
func (r *Repo) BattleInitiator(ctx context.Context, tx pgx.Tx, thread, round int64) (int64, error) {
	var user int64
	err := tx.QueryRow(ctx, `select initiator from battle where game_id=1 and thread_id=$1 and round_no=$2`,
		thread, round).Scan(&user)
	return user, err
}

// CountryForUpdate locks one country row for an assignment transaction.
func (r *Repo) CountryForUpdate(ctx context.Context, tx pgx.Tx, code string) (*int64, error) {
	var current *int64
	err := tx.QueryRow(ctx, `select player_id from country where game_id=1 and code=$1 for update`, code).Scan(&current)
	return current, err
}

func (r *Repo) SetCountryPlayer(ctx context.Context, tx pgx.Tx, code string, player int64) (int64, error) {
	tag, err := tx.Exec(ctx, `update country set player_id=$2,npc_order=null where game_id=1 and code=$1`, code, player)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (r *Repo) CancelPreparedSlots(ctx context.Context, tx pgx.Tx, code string) (int64, error) {
	tag, err := tx.Exec(ctx, `update npc_slot set status='cancelled'
		where game_id=1 and country_code=$1 and status in ('waiting','prepared')`, code)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (r *Repo) SetCountryActive(ctx context.Context, tx pgx.Tx, code string, active bool) (int64, error) {
	tag, err := tx.Exec(ctx, `update country set active=$2 where game_id=1 and code=$1`, code, active)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (r *Repo) SetNPCEnabled(ctx context.Context, tx pgx.Tx, code string, enabled bool) (int64, error) {
	// NPC membership is the switch itself: any ownerless country qualifies,
	// including dynamic ones outside the scenario seed.
	tag, err := tx.Exec(ctx, `update country set npc_enabled=$2
		where game_id=1 and code=$1 and player_id is null`, code, enabled)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ReopenCancelledSlots returns only future slots cancelled by a switch, never
// sent, unknown or missed ones.
func (r *Repo) ReopenCancelledSlots(ctx context.Context, tx pgx.Tx, code string) error {
	_, err := tx.Exec(ctx, `update npc_slot set status='waiting'
		where game_id=1 and country_code=$1 and status='cancelled' and due_at>now()`, code)
	return err
}

// ExistingMessages returns which of the IDs already exist, in one query.
func (r *Repo) ExistingMessages(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]bool, error) {
	out := make(map[int64]bool, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx, `select distinct msg_id from pub_revision where game_id=1 and msg_id = any($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// LastPostBody returns the newest stored body of one public message.
func (r *Repo) LastPostBody(ctx context.Context, tx pgx.Tx, msg int64) (string, error) {
	var body string
	err := tx.QueryRow(ctx, `select body from pub_revision
		where game_id=1 and msg_id=$1 order by rev desc limit 1`, msg).Scan(&body)
	return body, err
}

func (r *Repo) AdminDM(ctx context.Context, q Pool) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, `select coalesce(admin_dm,0) from game where id=1`).Scan(&id)
	return id, err
}

func (r *Repo) Binding(ctx context.Context, q Pool) (chat, thread int64, err error) {
	err = q.QueryRow(ctx, `select tg_chat,events_thread from game where id=1`).Scan(&chat, &thread)
	return
}

// SaveImportPreview binds the confirmed import to one file hash for a short
// window. A changed file requires a new preview.
func (r *Repo) SaveImportPreview(ctx context.Context, tx pgx.Tx, user int64, hash string) error {
	_, err := tx.Exec(ctx, `insert into import_preview(game_id,user_id,file_hash,expires_at)
		values(1,$1,$2,now()+interval '30 minutes')
		on conflict(game_id,user_id) do update set file_hash=excluded.file_hash,expires_at=excluded.expires_at`,
		user, hash)
	return err
}

// TakeImportPreview consumes the stored hash. An empty result means the preview
// expired or never happened; a mismatch means the file changed.
func (r *Repo) TakeImportPreview(ctx context.Context, tx pgx.Tx, user int64) (string, error) {
	var hash string
	err := tx.QueryRow(ctx, `delete from import_preview
		where game_id=1 and user_id=$1 and expires_at>now() returning file_hash`, user).Scan(&hash)
	return hash, err
}

// GameRowExists is the readiness check that migrations completed and the single
// game row is readable. It is the only SQL the composition root may call.
func (r *Repo) GameRowExists(ctx context.Context, q Pool) error {
	var one int
	return q.QueryRow(ctx, `select 1 from game where id=1`).Scan(&one)
}

// MarkCommandSeen records a command once per chat+message. It returns false
// when the same command on the same message (an edited_message carrying a new
// update_id) was already applied, so its confirmation is not repeated.
func (r *Repo) MarkCommandSeen(ctx context.Context, tx pgx.Tx, chat, msg int64, command string) (bool, error) {
	tag, err := tx.Exec(ctx, `insert into cmd_seen(chat_id,msg_id,command) values($1,$2,$3) on conflict do nothing`,
		chat, msg, command)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
