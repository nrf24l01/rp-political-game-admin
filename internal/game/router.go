package game

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/telegram"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	menus "github.com/nrf24l01/rp-political-game-admin/templates/telegram"
)

// Handle processes one Telegram update inside a single game-locked transaction.
// User text is never interpreted as an authorization token.
func (g *Game) Handle(ctx context.Context, u telegram.Update) error {
	if g.Messenger == nil {
		return errors.New("messenger_missing")
	}
	// The private delivery channel is verified before battles are enabled.
	if m := u.Message; m.Private && !m.Bot && m.User == g.Config.Admin && strings.HasPrefix(strings.TrimSpace(m.Text), "/start") {
		var seen bool
		if err := g.DB.QueryRow(ctx, `select exists(select 1 from tg_seen where bot_id=$1 and update_id=$2)`, g.Config.BotID, u.ID).Scan(&seen); err == nil && !seen {
			if _, err := g.Messenger.Send(ctx, telegram.Out{Chat: m.Chat, Text: menus.Text("admin_started")}); err != nil {
				return err
			}
		}
	}
	metrics.TelegramUpdates.WithLabelValues("received").Inc()
	var outs []telegram.Out
	var edits []telegram.Out
	duplicate := false
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		outs = nil
		edits = nil
		tag, err := tx.Exec(ctx, `insert into tg_seen(bot_id,update_id) values($1,$2) on conflict do nothing`, g.Config.BotID, u.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			duplicate = true
			return nil
		}
		return g.route(ctx, tx, u, &outs, &edits)
	})
	if err != nil {
		metrics.TelegramUpdates.WithLabelValues("error").Inc()
		metrics.Error("game", "internal")
		return err
	}
	if duplicate {
		metrics.TelegramUpdates.WithLabelValues("duplicate").Inc()
		audit.Update(u.ID, u.Chat, u.Thread, u.User, u.ID, "update", "", "duplicate")
	} else {
		metrics.TelegramUpdates.WithLabelValues("applied").Inc()
	}
	for _, out := range outs {
		if _, err := g.Messenger.Send(ctx, out); err != nil {
			if errors.Is(err, telegram.ErrRejected) {
				continue
			}
			return err
		}
	}
	for _, e := range edits {
		_, _ = g.Messenger.Send(ctx, e)
	}
	if len(edits) == 0 && false {
		_ = outs
	}
	return nil
}

