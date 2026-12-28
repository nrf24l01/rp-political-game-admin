package battles

import (
	"regexp"
	"strings"
	"unicode"
)

// countryDictionary maps historical and modern country names (ru and en) to
// stable codes. Only exact matches are trusted: a ministerial or other
// position title never lands here. It lives with the battle side resolver so
// the /bind_war topic-title detection shares one truth with the tag
// recognition in the game package.
var countryDictionary = map[string]string{
	"ссср": "SU", "советский союз": "SU", "союз": "SU", "soviet union": "SU", "ussr": "SU",
	"россия": "RU", "russia": "RU",
	"латвия": "LV", "latvia": "LV",
	"литва": "LT", "lithuania": "LT",
	"эстония": "EE", "estonia": "EE",
	"германия": "DE", "germany": "DE",
	"франция": "FR", "france": "FR",
	"британия": "GB", "великобритания": "GB", "англия": "GB", "britain": "GB", "uk": "GB",
	"италия": "IT", "italy": "IT",
	"испания": "ES", "spain": "ES",
	"португалия": "PT", "portugal": "PT",
	"польша": "PL", "poland": "PL",
	"чехословакия": "CZ", "czechoslovakia": "CZ",
	"венгрия": "HU", "hungary": "HU",
	"румыния": "RO", "romania": "RO",
	"болгария": "BG", "bulgaria": "BG",
	"югославия": "YU", "yugoslavia": "YU",
	"греция": "GR", "greece": "GR",
	"турция": "TR", "turkey": "TR",
	"иран": "IR", "iran": "IR",
	"китай": "CN", "china": "CN",
	"япония": "JP", "japan": "JP",
	"сша": "US", "америка": "US", "usa": "US",
	"бразилия": "BR", "brazil": "BR",
	"аргентина": "AR", "argentina": "AR",
	"мексика": "MX", "mexico": "MX",
	"канада": "CA", "canada": "CA",
	"австралия": "AU", "australia": "AU",
	"нидерланды": "NL", "голландия": "NL", "netherlands": "NL",
	"бельгия": "BE", "belgium": "BE",
	"швеция": "SE", "sweden": "SE",
	"норвегия": "NO", "norway": "NO",
	"дания": "DK", "denmark": "DK",
	"финляндия": "FI", "finland": "FI",
	"швейцария": "CH", "switzerland": "CH",
	"австрия": "AT", "austria": "AT",
	"египет": "EG", "egypt": "EG",
	"албания": "AL", "albania": "AL",
	"монголия": "MN", "mongolia": "MN",
}

// russiaCode picks the code for a modern-Russia mention: RU when the
// catalog knows RU, otherwise SU when the catalog knows SU and RU is
// absent; without any catalog knowledge RU stays. A direct «СССР» or
// «советский» never lands here: the dictionary and the «совет» stem
// always resolve it to SU.
func russiaCode(known func(string) bool) string {
	if known != nil {
		if known("RU") {
			return "RU"
		}
		if known("SU") {
			return "SU"
		}
	}
	return "RU"
}

// russiaMention matches the modern-Russia names and their adjectival
// stems («Россия», «российский», «русско-»); the RU-or-SU preference of
// russiaCode decides the code. Everything else returns false.
func russiaMention(word string, known func(string) bool) (string, bool) {
	lower := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(word), "@"))
	switch {
	case lower == "россия" || lower == "russia":
		return russiaCode(known), true
	case strings.HasPrefix(lower, "российск"), strings.HasPrefix(lower, "русс"):
		return russiaCode(known), true
	}
	return "", false
}

// DictionaryCountry returns the code for an exact country-name match.
func DictionaryCountry(tag string) (string, bool) {
	key := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(tag), "@")))
	if key == "" {
		return "", false
	}
	code, ok := countryDictionary[key]
	return code, ok
}

// titleCountries extracts country codes from a topic title such as
// «Японо-китайский конфликт». Tokens split on spaces and hyphens; a
// compound adjectival stem («японо-», «китайск-») counts through its
// dictionary prefix, every other token as an exact country name. The
// prefix scan needs at least four characters, so common short words
// («данные», «турнир», «литература») never become countries. Only trusted
// names are returned: a position, a rank or free-form chatter yields
// nothing. The order is the order of mention in the title: the first
// mentioned country is side A, the second side B.
func titleCountries(title string) []string {
	return titleCountriesWith(title, nil)
}

