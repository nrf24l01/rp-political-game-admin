package game

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/nrf24l01/rp-political-game-admin/internal/game/secrets"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/handlers"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
)

// Handle processes one Telegram update inside a single game-locked transaction.
// User text is never interpreted as an authorization token. Replies are recorded
// as delivery intents in that transaction and sent only after commit.
func (g *Game) Handle(ctx context.Context, u telegram.Update) error {
	if g.Messenger == nil {
		return errors.New("messenger_missing")
	}
	metrics.TelegramUpdates.WithLabelValues("received").Inc()
	// A local import file is read before the game lock, never inside it.
	var imp *importFile
	var impErr error
	if isImportCommand(u.Message.Text, u.Message.Private) {
		imp, impErr = g.readImport()
	}
	var outs, edits []telegram.Out
	// The date probe runs before the game lock: a model call never happens
	// inside the game-locked transaction. Only a candidate events post leaves
	// the process; the verdict is applied under the transaction below.
	probe := g.probeEventDate(ctx, u)
	// Buffered conflict chatter is dated only when this update is an
	// authorized /bind_war in a game-group topic: before the bind nothing
	// is sent to the model, and the probes run outside the game-locked
	// transaction under a bounded deadline.
	warBuf := g.probeBufferedWarPosts(ctx, u)
	duplicate := false
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		outs = nil
		edits = nil
		fresh, err := g.repo.MarkSeen(ctx, tx, g.Config.BotID, u.ID)
		if err != nil {
			return err
		}
		if !fresh {
			duplicate = true
			return nil
		}
		if err := g.route(ctx, tx, u, probe, warBuf, imp, impErr, &outs, &edits); err != nil {
			return err
		}
		items := make([]postgres.Intent, 0, len(outs)+len(edits))
		for _, out := range outs {
			items = append(items, postgres.Intent{Chat: out.Chat, Thread: out.Thread, ReplyTo: out.Reply, Edit: out.Edit, Body: out.Text, Buttons: intentButtons(out.Buttons)})
		}
		for _, out := range edits {
			items = append(items, postgres.Intent{Chat: out.Chat, Thread: out.Thread, ReplyTo: out.Reply, Edit: out.Edit, Body: out.Text, Buttons: intentButtons(out.Buttons)})
		}
		return g.repo.AddIntents(ctx, tx, g.Config.BotID, u.ID, items)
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
	// A callback is always answered, even when the action was refused, so the
	// client spinner stops. This is not a game action.
	if u.CallbackID != "" {
		if err := g.Messenger.Ack(ctx, u.CallbackID); err != nil {
			metrics.Error("telegram", "unknown")
		}
	}
	// Sending happens outside the transaction. A transport failure is recorded
	// as an intent outcome and never replays the game action.
	if err := g.deliverUpdate(ctx, u.ID); err != nil {
		metrics.Error("db", "internal")
		return err
	}
	return nil
}

// eventDateProbe carries the verdict of the date probe of one candidate
// events post. Probed is false when the message never reaches the events
// branch or when no resolver is installed.
type eventDateProbe struct {
	Probed bool
	Day    string
	Err    error
}

// eventDateMissingReply is the exact fixed answer to a post whose probe
// found no usable signature date. The post is never edited and never
// reacted to; the request names the repeat-by-edit path.
const eventDateMissingReply = "Не удалось распознать игровую дату. Отредактируйте сообщение и укажите дату в конце, например: 13.01.1936."

// eventDateProviderReply is the fixed answer when the date could not be
// verified at all (no probe ran, the provider failed): a retryable
// processing error, not the absence of a date. Telegram rejects an edit
// that does not change the text, so the request names a real change. The
// message is never edited by the bot itself.
const eventDateProviderReply = "Сейчас не удалось проверить игровую дату. Попробуйте чуть позже: измените текст исходного сообщения и сохраните его."