func (g *Game) route(ctx context.Context, tx pgx.Tx, u telegram.Update, outs, edits *[]telegram.Out) error {
	m := u.Message
	if u.CallbackID != "" {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "callback", u.Callback, "callback")
		return g.callback(ctx, tx, u, edits)
	}
	if m.Bot {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "bot", "", "ignored")
		return nil
	}
	if m.Private {
		cmd := firstToken(m.Text)
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "private", cmd, "routed")
		return g.private(ctx, tx, m, outs)
	}
	if m.Service {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "service", "", "ignored")
		return nil
	}
	var chatID, events int64
	if err := tx.QueryRow(ctx, `select tg_chat,events_thread from game where id=1`).Scan(&chatID, &events); err != nil {
		return err
	}
	cmd := stripBotCommand(firstToken(m.Text))
	if m.User == g.Config.Admin {
		if cmd == "/reg" {
			return g.registerGroup(ctx, tx, u, m, outs, true)
		}
		if cmd == "/bind_events" && (chatID == 0 || m.Chat == chatID) {
			return g.registerGroup(ctx, tx, u, m, outs, false)
		}
	}
	if m.Chat != chatID {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "foreign", "", "ignored")
		return nil
	}
	if strings.HasPrefix(strings.TrimSpace(m.Text), "/") {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "group", firstToken(m.Text), "command")
		return g.groupCommand(ctx, tx, m, events, outs)
	}
	if m.Unsupported && m.Text == "" {
		m.Text = "[media]"
	}
	if strings.TrimSpace(m.Text) == "" {
		return nil
	}
	// A registered battle accepts inputs only while its round is open.
	if _, err := g.battle(ctx, tx, m.Thread); err == nil {
		sent := m.Sent
		var edited *time.Time
		if !m.Edited.IsZero() {
			edited = &m.Edited
		}
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "battle", "", "input")
		if err := g.appendBattleInput(ctx, tx, m.Thread, m.ID, m.User, "", m.Text, sent, edited, u.ID); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Text: menus.Text("input_saved")})
			return nil
		}
		return nil
	}
	if m.Thread == events && events != 0 {
		origin := "player"
		if m.User == g.Config.Admin {
			origin = "admin"
		}
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "events", "", "public_post")
		return g.appendPost(ctx, tx, Post{ID: m.ID, User: m.User, Update: u.ID, Body: m.Text, Origin: origin, Sent: m.Sent, Edited: m.Edited})
	}
	if m.Thread <= 0 {
		return nil
	}
	var excluded bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from excluded_thread where thread_id=$1)`, m.Thread).Scan(&excluded); err != nil {
		return err
	}
	if excluded || g.Config.Buffer == 0 {
		return nil
	}
	expires := time.Now().Add(g.Config.Buffer)
	var edited *time.Time
	if !m.Edited.IsZero() {
		edited = &m.Edited
	}
	audit.Buffer(m.Thread, m.ID, m.User, "buffered", u.ID, len([]rune(m.Text)))
	_, err := tx.Exec(ctx, `insert into thread_buffer(game_id,thread_id,msg_id,author_id,body,sent_at,edited_at,expires_at,update_id)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8)
		on conflict(game_id,thread_id,msg_id) do update set body=excluded.body,edited_at=excluded.edited_at,update_id=excluded.update_id
		where thread_buffer.edited_at is null or excluded.edited_at >= thread_buffer.edited_at`,
		m.Thread, m.ID, m.User, m.Text, m.Sent, edited, expires, u.ID)
	return err
}

func (g *Game) reply(out *[]telegram.Out, m telegram.Message, text string) {
	*out = append(*out, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: text})
}

func (g *Game) groupCommand(ctx context.Context, tx pgx.Tx, m telegram.Message, events int64, outs *[]telegram.Out) error {
	fields := strings.Fields(m.Text)
	if len(fields) == 0 {
		return nil
	}
	cmd := fields[0]
	if i := strings.Index(cmd, "@"); i >= 0 {
		cmd = cmd[:i]
	}
	isAdmin := m.User == g.Config.Admin
	switch cmd {
	case "/reg":
		g.reply(outs, m, menus.Text("forbidden"))
		return nil
	case "/bind_events":
		if !isAdmin {
			g.reply(outs, m, menus.Text("bind_only_admin"))
			return nil
		}
		var title, topic string
		_ = tx.QueryRow(ctx, `select coalesce((select title from thread_name where thread_id=$1),'')`, m.Thread).Scan(&topic)
		title = m.Title
		if _, err := tx.Exec(ctx, `update game set events_thread=$1,config_revision=config_revision+1 where id=1`, m.Thread); err != nil {
			return err
		}
		g.reply(outs, m, menus.Text("bound_events", menus.Data{"Topic": topic, "Title": title}))
		var dm int64
		if err := tx.QueryRow(ctx, `select coalesce(admin_dm,0) from game where id=1`).Scan(&dm); err == nil && dm != 0 {
			*outs = append(*outs, telegram.Out{Chat: dm, Text: menus.Text("bound_events", menus.Data{"Topic": topic, "Title": title})})
		}
		g.addEvent(ctx, tx, events, m)
		return nil
	case "/status":
		if m.Reply == 0 {
			g.reply(outs, m, menus.Text("need_reply"))
			return nil
		}
		var rev int
		var changes int
		if err := tx.QueryRow(ctx, `select coalesce(max(rev),0) from pub_revision where game_id=1 and msg_id=$1`, m.Reply).Scan(&rev); err != nil {
			return err
		}
		if rev == 0 {
			g.reply(outs, m, menus.Text("status_saved"))
			return nil
		}
		var unresolved int
		_ = tx.QueryRow(ctx, `select coalesce(jsonb_array_length(effects),0),coalesce(jsonb_array_length(unresolved),0) from effect_set where game_id=1 and msg_id=$1 and rev=$2 order by generation desc limit 1`, m.Reply, rev).Scan(&changes, &unresolved)
		state := "status_saved"
		if changes > 0 {
			state = "status_done"
		}
		if unresolved > 0 {
			state = "status_pending"
		}
		g.reply(outs, m, menus.Text("status_line", menus.Data{"Msg": m.Reply, "Rev": rev, "State": menus.Text(state), "Changes": changes}))
		return nil
	case "/ask":
		if m.Chat == g.Config.Chat && m.Thread == events {
			g.reply(outs, m, menus.Text("ask_hint"))
			return nil
		}
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Text), cmd))
		if text == "" {
			g.reply(outs, m, menus.Text("invalid"))
			return nil
		}
		if err := g.enqueueAnswer(ctx, tx, m.Chat, m.Thread, m.User, text); err != nil {
			return err
		}
		g.reply(outs, m, menus.Text("ask_queued"))
		return nil
	case "/battle", "/check", "/resolve":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		args := fields[1:]
		if cmd == "/battle" {
			if m.Thread == events || m.Thread == 0 {
				return nil
			}
			var a, b string
			if len(args) >= 2 {
				a, b = strings.ToUpper(args[0]), strings.ToUpper(args[1])
			}
			row, err := g.registerThread(ctx, tx, m.Thread, a, b)
			if err != nil {
				return err
			}
			if err := g.moveBuffer(ctx, tx, m.Thread); err != nil {
				return err
			}
			g.reply(outs, m, menus.Text("battle_registered", menus.Data{"No": row.No, "PartyA": row.PartyA, "PartyB": row.PartyB, "Round": row.Round}))
			return nil
		}
		// /check and /resolve share one handler.
		if m.Thread == events || m.Thread == 0 {
			return nil
		}
		row, err := g.battle(ctx, tx, m.Thread)
		if errors.Is(err, pgx.ErrNoRows) {
			var a, b string
			if len(args) >= 2 {
				a, b = strings.ToUpper(args[0]), strings.ToUpper(args[1])
			}
			row, err = g.registerThread(ctx, tx, m.Thread, a, b)
		}
		if err != nil {
			return err
		}
		switch row.Status {
		case "open":
			if err := g.moveBuffer(ctx, tx, m.Thread); err != nil {
				return err
			}
			if _, err := g.freezeRound(ctx, tx, m.Thread); err != nil {
				if err.Error() == "no_inputs" {
					var dm int64
					if e := tx.QueryRow(ctx, `select coalesce(admin_dm,0) from game where id=1`).Scan(&dm); e == nil && dm != 0 {
						*outs = append(*outs, telegram.Out{Chat: dm, Text: menus.Text("check_no_inputs")})
					}
					return nil
				}
				return err
			}
		case "frozen":
			if _, err := g.rerunRound(ctx, tx, m.Thread); err != nil && err.Error() != "already_running" {
				return err
			}
		}
		g.reply(outs, m, menus.Text("check_started", menus.Data{"No": row.No}))
		return nil
	case "/a", "/b":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Text), cmd))
		if _, err := g.battle(ctx, tx, m.Thread); err != nil {
			g.reply(outs, m, menus.Text("battle_bound_needed"))
			return nil
		}
		side := "A"
		if cmd == "/b" {
			side = "B"
		}
		if err := g.appendBattleInput(ctx, tx, m.Thread, m.ID, m.User, side, text, m.Sent, nil, u64(m)); err != nil {
			g.reply(outs, m, menus.Text("invalid"))
			return nil
		}
		g.reply(outs, m, menus.Text("input_saved"))
		return nil
	case "/round":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		row, err := g.nextRound(ctx, m.Thread)
		if err != nil {
			g.reply(outs, m, menus.Text("invalid"))
			return nil
		}
		g.reply(outs, m, menus.Text("round_started", menus.Data{"No": row.No, "Round": row.Round}))
		return nil
	case "/close":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		if err := g.closeRound(ctx, m.Thread); err != nil {
			return err
		}
		g.reply(outs, m, menus.Text("round_closed"))
		return nil
	case "/reconcile":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		var gameChat int64
		_ = tx.QueryRow(ctx, `select tg_chat from game where id=1`).Scan(&gameChat)
		if m.Target == nil || m.Target.Chat != gameChat || m.Target.Thread != m.Thread {
			g.reply(outs, m, menus.Text("action_invalid"))
			return nil
		}
		target := m.Target
		// The real posted text, not a forgotten draft, becomes the source.
		origin := "import"
		if err := g.appendPost(ctx, tx, Post{ID: target.ID, Body: target.Text, Origin: origin, Sent: target.Sent, Day: ""}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update delivery set status='sent',sent_at=now()
			where status in ('sending','unknown') and public_text=$1 and job_id in (
				select j.id from job j join npc_slot s on s.job_id=j.id
				where (j.meta->>'Thread')::bigint=$2)`, target.Text, m.Thread); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `update npc_slot set status='sent' where job_id in (
			select job_id from delivery where status='sent' and public_text=$1)`, target.Text)
		_, _ = tx.Exec(ctx, `update job set status='done',updated_at=now() where id in (
			select job_id from delivery where status='sent' and public_text=$1)`, target.Text)
		g.reply(outs, m, menus.Text("reconcile_ok"))
		return nil
	case "/secret", "/note":
		g.reply(outs, m, menus.Text("secret_private"))
		*outs = append(*outs, telegram.Out{Chat: m.User, Text: menus.Text("secret_private")})
		return nil
	}
	return nil
}

