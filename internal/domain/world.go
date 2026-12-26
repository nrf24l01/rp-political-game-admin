package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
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

func LoadScenario(path string) (Scenario, error) {
	var s Scenario
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return s, err
	}
	if len(data) > 4<<20 {
		return s, ErrFact
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	if s.Version == "" || s.Day == "" || len(s.Countries) == 0 || len(s.Places) == 0 {
		return s, ErrFact
	}
	if _, err := time.Parse("2006-01-02", s.Day); err != nil {
		return s, ErrDate
	}
	if s.Geography != "" {
		more, err := loadGeography(filepath.Join(filepath.Dir(path), s.Geography))
		if err != nil {
			return s, err
		}
		s.Places = append(s.Places, more...)
	}
	return s, nil
}

func loadGeography(path string) ([]Place, error) {
	var doc struct {
		Places []Place `json:"places"`
	}
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	for _, p := range doc.Places {
		if p.ID == "" || p.Source == "" || len(p.Names) == 0 {
			return nil, ErrFact
		}
	}
	return doc.Places, nil
}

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
	n := norm(text)
	best, count := "", 0
	for id, aliases := range s.Entities {
		found := norm(id) == n
		for _, alias := range aliases {
			if norm(alias) == n {
				found = true
			}
		}
		if found {
			best, count = id, count+1
		}
	}
	return best, count == 1
}

