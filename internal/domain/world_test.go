package domain

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func trainingWorld(t *testing.T) (Scenario, World) {
	t.Helper()
	s, err := LoadScenario("../../data/scenario.json")
	if err != nil {
		t.Fatal(err)
	}
	return s, s.Initial()
}

func worldFact(t *testing.T, w World, day, id, key, value string) Fact {
	t.Helper()
	var got []Fact
	for _, f := range w.At(day) {
		if f.Subject == id && f.Key == key {
			got = append(got, f)
		}
	}
	if len(got) != 1 || got[0].Value != value {
		t.Fatalf("%s %s.%s: want %q; got %+v", day, id, key, value, got)
	}
	return got[0]
}

func worldPost(t *testing.T, w *World, s Scenario, id, day string, e Effect) {
	t.Helper()
	src := Source{ID: id, Date: day, Text: e.Quote}
	x := Extraction{Effects: []Effect{e}}
	if err := ValidateExtraction(src, x, w.At(day), s.Entities); err != nil {
		t.Fatalf("validate %s: %v", id, err)
	}
	if err := w.Apply(src, x, s.Entities); err != nil {
		t.Fatalf("apply %s: %v", id, err)
	}
}

func TestWorldWithdrawal03(t *testing.T) {
	s, w := trainingWorld(t)
	for _, text := range []string{
		"С участка R7 отведены основные силы.",
		"На участке R7 нет сведений об охране.",
		"На участке R7 приказано снять охрану.",
		"На участке R7 охраны нет?",
		"На участке R7 остались пограничники. В городе G охраны нет.",
	} {
		e := Effect{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: text}
		src := Source{ID: "E101.1", Date: s.Day, Text: text}
		if err := w.Apply(src, Extraction{Effects: []Effect{e}}, s.Entities); err == nil {
			t.Errorf("accepted defense=none for %q", text)
		}
	}
}

func TestWorldReplayLosses11And12(t *testing.T) {
	s, _ := trainingWorld(t)
	for _, tc := range []struct{ revision, base, remaining string }{
		{"E10.1", "100", "70"},
		{"E10.2", "80", "50"},
	} {
		w := s.Initial()
		base := Effect{Subject: "unit42", Key: "personnel", Op: "set", Value: tc.base, Quote: "В unit42 осталось " + tc.base + " человек."}
		worldPost(t, &w, s, tc.revision, s.Day, base)
		loss := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-10", Quote: "Бой B17: unit42 потеряла 10 человек."}
		worldPost(t, &w, s, "E11.1", s.Day, loss)
		worldPost(t, &w, s, "E11.1", s.Day, loss)
		data, err := json.Marshal(w)
		if err != nil {
			t.Fatal(err)
		}
		var restored World
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		loss.Quote = "Сводка B17: потери unit42 — 10 человек."
		worldPost(t, &restored, s, "E12.1", "1936-06-03", loss)
		loss.Value, loss.Quote = "-20", "Бой B18: unit42 потеряла 20 человек."
		worldPost(t, &restored, s, "E13.1", "1936-06-03", loss)
		got := worldFact(t, restored, "1936-06-03", "unit42", "personnel", tc.remaining)
		if got.Unit != "people" || got.Ref != "E13.1" || got.Quote != loss.Quote {
			t.Fatalf("loss provenance: %+v", got)
		}
		loss.Value, loss.Quote = "-90", "Бой B19: unit42 потеряла 90 человек."
		if err := restored.Apply(Source{ID: "E14.1", Date: "1936-06-03", Text: loss.Quote}, Extraction{Effects: []Effect{loss}}, s.Entities); err == nil {
			t.Fatal("negative remainder")
		}
	}
}

func TestWorldDefense02AndBridge(t *testing.T) {
	s, w := trainingWorld(t)
	e := Effect{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "На участке R7 граница оставлена полностью, охраны нет."}
	worldPost(t, &w, s, "E101.1", s.Day, e)
	if f := worldFact(t, w, s.Day, "R7", "defense", "none"); f.Status != "known" || f.Ref != "E101.1" {
		t.Fatal(f)
	}
	for _, id := range []string{"R7", "G", "M"} {
		worldFact(t, w, s.Day, id, "control", "B")
	}
	text := "Занят только мост M, район R7 удержала сторона B"
	bridge := Effect{Subject: "мост M", Key: "control", Op: "set", Value: "A", Quote: text}
	worldPost(t, &w, s, "E102.1", s.Day, bridge)
	worldFact(t, w, s.Day, "M", "control", "A")
	worldFact(t, w, s.Day, "R7", "control", "B")
	worldFact(t, w, s.Day, "G", "control", "B")
	bridge.Subject = "R7"
	if err := w.Apply(Source{ID: "E103.1", Text: text, Date: s.Day}, Extraction{Effects: []Effect{bridge}}, s.Entities); err == nil {
		t.Fatal("changed the district on evidence for a bridge")
	}
	worldFact(t, s.Initial(), s.Day, "M", "control", "B")
}