func u64(m telegram.Message) int64 { return m.ID }

func stripBotCommand(cmd string) string {
	if i := strings.Index(cmd, "@"); i >= 0 {
		return cmd[:i]
	}
	return cmd
}

func (g *Game) groupChat(ctx context.Context, tx pgx.Tx) (int64, error) {
	var chat int64
	err := tx.QueryRow(ctx, `select tg_chat from game where id=1`).Scan(&chat)
	return chat, err
}

// registerGroup registers the forum/group (and, when sent inside a topic, that
// topic as the Events branch). Only the configured admin may call it.
func (g *Game) registerGroup(ctx context.Context, tx pgx.Tx, u telegram.Update, m telegram.Message, outs *[]telegram.Out, viaReg bool) error {
	if m.User != g.Config.Admin || m.Chat >= 0 {
		g.reply(outs, m, menus.Text("forbidden"))
		return nil
	}
	var oldChat, oldEvents int64
	_ = tx.QueryRow(ctx, `select tg_chat,events_thread from game where id=1`).Scan(&oldChat, &oldEvents)
	events := oldEvents
	if m.Thread > 0 {
		events = m.Thread
	} else if oldChat != 0 && oldChat != m.Chat {
		events = 0
	}
	if _, err := tx.Exec(ctx, `update game set tg_chat=$1,events_thread=$2,config_revision=config_revision+1 where id=1`, m.Chat, events); err != nil {
		return err
	}
	if m.Thread > 0 {
		_, _ = tx.Exec(ctx, `insert into thread_name(thread_id,title) values($1,$2) on conflict(thread_id) do update set title=excluded.title`, m.Thread, firstNonEmptyStr(m.Topic, "События"))
	}
	topic := m.Topic
	if m.Thread > 0 && topic == "" {
		topic = "События"
	}
	var text string
	if viaReg {
		text = menus.Text("registered_group", menus.Data{"Title": m.Title, "Topic": topic})
	} else {
		text = menus.Text("bound_events", menus.Data{"Title": m.Title, "Topic": topic})
	}
	g.reply(outs, m, text)
	var dm int64
	_ = tx.QueryRow(ctx, `select coalesce(admin_dm,0) from game where id=1`).Scan(&dm)
	if dm != 0 && dm != m.Chat {
		*outs = append(*outs, telegram.Out{Chat: dm, Text: text})
	}
	audit.Command(u.ID, m.Chat, m.Thread, m.User, m.ID, firstToken(m.Text), "applied", map[string]any{"group_registered": m.Chat, "events_thread": events})
	return nil
}

func firstNonEmptyStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func firstToken(text string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func (g *Game) addEvent(ctx context.Context, tx pgx.Tx, thread int64, m telegram.Message) {
	_, _ = tx.Exec(ctx, `insert into thread_name(thread_id,title) values($1,$2) on conflict do nothing`, thread, m.Topic)
}

func (g *Game) moveBuffer(ctx context.Context, tx pgx.Tx, thread int64) error {
	rows, err := tx.Query(ctx, `select msg_id,author_id,body,sent_at,coalesce(edited_at,sent_at),update_id from thread_buffer
		where game_id=1 and thread_id=$1 and expires_at>now() order by sent_at,msg_id`, thread)
	if err != nil {
		return err
	}
	type row struct {
		msg, author, update int64
		body                string
		sent, edited        time.Time
	}
	var items []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.msg, &r.author, &r.body, &r.sent, &r.edited, &r.update); err != nil {
			rows.Close()
			return err
		}
		items = append(items, r)
	}
	rows.Close()
	for _, r := range items {
		parts := splitSides(r.body)
		for i, p := range parts {
			if err := g.appendPart(ctx, tx, thread, r.msg, r.author, p.side, p.text, r.sent, r.edited, r.update, i); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec(ctx, `delete from thread_buffer where game_id=1 and thread_id=$1 and expires_at>now()`, thread)
	return err
}

type sidePart struct{ side, text string }

func splitSides(body string) []sidePart {
	trimmed := strings.TrimSpace(body)
	if strings.HasPrefix(trimmed, "/a ") || strings.HasPrefix(trimmed, "/b ") {
		return []sidePart{{side: strings.ToUpper(trimmed[1:2]), text: strings.TrimSpace(trimmed[3:])}}
	}
	a := strings.Index(body, "[A]")
	b := strings.Index(body, "[B]")
	if a < 0 && b < 0 {
		return []sidePart{{side: "", text: body}}
	}
	var parts []sidePart
	type cut struct {
		pos  int
		side string
	}
	var cuts []cut
	if a >= 0 {
		cuts = append(cuts, cut{a, "A"})
	}
	if b >= 0 {
		cuts = append(cuts, cut{b, "B"})
	}
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].pos < cuts[j].pos })
	if cuts[0].pos > 0 {
		if prefix := strings.TrimSpace(body[:cuts[0].pos]); prefix != "" {
			parts = append(parts, sidePart{side: "", text: prefix})
		}
	}
	for i := range cuts {
		end := len(body)
		if i+1 < len(cuts) {
			end = cuts[i+1].pos
		}
		text := strings.TrimSpace(body[cuts[i].pos+3 : end])
		if text != "" {
			parts = append(parts, sidePart{side: cuts[i].side, text: text})
		}
	}
	if len(parts) == 0 {
		return []sidePart{{side: "", text: body}}
	}
	return parts
}

