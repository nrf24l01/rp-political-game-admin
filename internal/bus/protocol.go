package bus

import (
	"context"
	"errors"
	"github.com/google/uuid"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"time"
)

const (
	Begin         = "game.v1.run.begin"
	Status        = "game.v1.run.status"
	Fail          = "game.v1.run.fail"
	State         = "game.v1.world.state"
	Search        = "game.v1.events.search"
	Sources       = "game.v1.events.get"
	Plans         = "game.v1.country.strategy"
	Battles       = "game.v1.battles.history"
	Geography     = "game.v1.geography.get"
	Restrictions  = "game.v1.knowledge.get"
	DeliverBattle = "game.v1.battle.deliver"
	DeliverAnswer = "game.v1.answer.deliver"
	OK            = pb.Code_CODE_OK
	Retry         = pb.Code_CODE_RETRY
	Stale         = pb.Code_CODE_STALE
	Done          = pb.Code_CODE_DONE
	Unknown       = pb.Code_CODE_UNKNOWN_DELIVERY
	Rejected      = pb.Code_CODE_REJECTED
	InFlight      = pb.Code_CODE_IN_FLIGHT
)

var Core = []string{Begin, Status, Fail, State, Search, Sources, Plans, Battles, Geography, Restrictions, DeliverBattle, DeliverAnswer}
var ErrInvalidMessage = errors.New("invalid_message")

func id(s string) bool { return len(s) == 36 && uuid.Validate(s) == nil && s != uuid.Nil.String() }
func validScope(s *pb.Scope) bool {
	return s != nil && id(s.JobId) && id(s.AttemptId) && len(s.Grant) == 32
}
func validJob(j *pb.Job) bool {
	return j != nil && id(j.JobId) && j.GameId == "1" && Name[j.Kind] != "" && id(j.InputId) && j.BundleVersion == Bundle && j.Expected != nil && j.ExpiresAtUnixMs > time.Now().UnixMilli()
}
func validCode(c pb.Code) bool { return c >= OK && c <= InFlight }
func known(m protoreflect.Message) bool {
	if len(m.GetUnknown()) != 0 {
		return false
	}
	ok := true
	m.Range(func(f protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if f.Message() == nil {
			return true
		}
		if f.IsList() {
			for i := 0; i < v.List().Len(); i++ {
				if !known(v.List().Get(i).Message()) {
					ok = false
					break
				}
			}
		} else {
			ok = known(v.Message())
		}
		return ok
	})
	return ok
}
func readSubject(r *pb.Read) string {
	switch r.Query.(type) {
	case *pb.Read_State:
		return State
	case *pb.Read_Search:
		return Search
	case *pb.Read_Sources:
		return Sources
	case *pb.Read_Plans:
		return Plans
	case *pb.Read_Battles:
		return Battles
	case *pb.Read_Geography:
		return Geography
	case *pb.Read_Restrictions:
		return Restrictions
	}
	return ""
}
func valid(s string, m proto.Message) bool {
	if s == "" {
		return false
	}
	switch v := m.(type) {
	case *pb.Job:
		return validJob(v) && s == JobSubject[v.Kind]
	case *pb.Begin:
		return s == Begin && validJob(v.Job) && v.JobId == v.Job.JobId && id(v.AttemptId) && v.StreamName == Jobs && v.StreamSequence > 0 && v.DeliveryNo > 0
	case *pb.Status:
		return s == Status && id(v.JobId) && id(v.AttemptId)
	case *pb.Fail:
		return s == Fail && id(v.JobId) && id(v.AttemptId) && (v.ReasonCode == "invalid" || v.ReasonCode == "provider" || v.ReasonCode == "skip" || v.ReasonCode == "stale")
	case *pb.Read:
		return validScope(v.Scope) && readSubject(v) == s
	case *pb.Deliver:
		return validScope(v.Scope) && v.Bound != nil && (s == DeliverBattle && len(v.GetBattleJson()) > 0 || s == DeliverAnswer && len(v.GetAnswerJson()) > 0)
	case *pb.PublicResult:
		return id(v.ResultId) && id(v.JobId) && id(v.AttemptId) && v.Bound != nil && v.BundleVersion == Bundle && (s == ResultSubject[Extract] && v.GetExtraction() != nil || s == ResultSubject[NPC] && v.GetNpc() != nil)
	case *pb.ContextReply:
		return s == Begin && validCode(v.Code) && (v.Code != OK || validScope(v.Scope) && v.Bound != nil && len(v.InputJson) > 0 && v.ExpiresAtUnixMs > time.Now().UnixMilli())
	case *pb.Receipt:
		return (s == Status || s == Fail || s == DeliverAnswer || s == DeliverBattle) && validCode(v.Code) && id(v.JobId) && id(v.AttemptId)
	case *pb.ReadReply:
		return (s == State || s == Search || s == Sources || s == Plans || s == Battles || s == Geography || s == Restrictions) && validCode(v.Code) && (v.Code != OK || len(v.PageJson) > 0)
	}
	return false
}
func Decode(s string, data []byte, out proto.Message) error {
	if len(data) == 0 || len(data) > MaxPayload || (proto.UnmarshalOptions{RecursionLimit: 16}).Unmarshal(data, out) != nil || !known(out.ProtoReflect()) || !valid(s, out) {
		return ErrInvalidMessage
	}
	return nil
}
func (b *Bus) Request(ctx context.Context, s string, in, out proto.Message) error {
	if !valid(s, in) || proto.Size(in) > MaxPayload {
		return ErrInvalidMessage
	}
	data, err := proto.Marshal(in)
	if err != nil {
		return ErrInvalidMessage
	}
	msg, err := b.NC.RequestWithContext(ctx, s, data)
	if err != nil {
		return err
	}
	if err = Decode(s, msg.Data, out); err != nil {
		return err
	}
	if r, ok := out.(*pb.Receipt); ok {
		var job, attempt string
		switch v := in.(type) {
		case *pb.Status:
			job, attempt = v.JobId, v.AttemptId
		case *pb.Fail:
			job, attempt = v.JobId, v.AttemptId
		case *pb.Deliver:
			job, attempt = v.Scope.JobId, v.Scope.AttemptId
		}
		if job != r.JobId || attempt != r.AttemptId {
			return ErrInvalidMessage
		}
	}
	return nil
}
