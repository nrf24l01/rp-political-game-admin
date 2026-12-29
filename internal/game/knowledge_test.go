//go:build integration

package game

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/domain"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
)

type knowledgeFixture struct {
	*Game
	tx pgx.Tx
	r  *Run
}

func knowledgeDB(t *testing.T, kind pb.Kind, country string) knowledgeFixture {
	t.Helper()
	ctx := t.Context()
	db, _ := testkit.Database(t)
	g, err := New(db, nil, Config{Scenario: "../../data/scenario.json", TZ: "UTC", Admin: 99234568})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(ctx))
	tx, err := db.Begin(ctx)
	testkit.Must(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	m := Meta{Day: "1936-06-02", Country: country}
	job, err := g.enqueue(ctx, tx, kind, uuid.NewString(), 1, &pb.Versions{Snapshot: 100}, m, time.Now().Add(time.Hour))
	testkit.Must(t, err)
	r := &Run{Job: job, Meta: m, Attempt: uuid.NewString(), Status: "active"}
	_, err = tx.Exec(ctx, `update job set current_attempt=$1,status='active' where id=$2`, r.Attempt, job.JobId)
	testkit.Must(t, err)
	return knowledgeFixture{g, tx, r}
}

func (k knowledgeFixture) snapshot(t *testing.T, w domain.World) {
	t.Helper()
	_, err := k.tx.Exec(t.Context(), `insert into snapshot(game_id,seq,game_day,facts,plans,source_map)
		select 1,100,'1936-06-05',$1,'[]',coalesce(jsonb_object_agg('E'||msg_id||'.'||rev,1),'{}')
		from pub_revision where game_id=1 and seq<=100 and not voided and msg_id<>88 and (msg_id<>1 or rev=2)`, w)
	testkit.Must(t, err)
}

func (k knowledgeFixture) call(t *testing.T, q *pb.Read) ([]byte, error) {
	t.Helper()
	q.Scope = &pb.Scope{JobId: k.r.Job.JobId, AttemptId: k.r.Attempt, Grant: k.grant(k.r)}
	return k.tool(t.Context(), k.tx, k.r, q)
}

func (k knowledgeFixture) page(t *testing.T, q *pb.Read) domain.Page {
	t.Helper()
	data, err := k.call(t, q)
	testkit.Must(t, err)
	var p domain.Page
	testkit.Must(t, json.Unmarshal(data, &p))
	return p
}