// titleCountriesWith is titleCountries with an optional catalog resolver:
// a token the dictionary and the stem scan do not recognize is looked up
// as an exact catalog title or alias. Only an unambiguous catalog hit
// (exactly one entry) counts, so a shared or free-form word never binds a
// side. The mention order is preserved across both sources. The optional
// known predicate reports which codes the catalog actually carries and
// feeds the RU-or-SU preference of the Russia mentions; a catalog lookup
// without it keeps the RU default.
func titleCountriesWith(title string, catalog func(string) (string, bool), known ...func(string) bool) []string {
	knownFn := func(string) bool { return false }
	if len(known) > 0 {
		knownFn = known[0]
	}
	var codes []string
	seen := map[string]bool{}
	add := func(code string) {
		if code == "" || seen[code] {
			return
		}
		seen[code] = true
		codes = append(codes, code)
	}
	for _, token := range strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '-'
	}) {
		for _, part := range strings.Split(token, "-") {
			// The contextual RU-or-SU choice first: a title mention of
			// «Россия»/«русско-» follows the catalog; the plain RU of the
			// dictionary stays for the out-of-title resolvers.
			if code, ok := russiaMention(part, knownFn); ok {
				add(code)
				continue
			}
			if code, ok := DictionaryCountry(part); ok {
				add(code)
				continue
			}
			lower := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "@"))
			matched := false
			for stem := lower; len(stem) >= 4; stem = stem[:len(stem)-1] {
				if code, ok := countryStem[stem]; ok {
					add(code)
					matched = true
					break
				}
			}
			if matched || catalog == nil || lower == "" {
				continue
			}
			// Catalog titles and aliases: an exact, unambiguous match only.
			if code, ok := catalog(part); ok {
				add(code)
			}
		}
	}
	return codes
}

// titleSpans splits the title into letter/hyphen token runs with their
// byte positions, so a mention position survives the multi-part parsing.
type titleSpan struct {
	start int
	text  string
}

var titleTokenRE = regexp.MustCompile(`[\p{L}\-]+`)

func titleSpans(title string) []titleSpan {
	var out []titleSpan
	for _, loc := range titleTokenRE.FindAllStringIndex(title, -1) {
		out = append(out, titleSpan{loc[0], title[loc[0]:loc[1]]})
	}
	return out
}

// wordIndex finds a whole-phrase occurrence: the phrase must not continue
// a word on either side, so «роса» never matches inside «Россия».
func wordIndex(lower, phrase []rune) (int, bool) {
	for i := 0; i+len(phrase) <= len(lower); i++ {
		if !equalRunes(lower[i:i+len(phrase)], phrase) {
			continue
		}
		if i > 0 && unicode.IsLetter(lower[i-1]) {
			continue
		}
		if end := i + len(phrase); end < len(lower) && unicode.IsLetter(lower[end]) {
			continue
		}
		return i, true
	}
	return 0, false
}

func equalRunes(a, b []rune) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// countryStem maps adjectival stems of country names (the «Японо-китайский»
// form) to stable codes. Every stem is at least four characters and ends a
// word only in real adjectival forms; a short random prefix («дан» in
// «данные», «тур» in «турнир», «лит» in «литература») never matches.
var countryStem = map[string]string{
	"япон": "JP", "китай": "CN", "китая": "CN", "герман": "DE", "герма": "DE",
	"франц": "FR", "брит": "GB", "англи": "GB", "америк": "US", "итал": "IT",
	"испан": "ES", "португал": "PT", "поль": "PL", "турец": "TR", "иран": "IR",
	"греч": "GR", "венг": "HU", "румын": "RO", "болгар": "BG", "чехословац": "CZ",
	"швед": "SE", "норвеж": "NO", "датск": "DK", "финск": "FI", "швейцар": "CH",
	"егип": "EG", "албан": "AL", "монгол": "MN", "латв": "LV", "литов": "LT",
	"эстон": "EE", "югослав": "YU", "совет": "SU",
}
