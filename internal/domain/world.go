package domain

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Scenario is the immutable starting point accepted by the host before play.
type Scenario struct {
	Version   string              `json:"version"`
	Day       string              `json:"day"`
	Countries []Country           `json:"countries"`
	Places    []Place             `json:"places"`
	Entities  map[string][]string `json:"entities"`
	Facts     []Fact              `json:"facts"`
	Geography string              `json:"geography,omitempty"`
	Fictional bool                `json:"fictional,omitempty"`
	Notice    string              `json:"notice,omitempty"`

	// CountryCodes is the explicit catalog of valid country codes beyond
	// knownCountries: the host-created entries of country_title. It is not
	// part of the serialized scenario; callers pass it explicitly.
	CountryCodes map[string]bool `json:"-"`
}
type Country struct {
	Code    string `json:"code"`
	Title   string `json:"title"`
	Player  int64  `json:"player"`
	Profile string `json:"profile"`
}
type Place struct {
	ID          string   `json:"id"`
	Names       []string `json:"names"`
	From        string   `json:"from"`
	Until       string   `json:"until"`
	Source      string   `json:"source"`
	Kind        string   `json:"kind,omitempty"`
	Neighbors   []string `json:"neighbors,omitempty"`
	Facilities  []string `json:"facilities,omitempty"`
	Version     string   `json:"version,omitempty"`
	Terrain     string   `json:"terrain,omitempty"`
	Rivers      []string `json:"rivers,omitempty"`
	Settlements []string `json:"settlements,omitempty"`
}
type Fact struct {
	Subject string `json:"subject"`
	Key     string `json:"key"`
	Value   string `json:"value"`
	Since   string `json:"since,omitempty"`
	Until   string `json:"until,omitempty"`
	Ref     string `json:"ref,omitempty"`
	Quote   string `json:"quote,omitempty"`
	Unit    string `json:"unit,omitempty"`
	Status  string `json:"status,omitempty"`
}
type World struct {
	Facts   []Fact   `json:"facts"`
	Reports []Fact   `json:"reports,omitempty"`
	Losses  []string `json:"losses,omitempty"`
}

var (
	ErrFact   = errors.New("invalid_fact")
	ErrDate   = errors.New("invalid_date")
	ErrQuote  = errors.New("invalid_quote")
	ErrEntity = errors.New("unresolved_entity")
)

func (s Scenario) Initial() World {
	w := World{Facts: make([]Fact, 0, len(s.Facts))}
	for _, f := range s.Facts {
		if f.Since == "" {
			f.Since = s.Day
		}
		if f.Status == "" {
			f.Status = statusFor(f.Value)
		}
		if f.Unit == "" {
			f.Unit = unitFor(s.kind(f.Subject), f.Key)
		}
		w.Facts = append(w.Facts, f)
	}
	return w
}

// At returns only facts whose interval contains the game day.
func (w World) At(day string) []Fact {
	if !validDate(day) {
		return nil
	}
	var out []Fact
	for _, f := range w.Facts {
		if f.Since <= day && (f.Until == "" || day < f.Until) {
			out = append(out, f)
		}
	}
	return out
}

func (w World) active(day, subject, key string) (int, bool) {
	for i, f := range w.Facts {
		if f.Subject == subject && f.Key == key && f.Since <= day && (f.Until == "" || day < f.Until) {
			return i, true
		}
	}
	return 0, false
}

