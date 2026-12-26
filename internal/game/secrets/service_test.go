package secrets

import "testing"

func TestAudienceNames(t *testing.T) {
	if got := AudienceNames([]int64{1, 2, 3}); got != "1, 2, 3" {
		t.Fatalf("%q", got)
	}
}
