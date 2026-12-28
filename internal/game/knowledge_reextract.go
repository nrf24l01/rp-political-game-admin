package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// KnowledgeReextract re-runs, on an explicit host action only, the extraction
// of the accepted posts of one country that the current generation left
// completely unsolved: no effects at all, at least one unresolved quote and
// no manual correction (a corrected post is already exactly what the host
// wants). Nothing else in the game is touched:
//   - the source posts, their revisions and the whole effect_set history stay
//     byte-identical: only new-generation rows are appended, old ones are
//     never rewritten;
//   - every other post of the chronicle is replayed through the ordinary
//     chronicle.Apply path from its stored extraction of the previous
//     generation — the model is NOT asked again for them;
//   - only the selected posts enter the standard extract queue, in their
//     chronological positions, with Notify off: no reaction is ever sent;
//   - the snapshot is published by the last queued job, exactly like a
//     regular rebuild, so no partial world state is ever observable.
//
// The projection is a strict fold over the chronicle, so a re-extraction is
// only possible without data loss when the selected posts form the last
// contiguous tail of active posts: everything before the first selected post
// is replayed synchronously, the tail itself is queued in order. If any post
// after the first selected one does not qualify (or a selected post sits in
// the middle of the chronicle), the call is refused — nothing is changed and
// nothing is lost; the host sees why.
//
// Guards: the game row lock (transaction), head==ready (no pending extract of
// the live generation) and the optimistic version (the current generation the
// host saw).
func (g *Game) KnowledgeReextract(ctx context.Context, req web.KnowledgeReextractRequest) (any, error) {
	country := normalizeCountry(req.Country)
	if country == "" || req.Version <= 0 {
		return nil, errUser("укажите страну и текущую версию")
	}
	queued := 0
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		// No unfinished extract of the live generation may be in flight:
		// otherwise the replay basis (ready==head means every active post of
		// the current generation has its stored result) is not guaranteed.
		c, err := g.repo.Counters(ctx, tx)
		if err != nil {
			return err
		}
		if c.Ready != c.Head {
			return errUser("дождитесь завершения текущей очереди разбора")
		}
		gen, err := g.repo.GameGeneration(ctx, tx)
		if err != nil {
			return err
		}
		if gen != req.Version {
			return errUser("версия изменилась: список уже пересобран, обновите страницу")
		}
		posts, err := g.repo.ActivePostsInOrder(ctx, tx)
		if err != nil {
			return err
		}
		targets, err := g.repo.UnextractedPosts(ctx, tx, country)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			return errUser("нет подходящих неразобранных событий этой страны")
		}
		selected := make(map[int64]bool, len(targets))
		for _, t := range targets {
			selected[t.Msg] = true
		}
		// Tail restriction: the first selected post must open the last
		// contiguous run of selected posts. Anything after it that does not
		// qualify makes the replay impossible without a model call — refuse.
		firstSelected := -1
		for i, p := range posts {
			if selected[p.Msg] {
				firstSelected = i
				break
			}
		}
		for _, p := range posts[firstSelected:] {
			if !selected[p.Msg] {
				return errUser("неразобранные события этой страны не образуют хвост хроники: после них есть обработанные посты")
			}
		}
		// The replay material of every kept post, read BEFORE the generation
		// moves: the newest stored result of each revision.
		kept := make(map[int64]*pb.Extraction, len(posts))
		for _, p := range posts {
			if selected[p.Msg] {
				continue
			}
			raw, unresolved, err := g.repo.LatestEffectSetAny(ctx, tx, p.Msg, p.Rev)
			if errors.Is(err, pgx.ErrNoRows) {
				return errUser(fmt.Sprintf("нет сохранённого разбора для E%d.%d", p.Msg, p.Rev))
			}
			if err != nil {
				return err
			}
			var effects []domain.Effect
			if err = json.Unmarshal(raw, &effects); err != nil {
				return err
			}
			var unres []string
			if err = json.Unmarshal(unresolved, &unres); err != nil {
				return err
			}
			x := pb.Extraction{Unresolved: unres}
			for _, e := range effects {
				x.Effects = append(x.Effects, &pb.Effect{Subject: e.Subject, Key: e.Key, Value: e.Value, Op: e.Op, At: e.At, Quote: e.Quote})
			}
			kept[p.Msg] = &x
		}
		head := c.Head
		newGen, err := g.repo.BumpGeneration(ctx, tx)
		if err != nil {
			return err
		}
		// The head moves one step, exactly like a correction: the snapshot of
		// the new generation is published under a fresh sequence number by the
		// last queued job, and the ready gate stays closed until then.
		head, _, err = g.repo.AdvanceHead(ctx, tx)
		if err != nil {
			return err
		}
		if err = g.repo.SupersedeExtractJobs(ctx, tx); err != nil {
			return err
		}
		initial, err := json.Marshal(projection{World: g.Scenario.Initial(), Sources: map[string]int64{}})
		if err != nil {
			return err
		}
		if err = g.repo.InsertProjection(ctx, tx, newGen, initial); err != nil {
			return err
		}
		// The snapshot is published by the last queued job, exactly like a
		// regular rebuild; replayed posts never publish one.
		lastQueued := -1
		for i, p := range posts {
			if selected[p.Msg] {
				lastQueued = i
			}
		}
		for i, p := range posts {
			pos := int64(i + 1)
			if selected[p.Msg] {
				meta := Meta{Msg: p.Msg, Rev: p.Rev, Day: p.Day, Position: pos}
				if i == lastQueued {
					meta.Target = head
				}
				if _, err = g.enqueue(ctx, tx, bus.Extract, fmt.Sprintf("E%d.%d", p.Msg, p.Rev), newGen,
					&pb.Versions{Snapshot: uint64(pos - 1), InputRevision: uint64(p.Rev)}, meta,
					time.Now().Add(7*24*time.Hour)); err != nil {
					return err
				}
				queued++
				continue
			}
			// Replay: the stored extraction of the previous generation goes
			// through the ordinary Apply path — validation, projection,
			// effect_set of the new generation. Notify stays off, so the
			// returned after() hook is always nil and no reaction is sent.
			x := kept[p.Msg]
			r := &Run{Generation: newGen, Meta: Meta{Msg: p.Msg, Rev: p.Rev, Day: p.Day, Position: pos}}
			if _, err = g.apply(ctx, tx, r, &pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: x}}); err != nil {
				return err
			}
		}
		audit.Command(0, 0, 0, g.webHost(ctx), 0, "knowledge_reextract", "queued",
			map[string]any{"country": country, "queued": queued, "generation": newGen})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "queued": queued}, nil
}