// probeEventDate resolves the signature date of one candidate events post
// before the game-locked transaction: a model call never runs inside it. Only
// a public group post of the events topic may leave the process — private,
// foreign, service, command, battle and known-duplicate texts are filtered by
// a read-only check first. Request/reply is synchronous per update, so an
// answer to an already corrected post, including a previously rejected edit,
// cannot arrive after the newer attempt.
func (g *Game) probeEventDate(ctx context.Context, u telegram.Update) eventDateProbe {
	m := u.Message
	if g.dateProbe == nil || u.CallbackID != "" || m.Bot || m.Private || m.Service ||
		!isProbeCandidateText(m.Text) {
		return eventDateProbe{}
	}
	candidate, seen, err := g.repo.PeekEventsPost(ctx, g.Config.BotID, m.Chat, m.Thread, u.ID)
	if err != nil {
		// The post cannot be classified: treat it as a retryable failure in
		// the events branch and never as a successful save.
		return eventDateProbe{Probed: true, Err: err}
	}
	if seen || !candidate {
		return eventDateProbe{}
	}
	day, perr := g.dateProbe(ctx, m.Text)
	return eventDateProbe{Probed: true, Day: day, Err: perr}
}

// isProbeCandidateText reports whether the text may leave the process for a
// date probe. A command never does — fresh or an edit of an older one:
// commands and service messages are not chronicle events, and Telegram
// rejects an edit that does not change the text, so a re-delivered edited
// command re-enters the same branch and is refused by the command-seen
// guard in route, never by a probe verdict. Probe decisions for a conflict
// topic are taken by the war intake itself.
func isProbeCandidateText(text string) bool {
	return !strings.HasPrefix(strings.TrimSpace(text), "/")
}

// validEventDay re-checks the calendar form of a recognized date.
func validEventDay(day string) bool {
	d, err := time.Parse("2006-01-02", day)
	return err == nil && d.Format("2006-01-02") == day
}