func TestWorldSuccession01And27(t *testing.T) {
	s, w := trainingWorld(t)
	before := worldFact(t, w, s.Day, "GB.cabinet", "prime_minister", "GB.reed")
	if !strings.HasPrefix(before.Ref, "SC.") {
		t.Fatalf("missing source for previous leader: %+v", before)
	}
	appointment := Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "set", Value: "Элис Шоу", Quote: "Премьер-министром Британии назначена Элис Шоу."}
	worldPost(t, &w, s, "E201.1", "1936-06-03", appointment)
	if old := worldFact(t, w, s.Day, "GB.cabinet", "prime_minister", before.Value); old.Until != "1936-06-03" || old.Ref != before.Ref {
		t.Fatal(old)
	}
	speech := Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "report", Value: "GB.reed", Quote: "Из старой речи: премьер-министр Артур Рид выступил в Палате."}
	worldPost(t, &w, s, "E202.1", "1936-06-04", speech)
	if f := worldFact(t, w, "1936-06-04", "GB.cabinet", "prime_minister", "GB.shaw"); f.Ref != "E201.1" {
		t.Fatal(f)
	}
	speech.Op = "set"
	if err := w.Apply(Source{ID: "E203.1", Date: "1936-06-04", Text: speech.Quote}, Extraction{Effects: []Effect{speech}}, s.Entities); err == nil {
		t.Fatal("old speech reinstated a former leader")
	}
}

func TestWorldSharedOffer09(t *testing.T) {
	s, w := trainingWorld(t)
	e := Effect{Subject: "agreement8", Key: "status", Op: "set", Value: "offered", Quote: "Испания пригласила Португалию обсудить снижение портовых сборов."}
	worldPost(t, &w, s, "E31.1", s.Day, e)
	if f := worldFact(t, w, s.Day, "AG8", "status", "offered"); f.Ref != "E31.1" {
		t.Fatal(f)
	}
	worldFact(t, w, s.Day, "AG8", "parties", "ES,PT")
	e.Subject, e.Value = "AG8", "active"
	for _, quote := range []string{e.Quote, "Португалия согласилась на встречу.", "Договор пока не подписан.", "Стороны намерены подписать договор."} {
		e.Quote = quote
		if err := w.Apply(Source{ID: "E32.1", Date: s.Day, Text: quote}, Extraction{Effects: []Effect{e}}, s.Entities); err == nil {
			t.Errorf("premature agreement: %s", quote)
		}
	}
	e.Quote = "Испания и Португалия подписали договор о снижении сборов."
	worldPost(t, &w, s, "E33.1", s.Day, e)
	worldFact(t, w, s.Day, "AG8", "status", "active")
}

func TestWorldAtomicValidation(t *testing.T) {
	s, w := trainingWorld(t)
	future, invalid := "1936-06-03", "1936-02-31"
	first := Effect{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "R7: охраны нет."}
	for _, bad := range []Effect{
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40.5", Quote: "unit42: 40.5 человека"},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit42: 40 самолётов"},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit42: осталось 400 человек"},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit42: потеряно 40 человек"},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "40 человек", At: &future},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "40 человек", At: &invalid},
		{Subject: "unit42", Key: "personnel", Op: "add", Value: "9223372036854775807", Quote: "Прибыли 9223372036854775807 человек"},
		{Subject: "R7", Key: "personnel", Op: "set", Value: "40", Quote: "40 человек"},
		{Subject: "M", Key: "control", Op: "set", Value: "ZZ", Quote: "Мост M занят ZZ."},
		{Subject: "G", Key: "control", Op: "set", Value: "A", Quote: "A планирует занять город G."},
		{Subject: "M", Key: "control", Op: "add", Value: "A", Quote: "Мост M занят A."},
		{Subject: "R7", Key: "defense", Op: "set", Value: "guards", Quote: "В R7 есть охрана."},
		{Subject: "R7", Key: "nonsense", Op: "set", Value: "none", Quote: "R7 пуст"},
		{Subject: "ES.ports", Key: "stage", Op: "set", Value: "completed", Quote: "Испания намерена завершить работы."},
		{Subject: "ES.ports", Key: "promised_by", Op: "set", Value: "завтра", Quote: "Срок завтра."},
		{Subject: "other", Key: "defense", Op: "set", Value: "none", Quote: "R7: охраны нет."},
	} {
		before := slices.Clone(w.Facts)
		src := Source{ID: "E200.1", Date: s.Day, Text: first.Quote + " " + bad.Quote}
		x := Extraction{Effects: []Effect{first, bad}}
		if ValidateExtraction(src, x, w.At(s.Day), s.Entities) == nil || w.Apply(src, x, s.Entities) == nil {
			t.Errorf("accepted invalid effect: %+v", bad)
		}
		if !reflect.DeepEqual(before, w.Facts) {
			t.Fatal("partial mutation")
		}
	}
	for _, x := range []Extraction{{Effects: []Effect{first}}, {Unresolved: []string{first.Quote}}} {
		if w.Apply(Source{ID: "E201.1", Date: s.Day, Text: "другой текст"}, x, s.Entities) == nil {
			t.Fatal("accepted a fabricated quote")
		}
	}
}