func (g *Game) appendPart(ctx context.Context, tx pgx.Tx, thread, msg, author int64, side, body string, sent, edited time.Time, update int64, part int) error {
	// Insert with explicit part number; appendBattleInput uses part 0.
	b, err := g.battle(ctx, tx, thread)
	if err != nil {
		return err
	}
	if b.Status != "open" {
		return errors.New("round_frozen")
	}
	if side == "" {
		var code string
		if err := tx.QueryRow(ctx, `select code from country where game_id=1 and player_id=$1 limit 1`, author).Scan(&code); err == nil {
			switch code {
			case b.PartyA:
				side = "A"
			case b.PartyB:
				side = "B"
			}
		}
	}
	if side == "" {
		side = "unknown"
	}
	var rev int64
	if err := tx.QueryRow(ctx, `select coalesce(max(rev),0)+1 from battle_input where game_id=1 and thread_id=$1 and round_no=$2 and msg_id=$3`, thread, b.Round, msg).Scan(&rev); err != nil {
		return err
	}
	var sourceChat int64
	_ = tx.QueryRow(ctx, `select tg_chat from game where id=1`).Scan(&sourceChat)
	_, err = tx.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,part_no,side,body,sent_at,edited_at,update_id,author_id)
		values(1,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, thread, b.Round, msg, rev, sourceChat, part, side, body, sent, edited, update, author)
	return err
}

