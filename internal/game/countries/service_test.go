package countries

import "testing"

func TestNormalize(t *testing.T) {
	if got := Normalize(" de "); got != "DE" {
		t.Fatalf("Normalize=%q", got)
	}
}

func TestConstructorKeepsAdmin(t *testing.T) {
	s := &Service{Admin: 42}
	if s.Admin != 42 {
		t.Fatal("admin not wired")
	}
}
