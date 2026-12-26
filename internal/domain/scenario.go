package domain

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// placeKinds is the closed vocabulary of catalogue entry types. Map rendering,
// battle regions and extraction all branch on it, so a misspelled kind is a
// broken fixture rather than a new category.
var placeKinds = map[string]bool{
	"border":   true,
	"bridge":   true,
	"city":     true,
	"port":     true,
	"region":   true,
	"district": true,
	"capital":  true,
	"facility": true,
}

// LoadScenario reads and validates the immutable starting point. Rules that the
// host, the engine and the extraction prompt rely on are checked once, here,
// instead of being repeated (and forgotten) in every caller.
func LoadScenario(path string) (Scenario, error) {
	var s Scenario
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return s, err
	}
	if len(data) > 4<<20 || shape(data) != nil {
		return s, ErrFact
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	if s.Geography != "" {
		more, err := loadGeography(filepath.Join(filepath.Dir(path), s.Geography))
		if err != nil {
			return s, err
		}
		s.Places = append(s.Places, more...)
	}
	if err := s.index(); err != nil {
		return s, err
	}
	if err := s.validate(); err != nil {
		return s, err
	}
	return s, nil
}

// geographyDoc is the external catalogue format (see docs/geography.md).
type geographyDoc struct {
	Version string  `json:"version"`
	Notice  string  `json:"notice,omitempty"`
	Places  []Place `json:"places"`
}

// loadGeography reads an external catalogue. Unlike the inline training places,
// a catalogue entry must cite a resolvable link: it carries claims about the
// past that the scenario author did not write himself.
func loadGeography(path string) ([]Place, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	var doc geographyDoc
	if len(data) > 4<<20 || shape(data) != nil || json.Unmarshal(data, &doc) != nil {
		return nil, ErrFact
	}
	if doc.Version == "" || len(doc.Places) == 0 {
		return nil, ErrFact
	}
	seen := map[string]bool{}
	for _, p := range doc.Places {
		if err := p.check(); err != nil {
			return nil, err
		}
		// A catalogue without a source link cannot be told apart from invention.
		if !isSourceURL(p.Source) {
			return nil, ErrFact
		}
		if seen[p.ID] {
			return nil, ErrFact
		}
		seen[p.ID] = true
	}
	return doc.Places, nil
}

