package workflows

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
)

// battle fixes one round: both sides, their evidence and their resource pools.
// The checked draft is private to the host, so it travels through Deliver.
func (s *Service) battle(ctx context.Context, reply *pb.ContextReply, in domain.Input) (*pb.PublicResult, []byte, error) {
	if in.Round == nil {
		return nil, nil, worker.ErrInvalid
	}
	allowed := in.Allowed()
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
	// passed materials. Tools only invite endless searches for the missing
	// orders in the shared chronicle: in this mode the model decides strictly
	// from the input, and the absent side gets insufficient, not a guess.
	var missing []string
	if len(in.Round.A) == 0 {
		missing = append(missing, "A")
	}
	if len(in.Round.B) == 0 {
		missing = append(missing, "B")
	}
	reads := s.reads(reply.Scope, &allowed)
	if s.sandbox {
		// The sandbox grant is empty by construction: an empty Scope must
		// never hand the model the party read tools. This holds for every
		// stage — the review and repair stages already run tool-free, so
		// the main stage is the only one that needs the explicit cut.
		reads = nil
	}
	if len(missing) > 0 {
		payload["sides_without_orders"] = missing
		reads = nil
	}
	validate := func(raw json.RawMessage) error {
		if domain.Validate("battle", raw) != nil {
			return fmt.Errorf("%w: battle JSON schema mismatch: sides must be array of exactly 2 objects A/B with losses arrays; use integer min/max or both null", runtime.ErrInvalid)
		}
		_, err := domain.CheckBattle(raw, in.Round.Pools, allowed, assets, control, in.Entities, domain.CountrySet(in.Countries))
		if err != nil {
			return fmt.Errorf("%w: battle rules failed: each losses.pool must be an exact id from input.pools and belong to that side with matching unit; sum of max per pool must not exceed its max; refs must be allowed source IDs from evidence/state/inputs or tools, never pool IDs; changes.region exact region id, changes.before must equal current state control and differ from after; damage asset must exist", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := s.run(ctx, "battle", payload, reads, validate)
	if err != nil {
		return nil, nil, err
	}
	fixed, err := s.reviewed(ctx, "battle", out, payload, in, map[string]any{"round": in.Round}, validate)
	if err != nil {
		return nil, nil, err
	}
	return nil, fixed, nil
}

func sideInput(items []domain.Source) map[string]any {
	if len(items) == 0 {
		return map[string]any{"id": "", "text": ""}
	}
	var b strings.Builder
	ids := make([]string, 0, len(items))
	for i, s := range items {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(s.Text)
		// The historical tag rides with the message into the context.
		if s.AuthorTag != "" {
			fmt.Fprintf(&b, " (автор: %s)", s.AuthorTag)
		}
		ids = append(ids, s.ID)
	}
	return map[string]any{"id": strings.Join(ids, ","), "refs": ids, "text": b.String()}
}

func sourceList(items []domain.Source) []map[string]string {
	out := make([]map[string]string, 0, len(items))
	for _, s := range items {
		out = append(out, map[string]string{"id": s.ID, "text": s.Text})
	}
	return out
}
