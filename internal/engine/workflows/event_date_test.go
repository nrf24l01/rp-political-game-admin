package workflows

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// dateModel returns scripted replies in order, then fails; it records the
// stage carried on the context and the last user prompt of every call.
type dateModel struct {
	replies []string
	err     error
	stages  []string
	prompt  string
}

func (m *dateModel) Generate(ctx context.Context, msgs []*schema.Message, _ []*schema.ToolInfo) (*schema.Message, error) {
	m.stages = append(m.stages, metrics.Stage(ctx))
	for _, msg := range msgs {
		if msg.Role == schema.User {
			m.prompt = msg.Content
		}
	}
	if m.err != nil {
		return nil, m.err
	}
	if len(m.replies) == 0 {
		return nil, errors.New("script exhausted")
	}
	r := m.replies[0]
	m.replies = m.replies[1:]
	return schema.AssistantMessage(r, nil), nil
}

func (m *dateModel) lastStage() string {
	if len(m.stages) == 0 {
		return ""
	}
	return m.stages[len(m.stages)-1]
}

func eventDate(t *testing.T, m *dateModel, text string) (string, string, error) {
	t.Helper()
	svc := &Service{Model: m}
	day, quote, err := svc.EventDate(context.Background(), text)
	return day, quote, err
}

// A numeric signature date is returned verbatim with its exact quote, and the
// model call carries the event_date stage.
func TestEventDateNumeric(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-01-13","quote":"13.01.1936"}`}}
	day, quote, err := eventDate(t, m, "Войска выдвинулись к границе.\n\n13.01.1936")
	if err != nil || day != "1936-01-13" || quote != "13.01.1936" {
		t.Fatalf("day=%q quote=%q err=%v", day, quote, err)
	}
	if m.lastStage() != "event_date" {
		t.Fatalf("stage = %q, want event_date", m.lastStage())
	}
}

// A verbal date in the signature is accepted; only the normalized day is
// reported, the quote stays the literal fragment from the text.
func TestEventDateVerbal(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"13 января 1936","quote":"13 января 1936 года"}`}}
	day, quote, err := eventDate(t, m, "Объявлена всеобщая мобилизация. 13 января 1936 года")
	if err != nil || day != "1936-01-13" || quote != "13 января 1936 года" {
		t.Fatalf("day=%q quote=%q err=%v", day, quote, err)
	}
}

// Explicit absence: OK with empty day and quote, no error.
func TestEventDateAbsent(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":null,"quote":""}`}}
	day, quote, err := eventDate(t, m, "Командование обсуждает план операции.")
	if err != nil || day != "" || quote != "" {
		t.Fatalf("day=%q quote=%q err=%v", day, quote, err)
	}
}

// A calendar-invalid date from the model is not a day: treated as absence.
func TestEventDateCalendarInvalid(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-13-45","quote":"1936-13-45"}`}}
	day, quote, err := eventDate(t, m, "Пост заканчивается 1936-13-45")
	if err != nil || day != "" || quote != "" {
		t.Fatalf("day=%q quote=%q err=%v", day, quote, err)
	}
}

// A date the model quotes from the middle of the narrative is not accepted:
// the quote must be the exact tail of the text.
func TestEventDateQuoteNotAtEnd(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-01-13","quote":"13 января 1936"}`}}
	day, quote, err := eventDate(t, m, "13 января 1936 началась атака. Войска вошли в город.")
	if err != nil || day != "" || quote != "" {
		t.Fatalf("day=%q quote=%q err=%v", day, quote, err)
	}
}

// A fabricated quote that never occurs verbatim in the text is rejected.
func TestEventDateQuoteNotVerbatim(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-01-13","quote":"даты нет, но 13 января"}`}}
	day, quote, err := eventDate(t, m, "Войска идут.\n13 января 1936")
	if err != nil || day != "" || quote != "" {
		t.Fatalf("day=%q quote=%q err=%v", day, quote, err)
	}
}

// A provider failure is an error, never a silent absence.
func TestEventDateProviderError(t *testing.T) {
	m := &dateModel{err: errors.New("http 503")}
	day, quote, err := eventDate(t, m, "13.01.1936")
	if err == nil || day != "" || quote != "" {
		t.Fatalf("expected provider error, got day=%q quote=%q err=%v", day, quote, err)
	}
}

