package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/engine/worker"
)

// The live defect: an extraction with five policy reports and three unresolved
// items quotes the source verbatim everywhere, but the report quotes never name
// the country, so ValidateExtraction rejected the whole post with ErrEntity and
// the chronicle stalled. Only that exact case is demoted to unresolved.
func extractInput(text string) domain.Input {
	return domain.Input{
		Context: domain.Context{
			Date:      "1936-06-02",
			Entities:  map[string][]string{"IT": {"Италия"}, "FR": {"Франция"}},
			Countries: []string{"IT", "FR"},
		},
		Source: &domain.Source{ID: "E30.1", Text: text, Date: "1936-06-02"},
	}
}

func extractReply(t *testing.T, effects []map[string]any, unresolved []string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"effects": effects, "unresolved": unresolved})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func effect(subject, key, op, value, quote string) map[string]any {
	return map[string]any{"subject": subject, "key": key, "op": op, "value": value, "quote": quote, "at": nil}
}

func runExtract(t *testing.T, in domain.Input, reply string) (*pb.PublicResult, error) {
	t.Helper()
	s := &Service{Model: &scripted{reply: reply}}
	res, _, err := s.extract(context.Background(), in)
	return res, err
}

func TestExtractDemotesUnconfirmedPolicyReport(t *testing.T) {
	in := extractInput("Италия объявила о новой программе. Обсуждён новый закон о печати.")
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "report", "программа перевооружения", "Италия объявила о новой программе."),
		effect("IT", "policy", "report", "закон о печати", "Обсуждён новый закон о печати."),
	}, []string{})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("unconfirmed report must not block the chronicle: %v", err)
	}
	ex := res.GetExtraction()
	if ex == nil || len(ex.Effects) != 1 || len(ex.Unresolved) != 1 {
		t.Fatalf("want 1 effect and 1 unresolved, got %+v", ex)
	}
	kept := ex.Effects[0]
	if kept.Subject != "IT" || kept.Key != "policy" || kept.Quote != "Италия объявила о новой программе." {
		t.Fatalf("confirmed report lost: %+v", kept)
	}
	// The demoted quote moves verbatim, exactly as it appears in the source.
	if ex.Unresolved[0] != "Обсуждён новый закон о печати." {
		t.Fatalf("quote must move verbatim, got %q", ex.Unresolved[0])
	}
}

// A war post is a public chronicle of statements: a set extracted from it is
// never an installed fact — it goes out as a report with the same value and
// quote, and a defective value moves verbatim to unresolved.
func TestExtractWarPostSetBecomesReport(t *testing.T) {
	in := extractInput("Италия объявила о новой налоговой реформе.")
	in.Source.WarPost = true
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "set", "новая налоговая реформа", "Италия объявила о новой налоговой реформе."),
	}, []string{})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("war-post set must not block the chronicle: %v", err)
	}
	ex := res.GetExtraction()
	if ex == nil || len(ex.Effects) != 1 || len(ex.Unresolved) != 0 {
		t.Fatalf("want one report, got %+v", ex)
	}
	if ex.Effects[0].Op != "report" || ex.Effects[0].Value != "новая налоговая реформа" || ex.Effects[0].Quote != "Италия объявила о новой налоговой реформе." {
		t.Fatalf("set must become a report with its value and quote: %+v", ex.Effects[0])
	}
}

func TestExtractSkipsDuplicateUnresolvedQuote(t *testing.T) {
	quote := "Обсуждён новый закон о печати."
	in := extractInput("Италия объявила о новой программе. " + quote)
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "report", "программа перевооружения", "Италия объявила о новой программе."),
		effect("IT", "policy", "report", "закон о печати", quote),
	}, []string{quote})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("got %v", err)
	}
	ex := res.GetExtraction()
	if len(ex.Effects) != 1 || len(ex.Unresolved) != 1 {
		t.Fatalf("no duplicates allowed: %+v", ex)
	}
}

// The sole source country names itself nowhere in the quote, but a policy
// report on that country is now attributed from source.country and applied
// as a real report instead of being demoted to unresolved.
func TestExtractAttributesSoleSourceCountryPolicyReport(t *testing.T) {
	in := extractInput("Правительство объявило налоговую реформу. Начато расследование подозрений.")
	in.Source.Country = "US"
	in.Context.Entities["US"] = []string{"США"}
	in.Context.Countries = []string{"IT", "FR", "US"}
	reply := extractReply(t, []map[string]any{
		effect("US", "policy", "report", "налоговая реформа", "Правительство объявило налоговую реформу."),
		effect("US", "policy", "report", "расследование коррупции", "Начато расследование подозрений."),
	}, []string{})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("sole source country reports must be applied: %v", err)
	}
	ex := res.GetExtraction()
	if ex == nil || len(ex.Effects) != 2 || len(ex.Unresolved) != 0 {
		t.Fatalf("both reports must be applied verbatim: %+v", ex)
	}
	if ex.Effects[0].Subject != "US" || ex.Effects[0].Quote != "Правительство объявило налоговую реформу." {
		t.Fatalf("report altered: %+v", ex.Effects[0])
	}
}

