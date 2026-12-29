package game

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	telegram "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
)

// War chronicle intake. One topic is one conflict: an ordinary post of a
// bound topic is one dated event of the general chronicle, linked to the
// conflict exactly once, and — while the conflict is live — also the
// author's вводная. The date verdict comes from the probe that ran before
// the game-locked transaction; nothing without a verified date is ever
// written.

// warBufferProbeTimeout bounds the whole batch of buffered-date probes at
// bind time: the probes run over the request/reply subject outside the
// game-locked transaction and never hang it.
const warBufferProbeTimeout = 2 * time.Minute

// warBindCandidate reports, read-only, whether one update is a /bind_war
// command that may need the buffered messages dated. Authorization and the
// correct group are repeated inside the bind itself; here they only keep
// the model out of the loop for anything that is not an authorized bind.
func (g *Game) warBindCandidate(m telegram.Message) bool {
	return !m.Bot && !m.Private && !m.Service && m.Thread > 0 &&
		g.IsAdmin(m.User) && stripBotCommand(firstToken(m.Text)) == "/bind_war"
}

// probeBufferedWarPosts reads the private buffer of one topic and resolves
// the signature date of every message OUTSIDE the game-locked transaction.
// Before the bind nothing is ever sent to the model: the probes run only
// for an authorized bind of a game-group topic, under a bounded deadline.
// A probe failure keeps the message buffered — nothing is lost, the next
// authorized bind retries it.
func (g *Game) probeBufferedWarPosts(ctx context.Context, u telegram.Update) []postgres.WarBuffered {
	m := u.Message
	if g.dateProbe == nil || !g.warBindCandidate(m) {
		return nil
	}
	chat, events, err := g.repo.Binding(ctx, g.DB)
	if err != nil || chat == 0 || m.Chat != chat || m.Thread == events {
		return nil
	}
	items, err := g.repo.BufferedWarItems(ctx, g.DB, m.Thread)
	if err != nil || len(items) == 0 {
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, warBufferProbeTimeout)
	defer cancel()
	out := make([]postgres.WarBuffered, 0, len(items))
	for _, it := range items {
		day, perr := g.dateProbe(pctx, it.Body)
		out = append(out, postgres.WarBuffered{Item: it, Day: day, Err: perr})
	}
	return out
}

// appendWarPost is the atomic intake of one accepted public post of a bound
// conflict topic: one appendPost(Dated:true), the conflict link and the
// author's вводная in one transaction. The author's country follows the
// player rules — the host's assignment and tag count as a player's, his
// powers never turn the post into an arbiter decision, and a country
// outside the conflict never commands. A frozen round still takes the
// event and the link; only the вводная is refused, with the existing
// reason. A closed conflict never reaches this path at all.
func (g *Game) appendWarPost(ctx context.Context, tx pgx.Tx, p postgres.WarPost, outs *[]telegram.Out) error {
	origin := "player"
	if g.IsAdmin(p.User) {
		origin = "admin"
	}
	country := ""
	if p.Tag != "" {
		if c, err := g.resolveAuthorTag(ctx, tx, p.User, p.Tag, p.AuthorName); err == nil && c != "" {
			country = c
		}
	}
	if err := g.appendPost(ctx, tx, Post{ID: p.Msg, User: p.User, Update: p.Update, Body: p.Body,
		Origin: origin, Country: country, Sent: p.Sent, Edited: p.Edited, SenderTag: p.Tag,
		Day: p.Day, Dated: true}); err != nil {
		return err
	}
	if err := g.repo.LinkWarPost(ctx, tx, p.Thread, p.Msg); err != nil {
		return err
	}
	var err error
	for i, part := range splitSides(p.Body) {
		// The host is a participant like any player: no explicit side, no
		// arbiter override; his marking of a foreign side falls through to
		// his own country or to unknown.
		if perr := g.appendPart(ctx, tx, p.Thread, p.Msg, p.User, part.side, part.text,
			p.Sent, p.Edited, p.Update, i, p.Tag, false); perr != nil {
			err = perr
			break
		}
	}
	switch {
	case err == nil:
		// A later message still resolves undecided sides.
		m := telegram.Message{ID: p.Msg, Chat: -100, Thread: p.Thread, Topic: p.Topic, User: p.User, Tag: p.Tag}
		return g.tryAutoParties(ctx, tx, p.Thread, m, outs)
	case errors.Is(err, ErrRoundFrozen):
		// A frozen round is a user-visible state, not a successful save of
		// the вводная; the event and the link stand.
		if b, berr := g.battle(ctx, tx, p.Thread); berr == nil {
			*outs = append(*outs, telegram.Out{Chat: p.Chat, Thread: p.Thread,
				Text: menus.Text("round_frozen", menus.Data{"Round": b.Round})})
		}
		return nil
	default:
		return err
	}
}

// applyWarBuffer replays the buffered messages of a just-bound conflict as
// dated events, conflict links and вводные, atomically with the bind.
// Only accepted posts leave the buffer: a message whose probe failed or
// found no date stays buffered and is retried by the next authorized bind.
func (g *Game) applyWarBuffer(ctx context.Context, tx pgx.Tx, chat, thread int64, items []postgres.WarBuffered, outs *[]telegram.Out) error {
	for _, it := range items {
		if it.Err != nil || !validEventDay(it.Day) {
			continue
		}
		p := postgres.WarPost{Chat: chat, Thread: thread, Msg: it.Item.Msg, User: it.Item.Author,
			Update: it.Item.Update, Body: it.Item.Body, Tag: it.Item.SenderTag,
			Sent: it.Item.Sent, Edited: it.Item.Edited, Day: it.Day}
		if err := g.appendWarPost(ctx, tx, p, outs); err != nil {
			return err
		}
		if err := g.repo.DeleteBufferedWarItem(ctx, tx, thread, it.Item.Msg); err != nil {
			return err
		}
	}
	return nil
}
