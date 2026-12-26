// Package engine workflows run one complete model process per job delivery.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type Service struct {
	Model runtime.Model
	Bus   *bus.Bus
}

var publicTools = map[string]string{
	"read_state": "state", "search_events": "search", "get_sources": "sources",
	"read_battles": "battles", "read_map": "geography",
}
var npcTools = map[string]string{
	"read_state": "state", "search_events": "search", "get_sources": "sources",
	"read_plans": "plans", "read_battles": "battles", "read_map": "geography",
}

func (s *Service) Workflow(ctx context.Context, kind pb.Kind, reply *pb.ContextReply) (*pb.PublicResult, []byte, error) {
	var in domain.Input
	if json.Unmarshal(reply.InputJson, &in) != nil {
		return nil, nil, ErrInvalid
	}
	switch kind {
	case bus.Extract:
		return s.extract(ctx, in)
	case bus.Answer:
		return s.answer(ctx, reply, in)
	case bus.Battle:
		return s.battle(ctx, reply, in)
	case bus.NPC:
		return s.npc(ctx, reply, in)
	}
	return nil, nil, ErrInvalid
}

func (s *Service) toolSet(scope *pb.Scope, input *domain.Input, allowed *domain.Allowed, names map[string]string) []runtime.Tool {
	var out []runtime.Tool
	for name := range names {
		n := name
		out = append(out, runtime.Tool{Name: n, Schema: domain.Schema("tool_" + n), Call: func(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
			norm, err := domain.NormalizeToolArgs(n, args)
			if err != nil || domain.Validate("tool_"+n, norm) != nil {
				return nil, runtime.ErrInvalid
			}
			read := &pb.Read{Scope: scope}
			if err := attachQuery(read, n, norm); err != nil {
				return nil, runtime.ErrInvalid
			}
			reply := new(pb.ReadReply)
			tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err = s.Bus.Request(tctx, readSubject(n), read, reply)
			cancel()
			if err != nil {
				return nil, runtime.ErrTemporary
			}
			switch reply.Code {
			case bus.OK:
			case bus.Stale:
				return nil, runtime.ErrStale
			case bus.Rejected:
				return nil, runtime.ErrInvalid
			default:
				return nil, runtime.ErrTemporary
			}
			if len(reply.PageJson) > 256<<10 {
				return nil, runtime.ErrInvalid
			}
			var page struct {
				Sources []domain.Source `json:"sources"`
				State   []domain.Fact   `json:"state"`
				Places  []domain.Place  `json:"places"`
			}
			if json.Unmarshal(reply.PageJson, &page) != nil {
				return nil, runtime.ErrInvalid
			}
			for _, src := range page.Sources {
				(*allowed)[src.ID] = true
			}
			for _, f := range page.State {
				if f.Ref != "" {
					(*allowed)[f.Ref] = true
				}
			}
			for _, p := range page.Places {
				(*allowed)[p.ID] = true
			}
			return reply.PageJson, nil
		}})
	}
	return out
}

func attachQuery(read *pb.Read, name string, args json.RawMessage) error {
	switch name {
	case "read_state":
		var a struct {
			Subjects []string `json:"subjects"`
			Keys     []string `json:"keys"`
		}
		if json.Unmarshal(args, &a) != nil {
			return ErrInvalid
		}
		read.Query = &pb.Read_State{State: &pb.State{Subjects: a.Subjects, Keys: a.Keys}}
	case "search_events":
		var a struct {
			Query    string   `json:"query"`
			Entities []string `json:"entities"`
			Cursor   *string  `json:"cursor"`
		}
		if json.Unmarshal(args, &a) != nil {
			return ErrInvalid
		}
		read.Query = &pb.Read_Search{Search: &pb.Search{Query: a.Query, Entities: a.Entities, Cursor: a.Cursor}}
	case "get_sources":
		var a struct {
			IDs []string `json:"ids"`
		}
		if json.Unmarshal(args, &a) != nil {
			return ErrInvalid
		}
		read.Query = &pb.Read_Sources{Sources: &pb.Sources{Ids: a.IDs}}
	case "read_plans":
		read.Query = &pb.Read_Plans{Plans: &pb.Plans{}}
	case "read_battles":
		var a struct {
			Parties []string `json:"parties"`
			Region  *string  `json:"region"`
		}
		if json.Unmarshal(args, &a) != nil {
			return ErrInvalid
		}
		read.Query = &pb.Read_Battles{Battles: &pb.Battles{Parties: a.Parties, Region: a.Region}}
	case "read_map":
		var a struct {
			Places []string `json:"places"`
		}
		if json.Unmarshal(args, &a) != nil {
			return ErrInvalid
		}
		read.Query = &pb.Read_Geography{Geography: &pb.MapQuery{Places: a.Places}}
	default:
		return ErrInvalid
	}
	return nil
}

