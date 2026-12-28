package domain

import (
	"errors"
	"testing"
)

// The live defect: the source carries exactly one known country (US) but the
// quotes about internal reforms, taxes and investigations never name the
// country, so every such policy report fell out as unresolved. The single
// exception: a policy report on the sole source country may be attributed
// from source.country itself. Everything else keeps the strict grounding.

func policyScenario() Scenario {
	return Scenario{
		Entities: map[string][]string{
			"US": {"США", "Соединённые Штаты"},
			"FR": {"Франция"},
			"GB": {"Британия"},
		},
		CountryCodes: map[string]bool{"US": true, "FR": true, "GB": true},
	}
}

func policySource(text string) Source {
	return Source{ID: "E40.1", Date: "1936-06-02", Text: text, Country: "US"}
}

func TestInternalPolicyReportAttributedToSoleSourceCountry(t *testing.T) {
	s := policyScenario()
	w := World{}
	text := "Правительство объявило налоговую реформу. Начато расследование подозрений в коррупции."
	e := Effect{Subject: "US", Key: "policy", Op: "report", Value: "налоговая реформа", Quote: "Правительство объявило налоговую реформу."}
	x := Extraction{Effects: []Effect{e}}
	if err := ValidateExtraction(policySource(text), x, nil, s.Entities, s.CountryCodes); err != nil {
		t.Fatalf("sole source country report must be accepted: %v", err)
	}
	if err := w.Apply(policySource(text), x, s.Entities, s.CountryCodes); err != nil {
		t.Fatalf("apply: %v", err)
	}
	found := false
	for _, r := range w.Reports {
		if r.Subject == "US" && r.Key == "policy" && r.Value == "налоговая реформа" && r.Quote == e.Quote {
			found = true
		}
	}
	if !found {
		t.Fatalf("report must land in World.Reports: %+v", w.Reports)
	}
}

func TestInternalPolicyReportKeepsIntentionsAndDates(t *testing.T) {
	s := policyScenario()
	w := World{}
	// A mere intention stays a report, never a set fact.
	text := "Кабмин намерен поднять налоги со следующего года."
	e := Effect{Subject: "US", Key: "policy", Op: "report", Value: "повышение налогов", Quote: text}
	if err := w.Apply(policySource(text), Extraction{Effects: []Effect{e}}, s.Entities, s.CountryCodes); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if len(w.Facts) != 0 {
		t.Fatalf("intention must not become a fact: %+v", w.Facts)
	}
	// A backdated at still validates against the source date.
	past := "1936-05-01"
	e2 := Effect{Subject: "US", Key: "policy", Op: "report", Value: "расследование", Quote: "Открыто расследование.", At: &past}
	if err := w.Apply(policySource("Открыто расследование."), Extraction{Effects: []Effect{e2}}, s.Entities, s.CountryCodes); err != nil {
		t.Fatalf("backdated report: %v", err)
	}
	future := "1936-06-03"
	e3 := Effect{Subject: "US", Key: "policy", Op: "report", Value: "реформа", Quote: "Открыто расследование.", At: &future}
	if err := w.Apply(policySource("Открыто расследование."), Extraction{Effects: []Effect{e3}}, s.Entities, s.CountryCodes); !errors.Is(err, ErrDate) {
		t.Fatalf("future date must stay rejected, got %v", err)
	}
}

func TestInternalPolicyReportRejectsForeignCountryInQuote(t *testing.T) {
	s := policyScenario()
	text := "Франция объявила о новой налоговой реформе."
	e := Effect{Subject: "US", Key: "policy", Op: "report", Value: "налоговая реформа", Quote: text}
	if err := ValidateExtraction(policySource(text), Extraction{Effects: []Effect{e}}, nil, s.Entities, s.CountryCodes); !errors.Is(err, ErrEntity) {
		t.Fatalf("quote naming another country must stay rejected, got %v", err)
	}
}

func TestInternalPolicyReportRejectsSetOp(t *testing.T) {
	s := policyScenario()
	text := "Правительство объявило налоговую реформу."
	e := Effect{Subject: "US", Key: "policy", Op: "set", Value: "налоговая реформа", Quote: text}
	if err := ValidateExtraction(policySource(text), Extraction{Effects: []Effect{e}}, nil, s.Entities, s.CountryCodes); !errors.Is(err, ErrEntity) {
		t.Fatalf("set must keep the strict grounding rule, got %v", err)
	}
}

func TestInternalPolicyReportRejectsOtherSubject(t *testing.T) {
	s := policyScenario()
	text := "Правительство объявило налоговую реформу."
	e := Effect{Subject: "FR", Key: "policy", Op: "report", Value: "налоговая реформа", Quote: text}
	if err := ValidateExtraction(policySource(text), Extraction{Effects: []Effect{e}}, nil, s.Entities, s.CountryCodes); !errors.Is(err, ErrEntity) {
		t.Fatalf("substituted subject must stay rejected, got %v", err)
	}
}

func TestInternalPolicyReportRequiresSourceCountry(t *testing.T) {
	s := policyScenario()
	text := "Правительство объявило налоговую реформу."
	e := Effect{Subject: "US", Key: "policy", Op: "report", Value: "налоговая реформа", Quote: text}
	src := Source{ID: "E40.2", Date: "1936-06-02", Text: text}
	if err := ValidateExtraction(src, Extraction{Effects: []Effect{e}}, nil, s.Entities, s.CountryCodes); !errors.Is(err, ErrEntity) {
		t.Fatalf("without source.country the strict rule holds, got %v", err)
	}
}

func TestInternalPolicyReportRejectsForeignSourceCountry(t *testing.T) {
	s := policyScenario()
	// The source country is FR while the subject claims US: substitution.
	text := "Правительство объявило налоговую реформу."
	e := Effect{Subject: "US", Key: "policy", Op: "report", Value: "налоговая реформа", Quote: text}
	src := Source{ID: "E40.3", Date: "1936-06-02", Text: text, Country: "FR"}
	if err := ValidateExtraction(src, Extraction{Effects: []Effect{e}}, nil, s.Entities, s.CountryCodes); !errors.Is(err, ErrEntity) {
		t.Fatalf("subject must match the source country, got %v", err)
	}
}