func (g *Game) route(ctx context.Context, tx pgx.Tx, u telegram.Update, probe eventDateProbe, warBuf []postgres.WarBuffered, imp *importFile, impErr error, outs, edits *[]telegram.Out) error {
	m := u.Message
	if u.CallbackID != "" {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "callback", "callback", "callback")
		return g.callback(ctx, tx, u, edits)
	}
	if m.Bot {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "bot", "", "ignored")
		return nil
	}
	// An edited_message arrives as a new update with a fresh update_id for the
	// same chat+message. The guard runs before any routing — private and
	// group alike, including /reg and /bind_events — so a command is applied
	// and confirmed once. Callbacks have no editable message body. A new
	// command (different text) on the same message still runs.
	if strings.HasPrefix(strings.TrimSpace(m.Text), "/") {
		command := commandName(m.Text)
		fresh, err := g.repo.MarkCommandSeen(ctx, tx, m.Chat, m.ID, command)
		if err != nil {
			return err
		}
		if !fresh {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "command", command, "edit_repeat_ignored")
			return nil
		}
	}
	if m.Private {
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "private", commandName(m.Text), "routed")
		return g.private(ctx, tx, m, imp, impErr, outs)
	}
	st, err := g.repo.State(ctx, tx)
	if err != nil {
		return err
	}
	chatID, events := st.Chat, st.Events
	if m.Service {
		// A topic is created or renamed through a service message; the
		// actual name is kept so /bind_war always binds by the current
		// title. Only the game group's own service messages count: a
		// foreign chat never writes anything. A rename overwrites the
		// stored name; a created name (also travelling in the reply chain
		// of old messages) fills a missing name only, so a stale
		// reply-chain name never clobbers a rename.
		if m.Topic != "" && m.Chat == chatID && m.Chat != 0 {
			_ = g.repo.PutThreadName(ctx, tx, m.Thread, m.Topic, m.TopicRenamed)
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "service", "", "topic_name")
		} else if m.Chat != chatID {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "service", "", "foreign")
		} else {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "service", "", "ignored")
		}
		return nil
	}
	cmd := stripBotCommand(firstToken(m.Text))
	if g.IsAdmin(m.User) {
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
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "group", commandName(m.Text), "command")
		return g.groupCommand(ctx, tx, m, events, warBuf, outs)
	}
	if m.Unsupported && m.Text == "" {
		m.Text = "[media]"
	}
	if strings.TrimSpace(m.Text) == "" {
		return nil
	}
	// A registered battle accepts inputs only while its war is open.
	battle, battleErr := g.battle(ctx, tx, m.Thread)
	if battleErr != nil && !errors.Is(battleErr, pgx.ErrNoRows) {
		// A database failure is not "no battle": never index this text as an event.
		return battleErr
	}
	if battleErr == nil {
		// A closed conflict accepts nothing and writes nothing globally:
		// no probe verdict is applied, no event, no link, no input.
		if battle.Status == "closed" {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "war", "", "closed_ignored")
			return nil
		}
		// The probe verdict decides the fate of the post, exactly like the
		// events branch: no record without a verified signature date. A
		// post that was never probed (no resolver, no verdict) is a
		// retryable processing failure and asks for the repeat-by-edit
		// retry; a probed post without a date gets the fixed refusal.
		if !probe.Probed {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "war", "", "date_unverified")
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: eventDateProviderReply})
			return nil
		}
		if probe.Err != nil {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "war", "", "date_provider")
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: eventDateProviderReply})
			return nil
		}
		// Durable watermark (chat, msg): the claim runs before the verdict,
		// so an answer of an outdated attempt never wins.
		fresh, err := g.repo.ClaimEventDate(ctx, tx, m.Chat, m.ID, u.ID, probe.Day)
		if err != nil {
			return err
		}
		if !fresh {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "war", "", "stale_attempt_ignored")
			return nil
		}
		if !validEventDay(probe.Day) {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "war", "", "date_missing")
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: eventDateMissingReply})
			return nil
		}
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "war", "", "public_post")
		// One dated event, the conflict link and the author's вводная, all
		// atomically: the host's assignment and tags count as a player's, a
		// country outside the conflict never commands.
		return g.appendWarPost(ctx, tx, postgres.WarPost{Chat: m.Chat, Thread: m.Thread,
			Msg: m.ID, User: m.User, Update: u.ID, Body: m.Text, Tag: m.Tag,
			AuthorName: m.AuthorName, Sent: m.Sent, Edited: m.Edited, Topic: m.Topic, Day: probe.Day}, outs)
	}
	if m.Thread == events && events != 0 {
		// The probe verdict decides the fate of the post. A post that was
		// never probed is never recorded: an events post without a verified
		// date has no place in the chronicle.
		if !probe.Probed {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "events", "", "date_unverified")
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: eventDateProviderReply})
			return nil
		}
		if probe.Err != nil {
			// A provider failure is a retryable processing error, not the
			// absence of a date. Telegram rejects an edit without changes, so
			// the repeat request names a real change of the text.
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "events", "", "date_provider")
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: eventDateProviderReply})
			return nil
		}
		// Durable watermark (chat, msg): the claim runs before the verdict.
		// A newer rejected edit also supersedes an older valid one: an
		// answer of an outdated attempt — a redelivery, a retry or an
		// edit Telegram has since superseded, including a previously
		// rejected one — is never applied on top of a newer update.
		fresh, err := g.repo.ClaimEventDate(ctx, tx, m.Chat, m.ID, u.ID, probe.Day)
		if err != nil {
			return err
		}
		if !fresh {
			// A stale claim leaves the chronicle untouched.
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "events", "", "stale_attempt_ignored")
			return nil
		}
		if !validEventDay(probe.Day) {
			audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "events", "", "date_missing")
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: eventDateMissingReply})
			return nil
		}
		origin := "player"
		if g.IsAdmin(m.User) {
			origin = "admin"
		}
		// The post is linked to the author's country when one is bound.
		postCountry := ""
		if m.Tag != "" {
			// Recognition of the author's tag: an exact country name (stored
			// catalog or the historical dictionary) creates the country if
			// missing and binds the author. Manual bindings, an existing
			// owner and position-like tags are never overridden. Failures
			// never block the post.
			if authorCountry, err := g.resolveAuthorTag(ctx, tx, m.User, m.Tag, m.AuthorName); err == nil && authorCountry != "" {
				postCountry = authorCountry
			}
		}
		audit.Update(u.ID, m.Chat, m.Thread, m.User, m.ID, "events", "", "public_post")
		return g.appendPost(ctx, tx, Post{ID: m.ID, User: m.User, Update: u.ID, Body: m.Text, Origin: origin, Country: postCountry, Sent: m.Sent, Edited: m.Edited, SenderTag: m.Tag, Day: probe.Day, Dated: probe.Probed})
	}
	if m.Thread <= 0 {
		return nil
	}
	excluded, err := g.repo.IsExcludedThread(ctx, tx, m.Thread)
	if err != nil {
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
	return g.repo.PutBuffer(ctx, tx, m.Thread, m.ID, m.User, m.Tag, m.Text, m.Sent, edited, expires, u.ID)
}

