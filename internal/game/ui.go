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
	"github.com/nrf24l01/rp-political-game-admin/internal/game/secrets"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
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
	data, err := json.Marshal(st.Data)
	if err != nil {
		return err
	}
	return g.repo.SaveUI(ctx, tx, user, st.Flow, st.Step, data)
}

func (g *Game) loadUI(ctx context.Context, tx pgx.Tx, user int64) (uiState, bool, error) {
	row, err := g.repo.LoadUI(ctx, tx, user)
	if errors.Is(err, pgx.ErrNoRows) {
		return uiState{}, false, nil
	}
	if err != nil {
		return uiState{}, false, err
	}
	st := uiState{Flow: row.Flow, Step: row.Step, Expires: row.Expires, Data: map[string]string{}}
	if time.Now().After(st.Expires) {
		_ = g.repo.ClearUI(ctx, tx, user)
		return uiState{}, false, nil
	}
	if len(row.Data) > 0 {
		if err := json.Unmarshal(row.Data, &st.Data); err != nil {
			// A corrupt wizard must be dropped, not silently treated as empty.
			_ = g.repo.ClearUI(ctx, tx, user)
			return uiState{}, false, nil
		}
	}
	return st, true, nil
}

func (g *Game) clearUI(ctx context.Context, tx pgx.Tx, user int64) {
	_ = g.repo.ClearUI(ctx, tx, user)
}

func (g *Game) configVersion(ctx context.Context, tx pgx.Tx) int64 {
	v, err := g.repo.ConfigRevision(ctx, tx)
	if err != nil {
		return 0
	}
	return v
}

func (g *Game) actionToken(ctx context.Context, tx pgx.Tx, user, chat, version int64, command string) string {
	token := uuid.NewString()
	if err := g.repo.AddAction(ctx, tx, token, user, chat, version, command); err != nil {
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
	if !g.IsAdmin(user) {
		return g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_player"), [][]uiButton{
			{btn("btn_ask", "flow:ask")},
			{btn("btn_help", "player:help"), btn("btn_events", "player:events")},
		})
	}
	return g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_main"), [][]uiButton{
		{btn("btn_state_short", "menu:state"), btn("btn_wars_short", "menu:wars"), btn("btn_secrets_short", "menu:secrets")},
		{btn("btn_schedule_short", "menu:schedule"), btn("btn_players", "menu:players"), btn("btn_import", "menu:import")},
		{btn("btn_ask", "flow:ask"), btn("btn_help", "menu:help")},
	})
}

