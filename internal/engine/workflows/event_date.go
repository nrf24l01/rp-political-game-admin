// Event-date extraction serves the «События» topic: the game sends the
// finishing part of one post, a single tool-free model call normalizes its
// signature date to YYYY-MM-DD and returns the verbatim fragment holding it.
// A date inside the narrative never counts; absence and an unusable date both
// yield an empty result, while a model or provider failure is an error so the
// game can retry instead of recording "no time".
package workflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/schema"
	"github.com/nats-io/nats.go"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
)

// eventDateStage names the metrics stage of the single extraction call.
const eventDateStage = "event_date"

// eventDateTailRunes bounds the prompt: only the finishing part of the post
// is sent, so a date buried deep in the narrative cannot be mistaken for the
// signature.
const eventDateTailRunes = 1200

const eventDateSystem = "Ты извлекаешь дату события из завершающей части публикации политической ролевой игры. " +
	"Годится только дата в самом конце публикации (подпись или датировка поста); дата внутри повествования не считается. " +
	"Поддерживаются словесные и числовые даты, например «13 января 1936», «13.01.1936», «1936-01-13»; время суток не требуется. " +
	"Ответ — только JSON без пояснений. Если дата есть в конце, верни {\"date\":\"YYYY-MM-DD\",\"quote\":\"дословный фрагмент конца публикации, содержащий дату\"}. " +
	"Если даты в конце нет, верни {\"date\":null,\"quote\":\"\"}. Не выдумывай дату и не пересказывай фрагмент своими словами."

// SubscribeEventDate registers the event-date request subject on the
// connection. Like the other sandbox handlers it answers only in replies.
func (s *Service) SubscribeEventDate() (*nats.Subscription, error) {
	sub, err := s.Bus.NC.Subscribe(bus.EventDateSubject, func(m *nats.Msg) {
		s.serveEventDate(m)
	})
	if err != nil {
		return nil, err
	}
	return sub, nil
}

func (s *Service) serveEventDate(m *nats.Msg) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out := new(bus.EventDateReply)
	var req bus.EventDateRequest
	if json.Unmarshal(m.Data, &req) != nil {
		out.Error = "invalid_request"
		replyJSON(m, out)
		return
	}
	day, quote, err := s.EventDate(ctx, req.Text)
	if err != nil {
		// Only a safe, fixed code crosses NATS: the underlying provider
		// error text may carry endpoint or payload details.
		switch {
		case errors.Is(err, errEventDateProvider):
			out.Error = "provider_unavailable"
		case errors.Is(err, errEventDateInvalid):
			out.Error = "invalid_model_response"
		default:
			out.Error = "internal_error"
		}
	} else {
		out.OK, out.Day, out.Quote = true, day, quote
	}
	replyJSON(m, out)
}

// Retryable dispositions of the event-date call. They stay sentinel errors so
// the reply carries only the fixed code, never the provider message.
var (
	errEventDateProvider = errors.New("provider_unavailable")
	errEventDateInvalid  = errors.New("invalid_model_response")
)