func TestKnowledgeContext(t *testing.T) {
	k := knowledgeDB(t, bus.NPC, "ES")
	ctx := t.Context()
	k.Scenario.Places = append(k.Scenario.Places, domain.Place{ID: "modern", From: "2000-01-01", Until: "2010-01-01", Source: "future"})
	_, err := k.tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,author_id,origin,country,body)
		select 1,i,1,i,now(),'1936-06-01',99234569,
			case when i between 11 and 19 then 'npc' else 'player' end,
			case when i between 11 and 19 then 'ES' end,
			case when i=2 then 'Договор подписан' when i=3 then 'Ранее район R7 удержала сторона B'
			     when i=4 then 'В гавани остановлены перевозки' when i=5 then 'Британия объявила о решении'
			     else 'Новость '||i end
		from generate_series(2,40) i;
		insert into snapshot(game_id,seq,game_day,facts,plans,source_map) values(1,101,'1936-06-05','{}','[]','{}')`)
	testkit.Must(t, err)
	w := k.Scenario.Initial()
	w.Facts = append(w.Facts,
		domain.Fact{Subject: "AG8", Key: "status", Value: "active", Ref: "E2.1", Since: "1936-06-01"},
		domain.Fact{Subject: "R7", Key: "defense", Value: "guards", Ref: "E3.1", Since: "1936-06-01", Until: "1936-06-02"},
		domain.Fact{Subject: "R7", Key: "defense", Value: "none", Ref: "SC.none", Since: "1936-06-02"},
		domain.Fact{Subject: "M", Key: "defense", Value: "guards", Ref: "SC.future", Since: "1936-06-03"})
	k.snapshot(t, w)
	c, err := k.public(ctx, k.tx, k.r, "перевозками Великобритания R7")
	testkit.Must(t, err)
	seen := domain.Allowed{}
	for _, s := range c.Evidence {
		if seen[s.ID] {
			t.Fatalf("duplicate evidence %s", s.ID)
		}
		seen[s.ID] = true
	}
	if !seen.Check([]string{"E2.1", "E3.1", "E5.1", "E12.1", "E19.1", "E29.1", "E40.1"}) || seen["E11.1"] || seen["E28.1"] {
		t.Errorf("missing required or incorrectly bounded evidence: %v", seen)
	}
	a, err := k.knowledge.Allowed(ctx, k.tx, k.r)
	testkit.Must(t, err)
	if !maps.Equal(c.Allowed(), a) || !a.Check([]string{"SC.none", "SC.ES", "R7"}) || a["modern"] || a["SC.future"] {
		t.Errorf("unexpected begin grants: %v", a)
	}
	data, err := json.Marshal(c)
	testkit.Must(t, err)
	if strings.Contains(string(data), "9923456") || c.Version != k.Scenario.Version || c.Date != k.r.Meta.Day {
		t.Fatal("wrong context metadata")
	}
	c, err = k.public(ctx, k.tx, k.r, "перевозками")
	testkit.Must(t, err)
	if !c.Allowed()["E4.1"] {
		t.Error("missing old Russian FTS hit")
	}
}

func TestKnowledgeSearchAndSources(t *testing.T) {
	k := knowledgeDB(t, bus.Answer, "")
	ctx := t.Context()
	_, err := k.tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,origin,body)
		select 1,i,1,i,now(),'1936-06-01','player','Британия открыла порт '||i from generate_series(1,11) i;
		insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,origin,body) values
		(1,1,2,12,now(),'1936-06-01','admin','GB закрыла порт'),
		(1,88,1,88,now(),'1936-06-01','admin','GB порт вне снимка'),
		(1,89,1,89,now(),'1936-06-03','player','GB порт из будущего'),
		(1,90,1,90,now(),'1936-06-01','player','Испания открыла порт'),
		(1,1,3,101,now(),'1936-06-01','admin','GB порт после правки')`)
	testkit.Must(t, err)
	k.snapshot(t, k.Scenario.Initial())
	get := &pb.Read{Query: &pb.Read_Sources{Sources: &pb.Sources{Ids: []string{"E1.1", "E1.2", "E1.3", "E88.1", "E89.1", "S1.1"}}}}
	if len(k.page(t, get).Sources) != 0 {
		t.Fatal("direct ID expanded access")
	}
	search := &pb.Search{Query: "портами", Entities: []string{"Великобритания"}}
	q := &pb.Read{Query: &pb.Read_Search{Search: search}}
	p := k.page(t, q)
	if len(p.Sources) != 10 || p.Next == nil || *p.Next == p.Sources[9].ID || p.Sources[0].ID != "E11.1" {
		t.Fatalf("unexpected first page: %+v", p)
	}
	a, err := k.knowledge.Allowed(ctx, k.tx, k.r)
	testkit.Must(t, err)
	if !maps.Equal(a, p.Allowed()) || a["E1.2"] {
		t.Fatal("lookahead registered as evidence")
	}
	search.Cursor = p.Next
	second := k.page(t, q)
	if len(second.Sources) != 1 || second.Next != nil || second.Sources[0].ID != "E1.2" {
		t.Fatalf("unexpected second page: %+v", second)
	}
	if got := k.page(t, get); len(got.Sources) != 1 || got.Sources[0].Text != "GB закрыла порт" {
		t.Fatalf("wrong revision: %+v", got)
	}
	search.Query = "другой запрос"
	if _, err := k.call(t, q); !errors.Is(err, ErrInvalid) {
		t.Fatal("cursor accepted for different query")
	}
	search.Query = "портами"
	k.r.Attempt = uuid.NewString()
	if _, err := k.call(t, q); !errors.Is(err, ErrInvalid) {
		t.Fatal("cursor accepted on another attempt")
	}
	if len(k.page(t, get).Sources) != 0 {
		t.Fatal("evidence transferred between attempts")
	}
}