func (g *Game) enqueueAnswer(ctx context.Context, tx pgx.Tx, chat, thread, user int64, body string) error {
	var head int64
	var day string
	if err := tx.QueryRow(ctx, `select head,game_day::text from game where id=1`).Scan(&head, &day); err != nil {
		return err
	}
	id := uuid.NewString()
	if _, err := tx.Exec(ctx, `insert into question_input(id,game_id,chat_id,thread_id,user_id,body,expires_at) values($1,1,$2,$3,$4,$5,now()+interval '1 hour')`, id, chat, thread, user, body); err != nil {
		return err
	}
	_, err := enqueueWithInput(ctx, tx, bus.Answer, id, id, 1, &pb.Versions{Snapshot: uint64(head)}, Meta{Day: day, Target: user, Thread: thread}, time.Now().Add(time.Hour))
	if err == nil {
		metrics.Questions.WithLabelValues("asked").Inc()
	}
	return err
}

func (g *Game) private(ctx context.Context, tx pgx.Tx, m telegram.Message, outs *[]telegram.Out) error {
	fields := strings.Fields(m.Text)
	if len(fields) == 0 {
		return nil
	}
	cmd := fields[0]
	isAdmin := m.User == g.Config.Admin
	if !isAdmin {
		var assistant bool
		_ = tx.QueryRow(ctx, `select exists(select 1 from assistant where user_id=$1)`, m.User).Scan(&assistant)
		if assistant && cmd == "/secret" {
			isAdmin = true
		}
	}
	switch cmd {
	case "/assistant":
		if m.User != g.Config.Admin || len(fields) < 2 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		if _, err := tx.Exec(ctx, `insert into assistant(user_id) values($1) on conflict do nothing`, id); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("assistant_added")})
		return nil
	case "/reg":
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("reg_private")})
		return nil
	case "/start", "/menu":
		if isAdmin {
			_, _ = tx.Exec(ctx, `update game set admin_dm=$1 where id=1`, m.Chat)
		}
		*outs = append(*outs, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
		return nil
	case "/help":
		*outs = append(*outs, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
		return nil
	case "/ask":
		text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Text), cmd))
		if text == "" {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		return g.enqueueAnswer(ctx, tx, m.Chat, 0, m.User, text)
	case "/secret":
		if !isAdmin {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		return g.createSecret(ctx, tx, m, fields[1:], outs)
	case "/note":
		if !isAdmin {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		return g.createNote(ctx, tx, m, fields[1:], outs)
	case "/void":
		if !isAdmin || len(fields) < 2 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		if err := g.appendPost(ctx, tx, Post{ID: id, Origin: "admin", Void: true}); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("voided", menus.Data{"Msg": id})})
		return nil
	case "/correct":
		if !isAdmin || len(fields) < 7 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		msg, err1 := strconv.ParseInt(strings.TrimPrefix(strings.ToUpper(fields[1]), "E"), 10, 64)
		rev, err2 := strconv.ParseInt(fields[2], 10, 64)
		if err1 != nil || err2 != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		quote := strings.Join(fields[6:], " ")
		var body string
		if err := tx.QueryRow(ctx, `select body from pub_revision where game_id=1 and msg_id=$1 and rev=$2`, msg, rev).Scan(&body); err != nil || !strings.Contains(body, quote) {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		x := domain.Extraction{Effects: []domain.Effect{{Subject: fields[3], Key: fields[4], Op: "set", Value: fields[5], Quote: quote}}}
		data, err := json.Marshal(x)
		if err != nil {
			return err
		}
		var generation, head int64
		if err := tx.QueryRow(ctx, `update game set head=head+1 where id=1 returning head,generation`).Scan(&head, &generation); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into correction(msg_id,rev,generation,data) values($1,$2,$3,$4)`, msg, rev, generation, data); err != nil {
			return err
		}
		if err := g.rebuild(ctx, tx, head); err != nil {
			return err
		}
		metrics.CorrectionsApplied.Inc()
		audit.Command(0, m.Chat, 0, m.User, m.ID, "/correct", "applied", map[string]any{"msg_id": msg, "rev": rev, "subject": fields[3], "key": fields[4], "value": fields[5]})
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("correction_saved", menus.Data{"Msg": msg, "Rev": rev})})
		return nil
	case "/import_preview", "/import_commit":
		if !isAdmin {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		return g.importCmd(ctx, tx, cmd, m.Chat, outs)
	case "/date":
		if !isAdmin || len(fields) < 2 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		if _, err := time.Parse("2006-01-02", fields[1]); err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		var head int64
		if err := tx.QueryRow(ctx, `update game set game_day=$1,head=head+1,config_revision=config_revision+1 where id=1 returning head`, fields[1]).Scan(&head); err != nil {
			return err
		}
		if err := g.rebuild(ctx, tx, head); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("date_set", menus.Data{"Day": fields[1]})})
		return nil
	case "/assign":
		if !isAdmin || len(fields) < 3 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		user, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		code := strings.ToUpper(fields[1])
		tag, err := tx.Exec(ctx, `update country set player_id=$2,npc_order=null where game_id=1 and code=$1`, code, user)
		if err != nil || tag.RowsAffected() == 0 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		_, _ = tx.Exec(ctx, `update npc_slot set status='cancelled' where game_id=1 and country_code=$1 and status in ('waiting','prepared')`, code)
		_, _ = tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("country_assigned", menus.Data{"Code": code})})
		return nil
	case "/pause", "/resume":
		if !isAdmin || len(fields) < 2 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		active := cmd == "/resume"
		code := strings.ToUpper(fields[1])
		if _, err := tx.Exec(ctx, `update country set active=$2 where game_id=1 and code=$1`, code, active); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`)
		name := "country_paused"
		if active {
			name = "country_resumed"
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text(name, menus.Data{"Code": code})})
		return nil
	case "/schedule_on":
		if !isAdmin {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		if _, err := tx.Exec(ctx, `update game set enabled_at=now(),config_revision=config_revision+1 where id=1 and enabled_at is null`); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("menu_schedule", menus.Data{"Cycles": strings.Join(g.Config.Cycles, ", "), "TZ": g.Config.TZ, "Enabled": true})})
		return nil
	}
	if strings.HasPrefix(strings.TrimSpace(m.Text), "/") {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	return g.handlePrivateText(ctx, tx, m, outs)
}