func (g *Game) reply(out *[]telegram.Out, m telegram.Message, text string) {
	*out = append(*out, telegram.Out{Chat: m.Chat, Thread: m.Thread, Reply: m.ID, Text: text})
}

func (g *Game) groupCommand(ctx context.Context, tx pgx.Tx, m telegram.Message, events int64, warBuf []postgres.WarBuffered, outs *[]telegram.Out) error {
	fields := strings.Fields(m.Text)
	if len(fields) == 0 {
		return nil
	}
	cmd := fields[0]
	if i := strings.Index(cmd, "@"); i >= 0 {
		cmd = cmd[:i]
	}
	isAdmin := g.IsAdmin(m.User)
	switch cmd {
	case "/reg":
		g.reply(outs, m, menus.Text("forbidden"))
		return nil
	case "/bind_events":
		if !isAdmin {
			g.reply(outs, m, menus.Text("bind_only_admin"))
			return nil
		}
		topic, _ := g.repo.ThreadTitle(ctx, tx, m.Thread)
		title := m.Title
		if err := g.repo.SetEventsThread(ctx, tx, m.Thread); err != nil {
			return err
		}
		g.reply(outs, m, menus.Text("bound_events", menus.Data{"Topic": topic, "Title": title}))
		if st, err := g.repo.State(ctx, tx); err == nil && st.AdminDM != 0 {
			*outs = append(*outs, telegram.Out{Chat: st.AdminDM, Text: menus.Text("bound_events", menus.Data{"Topic": topic, "Title": title})})
		}
		g.addEvent(ctx, tx, events, m)
		return nil
	case "/status":
		if m.Reply == 0 {
			g.reply(outs, m, menus.Text("need_reply"))
			return nil
		}
		rev, err := g.repo.LastRevision(ctx, tx, m.Reply)
		if err != nil {
			return err
		}
		if rev == 0 {
			g.reply(outs, m, menus.Text("status_saved"))
			return nil
		}
		changes, unresolved, _ := g.repo.EffectCounts(ctx, tx, m.Reply, rev)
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
		if m.Thread == events && events != 0 {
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
			g.reply(outs, m, menus.Text("war_registered", menus.Data{"PartyA": row.PartyA, "PartyB": row.PartyB, "Title": m.Topic}))
			return nil
		}
		// /check and /resolve share one handler; they never touch the
		// events branch and never run without a topic. A topic already
		// bound through /bind_war is never re-drained here: the war
		// intake owns its buffer and the undated or rejected messages
		// stay for the next authorized bind — only the legacy
		// registration path below replays the raw buffer.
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
			if err != nil {
				return err
			}
			if err := g.moveBuffer(ctx, tx, m.Thread); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		switch row.Status {
		case "open":
			if _, err := g.freezeRound(ctx, tx, m.Thread, m.User); err != nil {
				if err.Error() == "already_running" {
					// A calculation in flight is never an error: the
					// initiator's DM learns it explicitly.
					if dm, e := g.repo.AdminHostDM(ctx, tx, m.User); e == nil && dm != 0 {
						*outs = append(*outs, telegram.Out{Chat: dm, Text: menus.Text("check_running")})
					}
					return nil
				}
				if err.Error() == "no_inputs" {
					if st, e := g.repo.State(ctx, tx); e == nil && st.AdminDM != 0 {
						*outs = append(*outs, telegram.Out{Chat: st.AdminDM, Text: menus.Text("check_no_inputs")})
					}
					return nil
				}
				// A party-less freeze is refused where the command was
				// given: the host must see why nothing started.
				if err.Error() == "no_parties" {
					g.reply(outs, m, menus.Text("check_no_parties"))
					if st, e := g.repo.State(ctx, tx); e == nil && st.AdminDM != 0 && st.AdminDM != m.Chat {
						*outs = append(*outs, telegram.Out{Chat: st.AdminDM, Text: menus.Text("check_no_parties")})
					}
					return nil
				}
				return err
			}
		case "frozen":
			if _, err := g.rerunRound(ctx, tx, m.Thread, m.User); err != nil {
				if err.Error() != "already_running" {
					return err
				}
				if dm, e := g.repo.AdminHostDM(ctx, tx, m.User); e == nil && dm != 0 {
					*outs = append(*outs, telegram.Out{Chat: dm, Text: menus.Text("check_running")})
				}
			}
		}
		g.reply(outs, m, menus.Text("check_started"))
		return nil
	case "/bind_war":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		// A battle topic binds in its own group, never in the events
		// branch, never in another group, never without a topic.
		if m.Thread == events || m.Thread == 0 {
			return nil
		}
		return g.bindWar(ctx, tx, m, warBuf, outs)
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
		if err := g.appendBattleInput(ctx, tx, m.Thread, m.ID, m.User, side, text, m.Sent, nil, u64(m), true, ""); err != nil {
			if errors.Is(err, ErrSideConflict) {
				g.reply(outs, m, menus.Text("side_conflict"))
				return nil
			}
			g.reply(outs, m, menus.Text("invalid"))
			return nil
		}
		g.reply(outs, m, menus.Text("input_saved"))
		return nil
	case "/reconcile":
		if !isAdmin {
			g.reply(outs, m, menus.Text("resolve_only"))
			return nil
		}
		bound, err := g.repo.State(ctx, tx)
		if err != nil {
			return err
		}
		if m.Target == nil || m.Target.Chat != bound.Chat || m.Target.Thread != m.Thread {
			g.reply(outs, m, menus.Text("action_invalid"))
			return nil
		}
		target := m.Target
		// The real posted text, not a forgotten draft, becomes the source.
		origin := "import"
		if err := g.appendPost(ctx, tx, Post{ID: target.ID, Body: target.Text, Origin: origin, Sent: target.Sent, Day: ""}); err != nil {
			return err
		}
		if err := g.repo.ReconcileSent(ctx, tx, target.Text, m.Thread); err != nil {
			return err
		}
		g.reply(outs, m, menus.Text("reconcile_ok"))
		return nil
	case "/secret", "/note":
		g.reply(outs, m, menus.Text("secret_private"))
		*outs = append(*outs, telegram.Out{Chat: m.User, Text: menus.Text("secret_private")})
		return nil
	}
	return nil
}

