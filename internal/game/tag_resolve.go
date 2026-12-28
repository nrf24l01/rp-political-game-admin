// Country-name recognition for observed Telegram tags. A tag that exactly
// matches a known country name (the historical dictionary below or the
// stored catalog) is a country; a position or a free-form title is not, and
// never auto-creates anything.
package game

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/battles"
)

// countryDictionary maps historical and modern country names (ru and en) to
// stable codes. Only exact matches auto-create a country: a ministerial or
// other position title never lands here.
// dictionaryCountry returns the code for an exact country-name match. The
// dictionary itself lives with the battle side resolver: the /bind_war
// topic-title detection shares one truth with the tag recognition.
func dictionaryCountry(tag string) (string, bool) {
	return battles.DictionaryCountry(tag)
}

// positionLike rejects tags that name an office or a rank rather than a
// country. The model may propose a binding for them, but they never
// auto-create a country entry.
func positionLike(tag string) bool {
	t := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(tag), "@"))
	if t == "" {
		return true
	}
	for _, marker := range []string{"министр", "президент", "генерал", "канцлер", "премьер",
		"маршал", "адмирал", "полковник", "капитан", "посол", "должность", "секретарь",
		"модератор", "админ", "администратор", "ведущий", "game master", "game master"} {
		if strings.Contains(t, marker) {
			return true
		}
	}
	// Emoji or symbol-only tags are never country names.
	for _, r := range t {
		if r > 0x2000 {
			return true
		}
	}
	return false
}

// normalizeTagCode keeps dictionary codes stable: uppercase, short.
func normalizeTagCode(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if len(code) > 8 {
		code = code[:8]
	}
	return code
}

// resolveAuthorTag recognizes the author's tag on a fresh post and keeps the
// author→country binding current:
//
//  1. The tag is recorded with its source; the author name rides along when
//     the transport provides one.
//  2. A manual binding or an existing country owner always wins — neither is
//     ever overwritten by automation.
//  3. An exact catalog match (title or alias) or a dictionary country name
//     creates the country entry when missing and binds the author as its
//     player. An automatic binding follows the tag: when the tag changes on
//     a later post, the previous automatic binding is deactivated and the
//     new country takes over. Old events keep their stored tag and link.
//  4. A position-like tag never creates a country; an unknown tag stays
//     unbound and may be resolved later via the model suggestions in the UI.
//
// The returned code is the author's country for the post link.
func (g *Game) resolveAuthorTag(ctx context.Context, tx pgx.Tx, author int64, tag, authorName string) (string, error) {
	if strings.TrimSpace(tag) == "" || author <= 0 {
		return "", nil
	}
	// The display name is stored with the observation; it never becomes a tag.
	if err := g.repo.RecordTagNamed(ctx, tx, tag, author, authorName, "message"); err != nil {
		return "", err
	}
	// Manual binding wins outright.
	manual, err := g.repo.ManualBinding(ctx, tx, author, tag)
	if err != nil {
		return "", err
	}
	if manual != "" {
		return manual, nil
	}
	// Existing owner binding (auto or manual): keep, but re-resolve when the
	// tag itself names another country.
	if code, err := g.repo.TitleByTag(ctx, tx, tag); err == nil && code != "" {
		if _, err := g.repo.AutoTagCountry(ctx, tx, author, tag, code); err != nil {
			return "", err
		}
		return g.authorCountry(ctx, tx, author)
	}
	// A position title («Модератор», «админ», emoji) never creates a country.
	if positionLike(tag) {
		return g.authorCountry(ctx, tx, author)
	}
	// Only a trusted country name auto-creates an entry: a dictionary name
	// (Германский рейх→DE, СССР→SU) or an exact title/alias already present
	// in the catalog. Anything else — «Модератор», «админ», emoji, free-form
	// chatter — is recorded as an observation and left for the host: the
	// model proposal endpoint (POST /api/players/resolve-tag) suggests a
	// country for it, but binding needs a manual confirmation. An arbitrary
	// string must never become a country on its own.
	name := strings.TrimPrefix(strings.TrimSpace(tag), "@")
	if _, dict := dictionaryCountry(name); !dict {
		known, err := g.repo.TitleByTag(ctx, tx, name)
		if err != nil {
			return "", err
		}
		if known == "" {
			// Untrusted name: no auto-creation, no binding.
			return g.authorCountry(ctx, tx, author)
		}
	}
	// The single name resolver: dictionary codes, aliases and derived codes
	// all land here, so the tag path and the web catalog share one truth.
	code, err := g.resolveCountryName(ctx, tx, name)
	if err != nil {
		return "", err
	}
	if err := g.repo.EnsureCountryRow(ctx, tx, code, name); err != nil {
		return "", err
	}
	// A new country belongs to nobody; the author becomes its player unless
	// the code was already claimed. AutoTagCountry handles both.
	if _, err := g.repo.AutoTagCountry(ctx, tx, author, tag, code); err != nil {
		return "", err
	}
	// The author may already be bound (auto binding from an earlier tag or a
	// manual fix): the post links to that country.
	return g.authorCountry(ctx, tx, author)
}

// authorCountry returns the country currently bound to the author.
func (g *Game) authorCountry(ctx context.Context, tx pgx.Tx, author int64) (string, error) {
	return g.repo.AuthorCountry(ctx, tx, author)
}

// npcListLines splits a multi-line NPC list into clean country names, one per
// line, ignoring empties and comments.
func npcListLines(text string) []string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "-"))
		name = strings.Trim(name, "•*")
		if name == "" || strings.HasPrefix(name, "#") || strings.HasPrefix(name, "//") {
			continue
		}
		out = append(out, name)
	}
	return out
}

// resolveCountryName is the single name→code resolver used by the web
// catalog, the NPC list and the tag recognition: a dictionary country keeps
// its historical code (СССР→SU), any other name derives a code by
// transliteration. The title is stored with the code either way, and an
// alias of an existing entry resolves to that entry's code instead of
// creating a duplicate.
func (g *Game) resolveCountryName(ctx context.Context, tx pgx.Tx, title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return "", errUser("название пустое")
	}
	// Dictionary name: stable historical code.
	if code, ok := dictionaryCountry(title); ok {
		code = normalizeTagCode(code)
		if err := g.repo.UpsertTitleCode(ctx, tx, code, title, true); err != nil {
			return "", err
		}
		return code, nil
	}
	// Existing entry whose title or alias matches (e.g. the host types the
	// same country under another spelling): reuse, never duplicate, and keep
	// the new spelling as an alias.
	code, err := g.repo.TitleByTag(ctx, tx, title)
	if err != nil {
		return "", err
	}
	if code != "" {
		if err := g.repo.RenameTitle(ctx, tx, code, title); err != nil {
			return "", err
		}
		if err := g.repo.AddAlias(ctx, tx, code, title); err != nil {
			return "", err
		}
		return code, nil
	}
	return g.repo.UpsertTitle(ctx, tx, title, true)
}
