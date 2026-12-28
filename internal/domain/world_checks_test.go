// These checks describe the historical-catalogue contract. They run in the
// default suite: the catalogue fixture lives in data/geography-macau.json, so
// there is no reason to hide the contract behind a build tag.
//
// The contract they pin:
//   - every country of the scenario resolves from its title to its code;
//   - a scenario rejects duplicates, an empty profile, a negative player,
//     unknown neighbours, blank sources/aliases and overlapping facts;
//   - a catalogue entry carries a link, a valid period, a known kind and no
//     collision with the scenario;
//   - evidence is grounded in the quote it cites, one loss belongs to one
//     episode, a backdated statement never rewrites the present, and a person
//     keeps one stable ID.
package domain

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorldTrainingCatalog(t *testing.T) {
	s, w := trainingWorld(t)
	// Демонстрационные назначения вынесены из scenario.json: новая реальная
	// установка не должна закреплять GB/DE/JP за фикстурными Telegram ID.
	// Тесты, которым нужны игроки, задают их фикстурой явно.
	fixtures := map[string]int64{"GB": 101, "DE": 102, "JP": 103}
	for _, c := range s.Countries {
		if p := fixtures[c.Code]; p != 0 {
			c.Player = p
		}
		id, ok := s.Resolve(c.Title)
		if !ok || id != c.Code || c.Profile == "" {
			t.Errorf("country: %+v", c)
		}
	}
	var npc []string
	for _, c := range s.Countries {
		if c.Player == 0 {
			npc = append(npc, c.Code)
		}
	}
	if len(s.Countries) != 16 || strings.Join(npc, " ") != "ES PT PL CN AU CA BR AR NL BE TR IR MX GB DE JP" {
		t.Fatal(s.Countries)
	}
	worldFact(t, w, s.Day, "factory9", "state", "operational")
	worldFact(t, w, s.Day, "ES.ports", "promised_by", "1936-09-01")
}

func TestWorldHistoricalCatalog(t *testing.T) {
	s, _ := trainingWorld(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "game.json")
	s.Geography = "map.json"
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := os.ReadFile("../../data/geography-macau.json")
	if err != nil {
		t.Fatal(err)
	}
	load := func(b string) (Scenario, error) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, s.Geography), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
		return LoadScenario(path)
	}
	got, err := load(string(catalog))
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := got.Resolve("Макао"); !ok || id != "MACAU" || len(got.Places) != len(s.Places)+1 {
		t.Fatalf("historical alias: id %s, places %+v", id, got.Places)
	}
	for from, to := range map[string]string{
		`"version"`: `"version":"dup","version"`, "https://": "no-link:", "MACAU": "R7",
		"1936-12-31": "1936-02-31", "1936-01-01": "2024-01-01", `"kind"`: `"typo"`,
	} {
		if _, err := load(strings.Replace(string(catalog), from, to, 1)); err == nil {
			t.Errorf("accepted invalid %s", to)
		}
	}
}

func TestWorldInvalidScenario(t *testing.T) {
	path := filepath.Join(t.TempDir(), "game.json")
	for name, modify := range map[string]func(*Scenario){
		"country":  func(s *Scenario) { s.Countries = append(s.Countries, s.Countries[0]) },
		"profile":  func(s *Scenario) { s.Countries[0].Profile = "" },
		"player":   func(s *Scenario) { s.Countries[0].Player = -3 },
		"place":    func(s *Scenario) { s.Places = append(s.Places, s.Places[0]) },
		"source":   func(s *Scenario) { s.Places[0].Source = " " },
		"date":     func(s *Scenario) { s.Places[0].From = "1936-02-31" },
		"alias":    func(s *Scenario) { s.Places[0].Names = []string{""} },
		"neighbor": func(s *Scenario) { s.Places[0].Neighbors = []string{"R999"} },
		"subject":  func(s *Scenario) { s.Facts[0].Subject = "R999" },
		"control":  func(s *Scenario) { s.Facts[0].Value = "ZZ" },
		"key":      func(s *Scenario) { s.Facts[0].Key = "personnel" },
		"unit":     func(s *Scenario) { s.Facts[0].Unit = "people" },
		"quote":    func(s *Scenario) { s.Facts[0].Quote = "" },
		"ref":      func(s *Scenario) { s.Facts[0].Ref = "S10" },
		"overlap":  func(s *Scenario) { s.Facts = append(s.Facts, s.Facts[0]) },
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := trainingWorld(t)
			modify(&s)
			b, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadScenario(path); err == nil {
				t.Fatal("invalid scenario accepted")
			}
		})
	}
}

