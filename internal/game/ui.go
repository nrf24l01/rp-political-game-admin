package game

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/telegram"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	menus "github.com/nrf24l01/rp-political-game-admin/templates/telegram"
)

type uiState struct {
	Flow    string
	Step    string
	Data    map[string]string
	Expires time.Time
}

type uiButton struct {
	text, command string
}

func (g *Game) saveUI(ctx context.Context, tx pgx.Tx, user int64, st uiState) error {
	data, _ := json.Marshal(st.Data)
	_, err := tx.Exec(ctx, `insert into ui_state(user_id,flow,step,data,expires_at,updated_at)
		values($1,$2,$3,$4,now()+interval '1 hour',now())
		on conflict(user_id) do update set flow=excluded.flow,step=excluded.step,data=excluded.data,expires_at=excluded.expires_at,updated_at=now()`,
		user, st.Flow, st.Step, data)
	return err
}

func (g *Game) loadUI(ctx context.Context, tx pgx.Tx, user int64) (uiState, bool, error) {
	var st uiState
	var data []byte
	err := tx.QueryRow(ctx, `select flow,step,data,expires_at from ui_state where user_id=$1`, user).Scan(&st.Flow, &st.Step, &data, &st.Expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, false, nil
	}
	if err != nil {
		return st, false, err
	}
	if time.Now().After(st.Expires) {
		_, _ = tx.Exec(ctx, `delete from ui_state where user_id=$1`, user)
		return st, false, nil
	}
	st.Data = map[string]string{}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &st.Data)
	}
	return st, true, nil
}

func (g *Game) clearUI(ctx context.Context, tx pgx.Tx, user int64) {
	_, _ = tx.Exec(ctx, `delete from ui_state where user_id=$1`, user)
}

func (g *Game) configVersion(ctx context.Context, tx pgx.Tx) int64 {
	var v int64
	_ = tx.QueryRow(ctx, `select config_revision from game where id=1`).Scan(&v)
	return v
}

func (g *Game) actionToken(ctx context.Context, tx pgx.Tx, user, chat, version int64, command string) string {
	token := uuid.NewString()
	if _, err := tx.Exec(ctx, `insert into action(token,user_id,chat_id,version,expires_at,command)
		values($1,$2,$3,$4,now()+interval '1 hour',$5)`, token, user, chat, version, command); err != nil {
		return ""
	}
	return token
}

func (g *Game) buttonsOut(ctx context.Context, tx pgx.Tx, user, chat, edit int64, text string, rows [][]uiButton) telegram.Out {
	version := g.configVersion(ctx, tx)
	var out [][]telegram.Button
	for _, row := range rows {
		var r []telegram.Button
		for _, b := range row {
			token := g.actionToken(ctx, tx, user, chat, version, b.command)
			if token == "" {
				continue
			}
			r = append(r, telegram.Button{Text: b.text, Data: token})
		}
		if len(r) > 0 {
			out = append(out, r)
		}
	}
	return telegram.Out{Chat: chat, Edit: edit, Text: text, Buttons: out}
}

func btn(key, command string) uiButton { return uiButton{text: menus.Text(key), command: command} }

func (g *Game) mainMenu(ctx context.Context, tx pgx.Tx, user, chat, edit int64) telegram.Out {
	if user != g.Config.Admin {
		return g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_player"), [][]uiButton{
			{btn("btn_ask", "flow:ask")},
			{btn("btn_help", "player:help"), btn("btn_events", "player:events")},
		})
	}
	return g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_main"), [][]uiButton{
		{btn("btn_state_short", "menu:state"), btn("btn_battles_short", "menu:battles"), btn("btn_secrets_short", "menu:secrets")},
		{btn("btn_schedule_short", "menu:schedule"), btn("btn_players", "menu:players"), btn("btn_import", "menu:import")},
		{btn("btn_set_date", "flow:date"), btn("btn_ask", "flow:ask"), btn("btn_help", "menu:help")},
	})
}