func (g *Game) createSecret(ctx context.Context, tx pgx.Tx, m telegram.Message, args []string, outs *[]telegram.Out) error {
	var countries, audience []string
	var users []int64
	until := ""
	body := ""
	seenUntil := false
	for _, tok := range args {
		up := strings.ToUpper(tok)
		switch {
		case strings.HasPrefix(strings.ToLower(tok), "до="):
			until = strings.TrimPrefix(tok, "до=")
			seenUntil = true
		case seenUntil:
			if body != "" {
				body += " "
			}
			body += tok
		case len(up) == 2 && up == strings.ToUpper(up):
			countries = append(countries, up)
		default:
			if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
				users = append(users, n)
			}
		}
	}
	if body == "" || len(countries) == 0 {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	if until == "" {
		until = ""
	} else if _, err := time.Parse("2006-01-02", until); err != nil {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	var startDay string
	if err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&startDay); err != nil {
		return err
	}
	if until != "" && until <= startDay {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	var end *string
	if until != "" {
		end = &until
	}
	aud := []int64{g.Config.Admin}
	aud = append(aud, users...)
	rows, err := tx.Query(ctx, `select distinct player_id from country where game_id=1 and code=any($1) and player_id is not null`, countries)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		aud = append(aud, id)
	}
	rows.Close()
	var day string
	if err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
		return err
	}
	noteID := uuid.NewString()
	if _, err := tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,end_day,audience,country_scopes,body,parties)
		values(1,$1,1,$2,$3,$4,$5,$6,$7)`, noteID, day, end, aud, countries, body, countries); err != nil {
		return err
	}
	audit.Secret(noteID, 1, "created", countries, len(aud), day, until, false)
	_, _ = tx.Exec(ctx, `update game set access_revision=access_revision+1 where id=1`)
	metrics.Secrets.WithLabelValues("created").Inc()
	names := make([]string, 0, len(aud))
	for _, id := range aud {
		names = append(names, strconv.FormatInt(id, 10))
	}
	*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("secret_saved", menus.Data{"Audience": strings.Join(names, ", "), "Until": until})})
	_ = audience
	return nil
}

func (g *Game) createNote(ctx context.Context, tx pgx.Tx, m telegram.Message, args []string, outs *[]telegram.Out) error {
	if len(args) < 2 {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	code, err := strconv.ParseInt(strings.TrimPrefix(strings.ToUpper(args[0]), "B"), 10, 64)
	if err != nil {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	var pa, pb *string
	if err := tx.QueryRow(ctx, `select party_a,party_b from battle where game_id=1 and battle_no=$1 order by round_no desc limit 1`, code).Scan(&pa, &pb); err != nil {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	parties := []string{}
	if pa != nil {
		parties = append(parties, *pa)
	}
	if pb != nil {
		parties = append(parties, *pb)
	}
	var day string
	if err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
		return err
	}
	body := strings.Join(args[1:], " ")
	noteID := uuid.NewString()
	if _, err := tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,audience,country_scopes,body,parties,arbiter)
		values(1,$1,1,$2,$3,$4,$5,$6,true)`, noteID, day, []int64{g.Config.Admin}, []string{}, body, parties); err != nil {
		return err
	}
	audit.Secret(noteID, 1, "note_created", parties, 1, day, "", true)
	_, _ = tx.Exec(ctx, `update game set access_revision=access_revision+1 where id=1`)
	*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("note_saved")})
	return nil
}