func TestKnowledgeTools(t *testing.T) {
	k := knowledgeDB(t, bus.NPC, "ES")
	k.Scenario.Places[0].Names = append(k.Scenario.Places[0].Names, "Перевал")
	k.Scenario.Places[1].Until = "1936-06-01"
	w := k.Scenario.Initial()
	w.Facts = append(w.Facts,
		domain.Fact{Subject: "AG8", Key: "status", Value: "offered", Ref: "SC.offer"},
		domain.Fact{Subject: "AG9", Key: "parties", Value: "GB,DE", Ref: "SC.other"},
		domain.Fact{Subject: "AG9", Key: "status", Value: "active", Ref: "SC.other"},
		domain.Fact{Subject: "ESX.fake", Key: "stage", Value: "active", Ref: "SC.other"})
	_, err := k.tx.Exec(t.Context(), `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,origin,body)
		values (1,2,1,2,now(),'1936-06-01','admin','Итог боя: Британия удержала район R7, Германия отступила.'),
		       (1,3,1,3,now(),'1936-06-01','admin','Итог боя: Британия удержала R7, Испания отступила.'),
		       (1,4,1,4,now(),'1936-06-01','admin','GB и DE строят школу в R7.')`)
	testkit.Must(t, err)
	k.snapshot(t, w)
	state := k.page(t, &pb.Read{Query: &pb.Read_State{State: &pb.State{Subjects: []string{"Великобритания"}, Keys: []string{"prime_minister"}}}})
	if len(state.State) != 1 || state.State[0].Value != "GB.reed" {
		t.Errorf("country lookup: %+v", state)
	}
	geo := k.page(t, &pb.Read{Query: &pb.Read_Geography{Geography: &pb.MapQuery{Places: []string{"Перевал", "G"}}}})
	if len(geo.Places) != 1 || geo.Places[0].ID != "R7" || len(geo.State) != 1 || geo.State[0].Subject != "R7" {
		t.Errorf("historical map: %+v", geo)
	}
	plans := &pb.Read{Query: &pb.Read_Plans{Plans: &pb.Plans{}}}
	if p := k.page(t, plans); p.Allowed()["SC.other"] || !p.Allowed().Check([]string{"SC.ES", "SC.AG8", "SC.offer"}) {
		t.Errorf("NPC plan scope: %+v", p)
	}
	region := "Перевал"
	b := k.page(t, &pb.Read{Query: &pb.Read_Battles{Battles: &pb.Battles{Parties: []string{"GB", "DE"}, Region: &region}}})
	if len(b.Sources) != 1 || b.Sources[0].ID != "E2.1" {
		t.Errorf("battle matches: %+v", b)
	}
	k.r.Job.Kind = bus.Answer
	for i, q := range []*pb.Read{
		plans, {Query: &pb.Read_Restrictions{Restrictions: &pb.RestrictedChoice{}}},
		{Query: &pb.Read_State{State: &pb.State{}}},
		{Query: &pb.Read_Search{Search: &pb.Search{}}},
		{Query: &pb.Read_Sources{Sources: &pb.Sources{Ids: make([]string, 9)}}},
		{Query: &pb.Read_Battles{Battles: &pb.Battles{Parties: make([]string, 7)}}},
		{Query: &pb.Read_Geography{Geography: &pb.MapQuery{}}},
	} {
		if _, err := k.call(t, q); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid tool %d: %v", i, err)
		}
	}
	k.r.Job.Kind = bus.Extract
	if _, err := k.call(t, &pb.Read{Query: &pb.Read_State{State: &pb.State{Subjects: []string{"R7"}}}}); !errors.Is(err, ErrInvalid) {
		t.Fatal("extract gained tools")
	}
}