// EventDate runs the tool-free extraction against one post tail. An empty
// result with no error means "the post has no usable signature date".
func (s *Service) EventDate(ctx context.Context, text string) (string, string, error) {
	if s.Model == nil {
		return "", "", errEventDateProvider
	}
	tail := eventDateTail(text)
	msgs := []*schema.Message{
		schema.SystemMessage(eventDateSystem),
		schema.UserMessage(tail),
	}
	out, err := s.Model.Generate(metrics.WithStage(ctx, eventDateStage), msgs, nil)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", errEventDateProvider, err)
	}
	var fields map[string]json.RawMessage
	text2 := contentText(out)
	if json.Unmarshal([]byte(text2), &fields) != nil {
		if err := json.Unmarshal([]byte(extractJSON(text2)), &fields); err != nil {
			return "", "", fmt.Errorf("%w", errEventDateInvalid)
		}
	}
	rawDate, ok := fields["date"]
	// {} or a JSON null instead of the object leave no date key: that is a
	// malformed reply and must be retried, not read as "no date". Only an
	// explicit "date": null means the model found no signature date.
	if fields == nil || !ok {
		return "", "", fmt.Errorf("%w", errEventDateInvalid)
	}
	if strings.TrimSpace(string(rawDate)) == "null" {
		return "", "", nil
	}
	var dateStr string
	if json.Unmarshal(rawDate, &dateStr) != nil {
		return "", "", fmt.Errorf("%w", errEventDateInvalid)
	}
	day, ok := parseEventDate(dateStr)
	if !ok {
		// The model named a calendar-impossible day: no usable date.
		return "", "", nil
	}
	rawQuote, ok := fields["quote"]
	quote := ""
	if ok && strings.TrimSpace(string(rawQuote)) != "null" {
		_ = json.Unmarshal(rawQuote, &quote)
	}
	quote = strings.TrimSpace(quote)
	body := strings.TrimSpace(tail)
	if quote == "" || !verifyEventDateSignature(body, quote, day) {
		// The fragment must be verbatim and end the publication; a quote
		// from the middle of the narrative is a date inside the story, not
		// a signature.
		return "", "", nil
	}
	return day, quote, nil
}

// eventDatePunct is what may legally trail the quote or the body around the
// date signature: whitespace and punctuation only, never arbitrary text.
const eventDatePunct = " \t\n\r.,!?;:»«()\"'„“”…—–-"

// eventDateWords maps a month number to its verbal forms for the quote
// pattern.
var eventDateWords = func() map[int]string {
	m := map[int][]string{}
	for w, n := range eventDateMonths {
		m[n] = append(m[n], strings.TrimSuffix(w, "ь"))
	}
	out := make(map[int]string, len(m))
	for n, ws := range m {
		seen := map[string]bool{}
		alts := ""
		for _, w := range ws {
			if seen[w] {
				continue
			}
			seen[w] = true
			if alts != "" {
				alts += "|"
			}
			alts += w
		}
		out[n] = "(?i:" + alts + ")"
	}
	return out
}()

// eventDatePattern builds the surface forms of one concrete calendar date:
// numeric (1 or 01, separators . , / - spaces), ISO (YYYY-MM-DD), verbal
// (month word, case insensitive), optional «Дата:» label, quotes and
// parentheses around, and «г.»/«года» after.
func eventDatePattern(year, month, day int) *regexp.Regexp {
	sep := `[\s.,/\-–—]{1,2}`
	d0 := fmt.Sprintf(`0?%d`, day)
	m0 := fmt.Sprintf(`0?%d`, month)
	y := fmt.Sprint(year)
	num := d0 + sep + m0 + sep + y
	iso := y + sep + m0 + sep + d0
	verbal := d0 + `\s+` + eventDateWords[month] + `\s+` + y
	return regexp.MustCompile(`(?i)(?:дата\s*[:\-–—]?\s*)?[(«"„“]?\s*(?:` + num + `|` + iso + `|` + verbal + `)\s*(?:год[ау]|г\.?)?[(»)"“”]?`)
}

// eventDateMatches returns the pattern matches that neither start in the
// middle of a number (a day like 3 must not be read out of «13», a year not
// out of «11936») nor end in the middle of one (the year must not swallow a
// following digit). The neighbor digit only voids a match whose own edge
// character is a digit: a match that begins with whitespace or decoration
// (the pattern's leading \s*, quotes) may legally follow a digit like the
// 7 of R7, and symmetrically for the trailing side.
func eventDateMatches(re *regexp.Regexp, s string) [][]int {
	isDigit := func(b byte) bool { return b >= '0' && b <= '9' }
	var out [][]int
	for _, loc := range re.FindAllStringIndex(s, -1) {
		if isDigit(s[loc[0]]) && loc[0] > 0 && isDigit(s[loc[0]-1]) {
			continue
		}
		if loc[1] > 0 && isDigit(s[loc[1]-1]) && loc[1] < len(s) && isDigit(s[loc[1]]) {
			continue
		}
		out = append(out, loc)
	}
	return out
}