func (g *Game) menuSection(ctx context.Context, tx pgx.Tx, user, chat, edit int64, section string) ([]telegram.Out, error) {
	back := [][]uiButton{{btn("btn_back", "menu:main"), btn("btn_cancel", "menu:main")}}
	switch section {
	case "battles":
		rows, err := tx.Query(ctx, `select b.battle_no,b.round_no,b.status,
			(select count(*) from battle_input bi where bi.game_id=b.game_id and bi.thread_id=b.thread_id and bi.round_no=b.round_no)
			from battle b where b.game_id=1 order by b.battle_no desc, b.round_no desc limit 10`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var textList []menus.Data
		var btnRows [][]uiButton
		for rows.Next() {
			var no, round, inputs int
			var status string
			if err := rows.Scan(&no, &round, &status, &inputs); err != nil {
				return nil, err
			}
			textList = append(textList, menus.Data{"No": no, "Round": round, "Status": status, "Inputs": inputs})
			btnRows = append(btnRows, []uiButton{{text: fmt.Sprintf("B%d · раунд %d · %s", no, round, status), command: fmt.Sprintf("battle:%d", no)}})
		}
		text := menus.Text("menu_battles", menus.Data{"Battles": textList})
		btnRows = append(btnRows, back...)
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "battle":
		return nil, errors.New("battle_requires_id")
	case "secrets":
		var count int
		_ = tx.QueryRow(ctx, `select count(*) from restricted_note where game_id=1 and not disabled`).Scan(&count)
		rows, _ := tx.Query(ctx, `select left(id::text,8),coalesce(array_to_string(parties,', '),''),coalesce(end_day::text,''),arbiter
			from restricted_note where game_id=1 and not disabled order by start_day desc,id limit 8`)
		var list []menus.Data
		if rows != nil {
			for rows.Next() {
				var id, parties, end string
				var arbiter bool
				if rows.Scan(&id, &parties, &end, &arbiter) == nil {
					list = append(list, menus.Data{"ID": id, "Parties": parties, "Until": end, "Arbiter": arbiter})
				}
			}
			rows.Close()
		}
		text := menus.Text("menu_secrets", menus.Data{"Count": count}) + "\n" + menus.Text("menu_secrets_list", menus.Data{"Notes": list})
		btnRows := [][]uiButton{{btn("btn_add_secret", "flow:secret")}, back[0]}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "schedule":
		var enabled bool
		_ = tx.QueryRow(ctx, `select enabled_at is not null from game where id=1`).Scan(&enabled)
		text := menus.Text("menu_schedule", menus.Data{"Cycles": strings.Join(g.Config.Cycles, ", "), "TZ": g.Config.TZ, "Enabled": enabled})
		btnRows := [][]uiButton{{btn("btn_schedule_on", "schedule:on"), btn("btn_schedule_off", "schedule:off")}, {btn("btn_countries", "menu:players")}, back[0]}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "players":
		rows, err := tx.Query(ctx, `select code,title,coalesce(player_id,0),active,npc_order is not null,npc_enabled from country where game_id=1 order by npc_order nulls last, code`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var list []menus.Data
		var btnRows [][]uiButton
		var row []uiButton
		for rows.Next() {
			var code, title string
			var player int64
			var active, npc, npcEnabled bool
			if err := rows.Scan(&code, &title, &player, &active, &npc, &npcEnabled); err != nil {
				return nil, err
			}
			list = append(list, menus.Data{"Code": code, "Title": title, "Player": player, "Active": active, "NPC": npc, "Enabled": npcEnabled})
			row = append(row, uiButton{text: code, command: "country:" + code})
			if len(row) == 4 {
				btnRows = append(btnRows, row)
				row = nil
			}
		}
		if len(row) > 0 {
			btnRows = append(btnRows, row)
		}
		btnRows = append(btnRows, back...)
		text := menus.Text("menu_players", menus.Data{"Countries": list})
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "import":
		btnRows := [][]uiButton{{btn("btn_import_check", "import:preview"), btn("btn_import_commit", "import:commit")}, back[0]}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_import"), btnRows)}, nil
	case "help":
		key := "menu_help_admin"
		if user != g.Config.Admin {
			key = "menu_help_player"
		}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(key), back)}, nil
	case "events":
		rows, err := tx.Query(ctx, `select body from (
			select distinct on (msg_id) msg_id,rev,body,seq,voided from pub_revision where game_id=1 order by msg_id,rev desc
		) r where not voided order by seq desc limit 5`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var posts []menus.Data
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				return nil, err
			}
			posts = append(posts, menus.Data{"Preview": truncateRunes(body, 220)})
		}
		rowsText := menus.Text("menu_events", menus.Data{"Posts": posts})
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, rowsText, back)}, nil
	default: // state
		var day string
		var head, ready int64
		var errs int
		_ = tx.QueryRow(ctx, `select game_day::text,head,ready,(select count(*) from job where status='failed') from game where id=1`).Scan(&day, &head, &ready, &errs)
		text := menus.Text("menu_state", menus.Data{"Day": day, "Head": head, "Ready": ready, "Errors": errs})
		btnRows := [][]uiButton{
			{{text: "−1 день", command: "date:shift:-1"}, {text: "+1 день", command: "date:shift:1"}, btn("btn_set_date", "flow:date")},
			{btn("btn_import_check", "import:preview"), btn("btn_import_commit", "import:commit")},
			back[0],
		}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func (g *Game) battleDetail(ctx context.Context, tx pgx.Tx, user, chat, edit, no int64) ([]telegram.Out, error) {
	var thread int64
	var round, inputs int
	var status, a, b string
	err := tx.QueryRow(ctx, `select b.thread_id,b.round_no,b.status,coalesce(b.party_a,''),coalesce(b.party_b,''),
		(select count(*) from battle_input bi where bi.game_id=b.game_id and bi.thread_id=b.thread_id and bi.round_no=b.round_no)
		from battle b where b.game_id=1 and b.battle_no=$1 order by b.round_no desc limit 1`, no).
		Scan(&thread, &round, &status, &a, &b, &inputs)
	if errors.Is(err, pgx.ErrNoRows) {
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:battles")}})}, nil
	}
	if err != nil {
		return nil, err
	}
	text := menus.Text("battle_detail", menus.Data{"No": no, "Round": round, "Status": status, "Inputs": inputs, "Thread": thread})
	var rows [][]uiButton
	switch status {
	case "open":
		rows = append(rows, []uiButton{btn("btn_resolve", fmt.Sprintf("battle:%d:resolve", no))})
	case "frozen":
		rows = append(rows, []uiButton{btn("btn_rerun", fmt.Sprintf("battle:%d:resolve", no))})
	}
	rows = append(rows,
		[]uiButton{btn("btn_round", fmt.Sprintf("battle:%d:round", no)), btn("btn_close", fmt.Sprintf("battle:%d:close", no))},
		[]uiButton{btn("btn_note", fmt.Sprintf("flow:note:%d", no))},
		[]uiButton{btn("btn_back", "menu:battles"), btn("btn_main", "menu:main")},
	)
	return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, rows)}, nil
}

