package bundle

import (
	"strings"
	"testing"
)

// The battle and review system prompts must teach format, not leak concrete
// scenario IDs from the rules as ready-made answers (for example a region ID
// the model then copies into changes.region without the state containing it).
func TestBattleAndReviewPromptsLeakNoExampleIDs(t *testing.T) {
	for _, stage := range []string{"battle", "review"} {
		sys, _, err := Render(stage, map[string]any{})
		if err != nil {
			t.Fatalf("%s render: %v", stage, err)
		}
		for _, id := range []string{"R7", "ES.ports", "E90.1", "T8", "T9"} {
			if strings.Contains(sys, id) {
				t.Fatalf("%s prompt leaks example ID %q", stage, id)
			}
		}
	}
}
