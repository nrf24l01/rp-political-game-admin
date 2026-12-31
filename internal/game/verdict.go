// The unified host-facing verdict text: the same short decision the war
// detail on the web and the Telegram draft to the leading host show — the
// exact header, the outcome built from the pinned sides' real catalog names
// and a brief live explanation. No draft banners, review-fallback warnings,
// service IDs or technical terms ever reach this text.
package game

import (
	"context"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// reviewFallbackSummary is the legacy prefix old stored drafts carry; the
// formatter strips it at render time, new drafts never receive it.
const reviewFallbackSummary = "Черновик. Дополнительная проверка ИИ не пройдена — проверьте итог вручную.\n"

// outcomeLine maps the battle outcome to the decision sentence: the winner
// is named by the real country name from the catalog of the pinned sides.
func outcomeLine(outcome, nameA, nameB string) string {
	switch outcome {
	case "A":
		return victory(nameA)
	case "B":
		return victory(nameB)
	case "draw":
		return "Ничья."
	case "partial":
		return "Частичный успех."
	case "insufficient":
		return "Недостаточно данных."
	}
	return ""
}

func victory(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Победа."
	}
	if strings.ToUpper(name) == name {
		return "Победа " + name + "."
	}
	// Arbitrary country names from the catalog are in the nominative case.
	return "Победитель: " + name + "."
}

// verdictHeader is the exact agreed first line of the decision text.
const verdictHeader = "Решение нейронки:"

// toWarDetailWithDecision maps the repo row to the panel DTO and renders
// the unified decision text from the stored calculation, old or new: the
// outcome and the summary of the latest accepted draft, with the pinned
// sides named by their real catalog names. The raw draft stays untouched.
// The draft is confidential: only the snapshot's initiator sees the
// decision, the parsed calc and the raw answer — another host gets the
// public status only.
func toWarDetailWithDecision(ctx context.Context, g *Game, tx pgx.Tx, d *postgres.WarDetail) web.WarDetail {
	w := toWarDetail(d)
	if d.Initiator != 0 && d.Initiator != g.webHost(ctx) {
		w.Decision, w.Calc, w.RawCalc, w.DecisionHidden = "", nil, "", true
		return w
	}
	if w.Calc == nil {
		return w
	}
	entities := g.Scenario.Entities
	if dyn, err := g.dynamicEntitiesTx(ctx, tx); err == nil && dyn != nil {
		entities, _ = domain.MergeEntities(g.Scenario.Entities, dyn)
	}
	w.Decision = VerdictText(calcField(w.Calc, "outcome"), entityTitle(entities, d.PartyA),
		entityTitle(entities, d.PartyB), calcField(w.Calc, "summary"))
	return w
}

// calcField reads a string field of the parsed calculation draft.
func calcField(calc map[string]any, key string) string {
	s, _ := calc[key].(string)
	return s
}

// entityTitle returns the real country name from the catalog: the scenario
// seeds merged with the host-created countries. A code without a catalog
// entry stays as the code; an empty one degrades to the side label.
func entityTitle(entities map[string][]string, code string) string {
	if names := entities[code]; len(names) > 0 && names[0] != "" {
		return names[0]
	}
	if code != "" {
		return code
	}
	return ""
}

// VerdictText renders the unified decision text. The summary is cleaned of
// legacy service additions before it is shown; nothing else is added.
func VerdictText(outcome, nameA, nameB, summary string) string {
	var b strings.Builder
	b.WriteString(verdictHeader)
	b.WriteString("\n\n")
	if line := outcomeLine(outcome, nameA, nameB); line != "" {
		b.WriteString(line)
		b.WriteString("\n\n")
	}
	text := cleanSummary(summary)
	for _, side := range []struct{ label, name string }{{"A", nameA}, {"B", nameB}} {
		if side.name != "" {
			text = strings.NewReplacer("Сторона "+side.label, side.name, "сторона "+side.label, side.name).Replace(text)
		}
	}
	b.WriteString(text)
	return strings.TrimSpace(b.String())
}

// Service-ID forms used by the system: evidence refs like E40.1 and tool
// refs like T8, bare or bracketed.
var serviceID = regexp.MustCompile(`\[?\b(?:E-?\d+\.\d+|T\d+)\b\]?`)
var citedGroup = regexp.MustCompile(`\s*\([^()]*\bE-?\d+\.\d+[^()]*\)`)

// Parentheticals and word tokens with technical vocabulary never belong in
// host-facing text.
var techParen = regexp.MustCompile(`\s*\([^)]*(?:outcome|partial|insufficient|draw|refs|schema|JSON|ID)[^)]*\)`)
var techWord = regexp.MustCompile(`\s*\b(?:outcome|partial|insufficient|draw|refs|schema|JSON)\b\s*`)
var refsLine = regexp.MustCompile(`(?i)^\s*(?:refs?|источники|ссылки|с ID)\s*[:：]`)
var missingMapData = regexp.MustCompile(`(?i)(?:Географической привязки нет|Данных о контроле нет|География боевых действий не определена)[^.!?]*[.!?]\s*`)

// duplicateOutcome marks a leading sentence that repeats the outcome line:
// the decision sentence above already says it.
var duplicateOutcome = regexp.MustCompile(`^(?:Победа|Ничья|Исход|Частичный успех|Недостаточно данных)`)

// cleanSummary reduces a stored summary to the live explanation: the legacy
// fallback prefix, service IDs, technical terms and a duplicated outcome
// sentence are removed programmatically — no new model call is involved.
func cleanSummary(summary string) string {
	s := strings.TrimSpace(summary)
	s = strings.TrimSpace(strings.TrimPrefix(s, strings.TrimSpace(reviewFallbackSummary)))
	// Whole service lines (bare ref lists and the like) are dropped first,
	// while the line structure still marks them.
	var kept []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || refsLine.MatchString(line) {
			continue
		}
		kept = append(kept, line)
	}
	s = strings.Join(kept, " ")
	s = citedGroup.ReplaceAllString(s, "")
	s = serviceID.ReplaceAllString(s, "")
	s = techParen.ReplaceAllString(s, "")
	s = techWord.ReplaceAllString(s, " ")
	s = strings.Join(strings.Fields(s), " ")
	s = strings.NewReplacer(" .", ".", " ,", ",", " ;", ";").Replace(s)
	// The outcome sentence right before the explanation duplicates the
	// decision line; the rest stays.
	if i := strings.Index(s, ". "); i > 0 && duplicateOutcome.MatchString(s[:i]) {
		s = strings.TrimSpace(s[i+2:])
	}
	if i := strings.LastIndex(s, ". Исход — "); i >= 0 {
		s = s[:i+1]
	}
	// Older summaries sometimes include a full sentence about missing map
	// metadata between the actions and their consequence.
	if short := strings.TrimSpace(missingMapData.ReplaceAllString(s, "")); short != "" {
		s = short
	}
	return s
}