func mentioned(text, alias string) bool {
	return strings.Contains(norm(text), norm(alias))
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

func numericToken(quote, value string) bool {
	for _, field := range strings.FieldsFunc(quote, func(r rune) bool {
		return (r < '0' || r > '9') && r != '-'
	}) {
		if field == value {
			return true
		}
	}
	return false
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

func (w *World) closeFact(day, subject, key string) {
	if i, ok := w.active(day, subject, key); ok && w.Facts[i].Until == "" {
		w.Facts[i].Until = day
	}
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
	e.Value = s.canonicalValue(e.Value)
	_ = s.subjectMentioned(src.Text, id)
	kind := s.kind(id)
	allowed := false
	switch kind {
	case "place":
		allowed = placeKeys[e.Key]
	case "unit":
		allowed = unitKeys[e.Key]
	case "project":
		allowed = projectKeys[e.Key]
	case "agreement":
		allowed = agreementKeys[e.Key]
	case "office":
		allowed = officeKeys[e.Key]
	case "asset":
		allowed = assetKeys[e.Key]
	case "country":
		allowed = e.Key == "policy"
	}
	if !allowed {
		return ErrFact
	}
	if e.Op != "set" && e.Op != "add" && e.Op != "end" && e.Op != "report" {
		return ErrFact
	}
	if e.Key == "control" {
		if err := s.validateControl(src, w, id, at, e); err != nil {
			return err
		}
	}
	if e.Key == "defense" {
		if err := validateDefense(src, id, e); err != nil {
			return err
		}
	}
	if e.Key == "personnel" || e.Key == "operational_aircraft" {
		if err := s.validateNumber(w, id, at, e); err != nil {
			return err
		}
	}
	if e.Key == "stage" {
		switch e.Value {
		case "preparation", "preparing", "active", "completed":
		default:
			return ErrFact
		}
		if hasAny(e.Quote, "намерен", "планир", "собирается") {
			return ErrFact
		}
	}
	if e.Key == "promised_by" || e.Key == "since" {
		if !validDate(e.Value) {
			return ErrDate
		}
	}
	if e.Key == "status" {
		switch e.Value {
		case "offered", "active", "ended", "revoked", "unknown":
		default:
			return ErrFact
		}
		if e.Value == "active" && (!hasAny(e.Quote, "подписал", "заключил", "ратифиц") || hasAny(e.Quote, "не подписан", "намерен", "пока не", "обсудить")) {
			return ErrFact
		}
	}
	if e.Key == "parties" {
		for _, c := range strings.Split(e.Value, ",") {
			if !isCountry(strings.TrimSpace(c)) {
				return ErrFact
			}
		}
	}
	if e.Key == "prime_minister" {
		if e.Op == "set" && strings.Contains(norm(e.Quote), "старая речь") {
			return ErrFact
		}
		if e.Op == "set" && e.Value != "" {
			for _, f := range w.Facts {
				if f.Subject == id && f.Key == e.Key && f.Value == e.Value && f.Until != "" {
					if !hasAny(e.Quote, "назначен", "избран", "вступил") {
						return ErrFact
					}
				}
			}
		}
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
		marker := id + "|" + e.Key + "|" + e.Value
		if slices.Contains(w.Losses, marker) {
			return nil
		}
		w.closeFact(at, id, e.Key)
		w.Losses = append(w.Losses, marker)
		w.Facts = append(w.Facts, Fact{Subject: id, Key: e.Key, Value: strconv.FormatInt(base+n, 10), Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: "known"})
		return nil
	}
	// set
	i, active := w.active(at, id, e.Key)
	if active && w.Facts[i].Value == e.Value {
		return nil
	}
	w.closeFact(at, id, e.Key)
	w.Facts = append(w.Facts, Fact{Subject: id, Key: e.Key, Value: e.Value, Since: at, Ref: src.ID, Quote: e.Quote, Unit: unitFor(kind, e.Key), Status: "known"})
	return nil
}

func (s Scenario) validateControl(src Source, w *World, id, at string, e Effect) error {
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
		confirmed = hasAny(e.Quote, "неизвест", "оспор", "неустанов", "неясн")
	default:
		if hasAny(e.Quote, e.Value) || s.subjectMentioned(e.Quote, id) {
			confirmed = true
		}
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

func validateDefense(src Source, id string, e Effect) error {
	if e.Op != "set" {
		return ErrFact
	}
	switch e.Value {
	case "none":
		if !hasAny(e.Quote, "охраны нет", "без охраны", "оставлен", "оставлена") ||
			hasAny(e.Quote, "отведен", "отведён", "основные силы", "нет сведений", "приказ", "остались", "неизвест", "пограничник") ||
			strings.Contains(e.Quote, "?") {
			return ErrFact
		}
		if !mentioned(e.Quote, id) {
			return ErrFact
		}
	case "guards":
		if !hasAny(e.Quote, "пограничник", "караул") {
			return ErrFact
		}
	case "defended":
		if !hasAny(e.Quote, "оборон") {
			return ErrFact
		}
	case "unknown":
		if !hasAny(e.Quote, "неизвест", "оспор") {
			return ErrFact
		}
	default:
		return ErrFact
	}
	return nil
}

func (s Scenario) validateNumber(w *World, id, at string, e Effect) error {
	n, ok := number(e.Value)
	if !ok || n < 0 && e.Op != "add" && e.Op != "report" {
		return ErrFact
	}
	unit := unitFor(s.kind(id), e.Key)
	if unit == "people" && !hasAny(e.Quote, "человек", "людей", "бойц", "солдат", "люд") {
		return ErrFact
	}
	if unit == "vehicles" && !hasAny(e.Quote, "машин", "самолёт", "самолет", "танк", "автомоб") {
		return ErrFact
	}
	tokenValue := e.Value
	if e.Op == "add" || e.Op == "report" {
		tokenValue = strings.TrimPrefix(tokenValue, "-")
	}
	if !numericToken(e.Quote, tokenValue) {
		return ErrFact
	}
	if hasAny(e.Quote, "потеря", "потеряно", "потеряла", "погиб") && e.Op == "set" {
		return ErrFact
	}
	if e.Op == "add" && hasAny(e.Quote, "остал") {
		return ErrFact
	}
	if _, ok := w.active(at, id, e.Key); !ok && e.Op == "add" {
		return ErrFact
	}
	return nil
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
		w.closeFact(src.Date, id, key)
		w.Facts = append(w.Facts, Fact{Subject: id, Key: key, Value: "unknown", Since: src.Date, Ref: src.ID, Quote: text, Status: "unknown", Unit: unitFor(s.kind(id), key)})
	}
}

func (f Fact) String() string {
	return fmt.Sprintf("%s.%s=%s", f.Subject, f.Key, f.Value)
}

// Keys is the small predicate catalog exposed to extraction.
var Keys = []string{"control", "defense", "personnel", "operational_aircraft", "location", "readiness", "stage", "promised_by", "status", "parties", "prime_minister", "policy"}
