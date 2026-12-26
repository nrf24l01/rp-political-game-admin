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
)

type npcOption struct {
	LocalID  string   `json:"local_id"`
	Kind     string   `json:"kind"`
	Action   string   `json:"action"`
	Refs     []string `json:"refs"`
	Requires []struct {
		Subject string `json:"subject"`
		Key     string `json:"key"`
		Value   string `json:"value"`
	} `json:"requires"`
	Thread   string  `json:"thread"`
	CauseRef *string `json:"cause_ref"`
}

func (s *Service) npc(ctx context.Context, reply *pb.ContextReply, in domain.Input) (*pb.PublicResult, []byte, error) {
	if in.Country == "" {
		return nil, nil, ErrInvalid
	}
	allowed := in.Allowed()
	for _, f := range in.State {
		if f.Ref != "" {
			allowed[f.Ref] = true
		}
	}
	payload := map[string]any{
		"country": in.Country, "date": in.Date, "profile": in.Profile,
		"evidence": in.Evidence, "state": in.State, "recent": in.Recent,
		"places": in.Places, "aliases": in.Entities,
	}
	tools := s.toolSet(reply.Scope, &in, &allowed, npcTools)
	facts := in.State
	validatePlan := func(_ string, raw json.RawMessage) error {
		if domain.Validate("npc_plan", raw) != nil {
			return fmt.Errorf("%w: npc_plan JSON schema mismatch: options array, each with local_id a/b/c, kind, action, refs, requires, thread, cause_ref", runtime.ErrInvalid)
		}
		var plan struct {
			Options []npcOption `json:"options"`
		}
		if json.Unmarshal(raw, &plan) != nil {
			return runtime.ErrInvalid
		}
		seen := map[string]bool{}
		for i := range plan.Options {
			if plan.Options[i].CauseRef != nil && *plan.Options[i].CauseRef == "" {
				plan.Options[i].CauseRef = nil
			}
		}
		for _, o := range plan.Options {
			if seen[o.LocalID] || !allowed.Check(o.Refs) || len(o.Refs) == 0 || strings.TrimSpace(o.Action) == "" || o.Thread == "" {
				return fmt.Errorf("%w: npc_plan rules failed: local_id unique, refs nonempty and only received source IDs, action nonempty, thread is open line ID", runtime.ErrInvalid)
			}
			seen[o.LocalID] = true
			if o.Kind == "pivot" && (o.CauseRef == nil || *o.CauseRef == "" || !allowed[*o.CauseRef]) {
				return fmt.Errorf("%w: npc_plan pivot requires cause_ref to a received source ID", runtime.ErrInvalid)
			}
			if o.CauseRef != nil && !allowed[*o.CauseRef] {
				return fmt.Errorf("%w: npc_plan cause_ref is not a received source ID", runtime.ErrInvalid)
			}
			for _, req := range o.Requires {
				if !factEquals(facts, req.Subject, req.Key, req.Value) {
					return fmt.Errorf("%w: npc_plan requires must exactly match current state facts subject/key/value", runtime.ErrInvalid)
				}
			}
		}
		return nil
	}
	out, err := runtime.Run(ctx, s.Model, "npc_plan", payload, tools, validatePlan)
	if err != nil {
		failMetric("npc_plan", err)
		return nil, nil, classify(err)
	}
	var plan struct {
		Options []npcOption `json:"options"`
	}
	if json.Unmarshal(out, &plan) != nil {
		return nil, nil, ErrInvalid
	}
	plan.Options = compatibleOptions(plan.Options, facts, allowed)
	if len(plan.Options) == 0 {
		return nil, nil, ErrSkip
	}
	selected := &plan.Options[0]
	restricted, err := s.restricted(ctx, reply.Scope)
	if err != nil {
		return nil, nil, err
	}
	if len(restricted) > 0 {
		choice, err := s.selectNpc(ctx, in, plan.Options, restricted)
		if err != nil {
			return nil, nil, err
		}
		if choice == "" {
			return nil, nil, ErrSkip
		}
		found := false
		for i := range plan.Options {
			if plan.Options[i].LocalID == choice {
				selected = &plan.Options[i]
				found = true
			}
		}
		if !found {
			return nil, nil, ErrInvalid
		}
	}
	// Only the selected public option crosses into the writing stage. Its
	// evidence set is rebuilt from the writer input, not from planner tool calls.
	writeAllowed := in.Allowed()
	for _, f := range in.State {
		if f.Ref != "" {
			writeAllowed[f.Ref] = true
		}
	}
	for _, src := range in.Evidence {
		writeAllowed[src.ID] = true
	}
	for _, ref := range selected.Refs {
		writeAllowed[ref] = true
	}
	writePayload := map[string]any{
		"country": in.Country, "date": in.Date, "evidence": in.Evidence,
		"state": in.State, "option": selected,
	}
	validateWrite := func(_ string, raw json.RawMessage) error {
		if domain.Validate("npc_write", raw) != nil {
			return fmt.Errorf("%w: npc_write JSON schema mismatch: fields text and refs", runtime.ErrInvalid)
		}
		var w struct {
			Text string   `json:"text"`
			Refs []string `json:"refs"`
		}
		if json.Unmarshal(raw, &w) != nil || len(w.Refs) == 0 || !writeAllowed.Check(w.Refs) || strings.TrimSpace(w.Text) == "" || len([]rune(w.Text)) > 1200 {
			return fmt.Errorf("%w: npc_write rules failed: text nonempty, refs subset of received source IDs", runtime.ErrInvalid)
		}
		for _, r := range w.Refs {
			if strings.HasPrefix(r, "S") && !strings.HasPrefix(r, "SC.") {
				return runtime.ErrInvalid
			}
		}
		return nil
	}
	written, err := runtime.Run(ctx, s.Model, "npc_write", writePayload, nil, validateWrite)
	if err != nil {
		failMetric("npc_write", err)
		return nil, nil, classify(err)
	}
	fixed, err := s.reviewed(ctx, "npc_write", written, writePayload, in, selected, validateWrite)
	if err != nil {
		return nil, nil, err
	}
	written = fixed
	var w struct {
		Text string   `json:"text"`
		Refs []string `json:"refs"`
	}
	if json.Unmarshal(written, &w) != nil {
		return nil, nil, ErrInvalid
	}
	post := &pb.PublicPost{
		Text: w.Text, Refs: w.Refs, Thread: selected.Thread, Action: selected.Action,
		Kind: selected.Kind, CauseRef: selected.CauseRef,
	}
	for _, r := range selected.Requires {
		post.Requires = append(post.Requires, &pb.Requirement{Subject: r.Subject, Key: r.Key, Value: r.Value})
	}
	return &pb.PublicResult{Result: &pb.PublicResult_Npc{Npc: post}}, nil, nil
}

