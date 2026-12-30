// Package workflows selects the stage sequence of every job kind: extract, the
// three NPC stages, battle review and the private answer. Each stage runs once;
// it holds no transport, broker or database code of its own.
package workflows

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/llmlog"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// Service runs workflows against one model transport and broker connection.
// Model and Bus are required; a zero Config selects the built-in stage limits.
// Journal, when present, receives the tool-call records of every stage.
// Sandbox marks a per-request copy serving the isolated sandbox battle: its
// grant is empty by construction, so no stage may run with tools.
type Service struct {
	Model   runtime.ChatModel
	Bus     *bus.Bus
	Config  runtime.Config
	Journal *llmlog.Recorder
	sandbox bool
}

// Workflow dispatches one job to exactly one stage sequence. The whole run —
// stages, tools and retries of one job — shares one trace id: the scope job
// id, or a fresh UUID when the run carries no scope (sandbox).
func (s *Service) Workflow(ctx context.Context, kind pb.Kind, reply *pb.ContextReply) (*pb.PublicResult, []byte, error) {
	trace := ""
	if reply.Scope != nil {
		trace = reply.Scope.GetJobId()
	}
	if trace == "" {
		trace = uuid.NewString()
	}
	ctx = llmlog.WithTrace(ctx, trace)
	var in domain.Input
	if json.Unmarshal(reply.InputJson, &in) != nil {
		return nil, nil, worker.ErrInvalid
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
	return nil, nil, worker.ErrInvalid
}

// run executes one stage with the configured limits and records its failure
// once. Everything below goes through here so metrics cannot be duplicated.
func (s *Service) run(ctx context.Context, stage string, input any, tools runtime.Tools, validate func(json.RawMessage) error) (json.RawMessage, error) {
	ctx = llmlog.WithRecorder(ctx, s.Journal)
	out, err := runtime.Run(ctx, runtime.FromChat(s.Model), s.Config, stage, input, tools, validate)
	if err != nil {
		failMetric(stage, err)
		return nil, classify(err)
	}
	return out, nil
}

// reads binds the public read capabilities to the current grant. Argument
// normalization, schema validation, caching, timeouts and the per-stage tool
// allowlist belong to runtime; this function only maps a call to one Core
// request and collects the source IDs it returned.
func (s *Service) reads(scope *pb.Scope, allowed *domain.Allowed) runtime.Tools {
	return func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		if s.Bus == nil {
			return nil, runtime.ErrInvalid
		}
		read := &pb.Read{Scope: scope}
		if err := attachQuery(read, name, args); err != nil {
			return nil, runtime.ErrInvalid
		}
		reply := new(pb.ReadReply)
		if err := s.Bus.Request(ctx, readSubject(name), read, reply); err != nil {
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
	}
}

func attachQuery(read *pb.Read, name string, args json.RawMessage) error {
	switch name {
	case "read_state":
		var a struct {
			Subjects []string `json:"subjects"`
			Keys     []string `json:"keys"`
		}
		if json.Unmarshal(args, &a) != nil {
			return worker.ErrInvalid
		}
		read.Query = &pb.Read_State{State: &pb.State{Subjects: a.Subjects, Keys: a.Keys}}
	case "search_events":
		var a struct {
			Query    string   `json:"query"`
			Entities []string `json:"entities"`
			Cursor   *string  `json:"cursor"`
		}
		if json.Unmarshal(args, &a) != nil {
			return worker.ErrInvalid
		}
		read.Query = &pb.Read_Search{Search: &pb.Search{Query: a.Query, Entities: a.Entities, Cursor: a.Cursor}}
	case "get_sources":
		var a struct {
			IDs []string `json:"ids"`
		}
		if json.Unmarshal(args, &a) != nil {
			return worker.ErrInvalid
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
			return worker.ErrInvalid
		}
		read.Query = &pb.Read_Battles{Battles: &pb.Battles{Parties: a.Parties, Region: a.Region}}
	case "read_map":
		var a struct {
			Places []string `json:"places"`
		}
		if json.Unmarshal(args, &a) != nil {
			return worker.ErrInvalid
		}
		read.Query = &pb.Read_Geography{Geography: &pb.MapQuery{Places: a.Places}}
	default:
		return worker.ErrInvalid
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
	case errors.Is(err, worker.ErrStale), errors.Is(err, runtime.ErrStale):
		code = "stale"
	case errors.Is(err, runtime.ErrInvalid):
		code = "invalid"
	case errors.Is(err, worker.ErrSkip):
		code = "skip"
	}
	metrics.LLMFailures.WithLabelValues(stage, code).Inc()
	metrics.Error("llm", code)
}

// classify maps runtime dispositions to the worker's retry vocabulary. Unknown
// provider errors stay transient so Game owns the failure budget.
func classify(err error) error {
	switch {
	case errors.Is(err, worker.ErrStale), errors.Is(err, runtime.ErrInvalid):
		if errors.Is(err, worker.ErrStale) {
			return worker.ErrStale
		}
		return worker.ErrInvalid
	case errors.Is(err, runtime.ErrStale):
		return worker.ErrStale
	case errors.Is(err, runtime.ErrTemporary):
		return errors.New("provider_temporary")
	}
	return err
}
