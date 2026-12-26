package domain

import "testing"

func TestStrictAnswer(t *testing.T) {
	for _, x := range []string{`{"status":"unknown","text":"?","refs":[],"address":3}`, `{"status":"unknown","text":"?","refs":[]} {}`, `null`, `{"status":"unknown","text":"?","refs":[],"text":"duplicate"}`} {
		if Validate("answer", []byte(x)) == nil {
			t.Fatal(x)
		}
	}
	if err := Validate("answer", []byte(`{"status":"unknown","text":"?","refs":[]}`)); err != nil {
		t.Fatal(err)
	}
}