var reDateTrail = regexp.MustCompile(`(?i)^(?:год[ау]|г\.?)$`)

// trimDateTrail strips from the end: punctuation, then a trailing «г.» or
// «года», then punctuation again — repeatedly until stable. This is the
// decoration a date signature may carry, never narrative text.
func trimDateTrail(s string) string {
	for {
		t := strings.TrimRight(s, eventDatePunct)
		fields := strings.Fields(t)
		if len(fields) > 0 && reDateTrail.MatchString(fields[len(fields)-1]) {
			t = strings.TrimRight(strings.TrimSuffix(t, fields[len(fields)-1]), eventDatePunct)
		}
		if t == s {
			return t
		}
		s = t
	}
}

// verifyEventDateSignature checks that the quote holds exactly this date and
// ends the publication: the last date occurrence in the body must reach its
// end, only punctuation may trail it (possibly outside the quote), and the
// quote must contain the same literal date surface with no text after it.
func verifyEventDateSignature(body, quote, day string) bool {
	year, _ := strconv.Atoi(day[:4])
	month, _ := strconv.Atoi(day[5:7])
	d, _ := strconv.Atoi(day[8:10])
	re := eventDatePattern(year, month, d)
	locs := eventDateMatches(re, body)
	if len(locs) == 0 {
		return false
	}
	last := locs[len(locs)-1]
	if trimDateTrail(body[last[1]:]) != "" {
		// Arbitrary text after the date: it is inside the narrative.
		return false
	}
	if !strings.Contains(body, quote) {
		return false
	}
	quoteLocs := eventDateMatches(re, quote)
	if len(quoteLocs) == 0 {
		return false
	}
	qlast := quoteLocs[len(quoteLocs)-1]
	if trimDateTrail(quote[qlast[1]:]) != "" {
		return false
	}
	// The quote must close the publication; a final «г.» and punctuation
	// may sit outside the quote itself.
	return strings.HasSuffix(trimDateTrail(body), trimDateTrail(quote))
}

// eventDateTail keeps the last eventDateTailRunes runes of the text.
func eventDateTail(text string) string {
	r := []rune(strings.TrimSpace(text))
	if len(r) > eventDateTailRunes {
		r = r[len(r)-eventDateTailRunes:]
	}
	return string(r)
}

// parseEventDate accepts the normalized ISO form plus the published word and
// numeric shapes, and rejects calendar-impossible combinations.
func parseEventDate(s string) (string, bool) {
	s = strings.TrimSpace(s)
	// Only four-digit years: a two-digit year turns 01.01.36 into 2036.
	layouts := []string{"2006-01-02", "02.01.2006", "2.1.2006"}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02"), true
		}
	}
	// "13 января 1936" and similar verbal forms.
	fields := strings.Fields(s)
	if len(fields) >= 3 && len(fields[len(fields)-1]) == 4 {
		day := strings.TrimSuffix(fields[0], "-е")
		month, ok := eventDateMonths[fields[1]]
		if !ok || !utf8.ValidString(s) {
			return "", false
		}
		t, err := time.Parse("2006-01-02",
			fmt.Sprintf("%s-%02d-%02s", fields[len(fields)-1], month, pad2(day)))
		if err != nil {
			return "", false
		}
		return t.Format("2006-01-02"), true
	}
	return "", false
}

var eventDateMonths = map[string]int{
	"января": 1, "февраля": 2, "марта": 3, "апреля": 4, "мая": 5, "июня": 6,
	"июля": 7, "августа": 8, "сентября": 9, "октября": 10, "ноября": 11, "декабря": 12,
	"январь": 1, "февраль": 2, "март": 3, "апрель": 4, "июнь": 6, "июль": 7,
	"август": 8, "сентябрь": 9, "октябрь": 10, "ноябрь": 11, "декабрь": 12,
}

func pad2(s string) string {
	if len(s) == 1 {
		return "0" + s
	}
	return s
}
