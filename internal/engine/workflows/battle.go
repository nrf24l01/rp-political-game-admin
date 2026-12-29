package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
)

// reviewFallbackSummary prefixes the summary of a draft whose independent
// review failed on its own: the host is told to check the outcome by hand.
const reviewFallbackSummary = "Черновик. Дополнительная проверка ИИ не пройдена — проверьте итог вручную.\n"

// battle fixes one round: both sides, their evidence and their resource pools.
// The checked draft is private to the host, so it travels through Deliver.
func (s *Service) battle(ctx context.Context, reply *pb.ContextReply, in domain.Input) (*pb.PublicResult, []byte, error) {
	if in.Round == nil {
		return nil, nil, worker.ErrInvalid
	}
	allowed := in.Allowed()
	// A long chronicle history is shortened once, before both stages: the
	// battle packet and the fresh review session share the digest. IDs stay
	// in every shortened entry, so the original remains readable through
	// get_sources; the sides' own orders never shrink.
	in.Evidence = truncateSources(in.Evidence, true)
	in.Round = &domain.Round{A: truncateSources(in.Round.A, false), B: truncateSources(in.Round.B, false),
		Unknown: truncateSources(in.Round.Unknown, false), Overrides: truncateSources(in.Round.Overrides, false),
		Pools: in.Round.Pools, PartyA: in.Round.PartyA, PartyB: in.Round.PartyB}
	// Human-readable party names from the entity registry: the model names
	// sides by them instead of bare country codes. Absent entries stay empty.
	partyName := func(code string) string {
		if names := in.Entities[code]; len(names) > 0 && names[0] != "" {
			return names[0]
		}
		return ""
	}
	payload := map[string]any{
		"cutoff": in.Date, "A": sideInput(in.Round.A), "B": sideInput(in.Round.B),
		"evidence": in.Evidence, "overrides": sourceList(in.Round.Overrides), "unknown": sourceList(in.Round.Unknown),
		"pools": in.Round.Pools, "state": in.State, "places": in.Places,
		"party_a": in.Round.PartyA, "party_b": in.Round.PartyB,
		"party_a_name": partyName(in.Round.PartyA), "party_b_name": partyName(in.Round.PartyB),
	}
	assets := map[string]string{}
	for _, f := range in.State {
		if f.Key == "state" {
			assets[f.Subject] = f.Value
		}
	}
	control := map[string]string{}
	for _, f := range in.State {
		if f.Key == "control" {
			control[f.Subject] = f.Value
			allowed[f.Subject] = true
		}
		if f.Ref != "" {
			allowed[f.Ref] = true
		}
	}
	for _, p := range in.Places {
		allowed[p.ID] = true
	}
	for _, group := range [][]domain.Source{in.Round.A, in.Round.B, in.Round.Overrides, in.Round.Unknown} {
		for _, src := range group {
			allowed[src.ID] = true
		}
	}
	// A side without submitted inputs has nothing to arbitrate beyond the
	// passed materials. The model must not invent the absent orders: the
	// packet keeps the sides_without_orders mark, and the prompt forbids
	// searching for the missing commands. The read tools stay granted for
	// the legitimate clarifications of sources and context.
	var missing []string
	absentSides := map[string]bool{}
	if len(in.Round.A) == 0 {
		missing = append(missing, "A")
		absentSides["A"] = true
	}
	if len(in.Round.B) == 0 {
		missing = append(missing, "B")
		absentSides["B"] = true
	}
	reads := s.reads(reply.Scope, &allowed)
	if s.sandbox {
		// The sandbox grant is empty by construction: an empty Scope must
		// never hand the model the party read tools. This holds for every
		// stage — the review and repair stages already run tool-free, so
		// the main stage is the only one that needs the explicit cut.
		reads = nil
	}
	// Tool-confirmed material for the review: a read_state can return
	// facts the start snapshot lacked, and page.sources carries the full
	// originals behind a digest entry. Both go to the review session, so
	// it does not dismiss what the tools already confirmed.
	var toolFacts []domain.Fact
	var toolSources []domain.Source
	if reads != nil {
		// Tool results extend the local check: a read_state can return newly
		// confirmed control/state facts that the start snapshot lacked. They
		// enter the check maps like start facts, so a correct before passes.
		// Reports and unknowns are statements, never state: they only add
		// their ref to the allowed set, not the maps.
		base := reads
		reads = func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
			page, err := base(ctx, name, args)
			if err != nil {
				return page, err
			}
			var p struct {
				Sources []domain.Source `json:"sources"`
				State   []domain.Fact   `json:"state"`
			}
			if json.Unmarshal(page, &p) != nil {
				return page, nil
			}
			toolSources = append(toolSources, p.Sources...)
			for _, f := range p.State {
				if f.Ref != "" {
					allowed[f.Ref] = true
				}
				if f.Status == "report" || f.Status == "unknown" || f.Value == "unknown" {
					continue
				}
				switch f.Key {
				case "control":
					control[f.Subject] = f.Value
					allowed[f.Subject] = true
					toolFacts = append(toolFacts, f)
				case "state":
					assets[f.Subject] = f.Value
					toolFacts = append(toolFacts, f)
				}
			}
			return page, nil
		}
	}
	if len(missing) > 0 {
		payload["sides_without_orders"] = missing
	}
	// A side that submitted no orders may never receive a result: the
	// only acceptable outcome is insufficient, and the absent side stays
	// empty — no claims, no losses. This rides the domain check object,
	// so it holds for the original draft, the repaired one and the
	// review-failure fallback alike, before any review runs.
	validate := func(raw json.RawMessage) error {
		if domain.Validate("battle", raw) != nil {
			return fmt.Errorf("%w: battle JSON schema mismatch: sides must be array of exactly 2 objects A/B with losses arrays; use integer min/max or both null", runtime.ErrInvalid)
		}
		checked, err := domain.CheckBattle(raw, in.Round.Pools, allowed, assets, control, in.Entities, domain.CountrySet(in.Countries))
		if err != nil {
			return fmt.Errorf("%w: battle rules failed: each losses.pool must be an exact id from input.pools and belong to that side with matching unit; sum of max per pool must not exceed its max; refs must be allowed source IDs from evidence/state/inputs or tools, never pool IDs; changes.region exact region id, changes.before must equal current state control and differ from after; damage asset must exist", runtime.ErrInvalid)
		}
		if len(missing) > 0 {
			if checked.Outcome != "insufficient" {
				return fmt.Errorf("%w: a side without submitted orders may never receive a result: outcome must be insufficient", runtime.ErrInvalid)
			}
			for _, side := range checked.Sides {
				if _, absent := absentSides[side.Side]; !absent {
					continue
				}
				if len(side.Refs) != 0 || len(side.Achieved) != 0 || len(side.Failed) != 0 || len(side.Losses) != 0 || len(side.Breakthrough) != 0 {
					return fmt.Errorf("%w: a side without submitted orders stays empty: no refs, achieved, failed, losses or breakthroughs", runtime.ErrInvalid)
				}
			}
		}
		return nil
	}
	out, err := s.run(ctx, "battle", payload, reads, validate)
	if err != nil {
		return nil, nil, err
	}
	// The review sees the same input plus what the tools confirmed during
	// the run: merged without duplicates and capped, so the review never
	// rejects a claim the main stage proved through a read tool.
	reviewIn := in
	reviewIn.State = mergeFacts(in.State, toolFacts)
	reviewIn.Evidence = mergeSources(in.Evidence, toolSources)
	fixed, err := s.reviewed(ctx, "battle", out, payload, reviewIn, map[string]any{"round": in.Round}, validate)
	if err != nil {
		// The review stage failed on its own (a temporary provider error,
		// an empty or invalid answer). The main stage already produced a
		// structurally valid private draft — validate() above passed it —
		// and that draft must not be lost: the host checks it by hand
		// instead. Stale input, a canceled or expired context and the
		// sandbox keep the strict behavior; the raw provider answer and
		// its errors never reach the text.
		if s.sandbox || ctx.Err() != nil || errors.Is(err, runtime.ErrStale) || errors.Is(err, worker.ErrStale) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, nil, err
		}
		var draft map[string]any
		if json.Unmarshal(out, &draft) != nil {
			return nil, nil, err
		}
		sum, ok := draft["summary"].(string)
		if !ok {
			return nil, nil, err
		}
		draft["summary"] = reviewFallbackSummary + sum
		fallback, jerr := json.Marshal(draft)
		if jerr != nil {
			return nil, nil, err
		}
		if verr := validate(fallback); verr != nil {
			return nil, nil, err
		}
		return nil, fallback, nil
	}
	return nil, fixed, nil
}

