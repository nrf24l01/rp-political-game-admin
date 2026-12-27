//go:build integration

package game

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

// The real extract stage must receive the historical sender tag and the
// author id of the post it parses. A stored historical tag is used as is; an
// author without history gets the current getChatMember hint, clearly a
// current value; an unknown tag stays empty.
func TestExtractStageCarriesHistoricalTagAndAuthor(t *testing.T) {
	ctx := t.Context()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 1})
	testkit.Must(t, err)
	testkit.Must(t, g.Init(ctx))

	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{
			ID: 601, User: 401, Body: "Германия объявляет мобилизацию",
			Origin: "player", Sent: time.Now(), SenderTag: "@reichstag_1936",
		}); err != nil {
			return err
		}
		if err := g.appendPost(ctx, tx, Post{
			ID: 602, User: 402, Body: "Франция отвечает",
			Origin: "player", Sent: time.Now(),
		}); err != nil {
			return err
		}
		// A current hint for the author without history, as getChatMember
		// would provide. Stored separately, source=getchatmember.
		return g.repo.SetTagHint(ctx, tx, 402, "@франция_сейчас")
	}))

	input := func(msg int64) string {
		var raw []byte
		testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
			// The extract prepare reads the previous projection state; seed
			// position 0 so the stage proceeds to building the source.
			if _, err := tx.Exec(ctx, `insert into projection(generation,position,state)
				values (1,0,$1) on conflict (generation) do update set state=excluded.state`,
				[]byte(`{"World":{},"Sources":{},"Blocked":false}`)); err != nil {
				return err
			}
			meta := Meta{Msg: msg, Rev: 1, Position: 1, Day: "1936-06-02"}
			job, err := g.enqueue(ctx, tx, bus.Extract, uuid.NewString(), 1,
				&pb.Versions{Snapshot: 100}, meta, time.Now().Add(time.Hour))
			if err != nil {
				return fmt.Errorf("enqueue: %w", err)
			}
			// The runtime fills Run.Meta from the stored job row; mirror that.
			r := &Run{Job: job, Meta: meta, Generation: 1, Attempt: uuid.NewString(), Status: "active"}
			raw, err = g.prepare(ctx, tx, r)
			if err != nil {
				return err
			}
			if raw == nil {
				return errors.New("prepare returned nil")
			}
			return err
		}))
		return string(raw)
	}

	// Historical tag travels with the source into the extract payload.
	var withTag struct {
		Source struct {
			Author    int64  `json:"author"`
			AuthorTag string `json:"author_tag"`
			Text      string `json:"text"`
		} `json:"source"`
	}
	if err := json.Unmarshal([]byte(input(601)), &withTag); err != nil {
		t.Fatal(err)
	}
	if withTag.Source.Author != 401 || withTag.Source.AuthorTag != "@reichstag_1936" {
		t.Fatalf("extract stage lost author or historical tag: %+v", withTag.Source)
	}
	if !strings.Contains(withTag.Source.Text, "мобилизацию") {
		t.Fatalf("source text lost: %+v", withTag.Source)
	}

	// No history: the payload carries the current hint only in the separate
	// current_tag_hint field; author_tag stays empty, so the current value
	// can never be mistaken for history. The raw record stays empty.
	var withHint struct {
		Source struct {
			Author         int64  `json:"author"`
			AuthorTag      string `json:"author_tag"`
			CurrentTagHint string `json:"current_tag_hint"`
		} `json:"source"`
	}
	if err := json.Unmarshal([]byte(input(602)), &withHint); err != nil {
		t.Fatal(err)
	}
	if withHint.Source.Author != 402 || withHint.Source.AuthorTag != "" || withHint.Source.CurrentTagHint != "@франция_сейчас" {
		t.Fatalf("hint must be separate from history: %+v", withHint.Source)
	}
	var stored string
	testkit.Must(t, db.QueryRow(ctx, `select sender_tag from pub_revision where msg_id=602`).Scan(&stored))
	if stored != "" {
		t.Fatalf("current hint must never be stored as historical sender_tag: %q", stored)
	}
}