// A quote that names another known country stays ambiguous and keeps the
// demotion-to-unresolved path instead of being attributed to the source.
func TestExtractKeepsForeignQuoteUnresolved(t *testing.T) {
	in := extractInput("Франция обсудила новую налоговую реформу.")
	in.Source.Country = "US"
	in.Context.Entities["US"] = []string{"США"}
	in.Context.Countries = []string{"IT", "FR", "US"}
	reply := extractReply(t, []map[string]any{
		effect("US", "policy", "report", "налоговая реформа", "Франция обсудила новую налоговую реформу."),
	}, []string{})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("got %v", err)
	}
	ex := res.GetExtraction()
	if len(ex.Effects) != 0 || len(ex.Unresolved) != 1 {
		t.Fatalf("foreign quote must stay unresolved: %+v", ex)
	}
}

func TestExtractRejectsInventedQuote(t *testing.T) {
	in := extractInput("Италия объявила о новой программе.")
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "report", "программа", "Этого текста в источнике нет."),
	}, nil)
	if _, err := runExtract(t, in, reply); !errors.Is(err, worker.ErrInvalid) {
		t.Fatalf("invented quote must stay rejected, got %v", err)
	}
}

func TestExtractRejectsUnknownSubject(t *testing.T) {
	in := extractInput("Италия объявила о новой программе.")
	reply := extractReply(t, []map[string]any{
		effect("XX", "policy", "report", "программа", "Италия объявила о новой программе."),
	}, nil)
	if _, err := runExtract(t, in, reply); !errors.Is(err, worker.ErrInvalid) {
		t.Fatalf("unknown subject must stay rejected, got %v", err)
	}
}

func TestExtractRejectsCountryKeyOutsidePolicy(t *testing.T) {
	in := extractInput("Франция заявила о контроле над регионом.")
	reply := extractReply(t, []map[string]any{
		effect("FR", "control", "report", "IT", "Франция заявила о контроле над регионом."),
	}, nil)
	if _, err := runExtract(t, in, reply); !errors.Is(err, worker.ErrInvalid) {
		t.Fatalf("non-policy defect must keep the strict path, got %v", err)
	}
}

func TestExtractKeepsValidMixUntouched(t *testing.T) {
	in := extractInput("Италия объявила о новой программе. Вопрос остаётся открытым.")
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "report", "программа", "Италия объявила о новой программе."),
	}, []string{"Вопрос остаётся открытым."})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("fully valid extraction must pass unchanged, got %v", err)
	}
	ex := res.GetExtraction()
	if len(ex.Effects) != 1 || !slices.Contains(ex.Unresolved, "Вопрос остаётся открытым.") {
		t.Fatalf("valid extraction altered: %+v", ex)
	}
}

// The live-party defect: an ordinary participant statement arrives as an
// ungrounded country.policy op=set (the quote names no country, but the
// subject matches the sole source country). Strict validation rejects it and
// blocked the whole calculation, so the one salvageable case is demoted to
// op=report — a statement, never an installed fact — with the full domain
// validation re-applied to the transformed extraction.
func TestExtractDemotesUngroundedPolicySetToReport(t *testing.T) {
	in := extractInput("Правительство объявило новую налоговую реформу.")
	in.Source.Country = "US"
	in.Context.Entities["US"] = []string{"США"}
	in.Context.Countries = []string{"IT", "FR", "US"}
	reply := extractReply(t, []map[string]any{
		effect("US", "policy", "set", "новая налоговая реформа", "Правительство объявило новую налоговую реформу."),
	}, []string{})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("ungrounded policy set must not block the chronicle: %v", err)
	}
	ex := res.GetExtraction()
	if ex == nil || len(ex.Effects) != 1 || len(ex.Unresolved) != 0 {
		t.Fatalf("want one demoted report, got %+v", ex)
	}
	if ex.Effects[0].Op != "report" || ex.Effects[0].Subject != "US" {
		t.Fatalf("set must become a report, got %+v", ex.Effects[0])
	}
	if ex.Effects[0].Value != "новая налоговая реформа" || ex.Effects[0].Quote != "Правительство объявило новую налоговую реформу." {
		t.Fatalf("value and quote must survive verbatim: %+v", ex.Effects[0])
	}
}

// A grounded set stays a set: the demotion covers only the ungrounded
// attribution failure, never a real confirmed fact.
func TestExtractKeepsGroundedPolicySet(t *testing.T) {
	in := extractInput("Италия провела налоговую реформу.")
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "set", "налоговая реформа", "Италия провела налоговую реформу."),
	}, []string{})
	res, err := runExtract(t, in, reply)
	if err != nil {
		t.Fatalf("grounded set must pass unchanged: %v", err)
	}
	ex := res.GetExtraction()
	if len(ex.Effects) != 1 || ex.Effects[0].Op != "set" {
		t.Fatalf("grounded set altered: %+v", ex)
	}
}

// A set whose value fails the value rules (e.g. an agreement-like stage
// token under policy is fine, but an empty value is not) keeps the strict
// rejection: only the attribution failure is salvageable.
func TestExtractRejectsDefectiveSetBeyondGrounding(t *testing.T) {
	in := extractInput("Италия объявила о новой программе.")
	reply := extractReply(t, []map[string]any{
		effect("IT", "policy", "set", "", "Италия объявила о новой программе."),
	}, nil)
	if _, err := runExtract(t, in, reply); !errors.Is(err, worker.ErrInvalid) {
		t.Fatalf("value defect must keep the strict path, got %v", err)
	}
}