func (g *Game) countryDetail(ctx context.Context, tx pgx.Tx, user, chat, edit int64, code string) ([]telegram.Out, error) {
	var title string
	var player int64
	var active, npc, npcEnabled bool
	err := tx.QueryRow(ctx, `select title,coalesce(player_id,0),active,npc_order is not null,npc_enabled from country where game_id=1 and code=$1`, code).Scan(&title, &player, &active, &npc, &npcEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:players")}})}, nil
	}
	if err != nil {
		return nil, err
	}
	text := menus.Text("country_detail", menus.Data{"Code": code, "Title": title, "Player": player, "Active": active, "NPC": npc, "Enabled": npcEnabled})
	var rows [][]uiButton
	if player == 0 && npc {
		if npcEnabled {
			rows = append(rows, []uiButton{btn("btn_npc_off", "country:"+code+":npcoff")})
		} else {
			rows = append(rows, []uiButton{btn("btn_npc_on", "country:"+code+":npcon")})
		}
	}
	rows = append(rows,
		[]uiButton{btn("btn_pause", "country:"+code+":pause"), btn("btn_resume", "country:"+code+":resume")},
		[]uiButton{btn("btn_assign", "flow:assign:"+code)},
		[]uiButton{btn("btn_back", "menu:players"), btn("btn_main", "menu:main")},
	)
	return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, rows)}, nil
}

func (g *Game) startFlow(ctx context.Context, tx pgx.Tx, user, chat, edit int64, flow, step, promptKey string, data map[string]string, extra ...[]uiButton) ([]telegram.Out, error) {
	if data == nil {
		data = map[string]string{}
	}
	if err := g.saveUI(ctx, tx, user, uiState{Flow: flow, Step: step, Data: data, Expires: time.Now().Add(time.Hour)}); err != nil {
		return nil, err
	}
	rows := [][]uiButton{}
	rows = append(rows, extra...)
	rows = append(rows, []uiButton{btn("btn_cancel", "flow:cancel")})
	return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(promptKey, menus.Data{"Code": data["code"], "No": data["battle_no"]}), rows)}, nil
}

