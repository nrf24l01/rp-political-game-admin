package game

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	audit "github.com/nrf24l01/rp-political-game-admin/internal/audit"
	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
)

func uiExpire() time.Time { return time.Now().Add(time.Hour) }

// bindWar implements /bind_war in a group topic: one command binds the
// battle topic reliably for a trusted host, replays the buffered messages
// and keeps every later input assigned. The two countries are decided from
// trusted evidence only — the topic title and the full history of real
// authors of the round (their real assignments and the historical sender
// tags they arrived with). Nothing is guessed when the evidence conflicts:
// the initiator picks the sides in a private wizard. The group never sees
// the wizard or the draft; when the initiator has no DM with the bot, the
// only group reply is the /start hint.
func (g *Game) bindWar(ctx context.Context, tx pgx.Tx, m telegram.Message, outs *[]telegram.Out) error {
	// Idempotent: an already bound topic keeps its sides. Only missing
	// sides are filled from trusted evidence, never overwritten.
	existing, err := g.battle(ctx, tx, m.Thread)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil {
		undecided := false
		if existing.PartyA == "" || existing.PartyB == "" {
			title := firstNonEmptyStr(m.Topic, func() string { t, _ := g.repo.ThreadTitle(ctx, tx, m.Thread); return t }())
			if a, b, ok, derr := g.autoParties(ctx, tx, m.Thread, title); derr != nil {
				return derr
			} else if ok {
				if err := g.repo.UpdateParties(ctx, tx, m.Thread, a, b); err != nil {
					return err
				}
				// The binding host keeps the round: a later auto-
				// determination offers the «Рассчитать» button to them.
				if err := g.repo.SetBattleInitiator(ctx, tx, m.Thread, existing.Round, m.User); err != nil {
					return err
				}
			} else {
				undecided = true
			}
		}
		// A frozen round is already cut: a repeated bind changes nothing.
		if existing.Status != "open" {
			g.bindWarDM(ctx, tx, m.User, m, outs)
			return nil
		}
		// Every bind replays the buffer and redistributes still-unknown
		// inputs of the open round: a player assigned after the fact gets
		// their messages counted. A bound side is never touched.
		if err := g.moveBuffer(ctx, tx, m.Thread); err != nil {
			return err
		}
		if _, err := g.redistributeUnknown(ctx, tx, m.Thread); err != nil {
			return err
		}
		// Undecided sides are never presented as a success: the wizard
		// reopens for the initiator, in their DM only.
		if undecided {
			return g.startBindWizard(ctx, tx, m.User, m, outs)
		}
		if !g.bindWarDM(ctx, tx, m.User, m, outs) {
			// No DM with the initiator: the /start hint is the only reply.
			g.reply(outs, m, menus.Text("bind_war_dm_hint"))
		}
		return nil
	}

	// The topic title travels on every message (forum_topic_created in
	// the reply chain); the stored name is only a fallback.
	title := firstNonEmptyStr(m.Topic, func() string { t, _ := g.repo.ThreadTitle(ctx, tx, m.Thread); return t }())
	a, b, ok, derr := g.autoParties(ctx, tx, m.Thread, title)
	if derr != nil {
		return derr
	}
	row, err := g.registerThread(ctx, tx, m.Thread, a, b)
	if err != nil {
		return err
	}
	_ = g.repo.PutThreadName(ctx, tx, m.Thread, firstNonEmptyStr(m.Topic, title), true)
	if err := g.moveBuffer(ctx, tx, m.Thread); err != nil {
		return err
	}
	// The binding host owns the round until the freeze: auto-determination
	// offers the «Рассчитать» button to them, in their DM only.
	if err := g.repo.SetBattleInitiator(ctx, tx, m.Thread, row.Round, m.User); err != nil {
		return err
	}
	if ok {
		g.reply(outs, m, menus.Text("battle_registered", menus.Data{
			"No": row.No, "PartyA": row.PartyA, "PartyB": row.PartyB, "Round": row.Round}))
		if !g.bindWarDM(ctx, tx, m.User, m, outs) {
			g.reply(outs, m, menus.Text("bind_war_dm_hint"))
		}
		audit.Command(m.User, m.Chat, m.Thread, m.User, m.ID, "bind_war", "applied",
			map[string]any{"thread": m.Thread, "parties": a + "/" + b})
		return nil
	}
	// The sides stay undecided; a later message still resolves them (see
	// tryAutoParties). No group announcement beyond the wizard path: the
	// DM gets the wizard, a missing DM gets only the /start hint.
	if err := g.startBindWizard(ctx, tx, m.User, m, outs); err != nil {
		return err
	}
	audit.Command(m.User, m.Chat, m.Thread, m.User, m.ID, "bind_war", "registered",
		map[string]any{"thread": m.Thread, "parties": " undecided"})
	return nil
}

// autoParties glue: the sides come from the whole author history of the
// topic, one decisive call.
func (g *Game) autoParties(ctx context.Context, tx pgx.Tx, thread int64, title string) (string, string, bool, error) {
	return g.battles.AutoParties(ctx, tx, thread, title)
}

