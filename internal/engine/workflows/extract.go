package workflows

import (
	"context"
	"encoding/json"
	"fmt"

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
	src := *in.Source
	validate := func(raw json.RawMessage) error {
		if domain.Validate("extract", raw) != nil {
			return fmt.Errorf("%w: JSON schema mismatch: fields effects/unresolved, effect.subject/key/op/value/quote/at", runtime.ErrInvalid)
		}
		var x domain.Extraction
		if json.Unmarshal(raw, &x) != nil || domain.ValidateExtraction(src, x, facts, entities) != nil {
			return fmt.Errorf("%w: extract rules failed: quote must be exact substring of source.text; subject must exist in context entities; allowed keys depend on entity type (place: control/defense, unit: personnel/operational_aircraft/location/readiness, project: stage/promised_by, agreement: status/parties, office: prime_minister); numeric values must match units and quotes; dates must be valid and not future; control side must be named next to the subject (attributing a place to a side that is explicitly holding another place is rejected; if the occupant is unnamed use control=unknown or unresolved)", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := s.run(ctx, "extract", payload, nil, validate)
	if err != nil {
		return nil, nil, err
	}
	var x domain.Extraction
	if json.Unmarshal(out, &x) != nil {
		return nil, nil, worker.ErrInvalid
	}
	ex := &pb.Extraction{Unresolved: append([]string{}, x.Unresolved...)}
	for _, e := range x.Effects {
		ex.Effects = append(ex.Effects, &pb.Effect{Subject: e.Subject, Key: e.Key, Op: e.Op, Value: e.Value, Quote: e.Quote, At: e.At})
	}
	return &pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: ex}}, nil, nil
}