// An unparseable model response is a model failure, not absence.
func TestEventDateGarbageResponse(t *testing.T) {
	m := &dateModel{replies: []string{"У меня нет доступа к дате, извините."}}
	day, quote, err := eventDate(t, m, "13.01.1936")
	if err == nil || day != "" || quote != "" {
		t.Fatalf("expected model failure, got day=%q quote=%q err=%v", day, quote, err)
	}
}

// A JSON object without the date key is malformed, not "no date": it must be
// retried.
func TestEventDateMissingDateKey(t *testing.T) {
	m := &dateModel{replies: []string{`{"quote":""}`}}
	if day, quote, err := eventDate(t, m, "13.01.1936"); err == nil || day != "" || quote != "" {
		t.Fatalf("missing date key must be an error, got day=%q quote=%q err=%v", day, quote, err)
	}
}

// An empty object or a bare JSON null are equally malformed.
func TestEventDateEmptyAndNullObjects(t *testing.T) {
	for _, reply := range []string{`{}`, `null`} {
		m := &dateModel{replies: []string{reply}}
		if day, quote, err := eventDate(t, m, "13.01.1936"); err == nil || day != "" || quote != "" {
			t.Fatalf("reply %q must be an error, got day=%q quote=%q err=%v", reply, day, quote, err)
		}
	}
}

// Only an explicit date:null means absence.
func TestEventDateExplicitNull(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":null,"quote":""}`}}
	if day, quote, err := eventDate(t, m, "Командование обсуждает план."); err != nil || day != "" || quote != "" {
		t.Fatalf("explicit null must be absence, got day=%q quote=%q err=%v", day, quote, err)
	}
}

// A single-digit day and month with «г.» and a «Дата:» label is accepted.
func TestEventDateJanuaryFirstWithLabels(t *testing.T) {
	cases := []struct {
		text, quote string
	}{
		{"Войска выступили.\n\n1 января 1936 г.", "1 января 1936 г."},
		{"Войска выступили.\n\nДата: 1 января 1936 года", "Дата: 1 января 1936 года"},
		{"Войска выступили.\n\n(01.01.1936)", "(01.01.1936)"},
		{"Войска выступили.\n\n1.1.1936.", "1.1.1936"},
	}
	for _, c := range cases {
		m := &dateModel{replies: []string{`{"date":"1936-01-01","quote":"` + c.quote + `"}`}}
		day, quote, err := eventDate(t, m, c.text)
		if err != nil || day != "1936-01-01" || quote != c.quote {
			t.Fatalf("%s: day=%q quote=%q err=%v", c.quote, day, quote, err)
		}
	}
}

// Final punctuation may sit outside the quote.
func TestEventDateTrailingPunctuationOutsideQuote(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-01-01","quote":"1 января 1936"}`}}
	day, _, err := eventDate(t, m, "Войска выступили.\n\nДата: 1 января 1936 г.")
	if err != nil || day != "1936-01-01" {
		t.Fatalf("day=%q err=%v", day, err)
	}
}

// A quote naming a different month or day than the parsed date is rejected:
// the surface must match the full date, not just the year.
func TestEventDateSubstitutedParts(t *testing.T) {
	cases := []struct {
		date, quote string
	}{
		{"1936-01-01", "3 января 1936"},   // wrong day
		{"1936-01-03", "13 января 1936"},  // wrong day
		{"1936-01-13", "13 февраля 1936"}, // wrong month
		{"1936-01-13", "13.02.1936"},      // wrong numeric month
		{"1936-01-01", "1 января 1935"},   // wrong year
	}
	for _, c := range cases {
		m := &dateModel{replies: []string{`{"date":"` + c.date + `","quote":"` + c.quote + `"}`}}
		if day, _, err := eventDate(t, m, "Войска выступили.\n\n"+c.quote); err != nil || day != "" {
			t.Fatalf("%s/%s must be rejected as absence, got day=%q err=%v", c.date, c.quote, day, err)
		}
	}
}

// Arbitrary text after the date inside the quote puts it back into the
// narrative.
func TestEventDateTextAfterDateInQuote(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-01-01","quote":"1 января 1936 началась атака"}`}}
	if day, _, err := eventDate(t, m, "Войска выступили.\n\n1 января 1936 началась атака"); err != nil || day != "" {
		t.Fatalf("text after date must be rejected as absence, got day=%q err=%v", day, err)
	}
}

