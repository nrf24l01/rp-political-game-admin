package workflows

import (
	"encoding/json"
	"testing"

	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
)

// The historical tag must ride into the battle payload together with the
// message text, and stay absent when unknown.
func TestSideInputCarriesHistoricalTag(t *testing.T) {
	out := sideInput([]domain.Source{
		{ID: "A1", Text: "наступление", AuthorTag: "@pl"},
		{ID: "A2", Text: "отход"},
	})
	text, _ := out["text"].(string)
	for _, want := range []string{"наступление", "@pl", "отход"} {
		if !jsonContains(text, want) {
			t.Fatalf("missing %q in %q", want, text)
		}
	}
	refs, _ := out["refs"].([]string)
	if len(refs) != 2 || refs[0] != "A1" {
		t.Fatalf("refs broken: %v", refs)
	}
	// Serialized input keeps the tag for the model.
	raw, _ := json.Marshal(out)
	if !jsonContains(string(raw), "@pl") {
		t.Fatalf("tag lost: %s", raw)
	}
}

func jsonContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