// mergeFacts appends tool-confirmed facts to the base state without
// duplicates and within a size budget: the review payload already carries
// the whole battle packet, so the additions stay compact.
const (
	maxToolFacts     = 40
	maxToolFactChars = 600
)

// cutRunes shortens a string to the byte budget without splitting a rune:
// the boundary moves back to the nearest rune start.
func cutRunes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	b := []byte(s)
	cut := limit
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}
	return string(b[:cut]) + "…"
}

func mergeFacts(base, extra []domain.Fact) []domain.Fact {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	key := func(f domain.Fact) string { return f.Key + "|" + f.Subject + "|" + f.Value + "|" + f.Ref }
	for _, f := range base {
		seen[key(f)] = true
	}
	out := base
	for _, f := range extra {
		if seen[key(f)] || len(out) >= maxToolFacts {
			continue
		}
		seen[key(f)] = true
		f.Value = cutRunes(f.Value, maxToolFactChars)
		f.Quote = cutRunes(f.Quote, maxToolFactChars)
		out = append(out, f)
	}
	return out
}

// mergeSources appends tool-fetched originals to the evidence without
// duplicates and within a per-source budget: a digest entry already
// shortened by truncateSources is never replaced, only missing originals
// arrive whole.
const (
	maxToolSources     = 20
	maxToolSourceChars = 1200
)

