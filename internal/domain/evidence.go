package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode"
)

// allowedKey reports whether a predicate belongs to an entity kind. An
// unsupported combination would store a fact no reader can interpret.
func allowedKey(kind, key string) bool {
	switch kind {
	case "place":
		return placeKeys[key]
	case "unit":
		return unitKeys[key]
	case "project":
		return projectKeys[key]
	case "agreement":
		return agreementKeys[key]
	case "office":
		return officeKeys[key]
	case "asset":
		return assetKeys[key]
	case "country":
		return key == "policy"
	}
	return false
}

// mentioned reports whether alias names something in text as a whole token. A
// bare substring is not enough: "R7" inside "R77" names another object, and a
// claim about R7 must not be sourced from it.
func mentioned(text, alias string) bool {
	low, a := norm(text), norm(alias)
	if a == "" {
		return false
	}
	for start := 0; ; {
		i := strings.Index(low[start:], a)
		if i < 0 {
			return false
		}
		i += start
		end := i + len(a)
		if !wordByte(low, i-1) && !wordByte(low, end) {
			return true
		}
		start = i + 1
	}
}

// wordByte reports whether position i holds a letter or digit. UTF-8
// continuation bytes are >= 0x80, so Cyrillic counts as a word too.
func wordByte(s string, i int) bool {
	if i < 0 || i >= len(s) {
		return false
	}
	b := s[i]
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// grounded reports whether the quote supports the subject at all. The office is
// evidenced by its holder (checked with the value) and the agreement by the
// states that take part in it, so the subject alias itself is not required
// there.
func (s Scenario) grounded(text, id string) bool {
	switch s.kind(id) {
	case "office":
		return true
	case "agreement":
		return s.countryMentioned(text)
	}
	return s.subjectMentioned(text, id)
}

func (s Scenario) countryMentioned(text string) bool {
	for id := range s.Entities {
		if s.kind(id) == "country" && s.subjectMentioned(text, id) {
			return true
		}
	}
	return false
}

// sideNamed reports whether the quote names a holder (side A/B or a country).
// Such a statement cannot be reduced to an unknown holder without losing it.
func (s Scenario) sideNamed(text string) bool {
	for _, word := range strings.FieldsFunc(norm(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if word == "a" || word == "b" {
			return true
		}
	}
	return s.countryMentioned(text)
}

// sameClause requires the subject and the claim to share one sentence, so that a
// statement about one object cannot lend evidence to another.
func (s Scenario) sameClause(text, id string, words ...string) bool {
	for _, part := range strings.FieldsFunc(text, func(r rune) bool {
		return r == '.' || r == '!' || r == '?' || r == ';' || r == '\n'
	}) {
		if s.subjectMentioned(part, id) && hasAny(part, words...) {
			return true
		}
	}
	return false
}

// token reports whether a value carries meaning. Placeholders such as "?" or "-"
// must never be stored as a fact.
func token(v string) bool {
	for _, r := range v {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// numberToken reports whether the quote states exactly this integer. A fragment
// of a decimal ("1" in "1.5") or a scaled figure ("40" in "40 тысяч") is a
// different claim.
func numberToken(text, value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			continue
		}
		j := i
		for j < len(text) && text[j] >= '0' && text[j] <= '9' {
			j++
		}
		if text[i:j] == value && !decimalAt(text, i, j) && !scaled(text[j:]) {
			return true
		}
		i = j
	}
	return false
}

func decimalAt(text string, i, j int) bool {
	return i > 0 && text[i-1] == '.' || j < len(text) && text[j] == '.'
}

var scaleWords = []string{"тысяч", "тыс", "млн", "миллион", "миллиард", "сотн"}

func scaled(rest string) bool {
	return hasAny(nextWord(rest), scaleWords...)
}

// nextWord returns the first word of rest without leading spaces.
func nextWord(rest string) string {
	rest = strings.TrimLeft(rest, " \u00a0\t")
	end := strings.IndexFunc(rest, func(r rune) bool { return !unicode.IsLetter(r) })
	if end < 0 {
		return rest
	}
	return rest[:end]
}

// numberWithUnit reports whether the figure appears next to a word of the
// claimed unit, so that "40 машин, 120 человек" cannot state 40 people.
func numberWithUnit(text, value string, units []string) bool {
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	for i, w := range words {
		if w != value {
			continue
		}
		if i > 0 && hasAny(strings.ToLower(words[i-1]), units...) {
			return true
		}
		for j := i + 1; j < len(words) && j <= i+2; j++ {
			if hasAny(strings.ToLower(words[j]), units...) {
				return true
			}
		}
	}
	return false
}

var battleEpisode = regexp.MustCompile(`(?i)\bb(\d{1,4})\b`)

// episode extracts the battle marker ("B17") that ties a statement to one
// episode. Without it two equal reports cannot be told apart, so losses are only
// reconciled when the quote names the battle.
func episode(text string) string {
	m := battleEpisode.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	return "B" + m[1]
}

// personKey keeps one identity for one person name: a name that is not in the
// catalogue gets a stable synthetic ID instead of a new one per report.
func personKey(subject, name string) string {
	country, _, _ := strings.Cut(subject, ".")
	sum := sha256.Sum256([]byte(norm(name)))
	return "tmp." + strings.ToUpper(country) + ".person." + hex.EncodeToString(sum[:4])
}
