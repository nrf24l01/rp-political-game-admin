package domain

import (
	"testing"
)

// A host-created country beyond knownCountries (a long catalog code such as
// ATLANTIDA) controls a place only once the host registered it in the
// country catalog: before registration the value is rejected, after
// registration the explicit catalog set accepts it. Places (bridge M,
// district R7) are never valid control holders, catalog or not.
func TestControlCountryValues(t *testing.T) {
	s, w := trainingWorld(t)
	entities := s.Entities
	entities["ATLANTIDA"] = []string{"Атлантида"}
	registered := map[string]bool{"ATLANTIDA": true}

	// Before registration the catalog does not know the code.
	src := Source{ID: "E80.1", Date: s.Day, Text: "Атлантида заняла участок R7."}
	x := Extraction{Effects: []Effect{{Subject: "R7", Key: "control", Op: "set", Value: "ATLANTIDA", Quote: "Атлантида заняла участок R7."}}}
	if err := ValidateExtraction(src, x, w.At(s.Day), entities); err == nil {
		t.Fatal("accepted unregistered ATLANTIDA as control holder")
	}

	// After registration the explicit catalog set accepts it.
	if err := ValidateExtraction(src, x, w.At(s.Day), entities, registered); err != nil {
		t.Fatalf("registered ATLANTIDA rejected: %v", err)
	}
	w2 := w
	if err := w2.Apply(src, x, entities, registered); err != nil {
		t.Fatalf("apply: %v", err)
	}
	worldFact(t, w2, s.Day, "R7", "control", "ATLANTIDA")

	// A bridge or a district is never a control holder, even in the catalog.
	places := map[string][]string{"M": {"мост M"}, "R7": {"участок R7"}}
	placeCatalog := map[string]bool{"M": true, "R7": true}
	for _, e := range []Effect{
		{Subject: "G", Key: "control", Op: "set", Value: "M", Quote: "Мост M контролирует город G."},
		{Subject: "G", Key: "control", Op: "set", Value: "R7", Quote: "Район R7 контролирует город G."},
	} {
		psrc := Source{ID: "E81.1", Date: s.Day, Text: e.Quote}
		if err := ValidateExtraction(psrc, Extraction{Effects: []Effect{e}}, w2.At(s.Day), places, placeCatalog); err == nil {
			t.Errorf("accepted %q as control holder", e.Value)
		}
	}
}

// CheckBattle mirrors the extraction rule: a change to a registered host
// country is valid, a change to a bridge or a district is not.
func TestBattleChangeCountryValues(t *testing.T) {
	pools := []Pool{{ID: "A1", Side: "A", Unit: "people", Max: intp(10)}}
	allowed := Allowed{"E1.1": true}
	sides := `[{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[{"pool":"A1","category":"combat","unit":"people","min":0,"max":0,"basis":"нет контакта","refs":["E1.1"]}],"refs":["E1.1"]},
		  {"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]}]`
	control := map[string]string{"R7": "A"}
	entities := map[string][]string{"ATLANTIDA": {"Атлантида"}, "M": {"мост M"}, "R7": {"участок R7"}}
	countries := CountrySet([]string{"ATLANTIDA"})
	change := func(after string) []byte {
		return battleData(t, sides, `[{"region":"R7","before":"A","after":"`+after+`","refs":["E1.1"]}]`)
	}
	for _, after := range []string{"ATLANTIDA", "B"} {
		if _, err := CheckBattle(change(after), pools, allowed, nil, control, entities, countries); err != nil {
			t.Errorf("rejected change to %q: %v", after, err)
		}
	}
	for _, after := range []string{"M", "R7"} {
		if _, err := CheckBattle(change(after), pools, allowed, nil, control, entities, countries); err == nil {
			t.Errorf("accepted change to place %q", after)
		}
	}
}