func (g *Game) secretWizard(ctx context.Context, tx pgx.Tx, user, chat, edit int64, st uiState) ([]telegram.Out, error) {
	selected := map[string]bool{}
	for _, c := range strings.Split(st.Data["parties"], ",") {
		if c != "" {
			selected[c] = true
		}
	}
	var btnRows [][]uiButton
	var row []uiButton
	for _, c := range g.Scenario.Countries {
		label := c.Code
		if selected[c.Code] {
			label += " ✓"
		}
		row = append(row, uiButton{text: label, command: "secret:country:" + c.Code})
		if len(row) == 4 {
			btnRows = append(btnRows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		btnRows = append(btnRows, row)
	}
	switch st.Step {
	case "until":
		text := menus.Text("secret_wizard", menus.Data{"Countries": splitNonEmpty(st.Data["parties"]), "Step": "until"})
		btnRows = [][]uiButton{{btn("btn_secret_none", "secret:until:none"), btn("btn_secret_30", "secret:until:30"), btn("btn_secret_90", "secret:until:90")},
			{btn("btn_secret_date", "secret:until:input")}, {btn("btn_back", "secret:parties"), btn("btn_cancel", "flow:cancel")}}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "text":
		text := menus.Text("secret_wizard", menus.Data{"Countries": splitNonEmpty(st.Data["parties"]), "Step": "text"})
		btnRows = [][]uiButton{{btn("btn_cancel", "flow:cancel")}}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	}
	text := menus.Text("secret_wizard", menus.Data{"Countries": splitNonEmpty(st.Data["parties"]), "Step": "parties"})
	btnRows = append(btnRows, []uiButton{btn("btn_next", "secret:next"), btn("btn_cancel", "flow:cancel")})
	return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
}

func splitNonEmpty(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (g *Game) runAction(ctx context.Context, tx pgx.Tx, u telegram.Update, command string) ([]telegram.Out, error) {
	user, chat, edit := u.User, u.Chat, u.ID
	parts := strings.Split(command, ":")
	isAdmin := user == g.Config.Admin
	if !isAdmin {
		if command == "flow:ask" || command == "flow:cancel" || command == "player:help" || command == "player:events" {
			// allowed participant UX
		} else {
			return []telegram.Out{{Chat: chat, Edit: edit, Text: menus.Text("forbidden")}}, nil
		}
	}
	switch parts[0] {
	case "menu":
		section := "main"
		if len(parts) > 1 {
			section = parts[1]
		}
		if section == "main" {
			return []telegram.Out{g.mainMenu(ctx, tx, user, chat, edit)}, nil
		}
		return g.menuSection(ctx, tx, user, chat, edit, section)
	case "player":
		switch parts[1] {
		case "help":
			return g.menuSection(ctx, tx, user, chat, edit, "help")
		case "events":
			return g.menuSection(ctx, tx, user, chat, edit, "events")
		}
	case "flow":
		switch parts[1] {
		case "cancel":
			g.clearUI(ctx, tx, user)
			return []telegram.Out{g.mainMenu(ctx, tx, user, chat, edit)}, nil
		case "ask":
			return g.startFlow(ctx, tx, user, chat, edit, "ask", "text", "ask_prompt", nil)
		case "date":
			return g.startFlow(ctx, tx, user, chat, edit, "date", "text", "date_prompt", nil)
		case "secret":
			st := uiState{Flow: "secret", Step: "parties", Data: map[string]string{}}
			if err := g.saveUI(ctx, tx, user, st); err != nil {
				return nil, err
			}
			return g.secretWizard(ctx, tx, user, chat, edit, st)
		case "note":
			if len(parts) < 3 {
				return nil, ErrInvalid
			}
			return g.startFlow(ctx, tx, user, chat, edit, "note", "text", "note_prompt", map[string]string{"battle_no": parts[2]})
		case "assign":
			if len(parts) < 3 {
				return nil, ErrInvalid
			}
			return g.startFlow(ctx, tx, user, chat, edit, "assign", "text", "assign_prompt", map[string]string{"code": parts[2]})
		}
	case "secret":
		st, ok, err := g.loadUI(ctx, tx, user)
		if err != nil || !ok || st.Flow != "secret" {
			return []telegram.Out{g.mainMenu(ctx, tx, user, chat, edit)}, err
		}
		switch parts[1] {
		case "country":
			if len(parts) < 3 {
				return nil, ErrInvalid
			}
			sel := splitNonEmpty(st.Data["parties"])
			code := parts[2]
			found := false
			out := make([]string, 0, len(sel)+1)
			for _, c := range sel {
				if c == code {
					found = true
					continue
				}
				out = append(out, c)
			}
			if !found {
				out = append(out, code)
			}
			st.Data["parties"] = strings.Join(out, ",")
			if err := g.saveUI(ctx, tx, user, st); err != nil {
				return nil, err
			}
			return g.secretWizard(ctx, tx, user, chat, edit, st)
		case "parties":
			st.Step = "parties"
		case "next":
			if len(splitNonEmpty(st.Data["parties"])) == 0 {
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "flow:cancel")}})}, nil
			}
			st.Step = "until"
		case "until":
			if len(parts) < 3 {
				return nil, ErrInvalid
			}
			switch parts[2] {
			case "none":
				st.Data["until"] = ""
				st.Step = "text"
			case "30", "90":
				days, _ := strconv.Atoi(parts[2])
				var today string
				_ = tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&today)
				t, _ := time.Parse("2006-01-02", today)
				st.Data["until"] = t.AddDate(0, 0, days).Format("2006-01-02")
				st.Step = "text"
			case "input":
				st.Step = "until_custom"
				if err := g.saveUI(ctx, tx, user, st); err != nil {
					return nil, err
				}
				return g.startFlow(ctx, tx, user, chat, edit, "secret", "until_custom", "date_prompt", st.Data)
			}
		}
		if err := g.saveUI(ctx, tx, user, st); err != nil {
			return nil, err
		}
		return g.secretWizard(ctx, tx, user, chat, edit, st)
	case "date":
		if parts[1] == "shift" {
			delta, _ := strconv.Atoi(parts[2])
			var day string
			_ = tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day)
			t, _ := time.Parse("2006-01-02", day)
			day = t.AddDate(0, 0, delta).Format("2006-01-02")
			if err := g.setGameDay(ctx, tx, day); err != nil {
				return nil, err
			}
			out := g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("date_set_ok", menus.Data{"Day": day}), [][]uiButton{{btn("btn_back", "menu:state")}})
			return []telegram.Out{out}, nil
		}
	case "battle":
		no, _ := strconv.ParseInt(parts[1], 10, 64)
		action := ""
		if len(parts) > 2 {
			action = parts[2]
		}
		extra := []telegram.Out{}
		gameChat, _ := g.groupChat(ctx, tx)
		if action != "" {
			var thread int64
			var status string
			err := tx.QueryRow(ctx, `select thread_id,status from battle where game_id=1 and battle_no=$1 order by round_no desc limit 1`, no).Scan(&thread, &status)
			if err != nil {
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:battles")}})}, nil
			}
			switch action {
			case "resolve":
				var err error
				switch status {
				case "open":
					_, err = g.freezeRound(ctx, tx, thread)
				case "frozen":
					_, err = g.rerunRound(ctx, tx, thread)
				}
				if err != nil {
					msg := "invalid"
					switch err.Error() {
					case "no_inputs":
						msg = "check_no_inputs"
					case "already_running":
						msg = "check_running"
					}
					return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(msg), [][]uiButton{{btn("btn_back", fmt.Sprintf("battle:%d", no))}})}, nil
				}
				extra = append(extra, telegram.Out{Chat: gameChat, Thread: thread, Text: menus.Text("check_started", menus.Data{"No": no})})
			case "round":
				row, err := g.nextRound(ctx, thread)
				if err != nil {
					return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", fmt.Sprintf("battle:%d", no))}})}, nil
				}
				extra = append(extra, telegram.Out{Chat: gameChat, Thread: thread, Text: menus.Text("round_started", menus.Data{"No": row.No, "Round": row.Round})})
			case "close":
				if err := g.closeRound(ctx, thread); err != nil {
					return nil, err
				}
				extra = append(extra, telegram.Out{Chat: gameChat, Thread: thread, Text: menus.Text("round_closed")})
			}
		}
		out, err := g.battleDetail(ctx, tx, user, chat, edit, no)
		if err != nil {
			return nil, err
		}
		return append(out, extra...), nil
	case "country":
		code := strings.ToUpper(parts[1])
		if len(parts) >= 3 {
			switch parts[2] {
			case "pause", "resume":
				active := parts[2] == "resume"
				if _, err := tx.Exec(ctx, `update country set active=$2 where game_id=1 and code=$1`, code, active); err != nil {
					return nil, err
				}
				_, _ = tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`)
			case "npcon", "npcoff":
				enabled := parts[2] == "npcon"
				tag, err := tx.Exec(ctx, `update country set npc_enabled=$2 where game_id=1 and code=$1 and player_id is null and npc_order is not null`, code, enabled)
				if err != nil {
					return nil, err
				}
				if tag.RowsAffected() == 0 {
					return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:players")}})}, nil
				}
				if !enabled {
					if _, err := tx.Exec(ctx, `update npc_slot set status='cancelled' where game_id=1 and country_code=$1 and status in ('waiting','prepared')`, code); err != nil {
						return nil, err
					}
				}
				_, _ = tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`)
				audit.Command(0, chat, 0, user, edit, "country:"+code+":"+parts[2], "applied", map[string]any{"country": code, "npc_enabled": enabled})
			}
		}
		return g.countryDetail(ctx, tx, user, chat, edit, code)
	case "schedule":
		switch parts[1] {
		case "on":
			_, _ = tx.Exec(ctx, `update game set enabled_at=now(),config_revision=config_revision+1 where id=1 and enabled_at is null`)
		case "off":
			_, _ = tx.Exec(ctx, `update game set enabled_at=null,config_revision=config_revision+1 where id=1`)
		}
		return g.menuSection(ctx, tx, user, chat, edit, "schedule")
	case "import":
		items, err := g.importData()
		if err != nil {
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("import_empty"), [][]uiButton{{btn("btn_back", "menu:import")}})}, nil
		}
		if parts[1] == "preview" {
			fresh, dup := 0, 0
			for _, it := range items {
				var exists bool
				if err := tx.QueryRow(ctx, `select exists(select 1 from pub_revision where game_id=1 and msg_id=$1)`, it.MsgID).Scan(&exists); err != nil {
					return nil, err
				}
				if exists {
					dup++
				} else {
					fresh++
				}
			}
			text := menus.Text("import_preview", menus.Data{"New": fresh, "Duplicate": dup})
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, [][]uiButton{{btn("btn_import_commit", "import:commit"), btn("btn_back", "menu:import")}})}, nil
		}
		for _, it := range items {
			if err := g.appendPost(ctx, tx, Post{ID: it.MsgID, User: it.Author, Body: it.Text, Origin: "import", Sent: it.Date}); err != nil {
				return nil, err
			}
		}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("import_done", menus.Data{"Count": len(items)}), [][]uiButton{{btn("btn_back", "menu:import")}})}, nil
	}
	return []telegram.Out{g.mainMenu(ctx, tx, user, chat, edit)}, nil
}

