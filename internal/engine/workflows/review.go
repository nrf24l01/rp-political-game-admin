package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

type reviewIssue struct {
	Code string   `json:"code"`
	Path string   `json:"path"`
	Refs []string `json:"refs"`
}

// askReview runs the independent review stage. Its session is fresh: no writer
// input, no candidate history and no tools cross the boundary.
func (s *Service) askReview(ctx context.Context, task string, candidate json.RawMessage, in domain.Input, goal any) ([]reviewIssue, error) {
	var cand any
	if json.Unmarshal(candidate, &cand) != nil {
		return nil, worker.ErrInvalid
	}
	evidence := map[string]any{"date": in.Date, "country": in.Country, "evidence": in.Evidence, "state": in.State, "places": in.Places, "entities": in.Entities}
	if goal != nil {
		evidence["goal"] = goal
	}
	payload := map[string]any{"candidate": cand, "task": task, "evidence": evidence}
	out, err := s.run(ctx, "review", payload, nil, func(raw json.RawMessage) error {
		if domain.Validate("review", raw) != nil {
			return runtime.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var r struct {
		Issues []reviewIssue `json:"issues"`
	}
	if json.Unmarshal(out, &r) != nil {
		return nil, worker.ErrInvalid
	}
	for _, issue := range r.Issues {
		metrics.LLMReviewIssues.WithLabelValues(task, issue.Code).Inc()
	}
	return r.Issues, nil
}

// reviewed runs the independent review. Concrete issues trigger exactly one
// semantic repair of the original stage, followed by one fresh review.
func (s *Service) reviewed(ctx context.Context, task string, candidate json.RawMessage, originalInput any, in domain.Input, goal any, validateOriginal func(json.RawMessage) error) (json.RawMessage, error) {
	issues, err := s.askReview(ctx, task, candidate, in, goal)
	if err != nil {
		return nil, err
	}
	if len(issues) == 0 {
		return candidate, nil
	}
	issuesJSON, err := json.Marshal(map[string]any{"issues": issues})
	if err != nil {
		return nil, worker.ErrInvalid
	}
	fixed, err := runtime.RepairOnce(ctx, runtime.FromChat(s.Model), s.Config, task, originalInput, candidate, issuesJSON, validateOriginal)
	if err != nil {
		return nil, classify(err)
	}
	again, err := s.askReview(ctx, task, fixed, in, goal)
	if err != nil {
		return nil, err
	}
	if len(again) > 0 {
		return nil, worker.ErrInvalid
	}
	return fixed, nil
}

// restricted asks Game which sources are available only to this selection. A
// missing projection is retryable; a stale grant is terminal.
func (s *Service) restricted(ctx context.Context, scope *pb.Scope) ([]domain.Source, error) {
	if s.Bus == nil {
		return nil, worker.ErrInvalid
	}
	read := &pb.Read{Scope: scope, Query: &pb.Read_Restrictions{Restrictions: &pb.RestrictedChoice{}}}
	reply := new(pb.ReadReply)
	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.Bus.Request(tctx, bus.Restrictions, read, reply); err != nil {
		return nil, errors.New("restrictions_unavailable")
	}
	if reply.Code == bus.Stale {
		return nil, worker.ErrStale
	}
	if reply.Code != bus.OK {
		return nil, worker.ErrInvalid
	}
	var page struct {
		Sources []domain.Source `json:"sources"`
	}
	if json.Unmarshal(reply.PageJson, &page) != nil {
		return nil, worker.ErrInvalid
	}
	return page.Sources, nil
}