func TestWorldUncertaintyAndEnd(t *testing.T) {
	s, w := trainingWorld(t)
	src := Source{ID: "E100.1", Date: s.Day, Text: "Численность unit42 оспаривается."}
	if err := w.Apply(src, Extraction{Unresolved: []string{src.Text}}, s.Entities); err != nil {
		t.Fatal(err)
	}
	if f := worldFact(t, w, s.Day, "unit42", "personnel", "unknown"); f.Status == "known" || f.Ref != src.ID {
		t.Fatal(f)
	}
	loss := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-300", Quote: "unit42 потеряла 300 человек."}
	if w.Apply(Source{ID: "E101.1", Date: s.Day, Text: loss.Quote}, Extraction{Effects: []Effect{loss}}, s.Entities) == nil {
		t.Fatal("invented a remainder")
	}
	loss.Op = "report"
	worldPost(t, &w, s, "E102.1", s.Day, loss)
	worldFact(t, w, s.Day, "unit42", "personnel", "unknown")
	if !slices.ContainsFunc(w.Reports, func(f Fact) bool {
		return f.Value == "-300" && f.Unit == "people" && f.Ref == "E102.1"
	}) {
		t.Fatal("known loss missing")
	}
	worldPost(t, &w, s, "E103.1", "1936-06-03", Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "end", Value: "GB.reed", Quote: "Артур Рид ушёл в отставку."})
	for _, f := range w.At("1936-06-03") {
		if f.Subject == "GB.cabinet" && f.Key == "prime_minister" {
			t.Fatal("expired fact still current")
		}
	}
}

func TestWorldLossReplayAfterExhaustion(t *testing.T) {
	s, w := trainingWorld(t)
	loss := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-100", Quote: "Бой B27: unit42 потеряла 100 человек."}
	worldPost(t, &w, s, "E27.1", s.Day, loss)
	worldPost(t, &w, s, "E27.1", s.Day, loss)
	loss.Quote = "Сводка B27: потери unit42 — 100 человек."
	worldPost(t, &w, s, "E28.1", s.Day, loss)
	worldFact(t, w, s.Day, "unit42", "personnel", "0")
}

func TestWorldEvidenceAndCatalogBoundaries(t *testing.T) {
	s, w := trainingWorld(t)
	for _, f := range w.At(s.Day) {
		if !slices.Contains(Keys, f.Key) || f.Unit == "" {
			t.Errorf("missing predicate or unit: %s", f)
		}
	}
	for _, e := range []Effect{
		{Subject: "M", Key: "control", Op: "set", Value: "A", Quote: "Мост M осмотрели, район R7 удержала сторона B."},
		{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "На участке R7 оставлен отряд."},
		{Subject: "unit42", Key: "location", Op: "set", Value: "M", Quote: "unit42 вошла в город G."},
		{Subject: "unit42", Key: "personnel", Op: "add", Value: "-20", Quote: "В unit42 прибыли 20 человек."},
		{Subject: "ES.ports", Key: "stage", Op: "set", Value: "completed", Quote: "Программа обновления портов: составлена смета."},
		{Subject: "GB.cabinet", Key: "prime_minister", Op: "set", Value: "GB.reed", Quote: "Из старой речи: премьер-министр Артур Рид выступил в Палате."},
	} {
		src := Source{ID: "E39.1", Date: s.Day, Text: e.Quote}
		if ValidateExtraction(src, Extraction{Effects: []Effect{e}}, w.At(s.Day), s.Entities) == nil {
			t.Errorf("accepted %q", e.Quote)
		}
	}
}

func TestWorldHistoricalMacau1936(t *testing.T) {
	b, err := os.ReadFile("../../data/geography-macau-1936.json")
	if err != nil {
		t.Fatal(err)
	}
	s, err := loadWithGeography(t, string(b))
	if err != nil {
		t.Fatal(err)
	}
	id, ok := s.Resolve("Macao")
	if !ok || id != "MACAU" || !s.Fictional {
		t.Fatalf("alias %q, fictional scenario %v", id, s.Fictional)
	}
	for _, p := range s.Places {
		if p.ID == id && p.Version != "" && p.From <= s.Day && s.Day <= p.Until &&
			p.Source == "https://www.loc.gov/item/2002628197/" && len(p.Facilities) == 0 {
			return
		}
	}
	t.Fatal("missing dated map evidence")
}
