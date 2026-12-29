package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
)

// extract turns one public revision into validated effects. It never receives
// tools: sources arrive with the job, and invented ones are rejected.
func (s *Service) extract(ctx context.Context, in domain.Input) (*pb.PublicResult, []byte, error) {
	if in.Source == nil {
		return nil, nil, worker.ErrInvalid
	}
	payload := map[string]any{
		"source": in.Source,
		"context": map[string]any{
			"entities": entityIDs(in.Entities), "aliases": in.Entities, "keys": in.Keys, "date": in.Date, "facts": in.State,
		},
	}
	entities := in.Entities
	facts := in.State
	countries := domain.CountrySet(in.Countries)
	src := *in.Source
	// accepted keeps the extraction that passed validation — possibly after a
	// demotion of unconfirmed reports — so the returned result is exactly the
	// validated one, never the raw model output.
	var accepted *domain.Extraction
	validate := func(raw json.RawMessage) error {
		if domain.Validate("extract", raw) != nil {
			return fmt.Errorf("%w: JSON schema mismatch: fields effects/unresolved, effect.subject/key/op/value/quote/at", runtime.ErrInvalid)
		}
		var x domain.Extraction
		if json.Unmarshal(raw, &x) != nil {
			return fmt.Errorf("%w: extract rules failed: quote must be exact substring of source.text; subject must exist in context entities; allowed keys depend on entity type (place: control/defense, unit: personnel/operational_aircraft/location/readiness, project: stage/promised_by, agreement: status/parties, office: prime_minister); numeric values must match units and quotes; dates must be valid and not future; control side must be named next to the subject (attributing a place to a side that is explicitly holding another place is rejected; if the occupant is unnamed use control=unknown or unresolved); a country.policy report on the sole source country is attributed from source.country even when the quote names no country, but a quote naming another known country stays unresolved", runtime.ErrInvalid)
		}
		if err := domain.ValidateExtraction(src, x, facts, entities, countries); err != nil {
			// The one benign ambiguity: a policy report on a known country
			// whose verbatim quote never names the subject is demoted to an
			// unresolved quote instead of blocking the whole chronicle. Every
			// other error keeps the strict validation and repair path.
			if !errors.Is(err, domain.ErrEntity) || !demoteUnconfirmedReports(&x, src, facts, entities, countries) {
				return fmt.Errorf("%w: extract rules failed: quote must be exact substring of source.text; subject must exist in context entities; allowed keys depend on entity type (place: control/defense, unit: personnel/operational_aircraft/location/readiness, project: stage/promised_by, agreement: status/parties, office: prime_minister); numeric values must match units and quotes; dates must be valid and not future; control side must be named next to the subject (attributing a place to a side that is explicitly holding another place is rejected; if the occupant is unnamed use control=unknown or unresolved); a country.policy report on the sole source country is attributed from source.country even when the quote names no country, but a quote naming another known country stays unresolved", runtime.ErrInvalid)
			}
		}
		accepted = &x
		return nil
	}
	if _, err := s.run(ctx, "extract", payload, nil, validate); err != nil {
		return nil, nil, err
	}
	if accepted == nil {
		return nil, nil, worker.ErrInvalid
	}
	x := *accepted
	// A war post is a public chronicle of statements: the model may never
	// install a fact from it. Every set/add goes out as a report; when the
	// value cannot stand as a report, the verbatim quote moves to
	// unresolved. The transformed extraction passes the same strict
	// validation; anything defective keeps the strict rejection.
	if src.WarPost {
		kept := make([]domain.Effect, 0, len(x.Effects))
		var moved []string
		changed := false
		for _, e := range x.Effects {
			if e.Op == "set" || e.Op == "add" {
				rep := e
				rep.Op = "report"
				cand := domain.Extraction{Effects: append(slices.Clone(kept), rep), Unresolved: append(slices.Clone(x.Unresolved), moved...)}
				if domain.ValidateExtraction(src, cand, facts, entities, countries) == nil {
					kept = cand.Effects
				} else if !slices.Contains(x.Unresolved, e.Quote) && !slices.Contains(moved, e.Quote) {
					moved = append(moved, e.Quote)
				}
				changed = true
				continue
			}
			kept = append(kept, e)
		}
		if changed {
			cand := domain.Extraction{Effects: kept, Unresolved: append(slices.Clone(x.Unresolved), moved...)}
			if domain.ValidateExtraction(src, cand, facts, entities, countries) != nil {
				return nil, nil, fmt.Errorf("%w: extract rules failed: a war post carries only statements, never installed facts", runtime.ErrInvalid)
			}
			x = cand
		}
	}
	ex := &pb.Extraction{Unresolved: append([]string{}, x.Unresolved...)}
	for _, e := range x.Effects {
		ex.Effects = append(ex.Effects, &pb.Effect{Subject: e.Subject, Key: e.Key, Op: e.Op, Value: e.Value, Quote: e.Quote, At: e.At})
	}
	return &pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: ex}}, nil, nil
}

// demoteUnconfirmedReports moves only unconfirmed policy reports to the
// unresolved list and keeps everything else. It succeeds only when at least
// one report was demoted and the transformed extraction passes the full
// domain validation again; otherwise the caller keeps the strict rejection.
func demoteUnconfirmedReports(x *domain.Extraction, src domain.Source, facts []domain.Fact, entities map[string][]string, countries map[string]bool) bool {
	kept := make([]domain.Effect, 0, len(x.Effects))
	var moved []string
	demoted := false
	for _, e := range x.Effects {
		if unconfirmedPolicyReport(src, e, facts, entities, countries) {
			demoted = true
			if e.Op == "set" {
				// A policy statement is never an installed fact: an
				// ungrounded set on the sole source country goes out as a
				// report with the same value and quote.
				e.Op = "report"
				kept = append(kept, e)
			} else if !slices.Contains(x.Unresolved, e.Quote) && !slices.Contains(moved, e.Quote) {
				moved = append(moved, e.Quote)
			}
			continue
		}
		kept = append(kept, e)
	}
	if !demoted {
		return false
	}
	cand := domain.Extraction{Effects: kept, Unresolved: append(x.Unresolved, moved...)}
	if domain.ValidateExtraction(src, cand, facts, entities, countries) != nil {
		return false
	}
	*x = cand
	return true
}

// unconfirmedPolicyReport matches exactly one salvageable case: a policy
// effect (op=set or op=report) whose subject resolves to a known catalog
// country but whose exact, non-empty quote never names the subject, so the
// domain rejects the effect with ErrEntity. A set is demoted to a report; a
// report's verbatim quote moves to unresolved. Invented quotes, unknown
// subjects and every other defect fall through to the strict validation
// and repair path.
func unconfirmedPolicyReport(src domain.Source, e domain.Effect, facts []domain.Fact, entities map[string][]string, countries map[string]bool) bool {
	if e.Key != "policy" || e.Op != "set" && e.Op != "report" {
		return false
	}
	if strings.TrimSpace(e.Quote) == "" || !strings.Contains(src.Text, e.Quote) {
		return false
	}
	sc := domain.Scenario{Entities: entities, Facts: facts, CountryCodes: countries}
	id, ok := sc.Resolve(e.Subject)
	if !ok || !countries[id] {
		return false
	}
	// Only the grounding failure is ambiguous; any other defect of this
	// effect is a real rule violation.
	single := domain.Extraction{Effects: []domain.Effect{e}}
	return errors.Is(domain.ValidateExtraction(src, single, facts, entities, countries), domain.ErrEntity)
}
