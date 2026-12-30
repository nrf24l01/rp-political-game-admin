//go:build live

package live

import (
	"encoding/json"
	"strings"
	"testing"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/workflows"
)

// TestLiveWarOrder checks the war-chronicle rule on a synthetic post: a slogan
// plus an order to send all troops and equipment on the offensive, from a
// single source.country, without any named unit or strength. The order must
// become a country.policy report attributed to source.country with a verbatim
// quote of the order itself, and no objective effect may be installed.
func TestLiveWarOrder(t *testing.T) {
	m, cfg := providerFor(t)
	text := "Слава нашей непобедимой армии, грядёт великая победа!\n" +
		"Приказ ставки: все войска и технику направить в решительное наступление."
	in := domain.Input{
		Context: domain.Context{
			Date: "1936-06-02",
			Entities: map[string][]string{
				"SU": {"SU", "СССР", "Советский Союз"},
				"US": {"US", "США", "Соединённые Штаты"},
			},
			Keys:      domain.Keys,
			Countries: []string{"SU", "US"},
		},
		Source: &domain.Source{
			ID:      "E901.1",
			Text:    text,
			Date:    "1936-06-02",
			Country: "SU",
			WarPost: true,
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	svc := &workflows.Service{Model: m, Config: cfg}
	res, _, err := svc.Workflow(t.Context(), bus.Extract, &pb.ContextReply{InputJson: raw})
	if err != nil {
		t.Fatalf("extract failed: %v", err)
	}
	ex := res.GetExtraction()
	if ex == nil {
		t.Fatal("no extraction in result")
	}
	order := false
	for _, e := range ex.Effects {
		if e.Op == "set" || e.Op == "add" || e.Op == "end" {
			t.Errorf("objective effect from a war post: %+v", e)
			continue
		}
		if e.Subject != "SU" || e.Key != "policy" || e.Op != "report" {
			t.Errorf("unexpected effect outside the source-country policy report: %+v", e)
			continue
		}
		if !strings.Contains(text, e.Quote) {
			t.Errorf("quote is not a verbatim substring: %q", e.Quote)
			continue
		}
		if strings.Contains(e.Quote, "наступление") && strings.Contains(e.Quote, "войска") {
			order = true
		}
	}
	if !order {
		t.Fatalf("no policy report quoting the offensive order: effects=%+v unresolved=%+v", ex.Effects, ex.Unresolved)
	}
}
