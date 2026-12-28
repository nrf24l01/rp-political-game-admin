package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// KnowledgeEffects lists extract results of the current generations, grouped
// by the public revision they came from. Read-only: nothing here touches the
// projection or the Telegram transport.
func (g *Game) KnowledgeEffects(ctx context.Context, f web.KnowledgeFilter) (any, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	var rows []postgres.EffectRow
	var version int64
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		if version, e = g.repo.GameGeneration(ctx, tx); e != nil {
			return e
		}
		rows, e = g.repo.KnowledgeEffects(ctx, tx, f.Country, f.Key, f.From, f.To, f.Query, f.Unresolved, f.Limit, f.Offset)
		return e
	})
	if err != nil {
		return nil, err
	}
	type effectRow struct {
		Msg, Rev, Generation       int64
		Day, Country, Origin, Body string
		Effects                    []domain.Effect
		Unresolved                 []string
	}
	out := make([]effectRow, 0, len(rows))
	for _, r := range rows {
		x := effectRow{Msg: r.Msg, Rev: int64(r.Rev), Generation: r.Generation, Day: r.Day,
			Country: r.Country, Origin: r.Origin, Body: r.Body}
		e := json.Unmarshal(r.Effects, &x.Effects)
		if e == nil {
			e = json.Unmarshal(r.Unresolved, &x.Unresolved)
		}
		if e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	return map[string]any{"effects": out, "version": version}, nil
}

// KnowledgeFix corrects the value (and, when needed, the verbatim quote) of
// one effect; KnowledgeDeleteFact removes one erroneous effect. Both:
//   - keep the source post: pub_revision is never touched, only a correction
//     is appended, so the projection is repaired through the standard Apply
//     path on the next rebuild, exactly like a Telegram /correct;
//   - keep history: effect_set is append-only, every change inserts a new
//     generation row and old generations stay readable;
//   - check the version: the change applies only to the generation the host
//     saw, so a concurrent rebuild is reported instead of overwritten.
func (g *Game) KnowledgeFix(ctx context.Context, req web.KnowledgeChange) (any, error) {
	return g.knowledgeChange(ctx, req, func(effects []domain.Effect, body string) ([]domain.Effect, error) {
		i, e := selectEffect(effects, req)
		if e != nil {
			return nil, e
		}
		if strings.TrimSpace(req.Value) == "" {
			return nil, errUser("значение не может быть пустым")
		}
		effects[i].Value = req.Value
		if req.NewQuote != "" {
			effects[i].Quote = req.NewQuote
		}
		return effects, nil
	}, "knowledge_fix")
}

func (g *Game) KnowledgeDeleteFact(ctx context.Context, req web.KnowledgeChange) (any, error) {
	return g.knowledgeChange(ctx, req, func(effects []domain.Effect, _ string) ([]domain.Effect, error) {
		i, e := selectEffect(effects, req)
		if e != nil {
			return nil, e
		}
		return append(append([]domain.Effect{}, effects[:i]...), effects[i+1:]...), nil
	}, "knowledge_delete")
}

func sameEffect(e domain.Effect, req web.KnowledgeChange) bool {
	if e.Subject != req.Subject || e.Key != req.Key {
		return false
	}
	if req.Quote != "" && e.Quote != req.Quote {
		return false
	}
	if req.Op != "" && e.Op != req.Op {
		return false
	}
	return true
}

// selectEffect pins the one effect a host change applies to. With an explicit
// Index (0-based, as served by the list) the pointed effect must still name
// the same subject and key, so a stale page cannot hit a shifted element.
// Without Index the change must be unambiguous: several identical candidates
// are refused instead of silently editing the first one.
func selectEffect(effects []domain.Effect, req web.KnowledgeChange) (int, error) {
	if req.Index != nil {
		i := *req.Index
		if i < 0 || i >= len(effects) {
			return 0, errUser("индекс эффекта вне диапазона")
		}
		if effects[i].Subject != req.Subject || effects[i].Key != req.Key {
			return 0, errUser("индекс указывает на другой эффект")
		}
		return i, nil
	}
	first, count := -1, 0
	for i := range effects {
		if sameEffect(effects[i], req) {
			if first < 0 {
				first = i
			}
			count++
		}
	}
	switch {
	case count == 0:
		return 0, errUser("эффект не найден в разборе")
	case count > 1:
		return 0, errUser("в разборе несколько одинаковых эффектов, укажите index")
	}
	return first, nil
}