func TestKnowledgeBattleHistory(t *testing.T) {
	k := knowledgeDB(t, bus.Battle, "")
	ctx := t.Context()
	_, err := k.tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,origin,body)
		values (1,2,1,2,now(),'1936-06-01','admin','GB DE R7: бой завершился победой GB.'),
		       (1,3,1,3,now(),'1936-06-01','admin','GB DE R7: сводка комендатуры.'),
		       (1,4,1,4,now(),'1936-06-01','admin','GB DE R7: сводка министерства.'),
		       (1,5,1,5,now(),'1936-06-03','admin','GB DE R7: занят мост.');
		insert into effect_set(game_id,msg_id,rev,generation,input_hash,bundle,effects,unresolved) values
		(1,3,1,1,'h','v','[{"subject":"R7","key":"control","value":"GB","op":"set"}]','[]'),
		(1,4,1,2,'h','v','[{"subject":"R7","key":"control","value":"GB","op":"set"}]','[]')`)
	testkit.Must(t, err)
	w := k.Scenario.Initial()
	w.Facts = append(w.Facts, domain.Fact{Subject: "R7", Key: "defense", Since: "1936-06-01", Ref: "E5.1", Quote: "занят мост"})
	k.snapshot(t, w)
	history := k.page(t, &pb.Read{Query: &pb.Read_Battles{Battles: &pb.Battles{Parties: []string{"GB", "DE"}}}})
	if len(history.Sources) != 2 || !history.Allowed().Check([]string{"E2.1", "E3.1"}) {
		t.Errorf("history does not match public outcomes at the pinned generation: %+v", history)
	}
	state := k.page(t, &pb.Read{Query: &pb.Read_State{State: &pb.State{Subjects: []string{"R7"}}}})
	if state.Allowed()["E5.1"] {
		t.Fatal("backdated effect exposed a future publication")
	}
}

func TestKnowledgePrivateChoice(t *testing.T) {
	k := knowledgeDB(t, bus.NPC, "ES")
	ctx := t.Context()
	_, err := k.tx.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,audience,country_scopes,body,parties)
		values(1,$1,1,'1936-06-01','{}','{ES}','закрытый выбор','{ES,PT}')`, uuid.NewString())
	testkit.Must(t, err)
	q := &pb.Read{Query: &pb.Read_Restrictions{Restrictions: &pb.RestrictedChoice{}}}
	if p := k.page(t, q); len(p.Sources) != 1 {
		t.Fatalf("private choice: %+v", p)
	}
	a, err := k.knowledge.Allowed(ctx, k.tx, k.r)
	testkit.Must(t, err)
	if len(a) != 0 {
		t.Fatal("private choice entered public evidence")
	}
	q.Scope.Grant[0] ^= 1
	if _, err := k.tool(ctx, k.tx, k.r, q); !errors.Is(err, ErrInvalid) {
		t.Fatal("accepted a modified grant")
	}
	k.r.Job.ExpiresAtUnixMs = 1
	if _, err := k.call(t, q); !errors.Is(err, ErrStale) {
		t.Fatal("accepted an expired grant")
	}
}

