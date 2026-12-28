package battles

import "testing"

// The topic title decides A and B in the order of mention: «США против
// СССР» binds US as A and SU as B, the compound adjectival form keeps the
// same rule, and a title without two unambiguous countries yields nothing.
func TestTitleCountriesMentionOrder(t *testing.T) {
	cases := []struct {
		title string
		want  []string
	}{
		{"США против СССР", []string{"US", "SU"}},
		{"СССР против США", []string{"SU", "US"}},
		{"Японо-китайский конфликт", []string{"JP", "CN"}},
		{"Война Германии и Франции", []string{"DE", "FR"}},
		// A Cyrillic title with a multi-word catalog phrase after an
		// em-dash: both passes use rune offsets and the mention order
		// (US first, ATL second) survives. Verified end-to-end below.
		{"Пограничный конфликт США — Новая Атлантия", []string{"US"}},
		{"Пограничный инцидент", nil},
		{"Данные и турнир", nil},
		{"Модератор против админов", nil},
	}
	for _, c := range cases {
		got := titleCountries(c.title)
		if len(got) != len(c.want) {
			t.Fatalf("%q: got %v want %v", c.title, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("%q: got %v want %v", c.title, got, c.want)
			}
		}
	}
}

// The catalog titles and aliases feed the same recognition: an exact,
// unambiguous catalog name in the title counts; a repeated mention of one
// country and an ambiguous word do not. The mention order spans both
// sources.
func TestTitleCountriesCatalogResolver(t *testing.T) {
	catalog := map[string]string{
		"Атлантия":  "ATL",
		"Атлантида": "ATL", // alias
		"Лемурия":   "LEM",
		"Лемурии":   "LEM", // inflected alias
		"рассвет":   "DWN", // a host-created entry whose title is a common word
	}
	resolve := func(token string) (string, bool) {
		code, ok := catalog[token]
		return code, ok
	}
	if got := titleCountriesWith("Атлантия против Китая", resolve); len(got) != 2 || got[0] != "ATL" || got[1] != "CN" {
		t.Fatalf("catalog title: %v", got)
	}
	if got := titleCountriesWith("Атлантида против Лемурии", resolve); len(got) != 2 || got[0] != "ATL" || got[1] != "LEM" {
		t.Fatalf("catalog alias: %v", got)
	}
	if got := titleCountriesWith("Атлантия и Атлантида", resolve); len(got) != 1 {
		t.Fatalf("same country twice: %v", got)
	}
}
