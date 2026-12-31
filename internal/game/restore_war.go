package game

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RestoreWarEvent queues one legacy public message for extraction. Only a
// single unedited, unsplit player post can be recovered without guessing.
func (g *Game) RestoreWarEvent(ctx context.Context, thread, msg int64) error {
	return g.transaction(ctx, func(tx pgx.Tx) error {
		src, country, err := g.repo.LegacyWarPost(ctx, tx, thread, msg)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("нет одиночного сообщения для восстановления в открытой войне или обработка ещё идёт")
		}
		if err != nil {
			return err
		}
		p := Post{ID: msg, Origin: "player", Silent: true, Country: country, User: src.User,
			Body: src.Body, Sent: src.Sent, Edited: src.Edited, SenderTag: src.Tag, Update: src.Update}
		// Read the historical tag without reassigning the player's current country.
		tag := strings.TrimPrefix(strings.TrimSpace(p.SenderTag), "@")
		if tag == "" {
			return errors.New("для восстановления нужен исходный тег страны")
		}
		code, err := g.repo.TitleByTag(ctx, tx, tag)
		if err != nil {
			return err
		}
		if code == "" {
			code, _ = dictionaryCountry(tag)
		}
		if code == "" || code != p.Country {
			return errors.New("страна по исходному тегу не подтверждает сторону сообщения; проверьте привязку")
		}
		if g.IsAdmin(p.User) {
			p.Origin = "admin"
		}
		if err := g.appendPost(ctx, tx, p); err != nil {
			return err
		}
		return g.repo.LinkWarPost(ctx, tx, thread, msg)
	})
}