func norm(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func isLetters(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func (s Scenario) subjectMentioned(text, id string) bool {
	if mentioned(text, id) {
		return true
	}
	for _, a := range s.Entities[id] {
		if len([]rune(a)) >= 2 && mentioned(text, a) {
			return true
		}
	}
	return false
}

// Resolve maps an alias to a stable scenario ID. Ambiguous aliases stay unresolved.
func (s Scenario) Resolve(text string) (string, bool) {
	ids := s.resolveAll(text)
	if len(ids) == 1 {
		return ids[0], true
	}
	return "", false
}

// resolveAll lists every stable ID that claims text. More than one means the
// text cannot name an entity; none means it is unknown.
func (s Scenario) resolveAll(text string) []string {
	n := norm(text)
	var ids []string
	for id, aliases := range s.Entities {
		found := norm(id) == n
		for _, alias := range aliases {
			if norm(alias) == n {
				found = true
			}
		}
		if found {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// idKind classifies a stable ID by its shape alone. Whether the ID is a place
// of this scenario is the catalogue's call, so kind resolves that separately.
func idKind(id string) string {
	switch {
	case strings.Contains(id, "."):
		if strings.HasSuffix(id, ".cabinet") {
			return "office"
		}
		return "project"
	case strings.HasPrefix(strings.ToUpper(id), "AG") || strings.HasPrefix(id, "agreement"):
		return "agreement"
	case strings.HasPrefix(id, "unit") || strings.HasPrefix(id, "airgroup"):
		return "unit"
	case strings.HasPrefix(id, "factory"):
		return "asset"
	case len(id) == 2 && isLetters(id):
		return "country"
	}
	return "place"
}

// kind classifies a subject from the scenario rather than from model-provided text.
func (s Scenario) kind(id string) string {
	if slices.ContainsFunc(s.Places, func(p Place) bool { return p.ID == id }) {
		return "place"
	}
	return idKind(id)
}

var placeKeys = map[string]bool{"control": true, "defense": true}
var unitKeys = map[string]bool{"personnel": true, "operational_aircraft": true, "location": true, "readiness": true}
var projectKeys = map[string]bool{"stage": true, "promised_by": true}
var agreementKeys = map[string]bool{"status": true, "parties": true}
var officeKeys = map[string]bool{"prime_minister": true}
var assetKeys = map[string]bool{"state": true}

func validDate(v string) bool {
	if len(v) != 10 {
		return false
	}
	t, err := time.Parse(time.DateOnly, v)
	return err == nil && t.Year() > 0
}

// knownCountries is the fixed historical code set. Host-created countries
// are not global state: they reach validation through the entities map that
// every caller passes (validateEffect, CheckBattle use the Scenario view of
// the current transaction), so a country added mid-game works in the engine
// without shared mutable state and without data races.
var knownCountries = map[string]bool{
	"ES": true, "PT": true, "PL": true, "CN": true, "AU": true, "CA": true,
	"BR": true, "AR": true, "NL": true, "BE": true, "TR": true, "IR": true,
	"MX": true, "GB": true, "DE": true, "JP": true, "US": true, "FR": true,
	"IT": true, "SU": true, "RU": true, "LV": true, "LT": true, "EE": true,
	"CZ": true, "HU": true, "RO": true, "BG": true, "YU": true, "GR": true,
	"SE": true, "NO": true, "DK": true, "FI": true, "CH": true, "AT": true,
	"EG": true, "AL": true, "MN": true,
}

// isCountryValue reports whether v is a valid control value: a fixed token, a
// known historical code, or a code from the caller's explicit country catalog
// (host-created countries registered in country_title). Places such as
// bridges and districts are never valid: being an entity is not enough.
func isCountryValue(countries map[string]bool, v string) bool {
	if v == "A" || v == "B" || v == "contested" || v == "unknown" {
		return true
	}
	return knownCountries[v] || countries[v]
}

func isCountry(v string) bool {
	return isCountryValue(nil, v)
}

// CountrySet turns a catalog code list into the set isCountryValue accepts.
func CountrySet(codes []string) map[string]bool {
	set := make(map[string]bool, len(codes))
	for _, c := range codes {
		set[c] = true
	}
	return set
}

// MergeEntities merges the dynamic country catalog into a copy of the scenario
// entity map. Neither input map is mutated: catalog names (title and aliases)
// are appended after the scenario aliases, so scenario spellings survive the
// catalog upsert, and the merged country codes are returned sorted.
func MergeEntities(base, dyn map[string][]string) (map[string][]string, []string) {
	out := make(map[string][]string, len(base)+len(dyn))
	for k, v := range base {
		out[k] = slices.Clone(v)
	}
	var codes []string
	for code, names := range dyn {
		merged := out[code]
		for _, n := range names {
			if n != "" && !slices.Contains(merged, n) {
				merged = append(merged, n)
			}
		}
		out[code] = merged
		codes = append(codes, code)
	}
	slices.Sort(codes)
	return out, codes
}

func number(v string) (int64, bool) {
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && strconv.FormatInt(n, 10) == v
}

func hasAny(text string, words ...string) bool {
	for _, w := range words {
		if strings.Contains(norm(text), norm(w)) {
			return true
		}
	}
	return false
}

// canonicalValue turns a scenario alias into its stable ID.
func (s Scenario) canonicalValue(v string) string {
	if id, ok := s.Resolve(v); ok {
		return id
	}
	return v
}

// ValidateExtraction checks an untrusted extraction without mutating any state.
// The optional catalog carries the host-created country codes registered so far.
func ValidateExtraction(src Source, x Extraction, facts []Fact, entities map[string][]string, countries ...map[string]bool) error {
	w := World{Facts: facts}
	return w.Apply(src, x, entities, countries...)
}

var eventRef = regexp.MustCompile(`^E-?[1-9][0-9]*\.[1-9][0-9]*$`)

// Apply validates first, then swaps the fact slice. A rejected extraction leaves no trace.
func (w *World) Apply(src Source, x Extraction, entities map[string][]string, countries ...map[string]bool) error {
	if !validDate(src.Date) {
		return ErrDate
	}
	if !eventRef.MatchString(src.ID) || strings.TrimSpace(src.Text) == "" {
		return ErrFact
	}
	s := Scenario{Entities: entities, Facts: w.Facts}
	if len(countries) > 0 {
		s.CountryCodes = countries[0]
	}
	next := World{Facts: slices.Clone(w.Facts), Reports: slices.Clone(w.Reports), Losses: slices.Clone(w.Losses)}
	for _, e := range x.Effects {
		if err := s.validateEffect(src, &next, e); err != nil {
			return err
		}
	}
	for _, u := range x.Unresolved {
		if strings.TrimSpace(u) == "" || !strings.Contains(src.Text, u) {
			return ErrQuote
		}
		s.markUnknown(&next, src, u)
	}
	*w = next
	return nil
}

// put stores f at its Since for the subject and key. The interval containing the
// day is split, so a backdated statement rewrites the past without touching the
// present, and a fact that starts on the same day is replaced.
func (w *World) put(f Fact) {
	for i := range w.Facts {
		cur := w.Facts[i]
		if cur.Subject != f.Subject || cur.Key != f.Key {
			continue
		}
		if cur.Since == f.Since {
			f.Until = cur.Until
			w.Facts[i] = f
			return
		}
		if cur.Since > f.Since || cur.Until != "" && f.Since >= cur.Until {
			continue
		}
		w.Facts[i].Until = f.Since
		f.Until = cur.Until
		w.Facts = append(w.Facts, f)
		return
	}
	// No interval contains the day: close the new fact at the next one.
	before := ""
	for _, cur := range w.Facts {
		if cur.Subject != f.Subject || cur.Key != f.Key || cur.Since <= f.Since {
			continue
		}
		if before == "" || cur.Since < before {
			before = cur.Since
		}
	}
	f.Until = before
	w.Facts = append(w.Facts, f)
}

// internalPolicyReport is the one attribution exception: a policy report on
// the source country may be grounded by source.country itself when that
// source names exactly one known country and the verbatim quote names no
// other known country. set and every non-policy key keep the strict quote
// rule; a substituted subject or a foreign or ambiguous quote is rejected.
// Internal events go to World.Reports as reports, never to objective facts.
func (s Scenario) internalPolicyReport(src Source, id string, e Effect) bool {
	if e.Key != "policy" || e.Op != "report" {
		return false
	}
	if strings.TrimSpace(src.Country) == "" {
		return false
	}
	srcID, ok := s.Resolve(src.Country)
	if !ok || !s.CountryCodes[srcID] || s.kind(srcID) != "country" {
		return false
	}
	if id != srcID {
		return false
	}
	// Ambiguous attribution or an explicitly foreign country: the quote
	// names another known country, so source.country cannot ground it.
	for cid := range s.Entities {
		if cid != srcID && s.kind(cid) == "country" && s.subjectMentioned(e.Quote, cid) {
			return false
		}
	}
	return true
}

func (s Scenario) validateEffect(src Source, w *World, e Effect) error {
	if strings.TrimSpace(e.Quote) == "" || !strings.Contains(src.Text, e.Quote) {
		return ErrQuote
	}
	at := src.Date
	if e.At != nil {
		if !validDate(*e.At) || *e.At > src.Date {
			return ErrDate
		}
		at = *e.At
	}
	id, ok := s.Resolve(e.Subject)
	if !ok {
		return ErrEntity
	}
	// Evidence must be about the subject: a claim sourced from a quote that
	// never names the object is not grounded, even if the words look plausible.
	// The single exception is the sole-source-country policy report below.
	if !s.grounded(e.Quote, id) && !s.internalPolicyReport(src, id, e) {
		return ErrEntity
	}
	kind := s.kind(id)
	if !allowedKey(kind, e.Key) {
		return ErrFact
	}
	if e.Op != "set" && e.Op != "add" && e.Op != "end" && e.Op != "report" {
		return ErrFact
	}
	if e.Op == "add" && e.Key != "personnel" && e.Key != "operational_aircraft" {
		return ErrFact
	}
	// A value must be a token: "?" or "-" is a question, not a fact. Only an
	// `end` may omit the value when the quote does not name the holder.
	if e.Value == "" {
		if e.Op != "end" {
			return ErrFact
		}
	} else if !token(e.Value) {
		return ErrFact
	}
	if e.Key == "location" || e.Key == "control" || e.Key == "prime_minister" {
		e.Value = s.canonicalValue(e.Value)
	}
	switch e.Key {
	case "control":
		if !isCountryValue(s.CountryCodes, e.Value) {
			return ErrFact
		}
		if err := s.validateControl(id, e); err != nil {
			return err
		}
	case "defense":
		if err := s.validateDefense(id, e); err != nil {
			return err
		}
	case "personnel", "operational_aircraft":
		if err := validateNumber(w, id, at, e); err != nil {
			return err
		}
	case "location":
		// A unit can only be in a place the catalogue knows.
		if !s.isPlace(e.Value) || !s.subjectMentioned(e.Quote, e.Value) {
			return ErrEntity
		}
	case "readiness":
		if !slices.Contains([]string{"ready", "limited", "unready", "low", "medium", "high", "unknown"}, e.Value) {
			return ErrFact
		}
	case "stage":
		if !isStage(e.Value) {
			return ErrFact
		}
		// A discussion is not a finished stage.
		if e.Op == "set" && e.Value == "completed" &&
			(!hasAny(e.Quote, "завершен", "завершён", "завершил", "окончен", "сданы", "введен") ||
				hasAny(e.Quote, "не заверш", "завершение", "намерен", "планир", "собирается", "обсуд", "переговор", "рассматрив", "предстоит", "готовится", "будет")) {
			return ErrFact
		}
	case "promised_by":
		if !validDate(e.Value) {
			return ErrDate
		}
	case "status":
		if !isStatus(e.Value) {
			return ErrFact
		}
		if e.Op == "set" && e.Value == "active" && (!hasAny(e.Quote, "подписал", "подписан", "заключил", "заключен", "заключён", "ратифицир", "вступил в силу") || hasAny(e.Quote, "не подпис", "не заключ", "не ратифиц", "не вступил", "намерен", "пока не", "обсудить", "предложил", "будет", "планир")) {
			return ErrFact
		}
	case "parties":
		parties := strings.Split(e.Value, ",")
		if len(parties) < 2 || !distinctCountries(e.Value) {
			return ErrFact
		}
		for i, c := range parties {
			parties[i] = strings.TrimSpace(c)
			if s.kind(parties[i]) != "country" {
				return ErrEntity
			}
		}
		slices.Sort(parties)
		e.Value = strings.Join(parties, ",")
	case "state":
		if !isAssetState(e.Value) {
			return ErrFact
		}
		if e.Value == "destroyed" && (!hasAny(e.Quote, "уничтож", "разруш", "взорван", "сгорел") || hasAny(e.Quote, "не уничтож", "не разруш", "планир", "приказ")) {
			return ErrFact
		}
		if i, ok := w.active(at, id, e.Key); ok && w.Facts[i].Value == "destroyed" && e.Op == "set" &&
			w.Facts[i].Ref != src.ID && !hasAny(e.Quote, "восстанов", "отстроен") {
			return ErrFact
		}
	case "prime_minister":
		value, err := s.validateMinister(w, id, e)
		if err != nil {
			return err
		}
		e.Value = value
	}
	if e.Op == "report" {
		report := Fact{Subject: id, Key: e.Key, Value: e.Value, Quote: e.Quote, Ref: src.ID, Since: at, Status: "report", Unit: unitFor(kind, e.Key)}
		if !slices.Contains(w.Reports, report) {
			w.Reports = append(w.Reports, report)
		}
		return nil
	}
	if e.Op == "end" {
		i, ok := w.active(at, id, e.Key)
		if !ok || e.Value != "" && w.Facts[i].Value != e.Value {
			return ErrFact
		}
		w.Facts[i].Until = at
		return nil
	}
	if e.Op == "add" {
		n, ok := number(e.Value)
		if !ok {
			return ErrFact
		}
		i, active := w.active(at, id, e.Key)
		if !active {
			return ErrFact
		}
		current := w.Facts[i]
		if current.Unit != "" && current.Unit != unitFor(kind, e.Key) {
			return ErrFact
		}
		ep := episode(e.Quote)
		mark := incrementMark(id, e.Key, ep, e.Value, src.ID)
		if slices.Contains(w.Losses, mark) || current.Ref == src.ID && current.Quote == e.Quote {
			return nil // the same revision was already applied
		}
		if ep != "" {
			if prev, seen := appliedAmount(w.Losses, id, e.Key, ep); seen {
				if prev == e.Value {
					return nil // one episode re-reported with the same figure
				}
				// One episode cannot have two casualty figures: the strength
				// stays disputed instead of being summed twice.
				w.put(Fact{Subject: id, Key: e.Key, Value: "unknown", Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: "disputed"})
				return nil
			}
			// Engine only receives active facts. The last cited loss can
			// still be recognized even if its subtraction exhausted the unit.
			if ep == episode(current.Quote) && hasAny(current.Quote, lossWords...) &&
				numberToken(current.Quote, strings.TrimPrefix(e.Value, "-")) {
				return nil
			}
		}
		base, ok := number(current.Value)
		if !ok || current.Status != "" && current.Status != "known" || base < 0 ||
			n < 0 && base+n < 0 || n > 0 && base > math.MaxInt64-n {
			return ErrFact
		}
		w.Losses = append(w.Losses, mark)
		w.put(Fact{Subject: id, Key: e.Key, Value: strconv.FormatInt(base+n, 10), Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: "known"})
		return nil
	}
	// set
	i, active := w.active(at, id, e.Key)
	if active && w.Facts[i].Value == e.Value && w.Facts[i].Ref == src.ID {
		return nil
	}
	w.put(Fact{Subject: id, Key: e.Key, Value: e.Value, Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: statusFor(e.Value)})
	return nil
}

// incrementMark identifies one applied incremental statement, so that a replay of
// the same revision is idempotent while an independent episode still counts.
func incrementMark(id, key, episode, amount, ref string) string {
	return strings.Join([]string{"add", id, key, episode, amount, ref}, "|")
}

// appliedAmount returns the figure already booked for one episode of a subject.
func appliedAmount(losses []string, id, key, episode string) (string, bool) {
	for _, m := range losses {
		parts := strings.Split(m, "|")
		if len(parts) != 6 || parts[0] != "add" || parts[1] != id || parts[2] != key || parts[3] != episode {
			continue
		}
		return parts[4], true
	}
	return "", false
}

// statusFor carries uncertainty into the fact, so an unknown value is never read
// as a known one.
func statusFor(value string) string {
	if value == "unknown" || value == "contested" {
		return "unknown"
	}
	return "known"
}

func (s Scenario) validateControl(id string, e Effect) error {
	if e.Op != "set" || !isCountryValue(s.CountryCodes, e.Value) {
		return ErrFact
	}
	if hasAny(e.Quote, "планир", "намерен", "приказ", "попыт", "готовит") {
		return ErrFact
	}
	confirmed := false
	switch e.Value {
	case "A", "B":
		confirmed = s.controlAssociation(e.Quote, id, e.Value)
		if !confirmed && e.Value == "A" && s.sameClause(e.Quote, id, "занят только", "взят только") {
			// "Занят только мост M, район R7 удержала сторона B": the only
			// named side holds another place, so the occupied object is the
			// opposing side. The reverse attribution (M=B) is never inferred.
			for other := range s.Entities {
				if other != id && s.kind(other) == "place" && s.controlAssociation(e.Quote, other, "B") {
					confirmed = true
					break
				}
			}
		}
	case "unknown", "contested":
		// "Занят мост M" reports an occupation without naming the side: the
		// honest state is unknown. The side is never invented, and a side the
		// quote does name is never thrown away.
		if s.sideNamed(e.Quote) {
			return ErrFact
		}
		confirmed = hasAny(e.Quote, "неизвест", "оспор", "неустанов", "неясн", "занят", "взят", "переш", "удерж", "оставл", "контрол")
	default:
		// A country may hold a place, but only the country the quote names:
		// "Город G контролирует Германия" cannot confirm control by GB.
		confirmed = s.subjectMentioned(e.Quote, e.Value)
	}
	if !confirmed {
		return ErrFact
	}
	return nil
}

// controlAssociation requires the side token to be close to the subject and
// forbids another place name between them. This rejects "Мост M занят" being
// attributed to a side that is explicitly holding a different place.
func (s Scenario) controlAssociation(quote, id, value string) bool {
	low := norm(quote)
	var subjects []int
	for _, alias := range append([]string{id}, s.Entities[id]...) {
		start := 0
		for {
			i := strings.Index(low[start:], norm(alias))
			if i < 0 {
				break
			}
			subjects = append(subjects, start+i)
			start += i + 1
		}
	}
	if len(subjects) == 0 {
		return false
	}
	var sides []int
	if value == "A" || value == "B" {
		for _, token := range strings.FieldsFunc(low, func(r rune) bool {
			return (r < 'a' || r > 'z') && (r < 'а' || r > 'я') && r != 'ё'
		}) {
			if token == strings.ToLower(value) {
				sides = append(sides, strings.Index(low, token))
			}
		}
	} else {
		if i := strings.Index(low, norm(value)); i >= 0 {
			sides = append(sides, i)
		}
	}
	if len(sides) == 0 {
		return false
	}
	for _, sub := range subjects {
		for _, side := range sides {
			lo, hi := sub, side
			if lo > hi {
				lo, hi = hi, lo
			}
			if hi-lo > 70 {
				continue
			}
			blocked := false
			for other := range s.Entities {
				if other == id {
					continue
				}
				for _, alias := range append([]string{other}, s.Entities[other]...) {
					if len([]rune(alias)) < 2 {
						continue
					}
					if i := strings.Index(low[lo:hi], norm(alias)); i >= 0 {
						blocked = true
						break
					}
				}
				if blocked {
					break
				}
			}
			if !blocked {
				return true
			}
		}
	}
	return false
}

func (s Scenario) validateDefense(id string, e Effect) error {
	if e.Op != "set" {
		return ErrFact
	}
	switch e.Value {
	case "none":
		// "none" needs the absence of guards stated about this object, in one
		// sentence: "R7: идёт проверка. В G охраны нет." is about G.
		if !s.sameClause(e.Quote, id, "охраны нет", "нет охраны", "без охраны", "охрана отсутствует", "не охраняется", "полностью оставлен", "оставлен полностью", "оставлена полностью") ||
			s.sameClause(e.Quote, id, "караул", "пограничник", "гарнизон", "охрана есть", "не оставлен", "не без охраны",
				"отведен", "отведён", "основные силы", "нет сведений", "приказ", "остались", "неизвест") ||
			strings.Contains(e.Quote, "?") {
			return ErrFact
		}
	case "guards":
		if !s.sameClause(e.Quote, id, "пограничник", "караул") {
			return ErrFact
		}
	case "defended":
		if !s.sameClause(e.Quote, id, "оборон") {
			return ErrFact
		}
	case "unknown":
		if !s.sameClause(e.Quote, id, "неизвест", "оспор", "основные силы", "нет сведений", "неясно") {
			return ErrFact
		}
	default:
		return ErrFact
	}
	return nil
}

var (
	peopleWords   = []string{"человек", "людей", "бойц", "солдат", "люд"}
	aircraftWords = []string{"самолёт", "самолет", "авиа", "истребител", "бомбардиров", "штурмовик", "борт"}
	lossWords     = []string{"потер", "погиб", "утрач", "выбыл", "лишил"}
)

func validateNumber(w *World, id, at string, e Effect) error {
	n, ok := number(e.Value)
	if !ok || n < 0 && e.Op != "add" && e.Op != "report" {
		return ErrFact
	}
	var units []string
	switch e.Key {
	case "personnel":
		units = peopleWords
	case "operational_aircraft":
		units = aircraftWords
	default:
		return ErrFact
	}
	// The figure must be stated as written and attached to its own unit, so
	// "40 машин, 120 человек" cannot claim 40 people and "40 танков" cannot
	// claim operational aircraft.
	if !numberToken(e.Quote, strings.TrimPrefix(e.Value, "-")) {
		return ErrFact
	}
	if !numberWithUnit(e.Quote, strings.TrimPrefix(e.Value, "-"), units) {
		return ErrFact
	}
	if hasAny(e.Quote, lossWords...) {
		// A loss statement never sets a new total and never adds strength.
		if e.Op == "set" || e.Op == "add" && n > 0 {
			return ErrFact
		}
	}
	if e.Op == "add" && (n == 0 || n < 0 && !hasAny(e.Quote, lossWords...) || hasAny(e.Quote, "остал")) {
		return ErrFact
	}
	if _, ok := w.active(at, id, e.Key); !ok && e.Op == "add" {
		return ErrFact
	}
	return nil
}

// validateMinister grounds a cabinet change in the quote and returns a stable
// person ID: a bare name is pinned once instead of minting a new ID per report.
func (s Scenario) validateMinister(w *World, id string, e Effect) (string, error) {
	value := e.Value
	if value != "" {
		ids := s.resolveAll(value)
		if len(ids) > 1 {
			return "", ErrEntity // one name cannot denote two people
		}
		if len(ids) == 1 {
			value = ids[0]
		}
		if !s.subjectMentioned(e.Quote, value) {
			return "", ErrFact // the appointment must name the person it makes
		}
	}
	if e.Op == "set" && (!hasAny(e.Quote, "назнач", "избран", "вступил", "возглавил", "стал премьер", "стала премьер") ||
		hasAny(e.Quote, "старая речь", "старой речи", "не назнач", "не избран", "намерен", "планир")) {
		return "", ErrFact
	}
	if e.Op == "set" && value != "" {
		for _, f := range w.Facts {
			if f.Subject == id && f.Key == e.Key && f.Value == value && f.Until != "" {
				if !hasAny(e.Quote, "назначен", "избран", "вступил") {
					return "", ErrFact
				}
			}
		}
		if len(s.resolveAll(value)) == 0 && !strings.HasPrefix(value, "tmp.") {
			value = personKey(id, value)
		}
	}
	return value, nil
}

func unitFor(kind, key string) string {
	switch key {
	case "personnel":
		return "people"
	case "operational_aircraft":
		return "vehicles"
	case "prime_minister":
		return "person"
	case "promised_by":
		return "date"
	case "location":
		return "place"
	case "parties":
		return "countries"
	case "policy":
		return "text"
	}
	return key
}

func (s Scenario) markUnknown(w *World, src Source, text string) {
	for _, id := range slices.Sorted(maps.Keys(s.Entities)) {
		if !s.subjectMentioned(text, id) {
			continue
		}
		key := ""
		switch s.kind(id) {
		case "unit":
			switch {
			case hasAny(text, "самолёт", "самолет", "авиа"):
				key = "operational_aircraft"
			case hasAny(text, "местополож", "дислокац", "прибыл"):
				key = "location"
			case hasAny(text, "готовност"):
				key = "readiness"
			case hasAny(text, "числен", "состав", "людей", "человек", "потер"):
				key = "personnel"
			}
		case "place":
			if hasAny(text, "охран", "погранич", "силы", "оборон") {
				key = "defense"
			} else if hasAny(text, "занят", "взят", "контрол", "переш", "удерж", "оставл") {
				key = "control"
			}
		case "office":
			key = "prime_minister"
		case "asset":
			key = "state"
		case "agreement":
			key = "status"
		case "project":
			if hasAny(text, "срок", "дату") {
				key = "promised_by"
			} else if hasAny(text, "проект", "этап", "стади", "работ") {
				key = "stage"
			}
		}
		if key == "" {
			continue
		}
		w.put(Fact{Subject: id, Key: key, Value: "unknown", Since: src.Date, Ref: src.ID, Quote: text, Status: "unknown", Unit: unitFor(s.kind(id), key)})
	}
}

func (f Fact) String() string {
	return fmt.Sprintf("%s.%s=%s", f.Subject, f.Key, f.Value)
}

// Keys is the small predicate catalog exposed to extraction.
var Keys = []string{"control", "defense", "personnel", "operational_aircraft", "location", "readiness", "state", "stage", "promised_by", "status", "parties", "prime_minister", "policy"}
