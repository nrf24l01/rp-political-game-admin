package domain

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadWithGeography writes the training scenario next to a patched catalogue and
// loads it the way the host does.
func loadWithGeography(t *testing.T, catalog string) (Scenario, error) {
	t.Helper()
	s, _ := trainingWorld(t)
	dir := t.TempDir()
	s.Geography = "geography.json"
	path := filepath.Join(dir, "game.json")
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, s.Geography), []byte(catalog), 0600); err != nil {
		t.Fatal(err)
	}
	return LoadScenario(path)
}

func catalogFixture(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("../../data/geography-macau.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Every country of a shipped scenario must be nameable: extraction resolves a
// subject through these aliases, so an unnamed country cannot take part in play.
func TestScenarioCountryNamesResolve(t *testing.T) {
	s, _ := trainingWorld(t)
	for _, c := range s.Countries {
		if id, ok := s.Resolve(c.Title); !ok || id != c.Code {
			t.Fatalf("%s: %q resolves to %q (%v)", c.Code, c.Title, id, ok)
		}
		if c.Profile == "" || c.Player < 0 {
			t.Fatalf("country: %+v", c)
		}
	}
}

func TestScenarioRejectsUnnamedCountry(t *testing.T) {
	s, _ := trainingWorld(t)
	delete(s.Entities, "MX")
	if _, err := LoadScenario(writeScenario(t, s)); err == nil {
		t.Fatal("country without a name accepted")
	}
}

func TestScenarioRejectsAmbiguousAlias(t *testing.T) {
	s, _ := trainingWorld(t)
	s.Entities["G"] = append(s.Entities["G"], "мост M")
	if _, err := LoadScenario(writeScenario(t, s)); err == nil {
		t.Fatal("one alias for two entities accepted")
	}
}

func writeScenario(t *testing.T, s Scenario) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "game.json")
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The catalogue fixture must load, stay inside the game period and cite a link.
func TestGeographyFixtureLoads(t *testing.T) {
	got, err := loadWithGeography(t, catalogFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	id, ok := got.Resolve("Макао")
	if !ok || id != "MACAU" {
		t.Fatalf("historical alias: %q (%v)", id, ok)
	}
	var found Place
	for _, p := range got.Places {
		if p.ID == "MACAU" {
			found = p
		}
	}
	if !isSourceURL(found.Source) {
		t.Fatalf("catalogue without a link: %+v", found)
	}
	if !validDate(found.From) || !validDate(found.Until) || found.From > found.Until || found.From > got.Day || found.Until < got.Day {
		t.Fatalf("catalogue period: %+v", found)
	}
	if !placeKinds[found.Kind] {
		t.Fatalf("catalogue kind: %+v", found)
	}
}

// A catalogue entry carries claims the scenario author did not write, so each of
// these defects has to be refused instead of entering the map.
func TestGeographyRejectsBrokenEntries(t *testing.T) {
	catalog := catalogFixture(t)
	for _, tc := range []struct{ name, from, to string }{
		{"link", "https://", "file://"},
		{"duplicate key", `"version"`, `"version": "geography-macau-training-v1", "version"`},
		{"duplicate id", `"MACAU"`, `"R7"`},
		{"empty period", `"1936-12-31"`, `"1936-02-31"`},
		{"period order", `"1936-01-01"`, `"2024-01-01"`},
		{"unknown kind", `"kind": "port"`, `"kind": "harbour"`},
		{"missing kind", `"kind": "port"`, `"cat": "port"`},
		{"unknown neighbour", `"facilities"`, `"neighbors": ["R999"], "facilities"`},
		{"missing names", `"names": ["Макао", "macau"],`, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := loadWithGeography(t, strings.Replace(catalog, tc.from, tc.to, 1)); err == nil {
				t.Fatalf("catalogue accepted %s", tc.name)
			}
		})
	}
}

// Overlapping intervals leave one predicate with two current values, which no
// reader can resolve.
func TestScenarioRejectsOverlappingFacts(t *testing.T) {
	s, _ := trainingWorld(t)
	s.Facts = append(s.Facts, Fact{Subject: "R7", Key: "control", Value: "A", Since: "1936-05-15", Ref: "SC.R7", Quote: "Сценарий: R7 занят стороной A."})
	if _, err := LoadScenario(writeScenario(t, s)); err == nil {
		t.Fatal("two values for one predicate accepted")
	}
}