func u64(m telegram.Message) int64      { return m.ID }
func stripBotCommand(cmd string) string { return handlers.StripBotSuffix(cmd) }

func (g *Game) groupChat(ctx context.Context, tx pgx.Tx) (int64, error) {
	st, err := g.repo.State(ctx, tx)
	return st.Chat, err
}

// registerGroup registers the forum/group (and, when sent inside a topic, that
// topic as the Events branch). Only a trusted host may call it.
func (g *Game) registerGroup(ctx context.Context, tx pgx.Tx, u telegram.Update, m telegram.Message, outs *[]telegram.Out, viaReg bool) error {
	if !g.IsAdmin(m.User) || m.Chat >= 0 {
		g.reply(outs, m, menus.Text("forbidden"))
		return nil
	}
	old, err := g.repo.State(ctx, tx)
	if err != nil {
		return err
	}
	oldChat, oldEvents := old.Chat, old.Events
	if oldChat != 0 && oldChat != m.Chat {
		// Moving the game to another group requires an explicit confirmed
		// migration of keys and deliveries; a silent overwrite is refused.
		g.reply(outs, m, menus.Text("group_change_unsupported"))
		return nil
	}
	events := oldEvents
	if m.Thread > 0 {
		events = m.Thread
	} else if oldChat != 0 && oldChat != m.Chat {
		events = 0
	}
	if err := g.repo.BindGroup(ctx, tx, m.Chat, events); err != nil {
		return err
	}
	if m.Thread > 0 {
		_ = g.repo.PutThreadName(ctx, tx, m.Thread, firstNonEmptyStr(m.Topic, "События"), true)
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
	dm, _ := g.repo.AdminDMLookup(ctx, tx)
	if dm != 0 && dm != m.Chat {
		*outs = append(*outs, telegram.Out{Chat: dm, Text: text})
	}
	audit.Command(u.ID, m.Chat, m.Thread, m.User, m.ID, commandName(m.Text), "applied", map[string]any{"group_registered": m.Chat, "events_thread": events})
	return nil
}

func firstNonEmptyStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func firstToken(text string) string { return handlers.FirstToken(text) }

func commandName(text string) string { return handlers.CommandName(text) }

func (g *Game) addEvent(ctx context.Context, tx pgx.Tx, thread int64, m telegram.Message) {
	_ = g.repo.PutThreadName(ctx, tx, thread, m.Topic, false)
}

func (g *Game) moveBuffer(ctx context.Context, tx pgx.Tx, thread int64) error {
	items, err := g.repo.BufferedMessages(ctx, tx, thread)
	if err != nil {
		return err
	}
	for _, r := range items {
		admin := g.IsAdmin(r.Author)
		for i, p := range splitSides(r.Body) {
			if err := g.appendPart(ctx, tx, thread, r.Msg, r.Author, p.side, p.text, r.Sent, r.Edited, r.Update, i, r.SenderTag, admin); err != nil {
				return err
			}
		}
	}
	return g.repo.DeleteBuffered(ctx, tx, thread)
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

func (g *Game) appendPart(ctx context.Context, tx pgx.Tx, thread, msg, author int64, side, body string, sent, edited time.Time, update int64, part int, historicalTag string, authorIsAdmin bool) error {
	b, err := g.battle(ctx, tx, thread)
	if err != nil {
		return err
	}
	if b.Status != "open" {
		return ErrRoundFrozen
	}
	// A non-empty incoming side is the marking the author typed ([A]/[B]
	// or /a, /b). Only the host may impose it: any other author — a
	// player of a battle party or of a third country alike — has his
	// typed marking dropped entirely, and the side is resolved from the
	// historical tag of the message and then the real assignment. The
	// historical tag of the message itself comes before the assignment: a
	// current getChatMember hint is never substituted into history.
	marked := side != ""
	if side != "" && !authorIsAdmin {
		side = ""
	}
	if side == "" && historicalTag != "" {
		if code, err := g.repo.TitleByTag(ctx, tx, strings.TrimPrefix(strings.TrimSpace(historicalTag), "@")); err == nil && code != "" {
			switch code {
			case b.PartyA:
				side = "A"
			case b.PartyB:
				side = "B"
			}
		}
	}
	if side == "" {
		if code, err := g.repo.InputAuthorCountry(ctx, tx, author); err == nil && code != "" {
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
	// Only the host's own side decision is explicit: a command or trusted
	// label (/a, /b, [A]/[B]) the host actually typed. A player's typed
	// label is never explicit, and neither is a side resolved
	// automatically (the assignment or the historical tag). Side=admin
	// (the admin's own вводная) is explicit by nature.
	explicit := side == "admin" || (marked && authorIsAdmin && side != "unknown")
	rev, err := g.repo.NextBattleInputRev(ctx, tx, thread, b.Round, msg)
	if err != nil {
		return err
	}
	if part > 0 {
		// The earlier parts of the same message were just recorded by the
		// same loop: the revision counter already counts them, so step
		// back onto the revision of the first part instead of opening a
		// new one (a fresh max(rev)+1 would hide the earlier parts from
		// BattleInputSnapshot, which keeps only the latest revision).
		rev--
	}
	st, err := g.repo.State(ctx, tx)
	if err != nil {
		return err
	}
	return g.repo.InsertBattlePart(ctx, tx, thread, b.Round, msg, rev, st.Chat, part, side, body, sent, edited, update, author, historicalTag, explicit)
}

func (g *Game) enqueueAnswer(ctx context.Context, tx pgx.Tx, chat, thread, user int64, body string) error {
	st, err := g.repo.State(ctx, tx)
	if err != nil {
		return err
	}
	head, day := st.Head, st.Day
	id := uuid.NewString()
	if err := g.repo.AddQuestion(ctx, tx, id, chat, thread, user, body); err != nil {
		return err
	}
	_, err = g.enqueueWithInput(ctx, tx, bus.Answer, id, id, 1, &pb.Versions{Snapshot: uint64(head)}, Meta{Day: day, Target: user, Thread: thread}, time.Now().Add(time.Hour))
	if err == nil {
		metrics.Questions.WithLabelValues("asked").Inc()
	}
	return err
}

func (g *Game) private(ctx context.Context, tx pgx.Tx, m telegram.Message, imp *importFile, impErr error, outs *[]telegram.Out) error {
	fields := strings.Fields(m.Text)
	if len(fields) == 0 {
		return nil
	}
	cmd := fields[0]
	isAdmin := g.IsAdmin(m.User)
	if !isAdmin {
		assistant, _ := g.repo.IsAssistant(ctx, tx, m.User)
		if assistant && cmd == "/secret" {
			isAdmin = true
		}
	}
	switch cmd {
	case "/assistant":
		if m.User != g.Config.Admin || len(fields) < 2 {
			// Only the primary owner manages assistants.
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		if err := g.repo.AddAssistant(ctx, tx, id); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("assistant_added")})
		return nil
	case "/reg":
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("reg_private")})
		return nil
	case "/start", "/menu":
		if isAdmin {
			// Every host keeps its own DM chat: a second host starting the
			// bot never overwrites the first one's chat. The legacy shared
			// admin_dm stays the primary owner's, set only by them.
			if m.User == g.Config.Admin {
				if current, err := g.repo.AdminDMLookup(ctx, tx); err == nil && current == 0 {
					*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("admin_started")})
				}
				_ = g.repo.SetAdminDM(ctx, tx, m.Chat)
			}
			if err := g.repo.UpsertAdminHost(ctx, tx, m.User, m.Chat); err != nil {
				return err
			}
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
		body, err := g.repo.PostBody(ctx, tx, msg, rev)
		if err != nil || !strings.Contains(body, quote) {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		x := domain.Extraction{Effects: []domain.Effect{{Subject: fields[3], Key: fields[4], Op: "set", Value: fields[5], Quote: quote}}}
		data, err := json.Marshal(x)
		if err != nil {
			return err
		}
		head, generation, err := g.repo.AdvanceHead(ctx, tx)
		if err != nil {
			return err
		}
		if err := g.repo.AddCorrection(ctx, tx, msg, rev, generation, data); err != nil {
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
		return g.importCmd(ctx, tx, cmd, m.Chat, m.User, imp, impErr, outs)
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
		res, err := g.assignPlayer(ctx, tx, m.User, fields[1], user)
		if err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text(assignErrorKey(err))})
			return nil
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("country_assigned", menus.Data{"Code": res.Code})})
		return nil
	case "/pause", "/resume":
		if !isAdmin || len(fields) < 2 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		active := cmd == "/resume"
		code := normalizeCountry(fields[1])
		if err := g.setCountryActive(ctx, tx, m.User, code, active); err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text(countryErrorKey(err))})
			return nil
		}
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
		if err := g.setScheduleEnabled(ctx, tx, m.User, true); err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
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
	var users []int64
	var codes []string
	until, body := "", ""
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
			codes = append(codes, up)
		default:
			if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
				users = append(users, n)
			}
		}
	}
	if body == "" || len(codes) == 0 {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	res, err := g.secrets.Create(ctx, tx, m.User, codes, users, until, body)
	if err != nil {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text(secretErrorKey(err))})
		return nil
	}
	*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("secret_saved", menus.Data{"Audience": secrets.AudienceNames(res.Audience), "Until": res.Until})})
	return nil
}

