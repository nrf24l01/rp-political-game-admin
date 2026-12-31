package game

import (
	"strings"
	"testing"
)

// TestVerdictTextOutcome proves the unified host-facing decision text: the
// exact header, the outcome line built from the pinned sides' real catalog
// names, and the short explanation — nothing else.
func TestVerdictTextOutcome(t *testing.T) {
	cases := []struct {
		outcome, nameA, nameB, summary, want string
	}{
		{"A", "СССР", "Германия", "Короткое объяснение из 2–3 предложений.",
			"Решение нейронки:\n\nПобеда СССР.\n\nКороткое объяснение из 2–3 предложений."},
		{"B", "Япония", "Китай", "Оборона удержалась.",
			"Решение нейронки:\n\nПобедитель: Китай.\n\nОборона удержалась."},
		{"draw", "Япония", "Китай", "Обе стороны удержали позиции.",
			"Решение нейронки:\n\nНичья.\n\nОбе стороны удержали позиции."},
		{"partial", "Япония", "Китай", "Цель достигнута лишь отчасти.",
			"Решение нейронки:\n\nЧастичный успех.\n\nЦель достигнута лишь отчасти."},
		{"insufficient", "Япония", "Китай", "Стороны и цели различить не удалось.",
			"Решение нейронки:\n\nНедостаточно данных.\n\nСтороны и цели различить не удалось."},
		{"", "Япония", "Китай", "Объяснение без распознанного исхода.",
			"Решение нейронки:\n\nОбъяснение без распознанного исхода."},
	}
	for _, c := range cases {
		if got := VerdictText(c.outcome, c.nameA, c.nameB, c.summary); got != c.want {
			t.Fatalf("outcome %q: got %q, want %q", c.outcome, got, c.want)
		}
	}
}

// TestVerdictTextCleansLegacySummary proves the legacy summaries are cleaned
// programmatically, without a new model call: the review-fallback prefix,
// service source IDs and technical terms are gone, a duplicated outcome
// sentence is dropped, and the live explanation stays.
func TestVerdictTextCleansLegacySummary(t *testing.T) {
	legacy := "Черновик. Дополнительная проверка ИИ не пройдена — проверьте итог вручную.\n" +
		"Победа Японии. [E40.1] Авиация Японии провела вылет, зенитный огонь был плотным (outcome: partial).\n" +
		" refs: E40.1, E41.2"
	want := "Решение нейронки:\n\nПобедитель: Япония.\n\nАвиация Японии провела вылет, зенитный огонь был плотным."
	if got := VerdictText("A", "Япония", "Китай", legacy); got != want {
		t.Fatalf("legacy cleanup wrong:\n got %q\nwant %q", got, want)
	}
	if strings.Contains(VerdictText("A", "Япония", "Китай", legacy), "Черновик") {
		t.Fatal("fallback prefix survived")
	}
}