// handlePrivateText processes free text in DM: wizards or plain player questions.
func (g *Game) handlePrivateText(ctx context.Context, tx pgx.Tx, m telegram.Message, outs *[]telegram.Out) error {
	st, ok, err := g.loadUI(ctx, tx, m.User)
	if err != nil {
		return err
	}
	if !ok {
		if m.User != g.Config.Admin {
			if err := g.enqueueAnswer(ctx, tx, m.Chat, 0, m.User, m.Text); err != nil {
				return err
			}
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("player_ask_queued")})
			return nil
		}
		*outs = append(*outs, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
		return nil
	}
	switch st.Flow {
	case "ask":
		g.clearUI(ctx, tx, m.User)
		if err := g.enqueueAnswer(ctx, tx, m.Chat, 0, m.User, m.Text); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("player_ask_queued")})
	case "date":
		day := strings.TrimSpace(m.Text)
		if _, err := time.Parse("2006-01-02", day); err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("date_prompt")})
			return nil
		}
		if err := g.setGameDay(ctx, tx, day); err != nil {
			return err
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("date_set_ok", menus.Data{"Day": day})}, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
	case "secret":
		if st.Step == "until_custom" {
			until := strings.TrimSpace(m.Text)
			if _, err := time.Parse("2006-01-02", until); err != nil {
				*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("date_prompt")})
				return nil
			}
			st.Data["until"] = until
			st.Step = "text"
			if err := g.saveUI(ctx, tx, m.User, st); err != nil {
				return err
			}
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("secret_wizard", menus.Data{"Countries": splitNonEmpty(st.Data["parties"]), "Step": "text"})})
			return nil
		}
		if st.Step != "text" {
			return nil
		}
		audience, err := g.saveSecret(ctx, tx, m.User, splitNonEmpty(st.Data["parties"]), st.Data["until"], m.Text)
		if err != nil {
			return err
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("secret_saved_wizard", menus.Data{"Audience": audience, "Until": st.Data["until"]})}, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
	case "note":
		no, _ := strconv.ParseInt(st.Data["battle_no"], 10, 64)
		round, err := g.saveNote(ctx, tx, m.User, no, m.Text)
		if err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			g.clearUI(ctx, tx, m.User)
			return nil
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("note_saved_wizard", menus.Data{"No": no, "Round": round})})
		if detail, err := g.battleDetail(ctx, tx, m.User, m.Chat, 0, no); err == nil {
			*outs = append(*outs, detail...)
		}
	case "assign":
		code := st.Data["code"]
		user, err := strconv.ParseInt(strings.TrimSpace(m.Text), 10, 64)
		if err != nil || user <= 0 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("assign_prompt", menus.Data{"Code": code})})
			return nil
		}
		if _, err := tx.Exec(ctx, `update country set player_id=$2,npc_order=null where game_id=1 and code=$1`, code, user); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `update npc_slot set status='cancelled' where game_id=1 and country_code=$1 and status in ('waiting','prepared')`, code)
		_, _ = tx.Exec(ctx, `update game set config_revision=config_revision+1 where id=1`)
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("assign_ok", menus.Data{"Code": code, "User": user})})
		if detail, err := g.countryDetail(ctx, tx, m.User, m.Chat, 0, code); err == nil {
			*outs = append(*outs, detail...)
		}
	}
	return nil
}

