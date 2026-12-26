package domain

import (
	"strings"
	"testing"
)

// evidence rejects an effect when the quote does not support it.
func evidence(t *testing.T, s Scenario, w World, e Effect) error {
	t.Helper()
	src := Source{ID: "E90.1", Date: s.Day, Text: e.Quote}
	return ValidateExtraction(src, Extraction{Effects: []Effect{e}}, w.At(s.Day), s.Entities)
}

// A claim has to be about its subject: words that merely look similar, or a
// statement about another object, are not evidence.
func TestEvidenceNeedsTheSubject(t *testing.T) {
	s, w := trainingWorld(t)
	for _, e := range []Effect{
		{Subject: "M", Key: "control", Op: "set", Value: "A", Quote: "Район R7 занят, город G удержала сторона B."},
		{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "Участок R77 оставлен без охраны."},
		{Subject: "G", Key: "control", Op: "set", Value: "A", Quote: "Сторона A заняла район R77."},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit420: 40 человек."},
	} {
		if evidence(t, s, w, e) == nil {
			t.Errorf("accepted ungrounded claim: %s", e.Quote)
		}
	}
	if err := evidence(t, s, w, Effect{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "R7: охраны нет."}); err != nil {
		t.Fatalf("grounded claim rejected: %v", err)
	}
}

// One sentence must carry both the subject and the claim, and a guard that stays
// contradicts "no guards".
func TestDefenseEvidenceScope(t *testing.T) {
	s, w := trainingWorld(t)
	for _, text := range []string{
		"R7: идёт проверка. В G охраны нет.",
		"На R7 оставлен караул.",
		"На участке R7 остались пограничники. В городе G охраны нет.",
		"На участке R7 охраны нет?",
	} {
		e := Effect{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: text}
		if evidence(t, s, w, e) == nil {
			t.Errorf("accepted defense=none for %q", text)
		}
	}
	e := Effect{Subject: "R7", Key: "defense", Op: "set", Value: "none", Quote: "На участке R7 граница оставлена полностью, охраны нет."}
	if err := evidence(t, s, w, e); err != nil {
		t.Fatalf("grounded defense rejected: %v", err)
	}
}

// A figure must be stated as written and carry its own unit.
func TestNumberEvidence(t *testing.T) {
	s, w := trainingWorld(t)
	for _, e := range []Effect{
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "1", Quote: "unit42: 1.5 тысячи человек."},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit42: 40 машин, 120 человек."},
		{Subject: "unit42", Key: "personnel", Op: "set", Value: "40", Quote: "unit42: 40 тысяч человек."},
		{Subject: "unit42", Key: "personnel", Op: "add", Value: "10", Quote: "unit42 потеряла 10 человек."},
		{Subject: "airgroup3", Key: "operational_aircraft", Op: "set", Value: "40", Quote: "airgroup3: 40 танков."},
	} {
		if evidence(t, s, w, e) == nil {
			t.Errorf("accepted bad figure: %s", e.Quote)
		}
	}
	for _, e := range []Effect{
		{Subject: "unit42", Key: "personnel", Op: "add", Value: "-10", Quote: "Бой B17: unit42 потеряла 10 человек."},
		{Subject: "airgroup3", Key: "operational_aircraft", Op: "set", Value: "12", Quote: "airgroup3: 12 самолётов."},
	} {
		if err := evidence(t, s, w, e); err != nil {
			t.Fatalf("grounded figure rejected %q: %v", e.Quote, err)
		}
	}
}