func (g *Game) menuSection(ctx context.Context, tx pgx.Tx, user, chat, edit int64, section string) ([]telegram.Out, error) {
	back := [][]uiButton{{btn("btn_back", "menu:main"), btn("btn_cancel", "menu:main")}}
	switch section {
	case "wars":
		items, err := g.repo.BattleList(ctx, tx, 20)
		if err != nil {
			return nil, err
		}
		var btnRows [][]uiButton
		seen := map[int64]bool{}
		for _, it := range items {
			if seen[it.No] {
				// One war — one entry: only the newest state of a thread
				// is shown, no technical rounds.
				continue
			}
			seen[it.No] = true
			handle, herr := g.repo.BattleHandle(ctx, tx, it.No)
			if herr != nil {
				continue
			}
			row, berr := g.battle(ctx, tx, handle.Thread)
			if berr != nil {
				continue
			}
			title := g.warTitle(ctx, tx, handle.Thread, row.PartyA, row.PartyB)
			btnRows = append(btnRows, []uiButton{{text: title, command: fmt.Sprintf("battle:%d", it.No)}})
		}
		if len(btnRows) == 0 {
			btnRows = append(btnRows, []uiButton{{text: menus.Text("wars_empty"), command: "menu:wars"}})
		}
		btnRows = append(btnRows, back[0])
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_wars"), btnRows)}, nil
	case "battle":
		return nil, errors.New("battle_requires_id")
	case "secrets":
		count, _ := g.repo.SecretsCount(ctx, tx)
		notes, _ := g.repo.SecretList(ctx, tx, 8)
		var list []menus.Data
		for _, n := range notes {
			list = append(list, menus.Data{"ID": n.ID, "Parties": n.Parties, "Until": n.Until, "Arbiter": n.Arbiter})
		}
		text := menus.Text("menu_secrets", menus.Data{"Count": count}) + "\n" + menus.Text("menu_secrets_list", menus.Data{"Notes": list})
		btnRows := [][]uiButton{{btn("btn_add_secret", "flow:secret")}, back[0]}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "schedule":
		state, _ := g.repo.State(ctx, tx)
		enabled := state.Enabled
		text := menus.Text("menu_schedule", menus.Data{"Cycles": strings.Join(g.Config.Cycles, ", "), "TZ": g.Config.TZ, "Enabled": enabled})
		btnRows := [][]uiButton{{btn("btn_schedule_on", "schedule:on"), btn("btn_schedule_off", "schedule:off")}, {btn("btn_countries", "menu:players")}, back[0]}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "players":
		countries, err := g.repo.CountryList(ctx, tx)
		if err != nil {
			return nil, err
		}
		var list []menus.Data
		var btnRows [][]uiButton
		var row []uiButton
		for _, c := range countries {
			list = append(list, menus.Data{"Code": c.Code, "Title": c.Title, "Player": c.Player, "Active": c.Active, "NPC": c.NPC, "Enabled": c.NPCEnabled})
			row = append(row, uiButton{text: c.Code, command: "country:" + c.Code})
			if len(row) == 4 {
				btnRows = append(btnRows, row)
				row = nil
			}
		}
		if len(row) > 0 {
			btnRows = append(btnRows, row)
		}
		btnRows = append(btnRows, []uiButton{btn("btn_npc_list", "flow:npclist")})
		btnRows = append(btnRows, back...)
		text := menus.Text("menu_players", menus.Data{"Countries": list})
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, btnRows)}, nil
	case "import":
		btnRows := [][]uiButton{{btn("btn_import_check", "import:preview"), btn("btn_import_commit", "import:commit")}, back[0]}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("menu_import"), btnRows)}, nil
	case "help":
		key := "menu_help_admin"
		if !g.IsAdmin(user) {
			key = "menu_help_player"
		}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(key), back)}, nil
	case "events":
		bodies, err := g.repo.EventsPreview(ctx, tx, 5)
		if err != nil {
			return nil, err
		}
		var posts []menus.Data
		for _, body := range bodies {
			posts = append(posts, menus.Data{"Preview": truncateRunes(body, 220)})
		}
		rowsText := menus.Text("menu_events", menus.Data{"Posts": posts})
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, rowsText, back)}, nil
	default: // state
		ms, _ := g.repo.MenuState(ctx, tx)
		text := menus.Text("menu_state", menus.Data{"Day": ms.Day, "Head": ms.Head, "Ready": ms.Ready, "Errors": ms.FailedJobs})
		btnRows := [][]uiButton{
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

// warTitle is the user-facing war name: the actual topic title; without it
// the names of the two countries; never a technical number.
func (g *Game) warTitle(ctx context.Context, tx pgx.Tx, thread int64, a, b string) string {
	if t, err := g.repo.ThreadTitle(ctx, tx, thread); err == nil && strings.TrimSpace(t) != "" {
		return strings.TrimSpace(t)
	}
	a, b = g.warCountryLabel(ctx, tx, a), g.warCountryLabel(ctx, tx, b)
	switch {
	case a != "" && b != "":
		return a + " против " + b
	case a != "":
		return a
	case b != "":
		return b
	}
	return "Война"
}

// warCountryLabel renders a party as the stored country name, the code as
// the fallback.
func (g *Game) warCountryLabel(ctx context.Context, tx pgx.Tx, code string) string {
	if code == "" {
		return ""
	}
	if c, err := g.repo.CountryDetail(ctx, tx, code); err == nil && c.Title != "" {
		return c.Title
	}
	return code
}

// warStatus is the Russian, user-facing state of a war. The internal
// statuses never leak into the UI.
func warStatus(status string) string {
	switch status {
	case "closed":
		return "завершена"
	case "frozen":
		return "идёт расчёт"
	}
	return "активна"
}

func (g *Game) warDetail(ctx context.Context, tx pgx.Tx, user, chat, edit, no int64) ([]telegram.Out, error) {
	d, err := g.repo.BattleDetail(ctx, tx, no)
	if errors.Is(err, pgx.ErrNoRows) {
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:wars")}})}, nil
	}
	if err != nil {
		return nil, err
	}
	title := g.warTitle(ctx, tx, d.Thread, d.A, d.B)
	text := menus.Text("war_detail", menus.Data{"Title": title, "PartyA": d.A, "PartyB": d.B, "Status": warStatus(d.Status), "Thread": d.Thread})
	var rows [][]uiButton
	if d.Status != "closed" {
		// «Рассчитать» works for both an open war and a running
		// calculation: a repeat is refused while the job is in flight.
		rows = append(rows, []uiButton{btn("btn_resolve", fmt.Sprintf("battle:%d:resolve", no))})
		if d.Status == "open" && d.A != "" && d.B != "" {
			// Only an open war may be re-sided: the button carries the
			// exact thread and round it was made for.
			rows = append(rows, []uiButton{btn("btn_change_sides", fmt.Sprintf("bindwar:change:%d:%d", d.Thread, d.Round))})
		}
		// The final outcome is typed by the host personally, in their DM.
		rows = append(rows, []uiButton{btn("btn_finish_war", fmt.Sprintf("flow:finish:%d", d.Thread))})
	}
	rows = append(rows,
		[]uiButton{btn("btn_note", fmt.Sprintf("flow:note:%d", no))},
		[]uiButton{btn("btn_back", "menu:wars"), btn("btn_main", "menu:main")},
	)
	return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, rows)}, nil
}