func (g *Game) createNote(ctx context.Context, tx pgx.Tx, m telegram.Message, args []string, outs *[]telegram.Out) error {
	if len(args) < 2 {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	no, err := strconv.ParseInt(strings.TrimPrefix(strings.ToUpper(args[0]), "B"), 10, 64)
	if err != nil {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
		return nil
	}
	if _, err := g.secrets.CreateNote(ctx, tx, m.User, no, strings.Join(args[1:], " ")); err != nil {
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text(secretErrorKey(err))})
		return nil
	}
	*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("note_saved")})
	return nil
}

func (g *Game) importCmd(ctx context.Context, tx pgx.Tx, cmd string, chat, user int64, imp *importFile, impErr error, outs *[]telegram.Out) error {
	if impErr != nil || imp == nil {
		*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_empty")})
		return nil
	}
	if cmd == "/import_preview" {
		fresh, duplicate, err := g.importPreview(ctx, tx, imp)
		if err != nil {
			return err
		}
		if err := g.repo.SaveImportPreview(ctx, tx, user, imp.Hash); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_preview", menus.Data{"New": fresh, "Duplicate": duplicate, "Hash": imp.Hash[:8]})})
		return nil
	}
	count, err := g.importCommit(ctx, tx, user, imp, imp.Hash)
	if errors.Is(err, ErrConflict) {
		*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_conflict")})
		return nil
	}
	if errors.Is(err, ErrImportChanged) {
		*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_changed")})
		return nil
	}
	if err != nil {
		return err
	}
	*outs = append(*outs, telegram.Out{Chat: chat, Text: menus.Text("import_done", menus.Data{"Count": count})})
	return nil
}

func secretErrorKey(err error) string {
	if errors.Is(err, secrets.ErrForbidden) {
		return "forbidden"
	}
	return "invalid"
}

func (g *Game) callback(ctx context.Context, tx pgx.Tx, u telegram.Update, edits *[]telegram.Out) error {
	if u.Callback == "" {
		return nil
	}
	act, err := g.repo.TakeAction(ctx, tx, u.Callback, u.User, u.Chat)
	if err != nil {
		return nil
	}
	command, version := act.Command, act.Version
	if version != g.configVersion(ctx, tx) {
		menu := g.mainMenu(ctx, tx, u.User, u.Chat, u.Message.ID)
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