func mergeSources(base, extra []domain.Source) []domain.Source {
	if len(extra) == 0 {
		return base
	}
	seen := make(map[string]bool, len(base)+len(extra))
	for _, s := range base {
		seen[s.ID] = true
	}
	out := base
	for _, s := range extra {
		if s.ID == "" || seen[s.ID] || len(out) >= maxToolSources {
			continue
		}
		seen[s.ID] = true
		s.Text = cutRunes(s.Text, maxToolSourceChars)
		out = append(out, s)
	}
	return out
}

func sideInput(items []domain.Source) map[string]any {
	if len(items) == 0 {
		return map[string]any{"id": "", "text": ""}
	}
	var b strings.Builder
	ids := make([]string, 0, len(items))
	single := len(items) == 1
	for _, s := range items {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		// With several sources the date rides with every ID: a consumer
		// matching one ID must see that source's own day, not one date
		// shared by the whole side.
		if !single && s.Date != "" {
			fmt.Fprintf(&b, "[%s, %s] ", s.ID, s.Date)
		}
		b.WriteString(s.Text)
		// The historical tag rides with the message into the context.
		if s.AuthorTag != "" {
			fmt.Fprintf(&b, " (автор: %s)", s.AuthorTag)
		}
		ids = append(ids, s.ID)
	}
	side := map[string]any{"id": strings.Join(ids, ","), "refs": ids, "text": b.String()}
	if single {
		if date := items[0].Date; date != "" {
			side["date"] = date
		}
	}
	return side
}

func sourceList(items []domain.Source) []map[string]string {
	out := make([]map[string]string, 0, len(items))
	for _, s := range items {
		e := map[string]string{"id": s.ID, "text": s.Text}
		if s.Date != "" {
			e["date"] = s.Date
		}
		out = append(out, e)
	}
	return out
}

// maxDigestChars caps the shared-chronicle digest inside the battle packet,
// in bytes: the digest rides both the battle and the review payload, so it
// must fit the smaller review input budget even when Cyrillic text costs two
// bytes per rune. Every long entry — the history and the sides' own orders —
// is shortened per source with its ID kept, so the original stays readable
// through get_sources.
const maxDigestChars = 12000

// truncateSources shortens a long history to the digest budget: the per-source
// cap keeps at least a meaningful lead, and every shortened item names its ID
// so the model knows where to read the full original. IDs, dates, countries
// and tags are never dropped. The marker never suggests get_sources for the
// sides' own orders: they are private to the two parties.
func truncateSources(items []domain.Source, suggest bool) []domain.Source {
	total := 0
	for _, s := range items {
		total += len(s.Text)
	}
	if total <= maxDigestChars || len(items) == 0 {
		return items
	}
	per := maxDigestChars / len(items)
	if per < 480 {
		per = 480
	}
	if per > 3600 {
		per = 3600
	}
	out := make([]domain.Source, len(items))
	for i, s := range items {
		out[i] = s
		b := []byte(s.Text)
		if len(b) <= per {
			continue
		}
		cut := per
		for cut > 0 && !utf8.RuneStart(b[cut]) {
			cut--
		}
		marker := fmt.Sprintf("… [сокращено, полный текст по ID: %s]", s.ID)
		if suggest {
			marker = fmt.Sprintf("… [сокращено, полный текст по ID: get_sources %s]", s.ID)
		}
		out[i].Text = string(b[:cut]) + marker
	}
	return out
}
