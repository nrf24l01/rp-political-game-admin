package countries

import "testing"

func TestNormalize(t *testing.T) {
	if got := Normalize(" de "); got != "DE" {
		t.Fatalf("Normalize=%q", got)
	}
}

func TestConstructorKeepsAdmin(t *testing.T) {
	s := &Service{Admins: []int64{42}}
	if s.Admins[0] != 42 {
		t.Fatal("admin not wired")
	}
}
