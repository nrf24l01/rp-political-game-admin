package workflows

import (
	"context"
	"encoding/json"
	"fmt"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/runtime"
)

// answer produces the private reply of one permitted asker. The result is
// delivered only to that grant and never enters a public result subject.
func (s *Service) answer(ctx context.Context, reply *pb.ContextReply, in domain.Input) (*pb.PublicResult, []byte, error) {
	allowed := in.Allowed()
	payload := map[string]any{"question": in.Question, "date": in.Date, "evidence": in.Evidence,
		"state": in.State, "places": in.Places}
	validate := func(raw json.RawMessage) error {
		_, err := domain.CheckAnswer(raw, allowed)
		if err != nil {
			return fmt.Errorf("%w: answer rules failed: fields status/text/refs; every ref must be an ID received in evidence or tool results; status known/conflict/hypothesis needs at least one ref", runtime.ErrInvalid)
		}
		return nil
	}
	out, err := s.run(ctx, "answer", payload, s.reads(reply.Scope, &allowed), validate)
	if err != nil {
		return nil, nil, err
	}
	return nil, out, nil
}