func factEquals(facts []domain.Fact, subject, key, value string) bool {
	for _, f := range facts {
		if f.Subject == subject && f.Key == key && f.Value == value {
			return true
		}
	}
	return false
}

func compatibleOptions(options []npcOption, facts []domain.Fact, allowed domain.Allowed) []npcOption {
	var keep []npcOption
	for _, o := range options {
		ok := allowed.Check(o.Refs) && len(o.Refs) > 0
		for _, r := range o.Requires {
			if !factEquals(facts, r.Subject, r.Key, r.Value) {
				ok = false
			}
		}
		if ok {
			keep = append(keep, o)
		}
	}
	return keep
}

func (s *Service) restricted(ctx context.Context, scope *pb.Scope) ([]domain.Source, error) {
	read := &pb.Read{Scope: scope, Query: &pb.Read_Restrictions{Restrictions: &pb.RestrictedChoice{}}}
	reply := new(pb.ReadReply)
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err := s.Bus.Request(tctx, bus.Restrictions, read, reply)
	cancel()
	if err != nil {
		return nil, errors.New("restrictions_unavailable")
	}
	if reply.Code == bus.Stale {
		return nil, ErrStale
	}
	if reply.Code != bus.OK {
		return nil, ErrInvalid
	}
	var page struct {
		Sources []domain.Source `json:"sources"`
	}
	if json.Unmarshal(reply.PageJson, &page) != nil {
		return nil, ErrInvalid
	}
	return page.Sources, nil
}

func (s *Service) selectNpc(ctx context.Context, in domain.Input, options []npcOption, restricted []domain.Source) (string, error) {
	payload := map[string]any{"country": in.Country, "options": options, "restricted": restricted}
	valid := map[string]bool{"": true}
	for _, o := range options {
		valid[o.LocalID] = true
	}
	validate := func(_ string, raw json.RawMessage) error {
		if domain.Validate("npc_select", raw) != nil {
			return fmt.Errorf("%w: npc_select JSON schema mismatch: only field choice with offered local_id or null", runtime.ErrInvalid)
		}
		var sel struct {
			Choice *string `json:"choice"`
		}
		if json.Unmarshal(raw, &sel) != nil {
			return runtime.ErrInvalid
		}
		if sel.Choice == nil {
			return nil
		}
		ok, exists := valid[*sel.Choice]
		if !exists || !ok {
			return fmt.Errorf("%w: npc_select choice must be one of offered local_ids or null", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := runtime.Run(ctx, s.Model, "npc_select", payload, nil, validate)
	if err != nil {
		failMetric("npc_select", err)
		return "", classify(err)
	}
	var sel struct {
		Choice *string `json:"choice"`
	}
	if json.Unmarshal(out, &sel) != nil {
		return "", ErrInvalid
	}
	if sel.Choice == nil {
		return "", nil
	}
	return *sel.Choice, nil
}