// Losses of one episode count once; different episodes count separately; and a
// second figure for one episode leaves the strength disputed rather than doubled.
func TestIndependentEpisodesAndReplay(t *testing.T) {
	s, w := trainingWorld(t)
	first := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-10", Quote: "Бой B17: unit42 потеряла 10 человек."}
	worldPost(t, &w, s, "E17.1", s.Day, first)
	worldPost(t, &w, s, "E17.1", s.Day, first) // replay of the same revision
	worldFact(t, w, s.Day, "unit42", "personnel", "90")
	first.Quote = "Сводка B17: потери unit42 — 10 человек."
	worldPost(t, &w, s, "E18.1", s.Day, first) // the same episode, restated
	worldFact(t, w, s.Day, "unit42", "personnel", "90")
	second := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-7", Quote: "Бой B20: unit42 потеряла 7 человек."}
	worldPost(t, &w, s, "E19.1", s.Day, second) // another episode
	worldFact(t, w, s.Day, "unit42", "personnel", "83")
	conflict := Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-9", Quote: "По итогам B20 unit42 потеряла 9 человек."}
	worldPost(t, &w, s, "E20.1", s.Day, conflict)
	if f := worldFact(t, w, s.Day, "unit42", "personnel", "unknown"); f.Status != "disputed" {
		t.Fatalf("conflicting episode: %+v", f)
	}
}

// Without an episode marker two equal reports cannot be proven to be one loss, so
// both count; inventing a remainder stays impossible.
func TestIndependentLossesWithoutEpisode(t *testing.T) {
	s, w := trainingWorld(t)
	for _, id := range []string{"E50.1", "E51.1"} {
		worldPost(t, &w, s, id, s.Day, Effect{Subject: "unit42", Key: "personnel", Op: "add", Value: "-5", Quote: "unit42 потеряла 5 человек."})
	}
	worldFact(t, w, s.Day, "unit42", "personnel", "90")
}

// A backdated statement rewrites the past and leaves the present alone.
func TestBackdatedFactSplitsInterval(t *testing.T) {
	s, w := trainingWorld(t)
	first, second := "1936-06-04", "1936-06-05"
	worldPost(t, &w, s, "E60.1", "1936-06-06", Effect{Subject: "R7", Key: "control", Op: "set", Value: "A", Quote: "Район R7 заняла сторона A.", At: &first})
	worldPost(t, &w, s, "E61.1", "1936-06-07", Effect{Subject: "R7", Key: "control", Op: "set", Value: "B", Quote: "Район R7 снова удерживает сторона B.", At: &second})
	worldFact(t, w, "1936-06-03", "R7", "control", "B")
	worldFact(t, w, "1936-06-04", "R7", "control", "A")
	worldFact(t, w, "1936-06-05", "R7", "control", "B")
	worldFact(t, w, "1936-06-07", "R7", "control", "B")
}

// A place is held by the side the quote names, and "unknown" must not erase a
// side that was named.
func TestControlEvidence(t *testing.T) {
	s, w := trainingWorld(t)
	if err := evidence(t, s, w, Effect{Subject: "G", Key: "control", Op: "set", Value: "GB", Quote: "Город G контролирует Германия."}); err == nil {
		t.Fatal("attributed a place to the wrong country")
	}
	if err := evidence(t, s, w, Effect{Subject: "M", Key: "control", Op: "set", Value: "unknown", Quote: "Мост M занят стороной A."}); err == nil {
		t.Fatal("forgot a named side")
	}
	worldPost(t, &w, s, "E70.1", s.Day, Effect{Subject: "G", Key: "control", Op: "set", Value: "DE", Quote: "Город G контролирует Германия."})
	worldFact(t, w, s.Day, "G", "control", "DE")
	worldPost(t, &w, s, "E71.1", s.Day, Effect{Subject: "M", Key: "control", Op: "set", Value: "unknown", Quote: "Занят мост M."})
	if f := worldFact(t, w, s.Day, "M", "control", "unknown"); f.Status != "unknown" {
		t.Fatalf("unknown control: %+v", f)
	}
}

// A stage is finished only by completion, not by talking about it.
func TestStageEvidence(t *testing.T) {
	s, w := trainingWorld(t)
	bad := Effect{Subject: "ES.ports", Key: "stage", Op: "set", Value: "completed", Quote: "Программа обновления портов: обсудили завершение работ."}
	if err := w.Apply(Source{ID: "E80.1", Date: s.Day, Text: bad.Quote}, Extraction{Effects: []Effect{bad}}, s.Entities); err == nil {
		t.Fatal("discussion accepted as completion")
	}
	good := Effect{Subject: "ES.ports", Key: "stage", Op: "set", Value: "completed", Quote: "Программа обновления портов: работы завершены."}
	worldPost(t, &w, s, "E81.1", s.Day, good)
	worldFact(t, w, s.Day, "ES.ports", "stage", "completed")
}