// The battle digest serves the two bound sides only: their facts and
// reports (with the report status kept), the objects they hold, the
// party-related public posts. Foreign subjects, the training scenario's
// SC.* demo entries and unrelated newest posts never enter.
func TestKnowledgeBattleParticipantDigest(t *testing.T) {
	k := knowledgeDB(t, bus.Battle, "")
	ctx := t.Context()
	row, err := k.registerThread(ctx, k.tx, 30, "GB", "DE")
	testkit.Must(t, err)
	k.r.Meta.Thread = row.Thread
	k.r.Meta.Round = 1
	// The parties come from the frozen round input (s.Battles.Input), never
	// from the mutable battle row: append both sides' вводная, freeze the
	// round and bind the run to the frozen input.
	sent := time.Now()
	testkit.Must(t, k.appendBattleInput(ctx, k.tx, row.Thread, 10, 99234568, "A",
		"Группа A выдвигается к R7 и занимает её.", sent, nil, 0, true, ""))
	testkit.Must(t, k.appendBattleInput(ctx, k.tx, row.Thread, 11, 99234568, "B",
		"Группа B удерживает фронт.", sent, nil, 0, true, ""))
	raw, err := json.Marshal([]map[string]any{
		{"Msg": 10, "Rev": 1, "Side": "A"},
		{"Msg": 11, "Rev": 1, "Side": "B"}})
	testkit.Must(t, err)
	frozen := uuid.NewString()
	_, err = k.tx.Exec(ctx, `insert into frozen values($1,$2,1,$3,'1936-06-02','scenario')`,
		frozen, row.Thread, raw)
	testkit.Must(t, err)
	k.r.Job.InputId = frozen
	_, err = k.tx.Exec(ctx, `update job set input_id=$1 where id=$2`, frozen, k.r.Job.JobId)
	testkit.Must(t, err)
	_, err = k.tx.Exec(ctx, `insert into pub_revision(game_id,msg_id,rev,seq,posted_at,game_day,origin,country,body)
		values (1,2,1,2,now(),'1936-06-01','admin','GB','GB продвинулась к R7'),
		       (1,3,1,3,now(),'1936-06-01','admin','DE','DE удерживает фронт'),
		       (1,4,1,4,now(),'1936-06-01','admin','SU','СУ ведёт манёвры в глубине'),
		       (1,5,1,5,now(),'1936-06-02','admin','GB','GB: заявление о победе не подтверждено')`)
	testkit.Must(t, err)
	w := k.Scenario.Initial()
	w.Facts = append(w.Facts,
		domain.Fact{Subject: "R7", Key: "control", Value: "GB", Ref: "E2.1", Since: "1936-06-01"},
		domain.Fact{Subject: "SC.GB", Key: "policy", Value: "demo", Ref: "SC.GB", Since: "1936-06-01"},
		domain.Fact{Subject: "GB.cabinet", Key: "policy", Value: "demo", Ref: "SC.GB", Since: "1936-06-01"},
		domain.Fact{Subject: "SU.army", Key: "policy", Value: "чужая политика", Ref: "E4.1", Since: "1936-06-01"})
	w.Reports = append(w.Reports,
		domain.Fact{Subject: "GB.plan", Key: "policy", Value: "заявленный план", Ref: "E5.1", Since: "1936-06-02", Status: "report"})
	k.snapshot(t, w)
	c, err := k.public(ctx, k.tx, k.r, "")
	testkit.Must(t, err)
	for _, f := range c.State {
		if strings.HasPrefix(f.Subject, "SC.") || strings.HasPrefix(f.Ref, "SC.") || strings.HasPrefix(f.Subject, "SU.") {
			t.Fatalf("demo or foreign fact in battle state: %+v", f)
		}
	}
	var report *domain.Fact
	for i := range c.State {
		if c.State[i].Subject == "GB.plan" {
			report = &c.State[i]
		}
	}
	if report == nil || report.Status != "report" {
		t.Fatalf("participant report missing or its status lost: %+v", c.State)
	}
	var control *domain.Fact
	for i := range c.State {
		if c.State[i].Subject == "R7" {
			control = &c.State[i]
		}
	}
	if control == nil || control.Value != "GB" {
		t.Fatalf("held object of a party lost: %+v", c.State)
	}
	seen := domain.Allowed{}
	for _, s := range c.Evidence {
		seen[s.ID] = true
	}
	if !seen.Check([]string{"E2.1", "E3.1"}) {
		t.Fatalf("party posts missing from the digest: %v", seen)
	}
	if seen["E4.1"] {
		t.Fatal("unrelated foreign post entered the battle digest")
	}
}