func isSourceURL(v string) bool {
	u, err := url.Parse(strings.TrimSpace(v))
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// check validates one place of either catalogue.
func (p Place) check() error {
	if p.ID == "" || strings.TrimSpace(p.ID) != p.ID {
		return ErrFact
	}
	if len(p.Names) == 0 {
		return ErrFact
	}
	for _, n := range p.Names {
		if strings.TrimSpace(n) == "" {
			return ErrFact
		}
	}
	if strings.TrimSpace(p.Source) == "" {
		return ErrFact
	}
	if !validDate(p.From) || !validDate(p.Until) {
		return ErrDate
	}
	if p.From > p.Until {
		return ErrDate
	}
	if p.Kind == "" || !placeKinds[p.Kind] {
		return ErrFact
	}
	for _, n := range p.Neighbors {
		if strings.TrimSpace(n) == "" {
			return ErrEntity
		}
	}
	for _, f := range p.Facilities {
		if strings.TrimSpace(f) == "" {
			return ErrFact
		}
	}
	return nil
}

// index registers catalogue names as aliases and rejects an alias that would
// name two entities: such a scenario cannot map text to a stable ID at all.
func (s *Scenario) index() error {
	if s.Entities == nil {
		s.Entities = map[string][]string{}
	}
	for _, p := range s.Places {
		names := s.Entities[p.ID]
		for _, n := range p.Names {
			if !slices.ContainsFunc(names, func(x string) bool { return norm(x) == norm(n) }) {
				names = append(names, n)
			}
		}
		s.Entities[p.ID] = names
	}
	owner := map[string]string{}
	for id, aliases := range s.Entities {
		if strings.TrimSpace(id) == "" || strings.ContainsAny(id, "| \t\n") {
			return ErrEntity
		}
		for _, name := range append([]string{id}, aliases...) {
			key := norm(name)
			if key == "" {
				return ErrEntity
			}
			if other, ok := owner[key]; ok && other != id {
				return ErrEntity
			}
			owner[key] = id
		}
	}
	return nil
}

func (s Scenario) validate() error {
	if s.Version == "" || s.Day == "" || len(s.Countries) == 0 || len(s.Places) == 0 {
		return ErrFact
	}
	if !validDate(s.Day) {
		return ErrDate
	}
	places := map[string]Place{}
	for _, p := range s.Places {
		if err := p.check(); err != nil {
			return err
		}
		if _, ok := places[p.ID]; ok {
			return ErrFact
		}
		places[p.ID] = p
	}
	for _, p := range s.Places {
		for _, n := range p.Neighbors {
			if n == p.ID {
				return ErrEntity
			}
			if _, ok := places[n]; !ok {
				return ErrEntity
			}
		}
	}
	codes := map[string]bool{}
	for _, c := range s.Countries {
		if len(c.Code) != 2 || !isLetters(c.Code) || codes[c.Code] {
			return ErrFact
		}
		codes[c.Code] = true
		if strings.TrimSpace(c.Title) == "" || strings.TrimSpace(c.Profile) == "" || c.Player < 0 {
			return ErrFact
		}
		// A country that cannot be named in an event is unusable: every code
		// must resolve from its title and nothing else.
		if id, ok := s.Resolve(c.Title); !ok || id != c.Code {
			return ErrEntity
		}
	}
	groups := map[string][]Fact{}
	for _, f := range s.Facts {
		if err := s.checkFact(f); err != nil {
			return err
		}
		key := f.Subject + "|" + f.Key
		groups[key] = append(groups[key], f)
	}
	for _, facts := range groups {
		slices.SortFunc(facts, func(a, b Fact) int { return strings.Compare(a.Since, b.Since) })
		for i := 1; i < len(facts); i++ {
			// Two values for one predicate at one moment make the world
			// unanswerable, so overlapping intervals are rejected.
			if prev := facts[i-1]; prev.Until == "" || facts[i].Since < prev.Until {
				return ErrFact
			}
		}
	}
	return nil
}

// checkFact pins the shape of a starting fact: a stable subject, a predicate the
// subject kind allows, evidence that names the subject, and a value of the right
// domain.
func (s Scenario) checkFact(f Fact) error {
	id, ok := s.Resolve(f.Subject)
	if !ok || id != f.Subject {
		return ErrEntity
	}
	kind := s.kind(id)
	if !allowedKey(kind, f.Key) {
		return ErrFact
	}
	if strings.TrimSpace(f.Quote) == "" || !s.grounded(f.Quote, id) {
		return ErrQuote
	}
	if !validRef(f.Ref) {
		return ErrFact
	}
	if f.Unit != "" && f.Unit != unitFor(kind, f.Key) {
		return ErrFact
	}
	if f.Since != "" && !validDate(f.Since) {
		return ErrDate
	}
	if f.Until != "" && (!validDate(f.Until) || f.Since > f.Until) {
		return ErrDate
	}
	switch f.Key {
	case "control":
		if !isCountry(f.Value) {
			return ErrFact
		}
	case "defense":
		if !slices.Contains([]string{"none", "guards", "defended", "unknown"}, f.Value) {
			return ErrFact
		}
	case "personnel", "operational_aircraft":
		if _, ok := number(f.Value); !ok {
			return ErrFact
		}
	case "location":
		if !s.isPlace(f.Value) {
			return ErrEntity
		}
	case "stage":
		if !isStage(f.Value) {
			return ErrFact
		}
	case "promised_by", "since":
		if !validDate(f.Value) {
			return ErrDate
		}
	case "status":
		if !isStatus(f.Value) {
			return ErrFact
		}
	case "parties":
		if !distinctCountries(f.Value) {
			return ErrFact
		}
	case "prime_minister":
		if !s.isPerson(f.Value) {
			return ErrEntity
		}
		if !s.subjectMentioned(f.Quote, f.Value) {
			return ErrQuote
		}
	case "state":
		if !isAssetState(f.Value) {
			return ErrFact
		}
	}
	return nil
}

// validRef pins the shape of a source revision: "<PREFIX>.<suffix>" without
// whitespace, for example E11.1 or SC.R7.
func validRef(v string) bool {
	if v == "" || strings.ContainsAny(v, " \t\n") {
		return false
	}
	prefix, rest, ok := strings.Cut(v, ".")
	if !ok || prefix == "" || rest == "" || prefix[0] < 'A' || prefix[0] > 'Z' {
		return false
	}
	for _, r := range prefix {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func isStage(v string) bool {
	return slices.Contains([]string{"preparation", "preparing", "active", "completed"}, v)
}

func isStatus(v string) bool {
	return slices.Contains([]string{"offered", "active", "ended", "revoked", "unknown"}, v)
}

func isAssetState(v string) bool {
	return slices.Contains([]string{"operational", "damaged", "disabled", "destroyed", "unknown"}, v)
}

func distinctCountries(v string) bool {
	seen := map[string]bool{}
	for _, c := range strings.Split(v, ",") {
		c = strings.TrimSpace(c)
		if !isCountry(c) || seen[c] {
			return false
		}
		seen[c] = true
	}
	return true
}

// isPlace reports whether value names a place of this scenario. Evidence paths
// only receive entities, so resolution is the fallback there.
func (s Scenario) isPlace(value string) bool {
	if slices.ContainsFunc(s.Places, func(p Place) bool { return p.ID == value }) {
		return true
	}
	ids := s.resolveAll(value)
	return len(ids) == 1 && s.kind(ids[0]) == "place"
}

// isPerson reports whether value names one stable person: a catalogue entity
// such as GB.reed or a synthetic identity minted by this package.
func (s Scenario) isPerson(value string) bool {
	if strings.HasPrefix(value, "tmp.") {
		return true
	}
	ids := s.resolveAll(value)
	if len(ids) != 1 {
		return false
	}
	id := ids[0]
	return strings.Contains(id, ".") && !strings.HasSuffix(id, ".cabinet")
}