// A verbatim ISO quote is accepted as the signature.
func TestEventDateISOQuoteVerbatim(t *testing.T) {
	cases := []struct{ text, quote, day string }{
		{"Гарнизон поднят по тревоге.\n\n1936-01-13", "1936-01-13", "1936-01-13"},
		{"Гарнизон поднят по тревоге.\n\nДата: 1936-01-01", "Дата: 1936-01-01", "1936-01-01"},
		{"Гарнизон поднят по тревоге.\n\n(1936-01-13)", "(1936-01-13)", "1936-01-13"},
	}
	for _, c := range cases {
		m := &dateModel{replies: []string{`{"date":"` + c.day + `","quote":"` + c.quote + `"}`}}
		day, quote, err := eventDate(t, m, c.text)
		if err != nil || day != c.day || quote != c.quote {
			t.Fatalf("%s: day=%q quote=%q err=%v", c.quote, day, quote, err)
		}
	}
}

// A two-digit year is refused: 01.01.36 must not become 2036.
func TestEventDateTwoDigitYear(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"13.01.36","quote":"13.01.36"}`}}
	if day, _, err := eventDate(t, m, "Войска выступили.\n\n13.01.36"); err != nil || day != "" {
		t.Fatalf("two-digit year must be rejected as absence, got day=%q err=%v", day, err)
	}
}

// Boundaries: a digit glued to the date surface must not extend or shift the
// match — neither a day read out of «13» nor a year out of «11936», and a
// stray digit after the year voids the match.
func TestEventDateDigitBoundaries(t *testing.T) {
	cases := []struct{ date, text string }{
		{"1936-01-03", "Войска выступили.\n\n13.01.1936"},       // day 3 out of 13
		{"1936-01-03", "Войска выступили.\n\n1936-01-03 из 13"}, // trailing text
		{"1936-01-13", "Войска выступили.\n\n11936-01-13"},      // year out of 11936
		{"1936-01-13", "Войска выступили.\n\n1936-01-134"},      // digit after year
	}
	for _, c := range cases {
		m := &dateModel{replies: []string{`{"date":"` + c.date + `","quote":"` + strings.TrimPrefix(c.text, "Войска выступили.\n\n") + `"}`}}
		if day, _, err := eventDate(t, m, c.text); err != nil || day != "" {
			t.Fatalf("%s with %q must be rejected as absence, got day=%q err=%v", c.date, c.text, day, err)
		}
	}
}

// A digit glued directly to the year inside the quote likewise voids it.
func TestEventDateQuoteDigitAfterYear(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":"1936-01-13","quote":"1936-01-13"}`}}
	if day, _, err := eventDate(t, m, "Войска выступили.\n\n1936-01-134"); err != nil || day != "" {
		t.Fatalf("digit after year must void the match, got day=%q err=%v", day, err)
	}
}

// The signature date glued to the end of a line (after a topic word like
// R7) is still a signature: the preceding digit of the word must not void
// the match, while a digit glued to the date itself must.
func TestEventDateSignatureGluedLine(t *testing.T) {
	if !verifyEventDateSignature("Сводка группы A1: GB наступает на участке R7\n1936-06-02", "1936-06-02", "1936-06-02") {
		t.Fatal("signature date on its own line after R7 must verify")
	}
	if verifyEventDateSignature("Сводка группы A1: GB наступает на участке R71936-06-02", "R71936-06-02", "1936-06-02") {
		t.Fatal("date glued to the R7 token must not verify")
	}
}

// Only the tail of a long text is sent to the model, so a date buried in the
// narrative cannot reach the prompt as a signature candidate.
func TestEventDateTailLimited(t *testing.T) {
	m := &dateModel{replies: []string{`{"date":null,"quote":""}`}}
	long := "1936-01-13 "
	for len(long) < eventDateTailRunes*2 {
		long += "повествование без дат "
	}
	long += "\nИтог: 14.02.1936"
	if _, _, err := eventDate(t, m, long); err != nil {
		t.Fatal(err)
	}
	if tail := []rune(m.prompt); len(tail) > eventDateTailRunes || !strings.HasSuffix(m.prompt, "Итог: 14.02.1936") {
		t.Fatalf("prompt tail = %d runes, suffix missing: %q", len(tail), m.prompt)
	}
}