func (g *Game) countryDetail(ctx context.Context, tx pgx.Tx, user, chat, edit int64, code string) ([]telegram.Out, error) {
	c, err := g.repo.CountryDetail(ctx, tx, code)
	if errors.Is(err, pgx.ErrNoRows) {
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:players")}})}, nil
	}
	if err != nil {
		return nil, err
	}
	text := menus.Text("country_detail", menus.Data{"Code": code, "Title": c.Title, "Player": c.Player, "Active": c.Active, "NPC": c.NPC, "Enabled": c.NPCEnabled})
	var rows [][]uiButton
	if c.Player == 0 && c.NPC {
		if c.NPCEnabled {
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
	return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(promptKey, menus.Data{"Code": data["code"]}), rows)}, nil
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
	user, chat, edit := u.User, u.Chat, u.Message.ID
	parts := strings.Split(command, ":")
	isAdmin := g.IsAdmin(user)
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
		case "finish":
			if len(parts) < 3 {
				return nil, ErrInvalid
			}
			thread, perr := strconv.ParseInt(parts[2], 10, 64)
			if perr != nil || thread == 0 {
				return nil, ErrInvalid
			}
			return g.startFlow(ctx, tx, user, chat, edit, "warfinish", "text", "finish_war_prompt", map[string]string{"thread": strconv.FormatInt(thread, 10)})
		case "assign":
			if len(parts) < 3 {
				return nil, ErrInvalid
			}
			return g.startFlow(ctx, tx, user, chat, edit, "assign", "text", "assign_prompt", map[string]string{"code": parts[2]})
		case "npclist":
			if !g.IsAdmin(user) {
				return []telegram.Out{{Chat: chat, Edit: edit, Text: menus.Text("forbidden")}}, nil
			}
			return g.startFlow(ctx, tx, user, chat, edit, "npclist", "text", "npc_list_prompt", nil)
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
				today, _ := g.repo.Day(ctx, tx)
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
	case "bindwar":
		// A wizard button: pick side A, side B or cancel. Only a trusted
		// host lands here (the menu button is admin-only).
		if len(parts) < 2 {
			return nil, ErrInvalid
		}
		if parts[1] == "change" {
			// «Изменить стороны» from the private status: only the open
			// round the button was made for may be re-sided. The rights
			// are already checked (the action path is admin-only); the
			// battle, the status and the round are re-checked here, at
			// press time. No stale wizard state is required: the press
			// opens a fresh one.
			if len(parts) < 4 {
				return nil, ErrInvalid
			}
			thread, perr := strconv.ParseInt(parts[2], 10, 64)
			round, rerr := strconv.ParseInt(parts[3], 10, 64)
			if perr != nil || rerr != nil || thread == 0 || round == 0 {
				return nil, ErrInvalid
			}
			row, berr := g.battle(ctx, tx, thread)
			if berr != nil || row.Status != "open" || row.Round != round {
				// Closed, frozen or superseded rounds are protected: no
				// re-choice.
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("sides_locked"), nil)}, nil
			}
			st := newBindWizardState(thread, round)
			if err := g.saveUI(ctx, tx, user, st); err != nil {
				return nil, err
			}
			return []telegram.Out{g.bindWizard(ctx, tx, user, chat, edit, st)}, nil
		}
		// A side-pick button: bindwar:<wiz>:<step>:<code>. The wizard
		// instance id ties the button to the wizard it was rendered for —
		// a stale button of a replaced wizard is refused without touching
		// the current state.
		if len(parts) < 4 {
			return nil, ErrInvalid
		}
		st, ok, err := g.loadUI(ctx, tx, user)
		if err != nil {
			return nil, err
		}
		if !ok || st.Flow != "bindwar" || st.Data["wiz"] != parts[1] {
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("action_invalid"), nil)}, nil
		}
		switch parts[2] {
		case "cancel":
			g.clearUI(ctx, tx, user)
			return []telegram.Out{g.mainMenu(ctx, tx, user, chat, edit)}, nil
		case "a":
			if st.Step != "a" || parts[3] == "" {
				return []telegram.Out{g.bindWizard(ctx, tx, user, chat, edit, st)}, nil
			}
			st.Data["a"] = parts[3]
			st.Step = "b"
			if err := g.saveUI(ctx, tx, user, st); err != nil {
				return nil, err
			}
			return []telegram.Out{g.bindWizard(ctx, tx, user, chat, edit, st)}, nil
		case "b":
			// Both countries must be present and different, the wizard
			// must stand at step B, and the round it was opened for must
			// still be the open one.
			if st.Step != "b" || st.Data["a"] == "" || parts[3] == "" || parts[3] == st.Data["a"] {
				// The same country twice is never a pair: the choice is
				// refused and side A is offered again.
				return []telegram.Out{g.bindWizard(ctx, tx, user, chat, edit, st)}, nil
			}
			thread, perr := strconv.ParseInt(st.Data["thread"], 10, 64)
			round, rerr := strconv.ParseInt(st.Data["round"], 10, 64)
			if perr != nil || rerr != nil || thread == 0 || round == 0 {
				g.clearUI(ctx, tx, user)
				return nil, ErrInvalid
			}
			row, berr := g.battle(ctx, tx, thread)
			if berr != nil {
				return nil, berr
			}
			if row.Status != "open" || row.Round != round {
				// The confirmation re-checks the round at press time: a
				// round frozen, closed or superseded since the wizard
				// opened is never re-sided.
				g.clearUI(ctx, tx, user)
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("sides_locked"), nil)}, nil
			}
			// The host's change overwrites the sides of the exact round
			// the wizard was opened for; a different round was refused
			// above.
			if err := g.repo.SetParties(ctx, tx, thread, round, st.Data["a"], parts[3]); err != nil {
				return nil, err
			}
			g.clearUI(ctx, tx, user)
			if err := g.moveBuffer(ctx, tx, thread); err != nil {
				return nil, err
			}
			// The whole open round follows the new parties: previously
			// auto-distributed inputs are re-sided too, so nothing stays
			// with the wrong side. The host's explicit markings and the
			// admin вводные are preserved.
			if _, err := g.redistributeRound(ctx, tx, thread); err != nil {
				return nil, err
			}
			// The confirmation shows the new sides, not the old ones.
			row, err = g.battle(ctx, tx, thread)
			if err != nil {
				return nil, err
			}
			text := menus.Text("bind_war_done", menus.Data{"PartyA": row.PartyA, "PartyB": row.PartyB})
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text,
				[][]uiButton{{btn("btn_resolve", fmt.Sprintf("battle:%d:resolve", row.No))}})}, nil
		}
		return nil, ErrInvalid
	case "battle":
		no, _ := strconv.ParseInt(parts[1], 10, 64)
		action := ""
		if len(parts) > 2 {
			action = parts[2]
		}
		extra := []telegram.Out{}
		if action == "resolve" {
			// The only calculation entry: an open war is calculated, a
			// running one is repeated. Legacy buttons of removed actions
			// (round, close) fall through to the detail card and never
			// close the war.
			handle, err := g.repo.BattleHandle(ctx, tx, no)
			if err != nil {
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("invalid"), [][]uiButton{{btn("btn_back", "menu:wars")}})}, nil
			}
			thread, status := handle.Thread, handle.Status
			var err2 error
			switch status {
			case "open":
				_, err2 = g.freezeRound(ctx, tx, thread, user)
			case "frozen":
				_, err2 = g.rerunRound(ctx, tx, thread, user)
			}
			if err2 != nil {
				msg := "invalid"
				switch err2.Error() {
				case "no_inputs":
					msg = "check_no_inputs"
				case "no_parties":
					msg = "check_no_parties"
				case "already_running":
					msg = "check_running"
				}
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(msg), [][]uiButton{{btn("btn_back", fmt.Sprintf("battle:%d", no))}})}, nil
			}
			// The launch notice goes to the initiator's DM, not to the
			// game chat; a closed war runs nothing, so it is silent.
			if status != "closed" {
				extra = append(extra, telegram.Out{Chat: user, Text: menus.Text("check_started")})
			}
		}
		out, err := g.warDetail(ctx, tx, user, chat, edit, no)
		if err != nil {
			return nil, err
		}
		return append(out, extra...), nil
	case "country":
		code := strings.ToUpper(parts[1])
		if len(parts) >= 3 {
			switch parts[2] {
			case "pause", "resume":
				if err := g.setCountryActive(ctx, tx, user, code, parts[2] == "resume"); err != nil {
					return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(countryErrorKey(err)), [][]uiButton{{btn("btn_back", "menu:players")}})}, nil
				}
			case "npcon", "npcoff":
				if _, err := g.setNPCEnabled(ctx, tx, user, code, parts[2] == "npcon"); err != nil {
					return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text(countryErrorKey(err)), [][]uiButton{{btn("btn_back", "menu:players")}})}, nil
				}
			}
		}
		return g.countryDetail(ctx, tx, user, chat, edit, code)
	case "schedule":
		switch parts[1] {
		case "on":
			if err := g.setScheduleEnabled(ctx, tx, user, true); err != nil {
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("forbidden"), [][]uiButton{{btn("btn_back", "menu:schedule")}})}, nil
			}
		case "off":
			if err := g.setScheduleEnabled(ctx, tx, user, false); err != nil {
				return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("forbidden"), [][]uiButton{{btn("btn_back", "menu:schedule")}})}, nil
			}
		}
		return g.menuSection(ctx, tx, user, chat, edit, "schedule")
	case "import":
		imp, err := g.readImport()
		if err != nil {
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("import_empty"), [][]uiButton{{btn("btn_back", "menu:import")}})}, nil
		}
		if parts[1] == "preview" {
			fresh, duplicate, err := g.importPreview(ctx, tx, imp)
			if err != nil {
				return nil, err
			}
			if err := g.repo.SaveImportPreview(ctx, tx, user, imp.Hash); err != nil {
				return nil, err
			}
			text := menus.Text("import_preview", menus.Data{"New": fresh, "Duplicate": duplicate, "Hash": imp.Hash[:8]})
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, text, [][]uiButton{{btn("btn_import_commit", "import:commit"), btn("btn_back", "menu:import")}})}, nil
		}
		count, err := g.importCommit(ctx, tx, user, imp, imp.Hash)
		if errors.Is(err, ErrConflict) {
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("import_conflict"), [][]uiButton{{btn("btn_back", "menu:import")}})}, nil
		}
		if errors.Is(err, ErrImportChanged) {
			return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("import_changed"), [][]uiButton{{btn("btn_back", "menu:import")}})}, nil
		}
		if err != nil {
			return nil, err
		}
		return []telegram.Out{g.buttonsOut(ctx, tx, user, chat, edit, menus.Text("import_done", menus.Data{"Count": count}), [][]uiButton{{btn("btn_back", "menu:import")}})}, nil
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
		if !g.IsAdmin(m.User) {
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
	case "npclist":
		lines := npcListLines(m.Text)
		if len(lines) == 0 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("npc_list_prompt")})
			return nil
		}
		replaced, created, err := g.replaceNPCList(ctx, tx, m.User, lines)
		if err != nil {
			return err
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("npc_list_done",
			menus.Data{"Count": replaced, "Created": created})}, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
	case "ask":
		g.clearUI(ctx, tx, m.User)
		if err := g.enqueueAnswer(ctx, tx, m.Chat, 0, m.User, m.Text); err != nil {
			return err
		}
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("player_ask_queued")})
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
		if _, err := g.saveNote(ctx, tx, m.User, no, m.Text); err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			g.clearUI(ctx, tx, m.User)
			return nil
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("note_saved_wizard")})
		if detail, err := g.warDetail(ctx, tx, m.User, m.Chat, 0, no); err == nil {
			*outs = append(*outs, detail...)
		}
	case "warfinish":
		// The final outcome text: only a host may submit it, and only for
		// the war the button was made for. The war is finished by this
		// explicit delivery alone; an ordinary host post is never final.
		if !g.IsAdmin(m.User) {
			g.clearUI(ctx, tx, m.User)
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("forbidden")})
			return nil
		}
		thread, perr := strconv.ParseInt(st.Data["thread"], 10, 64)
		if perr != nil || thread == 0 {
			g.clearUI(ctx, tx, m.User)
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("invalid")})
			return nil
		}
		// The finishing runs in a nested transaction with a savepoint: a
		// failure of finishWar rolls the archive writes back to the
		// savepoint, so no partial archiving can be committed by the
		// enclosing game transaction. On failure the war stays open, the
		// wizard is dropped and the host sees the retryable refusal.
		finishErr := pgx.BeginFunc(ctx, tx, func(ftx pgx.Tx) error {
			return g.finishWar(ctx, ftx, m.User, thread, strings.TrimSpace(m.Text))
		})
		if finishErr != nil {
			g.clearUI(ctx, tx, m.User)
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("war_failed")})
			return nil
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("war_finished")}, g.mainMenu(ctx, tx, m.User, m.Chat, 0))
	case "assign":
		code := st.Data["code"]
		user, err := strconv.ParseInt(strings.TrimSpace(m.Text), 10, 64)
		if err != nil || user <= 0 {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("assign_prompt", menus.Data{"Code": code})})
			return nil
		}
		if _, err := g.assignPlayer(ctx, tx, m.User, code, user); err != nil {
			*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text(assignErrorKey(err))})
			g.clearUI(ctx, tx, m.User)
			return nil
		}
		g.clearUI(ctx, tx, m.User)
		*outs = append(*outs, telegram.Out{Chat: m.Chat, Text: menus.Text("assign_ok", menus.Data{"Code": code, "User": user})})
		if detail, err := g.countryDetail(ctx, tx, m.User, m.Chat, 0, code); err == nil {
			*outs = append(*outs, detail...)
		}
	}
	return nil
}

func (g *Game) saveSecret(ctx context.Context, tx pgx.Tx, admin int64, countries []string, until, body string) (string, error) {
	res, err := g.secrets.Create(ctx, tx, admin, countries, nil, until, body)
	if err != nil {
		return "", err
	}
	return secrets.AudienceNames(res.Audience), nil
}

func (g *Game) saveNote(ctx context.Context, tx pgx.Tx, admin int64, no int64, body string) (int, error) {
	return g.secrets.CreateNote(ctx, tx, admin, no, body)
}
