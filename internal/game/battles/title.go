package battles

import (
	"slices"
	"sort"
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
// nothing.
func titleCountries(title string) []string {
	var codes []string
	for _, token := range strings.FieldsFunc(title, func(r rune) bool {
		return !unicode.IsLetter(r) && r != '-'
	}) {
		for _, part := range strings.Split(token, "-") {
			if code, ok := DictionaryCountry(part); ok {
				codes = append(codes, code)
				continue
			}
			lower := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(part), "@"))
			for stem := lower; len(stem) >= 4; stem = stem[:len(stem)-1] {
				if code, ok := countryStem[stem]; ok {
					codes = append(codes, code)
					break
				}
			}
		}
	}
	sort.Strings(codes)
	return slices.Compact(codes)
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
