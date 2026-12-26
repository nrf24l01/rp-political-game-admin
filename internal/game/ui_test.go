//go:build integration

package game

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/telegram"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

func TestAdminSecretWizardAndBattleButtons(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	admin := telegram.Update{ID: 1, Message: telegram.Message{ID: 10, Chat: 900, User: 900, Private: true}}

	// Main menu and wizard navigation.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		main := g.mainMenu(ctx, tx, 900, 900, 0)
		if len(main.Buttons) < 2 {
			t.Fatal("main menu has no buttons")
		}
		outs, err := g.runAction(ctx, tx, admin, "flow:secret")
		if err != nil {
			return err
		}
		if len(outs) != 1 || len(outs[0].Buttons) == 0 {
			t.Fatal("secret wizard missing buttons")
		}
		for _, cmd := range []string{"secret:country:DE", "secret:country:GB", "secret:next", "secret:until:none"} {
			if _, err := g.runAction(ctx, tx, admin, cmd); err != nil {
				return err
			}
		}
		var textOuts []telegram.Out
		if err := g.handlePrivateText(ctx, tx, telegram.Message{Chat: 900, User: 900, Private: true, Text: "ТЕСТ_СЕКРЕТ"}, &textOuts); err != nil {
			return err
		}
		if len(textOuts) == 0 {
			t.Fatal("secret confirmation missing")
		}
		return nil
	}))
	var body, parties string
	var audience []int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select body,array_to_string(parties,','),audience from restricted_note where body='ТЕСТ_СЕКРЕТ'`).Scan(&body, &parties, &audience))
	if parties != "DE,GB" && parties != "GB,DE" {
		t.Fatalf("parties=%q", parties)
	}
	seen := map[int64]bool{}
	for _, id := range audience {
		seen[id] = true
	}
	if !seen[900] || !seen[101] || !seen[102] {
		t.Fatalf("audience=%v", audience)
	}
	var access int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select access_revision from game`).Scan(&access))
	if access != 1 {
		t.Fatalf("access_revision=%d", access)
	}

	// Battle control from DM button: resolve freezes and queues one job.
	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version) values(1,20,1,1,'GB','DE','open',0)`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
		values(1,20,1,5,1,-100,'A','200 человек',now(),5,900)`)
	testkit.Must(t, err)
	var groupNotice string
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.runAction(ctx, tx, admin, "battle:1:resolve")
		if err != nil {
			return err
		}
		for _, o := range outs {
			if o.Edit == 0 && o.Chat == g.Config.Chat && o.Thread == 20 {
				groupNotice = o.Text
			}
		}
		return nil
	}))
	var statuses int
	testkit.Must(t, g.DB.QueryRow(ctx, `select count(*) from job where kind='battle'`).Scan(&statuses))
	if statuses != 1 || groupNotice == "" {
		t.Fatalf("battle job=%d notice=%q", statuses, groupNotice)
	}
	// A second press while the calculation is in flight must not duplicate it.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		outs, err := g.runAction(ctx, tx, admin, "battle:1:resolve")
		if err != nil {
			return err
		}
		if len(outs) == 0 || !strings.Contains(outs[0].Text, "выполняется") {
			t.Fatalf("duplicate calculation not rejected: %+v", outs)
		}
		return nil
	}))

	// A participant can simply write a question in DM without /ask.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		var outs []telegram.Out
		if err := g.handlePrivateText(ctx, tx, telegram.Message{Chat: 777, User: 101, Private: true, Text: "Есть ли охрана на R7?"}, &outs); err != nil {
			return err
		}
		if len(outs) != 1 || len(outs[0].Text) == 0 {
			t.Fatal("player question not acknowledged")
		}
		return nil
	}))
	var qBody string
	testkit.Must(t, g.DB.QueryRow(ctx, `select body from question_input limit 1`).Scan(&qBody))
	if qBody != "Есть ли охрана на R7?" {
		t.Fatalf("question=%q", qBody)
	}
}