type importItem struct {
	MsgID  int64     `json:"msg_id"`
	Author int64     `json:"author"`
	Date   time.Time `json:"date"`
	Text   string    `json:"text"`
}

func (g *Game) importData() ([]importItem, error) {
	path := filepath.Join(filepath.Dir(g.Config.Scenario), "import.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var items []importItem
	if err := json.Unmarshal(data, &items); err != nil || len(items) > 10000 {
		return nil, errors.New("invalid_import")
	}
	return items, nil
}

func (g *Game) importCmd(ctx context.Context, tx pgx.Tx, cmd string, chat int64, outs *[]telegram.Out) error {
	items, err := g.importData()
	if err != nil {
		*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_empty")})
		return nil
	}
	if cmd == "/import_preview" {
		fresh, dup := 0, 0
		for _, it := range items {
			var exists bool
			if err := tx.QueryRow(ctx, `select exists(select 1 from pub_revision where game_id=1 and msg_id=$1)`, it.MsgID).Scan(&exists); err != nil {
				return err
			}
			if exists {
				dup++
				metrics.ImportMessages.WithLabelValues("duplicate").Inc()
			} else {
				fresh++
				metrics.ImportMessages.WithLabelValues("new").Inc()
			}
		}
		*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_preview", menus.Data{"New": fresh, "Duplicate": dup})})
		return nil
	}
	audit.Command(0, chat, 0, g.Config.Admin, 0, cmd, "applied", map[string]any{"items": len(items)})
	count := 0
	for _, it := range items {
		if err := g.appendPost(ctx, tx, Post{ID: it.MsgID, User: it.Author, Body: it.Text, Origin: "import", Sent: it.Date}); err != nil {
			return err
		}
		count++
	}
	*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_done", menus.Data{"Count": count})})
	return nil
}

func (g *Game) callback(ctx context.Context, tx pgx.Tx, u telegram.Update, edits *[]telegram.Out) error {
	if u.Callback == "" {
		return nil
	}
	var command string
	var version int64
	err := tx.QueryRow(ctx, `delete from action where token=$1::uuid and user_id=$2 and chat_id=$3 and expires_at>now()
		returning command,version`, u.Callback, u.User, u.Chat).Scan(&command, &version)
	if err != nil {
		return nil
	}
	if version != g.configVersion(ctx, tx) {
		menu := g.mainMenu(ctx, tx, u.User, u.Chat, u.ID)
		menu.Text = menus.Text("action_invalid") + "\n" + menu.Text
		*edits = append(*edits, menu)
		return nil
	}
	outs, err := g.runAction(ctx, tx, u, command)
	if err != nil {
		return err
	}
	*edits = append(*edits, outs...)
	return nil
}
