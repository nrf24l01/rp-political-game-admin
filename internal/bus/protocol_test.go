package bus

import (
	"github.com/google/uuid"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"google.golang.org/protobuf/proto"
	"testing"
)

func TestT09Oneof(t *testing.T) {
	r := &pb.Read{Scope: &pb.Scope{JobId: uuid.NewString(), AttemptId: uuid.NewString(), Grant: make([]byte, 32)}, Query: &pb.Read_Restrictions{Restrictions: &pb.RestrictedChoice{}}}
	data, _ := proto.Marshal(r)
	for _, s := range []string{"unknown", State, "ai.v1.results.battle"} {
		if Decode(s, data, new(pb.Read)) == nil {
			t.Fatalf("accepted %s", s)
		}
	}
	if err := Decode(Restrictions, data, new(pb.Read)); err != nil {
		t.Fatal(err)
	}
	if Decode(Restrictions, append(data, 0xf8, 0x07, 0x01), new(pb.Read)) == nil {
		t.Fatal("unknown field")
	}
}