func TestWorldIndependentEpisodes(t *testing.T) {
	s, w := trainingWorld(t)
	for _, n := range []int{17, 18} {
		e := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-10", Quote: fmt.Sprintf("Бой B%d: unit42 потеряла 10 человек.", n)}
		worldPost(t, &w, s, fmt.Sprintf("E%d.1", n), s.Day, e)
	}
	worldFact(t, w, s.Day, "unit42", "personnel", "80")
	e := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-12", Quote: "По итогам B18 unit42 потеряла 12 человек."}
	worldPost(t, &w, s, "E19.1", s.Day, e)
	if f := worldFact(t, w, s.Day, "unit42", "personnel", "unknown"); f.Status != "disputed" {
		t.Fatal(f)
	}
}

func TestWorldInvalidEvidence(t *testing.T) {
	s, w := trainingWorld(t)
	for _, bad := range []Effect{
		{Subject: "M", Key: "control", Op: "set", Value: "A", Quote: "Район R7 занят, город G удержала сторона B."},
		{Subject: "G", Key: "control", Op: "set", Value: "GB", Quote: "Город G контролирует Германия."},
		{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "Участок R77 оставлен без охраны."},
		{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "На R7 оставлен караул."},
		{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "R7: идёт проверка. В G охраны нет."},
		{Subject: "unit42", Key: "personnel", Op: "add", Value: "10", Quote: "unit42 потеряла 10 человек."},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "1", Quote: "unit42: 1.5 тысячи человек."},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit42: 40 машин, 120 человек."},
		{Subject: "airgroup3", Key: "operational_aircraft", Op: "set", Value: "40", Quote: "airgroup3: 40 танков."},
		{Subject: "unit42", Key: "location", Op: "set", Value: "MARS", Quote: "unit42 прибыла в MARS."},
		{Subject: "unit42", Key: "readiness", Op: "set", Value: "?", Quote: "unit42: ?"},
		{Subject: "factory9", Key: "state", Op: "set", Value: "destroyed", Quote: "Завод 9 временно остановлен."},
		{Subject: "factory9", Key: "state", Op: "set", Value: "exploded", Quote: "Завод 9 повреждён."},
		{Subject: "AG8", Key: "parties", Op: "set", Value: "ES,ES", Quote: "Испания и Испания."},
		{Subject: "AG8", Key: "status", Op: "set", Value: "active", Quote: "Испания и Португалия не подписали договор."},
		{Subject: "ES.ports", Key: "stage", Op: "set", Value: "completed", Quote: "Обсудили завершение работ."},
		{Subject: "GB.cabinet", Key: "prime_minister", Op: "set", Value: "GB.reed", Quote: "Назначена Элис Шоу."},
	} {
		src := Source{ID: "E40.1", Date: s.Day, Text: bad.Quote}
		if ValidateExtraction(src, Extraction{Effects: []Effect{bad}}, w.At(s.Day), s.Entities) == nil {
			t.Errorf("invalid evidence accepted: %s", bad.Quote)
		}
	}
}

func TestWorldUnknownControlAndChronology(t *testing.T) {
	s, w := trainingWorld(t)
	worldPost(t, &w, s, "E20.1", "1936-06-05", Effect{Subject: "M", Key: "control", Op: "set", Value: "unknown", Quote: "Занят мост M."})
	day := "1936-06-03"
	worldPost(t, &w, s, "E21.1", "1936-06-06", Effect{Subject: "M", Key: "control", Op: "set", Value: "A", Quote: "Мост M заняла сторона A.", At: &day})
	worldFact(t, w, s.Day, "M", "control", "B")
	worldFact(t, w, day, "M", "control", "A")
	if f := worldFact(t, w, "1936-06-06", "M", "control", "unknown"); f.Status != "unknown" {
		t.Fatal(f)
	}
}

func TestWorldPersonAliases(t *testing.T) {
	s, w := trainingWorld(t)
	e := Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "set", Value: "Анна Рой", Quote: "Премьер-министром назначена Анна Рой."}
	worldPost(t, &w, s, "E31.1", s.Day, e)
	last := w.Facts[len(w.Facts)-1]
	if !strings.HasPrefix(last.Value, "tmp.GB.person.") {
		t.Fatalf("missing stable ID: %q", last.Value)
	}
	e.Value = "анна рой"
	replay := s.Initial()
	worldPost(t, &replay, s, "E32.1", s.Day, e)
	worldFact(t, replay, s.Day, "GB.cabinet", "prime_minister", last.Value)
	s.Entities["GB.a"], s.Entities["GB.b"] = []string{"Анна Рой"}, []string{"Анна Рой"}
	if err := ValidateExtraction(Source{ID: "E33.1", Text: e.Quote, Date: s.Day}, Extraction{Effects: []Effect{e}}, w.At(s.Day), s.Entities); err == nil {
		t.Fatal("ambiguous person alias")
	}
}