// tryAutoParties resolves still-undecided sides from the full history of
// real authors of the round and, once two sides are decided, redistributes
// the stored unknown inputs of the open round to them and offers the
// «Рассчитать» button to the round's host in their DM — no repeated
// /bind_war needed. A stale wizard is dropped; a conflict never guesses
// and never overwrites.
func (g *Game) tryAutoParties(ctx context.Context, tx pgx.Tx, thread int64, m telegram.Message, outs *[]telegram.Out) error {
	b, err := g.battle(ctx, tx, thread)
	if err != nil || (b.PartyA != "" && b.PartyB != "") {
		return err
	}
	title := firstNonEmptyStr(m.Topic, func() string { t, _ := g.repo.ThreadTitle(ctx, tx, thread); return t }())
	a, bb, ok, err := g.autoParties(ctx, tx, thread, title)
	if err != nil || !ok {
		return err
	}
	if err := g.repo.UpdateParties(ctx, tx, thread, a, bb); err != nil {
		return err
	}
	if _, err := g.redistributeUnknown(ctx, tx, thread); err != nil {
		return err
	}
	// A stale side-choice wizard must not survive the decision.
	if err := g.repo.ClearUIFlowThread(ctx, tx, "bindwar", thread); err != nil {
		return err
	}
	// The private status with the button goes to the round's host only.
	if host, err := g.repo.BattleInitiator(ctx, tx, thread, b.Round); err == nil && host != 0 {
		g.bindWarDM(ctx, tx, host, telegram.Message{Chat: -1, Thread: thread}, outs)
	}
	return nil
}

// redistributeUnknown reassigns stored unknown inputs of the round through
// the real assignments and the stored historical tags of their authors.
func (g *Game) redistributeUnknown(ctx context.Context, tx pgx.Tx, thread int64) (int, error) {
	return g.battles.RedistributeUnknown(ctx, tx, thread)
}

// wizardCountries is the dynamic catalog: every stored country entry (the
// scenario seed plus host-created titles), stable order.
func (g *Game) wizardCountries(ctx context.Context, tx pgx.Tx) []string {
	list, err := g.repo.CountryList(ctx, tx)
	if err != nil {
		return nil
	}
	codes := make([]string, 0, len(list))
	for _, c := range list {
		codes = append(codes, c.Code)
	}
	return codes
}

// bindWizard renders one side-choice step of the /bind_war wizard from the
// dynamic catalog.
func (g *Game) bindWizard(ctx context.Context, tx pgx.Tx, user, chat, edit int64, st uiState) telegram.Out {
	exclude := st.Data["a"]
	var btnRows [][]uiButton
	var row []uiButton
	for _, code := range g.wizardCountries(ctx, tx) {
		if code == exclude {
			continue
		}
		row = append(row, uiButton{text: code, command: "bindwar:" + st.Step + ":" + code})
		if len(row) == 4 {
			btnRows = append(btnRows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		btnRows = append(btnRows, row)
	}
	btnRows = append(btnRows, []uiButton{btn("btn_cancel", "flow:cancel")})
	text := menus.Text("bind_war_wizard", menus.Data{"Step": st.Step, "A": exclude})
	return g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)
}

// startBindWizard saves the wizard state and sends the first side prompt to
// the initiator's DM. Without a known DM the wizard never appears in the
// group: the only reply is the /start hint.
func (g *Game) startBindWizard(ctx context.Context, tx pgx.Tx, user int64, m telegram.Message, outs *[]telegram.Out) error {
	thread := strconv.FormatInt(m.Thread, 10)
	if err := g.saveUI(ctx, tx, user, uiState{Flow: "bindwar", Step: "a",
		Data: map[string]string{"thread": thread}, Expires: uiExpire()}); err != nil {
		return err
	}
	dm, err := g.repo.AdminHostDM(ctx, tx, user)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if dm == 0 || dm == m.Chat {
		g.reply(outs, m, menus.Text("bind_war_start_hint"))
		return nil
	}
	st := uiState{Flow: "bindwar", Step: "a", Data: map[string]string{"thread": thread}, Expires: uiExpire()}
	*outs = append(*outs, g.bindWizard(ctx, tx, user, dm, 0, st))
	return nil
}

// bindWarDM sends the initiator's private status with the «Рассчитать»
// button: the freeze needs no further command. Only the initiator's own DM
// receives it, never another host, never the group. Without the
// initiator's DM the caller falls back to the /start hint.
func (g *Game) bindWarDM(ctx context.Context, tx pgx.Tx, user int64, m telegram.Message, outs *[]telegram.Out) bool {
	row, err := g.battle(ctx, tx, m.Thread)
	if err != nil {
		return false
	}
	dm, err := g.repo.AdminHostDM(ctx, tx, user)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false
	}
	if dm == 0 || dm == m.Chat {
		return false
	}
	text := menus.Text("bind_war_dm", menus.Data{
		"No": row.No, "Round": row.Round, "PartyA": row.PartyA, "PartyB": row.PartyB, "Status": row.Status})
	*outs = append(*outs, g.buttonsOut(ctx, tx, user, dm, 0, text, [][]uiButton{
		{btn("btn_resolve", fmt.Sprintf("battle:%d:resolve", row.No))},
	}))
	return true
}
