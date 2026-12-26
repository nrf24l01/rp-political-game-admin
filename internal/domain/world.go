package domain

import (
	"errors"
	"fmt"
	"math"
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
}
type Country struct {
	Code    string `json:"code"`
	Title   string `json:"title"`
	Player  int64  `json:"player"`
	Profile string `json:"profile"`
}
type Place struct {
	ID         string   `json:"id"`
	Names      []string `json:"names"`
	From       string   `json:"from"`
	Until      string   `json:"until"`
	Source     string   `json:"source"`
	Kind       string   `json:"kind,omitempty"`
	Neighbors  []string `json:"neighbors,omitempty"`
	Facilities []string `json:"facilities,omitempty"`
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
			f.Status = "known"
		}
		w.Facts = append(w.Facts, f)
	}
	return w
}

// At returns only facts whose interval contains the game day.
func (w World) At(day string) []Fact {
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

func resolveMention(s Scenario, text, raw string) (string, bool) {
	_ = text
	return s.Resolve(raw)
}

// kind classifies a subject from the scenario rather than from model-provided text.
func (s Scenario) kind(id string) string {
	if slices.ContainsFunc(s.Places, func(p Place) bool { return p.ID == id }) {
		return "place"
	}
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
	t, err := time.Parse("2006-01-02", v)
	return err == nil && t.Format("2006-01-02") == v
}

func isCountry(v string) bool {
	if v == "A" || v == "B" || v == "contested" || v == "unknown" {
		return true
	}
	switch v {
	case "ES", "PT", "PL", "CN", "AU", "CA", "BR", "AR", "NL", "BE", "TR", "IR", "MX", "GB", "DE", "JP", "US", "FR", "IT", "SU":
		return true
	}
	return false
}

func number(v string) (int64, bool) {
	if v == "" || strings.ContainsAny(v, ".eE") {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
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
func ValidateExtraction(src Source, x Extraction, facts []Fact, entities map[string][]string) error {
	s := Scenario{Entities: entities, Facts: facts}
	w := World{Facts: slices.Clone(facts)}
	for _, u := range x.Unresolved {
		if u == "" || !strings.Contains(src.Text, u) {
			return ErrQuote
		}
	}
	for _, e := range x.Effects {
		if err := s.validateEffect(src, &w, e); err != nil {
			return err
		}
	}
	return nil
}

// Apply validates first, then swaps the fact slice. A rejected extraction leaves no trace.
func (w *World) Apply(src Source, x Extraction, entities map[string][]string) error {
	s := Scenario{Entities: entities}
	if err := ValidateExtraction(src, x, w.Facts, entities); err != nil {
		return err
	}
	next := World{Facts: slices.Clone(w.Facts), Reports: slices.Clone(w.Reports), Losses: slices.Clone(w.Losses)}
	for _, e := range x.Effects {
		if err := s.validateEffect(src, &next, e); err != nil {
			return err
		}
	}
	for _, u := range x.Unresolved {
		s.markUnknown(&next, src, u)
	}
	w.Facts, w.Reports, w.Losses = next.Facts, next.Reports, next.Losses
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

func (s Scenario) validateEffect(src Source, w *World, e Effect) error {
	if e.Quote == "" || !strings.Contains(src.Text, e.Quote) {
		return ErrQuote
	}
	day := src.Date
	if day == "" || !validDate(day) {
		return ErrDate
	}
	at := day
	if e.At != nil {
		if !validDate(*e.At) || *e.At > src.Date {
			return ErrDate
		}
		at = *e.At
	}
	id, ok := resolveMention(s, src.Text, e.Subject)
	if !ok {
		return ErrEntity
	}
	// Evidence must be about the subject: a claim sourced from a quote that
	// never names the object is not grounded, even if the words look plausible.
	if !s.grounded(e.Quote, id) {
		return ErrEntity
	}
	kind := s.kind(id)
	if !allowedKey(kind, e.Key) {
		return ErrFact
	}
	if e.Op != "set" && e.Op != "add" && e.Op != "end" && e.Op != "report" {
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
	e.Value = s.canonicalValue(e.Value)
	switch e.Key {
	case "control":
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
		if !s.isPlace(e.Value) {
			return ErrEntity
		}
	case "stage":
		if !isStage(e.Value) {
			return ErrFact
		}
		// A discussion is not a finished stage.
		if hasAny(e.Quote, "намерен", "планир", "собирается", "обсуд", "переговор", "рассматрив", "предстоит", "готовится") {
			return ErrFact
		}
	case "promised_by", "since":
		if !validDate(e.Value) {
			return ErrDate
		}
	case "status":
		if !isStatus(e.Value) {
			return ErrFact
		}
		if e.Value == "active" && (!hasAny(e.Quote, "подписал", "заключил", "ратифиц") || hasAny(e.Quote, "не подписан", "не подписал", "намерен", "пока не", "обсудить")) {
			return ErrFact
		}
	case "parties":
		if !distinctCountries(e.Value) {
			return ErrFact
		}
	case "state":
		if !isAssetState(e.Value) {
			return ErrFact
		}
		if e.Value == "destroyed" && !hasAny(e.Quote, "уничтож", "разруш", "взорван", "сгорел") {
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
		w.Reports = append(w.Reports, Fact{Subject: id, Key: e.Key, Value: e.Value, Quote: e.Quote, Ref: src.ID, Since: at, Status: "report", Unit: unitFor(kind, e.Key)})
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
		base, ok := number(w.Facts[i].Value)
		if !ok || base < 0 || n < 0 && base+n < 0 || n > 0 && base > math.MaxInt64-n {
			return ErrFact
		}
		mark := incrementMark(id, e.Key, episode(e.Quote), e.Value, src.ID)
		if slices.Contains(w.Losses, mark) {
			return nil // the same revision was already applied
		}
		if ep := episode(e.Quote); ep != "" {
			if prev, seen := appliedAmount(w.Losses, id, e.Key, ep); seen {
				if prev == e.Value {
					return nil // one episode re-reported with the same figure
				}
				// One episode cannot have two casualty figures: the strength
				// stays disputed instead of being summed twice.
				w.put(Fact{Subject: id, Key: e.Key, Value: "unknown", Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: "disputed"})
				return nil
			}
		}
		w.Losses = append(w.Losses, mark)
		w.put(Fact{Subject: id, Key: e.Key, Value: strconv.FormatInt(base+n, 10), Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: "known"})
		return nil
	}
	// set
	i, active := w.active(at, id, e.Key)
	if active && w.Facts[i].Value == e.Value {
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
	if e.Op != "set" || !isCountry(e.Value) {
		return ErrFact
	}
	if hasAny(e.Quote, "планир", "намерен", "приказ", "попыт", "готовит") {
		return ErrFact
	}
	confirmed := false
	switch e.Value {
	case "A", "B":
		confirmed = s.controlAssociation(e.Quote, id, e.Value)
		if !confirmed && e.Value == "A" && hasAny(e.Quote, "занят", "взят", "переш", "оставл") {
			// "Занят только мост M, район R7 удержала сторона B": the only
			// named side holds another place, so the occupied object is the
			// opposing side. The reverse attribution (M=B) is never inferred.
			for other := range s.Entities {
				if other != id && s.controlAssociation(e.Quote, other, "B") {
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
		if !s.sameClause(e.Quote, id, "охраны нет", "без охраны", "охрана отсутствует", "не охраняется", "оставлен", "оставлена", "оставлено") ||
			s.sameClause(e.Quote, id, "караул", "пограничник", "гарнизон", "охраняется", "охрана есть",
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
		if !s.sameClause(e.Quote, id, "неизвест", "оспор") {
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
	lossWords     = []string{"потеря", "потеряно", "потеряла", "потеряли", "погиб"}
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
	if e.Op == "add" && hasAny(e.Quote, "остал") {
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
	if e.Op == "set" && strings.Contains(norm(e.Quote), "старая речь") {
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
	case "stage":
		return "stage"
	case "control":
		return "control"
	}
	return ""
}

func (s Scenario) markUnknown(w *World, src Source, text string) {
	for id, aliases := range s.Entities {
		matched := false
		for _, a := range append([]string{id}, aliases...) {
			if len([]rune(a)) >= 2 && mentioned(text, a) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		key := ""
		switch s.kind(id) {
		case "unit":
			key = "personnel"
		case "place":
			if hasAny(text, "занят", "взят", "контрол", "переш", "удерж", "оставл") {
				key = "control"
			} else {
				key = "defense"
			}
		case "office":
			key = "prime_minister"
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
var Keys = []string{"control", "defense", "personnel", "operational_aircraft", "location", "readiness", "stage", "promised_by", "status", "parties", "prime_minister", "policy"}