func readSubject(name string) string {
	switch name {
	case "read_state":
		return bus.State
	case "search_events":
		return bus.Search
	case "get_sources":
		return bus.Sources
	case "read_plans":
		return bus.Plans
	case "read_battles":
		return bus.Battles
	case "read_map":
		return bus.Geography
	}
	return ""
}

func (s *Service) extract(ctx context.Context, in domain.Input) (*pb.PublicResult, []byte, error) {
	if in.Source == nil {
		return nil, nil, ErrInvalid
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
	validate := func(stage string, raw json.RawMessage) error {
		if domain.Validate("extract", raw) != nil {
			return fmt.Errorf("%w: JSON schema mismatch: fields effects/unresolved, effect.subject/key/op/value/quote/at", runtime.ErrInvalid)
		}
		var x domain.Extraction
		if json.Unmarshal(raw, &x) != nil || domain.ValidateExtraction(src, x, facts, entities) != nil {
			return fmt.Errorf("%w: extract rules failed: quote must be exact substring of source.text; subject must exist in context entities; allowed keys depend on entity type (place: control/defense, unit: personnel/operational_aircraft/location/readiness, project: stage/promised_by, agreement: status/parties, office: prime_minister); numeric values must match units and quotes; dates must be valid and not future; control side must be named next to the subject (attributing a place to a side that is explicitly holding another place is rejected; if the occupant is unnamed use control=unknown or unresolved)", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := runtime.Run(ctx, s.Model, "extract", payload, nil, validate)
	if err != nil {
		failMetric("extract", err)
		return nil, nil, classify(err)
	}
	var x domain.Extraction
	if json.Unmarshal(out, &x) != nil {
		return nil, nil, ErrInvalid
	}
	ex := &pb.Extraction{Unresolved: append([]string{}, x.Unresolved...)}
	for _, e := range x.Effects {
		ex.Effects = append(ex.Effects, &pb.Effect{Subject: e.Subject, Key: e.Key, Op: e.Op, Value: e.Value, Quote: e.Quote, At: e.At})
	}
	return &pb.PublicResult{Result: &pb.PublicResult_Extraction{Extraction: ex}}, nil, nil
}

func (s *Service) answer(ctx context.Context, reply *pb.ContextReply, in domain.Input) (*pb.PublicResult, []byte, error) {
	allowed := in.Allowed()
	payload := map[string]any{"question": in.Question, "date": in.Date, "evidence": in.Evidence,
		"state": in.State, "places": in.Places}
	tools := s.toolSet(reply.Scope, &in, &allowed, publicTools)
	validate := func(stage string, raw json.RawMessage) error {
		_, err := domain.CheckAnswer(raw, allowed)
		if err != nil {
			return fmt.Errorf("%w: answer rules failed: fields status/text/refs; every ref must be an ID received in evidence or tool results; status known/conflict/hypothesis needs at least one ref", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := runtime.Run(ctx, s.Model, "answer", payload, tools, validate)
	if err != nil {
		failMetric("answer", err)
		return nil, nil, classify(err)
	}
	return nil, out, nil
}

func (s *Service) battle(ctx context.Context, reply *pb.ContextReply, in domain.Input) (*pb.PublicResult, []byte, error) {
	if in.Round == nil {
		return nil, nil, ErrInvalid
	}
	allowed := in.Allowed()
	payload := map[string]any{
		"cutoff": in.Date, "A": sideInput(in.Round.A), "B": sideInput(in.Round.B),
		"evidence": in.Evidence, "overrides": sourceList(in.Round.Overrides), "unknown": sourceList(in.Round.Unknown),
		"pools": in.Round.Pools, "state": in.State, "places": in.Places,
		"party_a": in.Round.PartyA, "party_b": in.Round.PartyB,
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
	tools := s.toolSet(reply.Scope, &in, &allowed, publicTools)
	validate := func(stage string, raw json.RawMessage) error {
		if domain.Validate("battle", raw) != nil {
			return fmt.Errorf("%w: battle JSON schema mismatch: sides must be array of exactly 2 objects A/B with losses arrays; use integer min/max or both null", runtime.ErrInvalid)
		}
		_, err := domain.CheckBattle(raw, in.Round.Pools, allowed, assets, control)
		if err != nil {
			return fmt.Errorf("%w: battle rules failed: each losses.pool must be an exact id from input.pools and belong to that side with matching unit; sum of max per pool must not exceed its max; refs must be allowed source IDs from evidence/state/inputs or tools, never pool IDs; changes.region exact region id, changes.before must equal current state control and differ from after; damage asset must exist", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := runtime.Run(ctx, s.Model, "battle", payload, tools, validate)
	if err != nil {
		failMetric("battle", err)
		return nil, nil, classify(err)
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

type reviewIssue struct {
	Code string   `json:"code"`
	Path string   `json:"path"`
	Refs []string `json:"refs"`
}

func (s *Service) askReview(ctx context.Context, task string, candidate json.RawMessage, in domain.Input, goal any) ([]reviewIssue, error) {
	var cand any
	if json.Unmarshal(candidate, &cand) != nil {
		return nil, ErrInvalid
	}
	evidence := map[string]any{"date": in.Date, "country": in.Country, "evidence": in.Evidence, "state": in.State, "places": in.Places, "entities": in.Entities}
	if goal != nil {
		evidence["goal"] = goal
	}
	payload := map[string]any{"candidate": cand, "task": task, "evidence": evidence}
	out, err := runtime.Run(ctx, s.Model, "review", payload, nil, func(_ string, raw json.RawMessage) error {
		if domain.Validate("review", raw) != nil {
			return runtime.ErrInvalid
		}
		return nil
	})
	if err != nil {
		failMetric("review", err)
		return nil, classify(err)
	}
	var r struct {
		Issues []reviewIssue `json:"issues"`
	}
	if json.Unmarshal(out, &r) != nil {
		return nil, ErrInvalid
	}
	for _, issue := range r.Issues {
		metrics.LLMReviewIssues.WithLabelValues(task, issue.Code).Inc()
	}
	return r.Issues, nil
}

// reviewed runs the independent review. Concrete issues trigger exactly one
// semantic repair of the original stage, followed by one fresh review.
func (s *Service) reviewed(ctx context.Context, task string, candidate json.RawMessage, originalInput any, in domain.Input, goal any, validateOriginal func(string, json.RawMessage) error) (json.RawMessage, error) {
	issues, err := s.askReview(ctx, task, candidate, in, goal)
	if err != nil {
		return nil, err
	}
	if len(issues) == 0 {
		return candidate, nil
	}
	issuesJSON, err := json.Marshal(map[string]any{"issues": issues})
	if err != nil {
		return nil, ErrInvalid
	}
	fixed, err := runtime.RepairOnce(ctx, s.Model, task, originalInput, candidate, issuesJSON, validateOriginal)
	if err != nil {
		return nil, classify(err)
	}
	again, err := s.askReview(ctx, task, fixed, in, goal)
	if err != nil {
		return nil, err
	}
	if len(again) > 0 {
		return nil, ErrInvalid
	}
	return fixed, nil
}

func entityIDs(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

func failMetric(stage string, err error) {
	code := "provider"
	switch {
	case errors.Is(err, ErrStale), errors.Is(err, runtime.ErrStale):
		code = "stale"
	case errors.Is(err, runtime.ErrInvalid):
		code = "invalid"
	case errors.Is(err, ErrSkip):
		code = "skip"
	}
	metrics.LLMFailures.WithLabelValues(stage, code).Inc()
	metrics.Error("llm", code)
}

func classify(err error) error {
	switch {
	case errors.Is(err, ErrStale), errors.Is(err, runtime.ErrInvalid):
		if errors.Is(err, ErrStale) {
			return ErrStale
		}
		return ErrInvalid
	case errors.Is(err, runtime.ErrStale):
		return ErrStale
	case errors.Is(err, runtime.ErrTemporary):
		return errors.New("provider_temporary")
	}
	return err
}