// An asset is destroyed only when the quote says so, and only known states exist.
func TestAssetStateEvidence(t *testing.T) {
	s, w := trainingWorld(t)
	for _, e := range []Effect{
		{Subject: "factory9", Key: "state", Op: "set", Value: "destroyed", Quote: "Завод 9 временно остановлен."},
		{Subject: "factory9", Key: "state", Op: "set", Value: "exploded", Quote: "Завод 9 уничтожен."},
	} {
		if evidence(t, s, w, e) == nil {
			t.Errorf("accepted asset state: %s", e.Quote)
		}
	}
	worldPost(t, &w, s, "E85.1", s.Day, Effect{Subject: "factory9", Key: "state", Op: "set", Value: "destroyed", Quote: "Завод 9 уничтожен."})
	worldFact(t, w, s.Day, "factory9", "state", "destroyed")
}

// One person keeps one ID, a catalogue person keeps its own, and a name that
// denotes two people is refused.
func TestPersonIdentity(t *testing.T) {
	s, w := trainingWorld(t)
	e := Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "set", Value: "Анна Рой", Quote: "Премьер-министром назначена Анна Рой."}
	worldPost(t, &w, s, "E31.1", s.Day, e)
	first := w.Facts[len(w.Facts)-1].Value
	if !strings.HasPrefix(first, "tmp.GB.person.") {
		t.Fatalf("no stable ID: %q", first)
	}
	e.Value = "анна рой"
	replay := s.Initial()
	worldPost(t, &replay, s, "E32.1", s.Day, e)
	if second := replay.Facts[len(replay.Facts)-1].Value; second != first {
		t.Fatalf("identity changed: %q then %q", first, second)
	}
	if err := evidence(t, s, w, Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "set", Value: "GB.reed", Quote: "Назначена Элис Шоу."}); err == nil {
		t.Fatal("appointed a person the quote did not name")
	}
	s.Entities["GB.a"], s.Entities["GB.b"] = []string{"Анна Рой"}, []string{"Анна Рой"}
	if err := evidence(t, s, w, e); err == nil {
		t.Fatal("accepted a name that denotes two people")
	}
}

// An office can end without naming the holder in the quote.
func TestOfficeEndWithoutValue(t *testing.T) {
	s, w := trainingWorld(t)
	worldPost(t, &w, s, "E89.1", "1936-06-03", Effect{Subject: "GB.cabinet", Key: "prime_minister", Op: "end", Quote: "Правительство Британии ушло в отставку."})
	for _, f := range w.At("1936-06-03") {
		if f.Subject == "GB.cabinet" && f.Key == "prime_minister" {
			t.Fatalf("office still current: %+v", f)
		}
	}
}

// A unit can only be in a place of the catalogue, and a placeholder is not a value.
func TestLocationAndValueTokens(t *testing.T) {
	s, w := trainingWorld(t)
	for _, e := range []Effect{
		{Subject: "unit42", Key: "location", Op: "set", Value: "MARS", Quote: "unit42 прибыла в MARS."},
		{Subject: "unit42", Key: "readiness", Op: "set", Value: "?", Quote: "unit42: ?"},
		{Subject: "unit42", Key: "readiness", Op: "set", Value: "--", Quote: "unit42: --."},
	} {
		if evidence(t, s, w, e) == nil {
			t.Errorf("accepted value: %+v", e)
		}
	}
	worldPost(t, &w, s, "E88.1", s.Day, Effect{Subject: "unit42", Key: "location", Op: "set", Value: "мост M", Quote: "unit42 прибыла к мосту M."})
	worldFact(t, w, s.Day, "unit42", "location", "M")
}