func (g *Game) saveSecret(ctx context.Context, tx pgx.Tx, admin int64, countries []string, until, body string) (string, error) {
	if len(countries) == 0 || strings.TrimSpace(body) == "" {
		return "", ErrInvalid
	}
	var day string
	if err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
		return "", err
	}
	if until != "" {
		if _, err := time.Parse("2006-01-02", until); err != nil || until <= day {
			return "", ErrInvalid
		}
	}
	var end *string
	if until != "" {
		end = &until
	}
	aud := []int64{admin}
	rows, err := tx.Query(ctx, `select distinct player_id from country where game_id=1 and code=any($1) and player_id is not null`, countries)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return "", err
		}
		aud = append(aud, id)
	}
	rows.Close()
	noteID := uuid.NewString()
	if _, err := tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,end_day,audience,country_scopes,body,parties)
		values(1,$1,1,$2,$3,$4,$5,$6,$7)`, noteID, day, end, aud, countries, body, countries); err != nil {
		return "", err
	}
	audit.Secret(noteID, 1, "created", countries, len(aud), day, until, false)
	_, _ = tx.Exec(ctx, `update game set access_revision=access_revision+1 where id=1`)
	metrics.Secrets.WithLabelValues("created").Inc()
	names := make([]string, 0, len(aud))
	for _, id := range aud {
		names = append(names, strconv.FormatInt(id, 10))
	}
	return strings.Join(names, ", "), nil
}

func (g *Game) saveNote(ctx context.Context, tx pgx.Tx, admin int64, no int64, body string) (int, error) {
	var pa, pb *string
	var round int
	if err := tx.QueryRow(ctx, `select round_no,party_a,party_b from battle where game_id=1 and battle_no=$1 order by round_no desc limit 1`, no).Scan(&round, &pa, &pb); err != nil {
		return 0, err
	}
	parties := []string{}
	if pa != nil {
		parties = append(parties, *pa)
	}
	if pb != nil {
		parties = append(parties, *pb)
	}
	var day string
	if err := tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
		return 0, err
	}
	noteID := uuid.NewString()
	if _, err := tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,audience,country_scopes,body,parties,arbiter)
		values(1,$1,1,$2,$3,$4,$5,$6,true)`, noteID, day, []int64{admin}, []string{}, body, parties); err != nil {
		return 0, err
	}
	audit.Secret(noteID, 1, "note_created", parties, 1, day, "", true)
	_, _ = tx.Exec(ctx, `update game set access_revision=access_revision+1 where id=1`)
	return round, nil
}

func (g *Game) setGameDay(ctx context.Context, tx pgx.Tx, day string) error {
	var head int64
	if err := tx.QueryRow(ctx, `update game set game_day=$1,head=head+1,config_revision=config_revision+1 where id=1 returning head`, day).Scan(&head); err != nil {
		return err
	}
	return g.rebuild(ctx, tx, head)
}