func (g *Game) knowledgeChange(ctx context.Context, req web.KnowledgeChange, transform func([]domain.Effect, string) ([]domain.Effect, error), action string) (any, error) {
	// Web posts carry negative msg_id; only zero is a broken reference.
	if req.MsgID == 0 || req.Rev <= 0 || req.Generation <= 0 || strings.TrimSpace(req.Subject) == "" || strings.TrimSpace(req.Key) == "" {
		return nil, errUser("неверная ссылка на эффект")
	}
	// The transaction takes the game row lock (InTx): concurrent knowledge
	// changes serialize here, so the second one re-reads the generation the
	// first one bumped and is rejected by the version check instead of
	// silently stacking on a stale extract.
	err := g.transaction(ctx, func(tx pgx.Tx) (e error) {
		var gameGen int64
		if gameGen, e = g.repo.GameGeneration(ctx, tx); e != nil {
			return e
		}
		if gameGen != req.Version {
			return errUser("версия изменилась: список уже пересобран, обновите страницу")
		}
		var raw, unres []byte
		var day, body, country string
		raw, unres, _, day, body, country, e = g.loadKnowledgeContext(ctx, tx, req)
		if e != nil {
			return e
		}
		var effects []domain.Effect
		if e = json.Unmarshal(raw, &effects); e != nil {
			return e
		}
		var unresolved []string
		if e = json.Unmarshal(unres, &unresolved); e != nil {
			return e
		}
		if unresolved == nil {
			// A JSON null or empty unresolved column must marshal back as a
			// real array, never as null.
			unresolved = []string{}
		}
		if effects, e = transform(effects, body); e != nil {
			return e
		}
		x := domain.Extraction{Effects: effects, Unresolved: unresolved}
		data, e := json.Marshal(x)
		if e != nil || domain.Validate("extract", data) != nil {
			return errUser("исправление не проходит схему разбора")
		}
		src := domain.Source{ID: fmt.Sprintf("E%d.%d", req.MsgID, req.Rev), Text: body, Date: day, Country: country}
		// Host-created countries validate exactly like on the Apply path:
		// the dynamic catalog merges over the scenario entities, and the
		// merged codes join the explicit country catalog.
		entities := g.Scenario.Entities
		countries := g.Scenario.CountryCodes
		if dyn, derr := g.dynamicEntitiesTx(ctx, tx); derr == nil && dyn != nil {
			var codes []string
			entities, codes = domain.MergeEntities(g.Scenario.Entities, dyn)
			merged := domain.CountrySet(codes)
			for c := range g.Scenario.CountryCodes {
				merged[c] = true
			}
			countries = merged
		}
		if e = domain.ValidateExtraction(src, x, g.Scenario.Facts, entities, countries); e != nil {
			return errUser("исправление отклонено правилами игры: " + e.Error())
		}
		head, next, e := g.repo.AdvanceHead(ctx, tx)
		if e != nil {
			return e
		}
		if e = g.repo.AddCorrection(ctx, tx, req.MsgID, req.Rev, next, data); e != nil {
			return e
		}
		if e = g.rebuild(ctx, tx, head); e != nil {
			return e
		}
		metrics.CorrectionsApplied.Inc()
		audit.Command(0, 0, 0, g.webHost(ctx), req.MsgID, action, "applied",
			map[string]any{"msg_id": req.MsgID, "rev": req.Rev, "subject": req.Subject, "key": req.Key})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]bool{"ok": true}, nil
}

// loadKnowledgeContext reads the latest extract generation of one revision,
// checks the optimistic version and the source quote of the fix.
func (g *Game) loadKnowledgeContext(ctx context.Context, tx pgx.Tx, req web.KnowledgeChange) (
	raw, unres []byte, generation int64, day, body, country string, err error,
) {
	raw, unres, generation, day, err = g.repo.LatestEffects(ctx, tx, req.MsgID, req.Rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, 0, "", "", "", errUser("разбор события не найден")
	}
	if err != nil {
		return nil, nil, 0, "", "", "", err
	}
	// Version check: the change applies only to the generation the host saw.
	if generation != req.Generation {
		return nil, nil, 0, "", "", "", errUser("версия изменилась: список уже пересобран, обновите страницу")
	}
	body, country, _, _, err = g.repo.SourceText(ctx, tx, req.MsgID, req.Rev)
	if err != nil {
		return nil, nil, 0, "", "", "", errUser("исходное сообщение не найдено")
	}
	if req.NewQuote != "" && req.NewQuote != req.Quote && !strings.Contains(body, req.NewQuote) {
		return nil, nil, 0, "", "", "", errUser("новая цитата должна быть точным фрагментом исходного сообщения")
	}
	return raw, unres, generation, day, body, country, nil
}
