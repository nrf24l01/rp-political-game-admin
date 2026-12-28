//go:build integration

package game

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	client "github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"github.com/nrf24l01/rp-political-game-admin/internal/web"
)

// The players view survives a mix of tagged and untagged posts: NULL author
// and NULL sender_tag rows must scan as empty strings (a Playwright-found
// regression: HTTP 400 "col: max: cannot scan NULL into *string").
func TestPlayersViewWithAndWithoutTag(t *testing.T) {
	ctx := context.Background()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 900})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))
	g.SetMessenger(&fakeMessenger{})
	// The events posts must be recorded: the fixture resolver recognizes
	// the fixed signature date without a model call.
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		return "1936-06-01", nil
	}

	// Register the group with the Events topic like a real install.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.runAction(ctx, tx, client.Update{ID: 1, Message: client.Message{ID: 10, Chat: 900, User: 900, Private: true}}, "menu:main")
		return err
	}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 2, Message: client.Message{
		ID: 11, Chat: -100, Thread: 10, User: 900, Text: "/bind_events", Sent: timeNow(),
	}}))
	// One post with a tag and one without.
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 3, Message: client.Message{
		ID: 12, Chat: -100, Thread: 10, User: 700, Text: "Событие с тегом.", Tag: "@СССР", Sent: timeNow(),
	}}))
	testkit.Must(t, g.Handle(ctx, client.Update{ID: 4, Message: client.Message{
		ID: 13, Chat: -100, Thread: 10, User: 800, Text: "Событие без тега.", Sent: timeNow(),
	}}))

	out, err := g.Players(ctx)
	testkit.Must(t, err)
	// Players returns an anonymous struct; pull Authors through reflection
	// instead of duplicating the type.
	v := reflect.ValueOf(out).Elem().FieldByName("Authors")
	authors := make([]web.Player, v.Len())
	for i := range authors {
		authors[i] = v.Index(i).Interface().(web.Player)
	}
	if len(authors) != 2 {
		t.Fatalf("authors wrong: %+v", authors)
	}
	for _, a := range authors {
		if a.Tag == "" && a.Name == "" && a.Country == "" {
			continue // fully unbound author is a valid row
		}
		_ = a
	}
	byAuthor := map[int64]web.Player{}
	for _, a := range authors {
		byAuthor[a.Author] = a
	}
	if a := byAuthor[700]; a.Tag != "@СССР" || a.Country != "SU" {
		t.Fatalf("tagged author wrong: %+v", a)
	}
	if a := byAuthor[800]; a.Tag != "" || a.Country != "" {
		t.Fatalf("untagged author wrong: %+v", a)
	}
}

func timeNow() time.Time { return time.Now() }
