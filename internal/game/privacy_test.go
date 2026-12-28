//go:build integration

package game

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	"github.com/nrf24l01/rp-political-game-admin/internal/testkit"
	"google.golang.org/protobuf/proto"
)

type fakeMessenger struct {
	mu    sync.Mutex
	sent  []telegram.Out
	fail  error
	after int
}
type cancelFunc = func()

func (f *fakeMessenger) Send(_ context.Context, out telegram.Out) (telegram.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil && (f.after == 0 || len(f.sent) >= f.after) {
		return telegram.Message{}, f.fail
	}
	f.sent = append(f.sent, out)
	return telegram.Message{ID: int64(1000 + len(f.sent)), Chat: out.Chat, Thread: out.Thread, Text: out.Text, Sent: time.Now()}, nil
}
func (f *fakeMessenger) React(context.Context, int64, int64, string) error { return nil }
func (f *fakeMessenger) Ack(context.Context, string) error                 { return nil }
func (f *fakeMessenger) GetChatMember(context.Context, int64, int64) (telegram.ChatMember, error) {
	return telegram.ChatMember{}, nil
}

func setup(t *testing.T) (*Game, *bus.Bus) {
	t.Helper()
	p, _ := testkit.Database(t)
	s := testkit.Server(t)
	b := testkit.Connect(t, s.ClientURL(), "game")
	g, err := New(p, b, Config{Admin: 900, BotID: 42, TZ: "UTC", Cycles: []string{"11:00", "19:00"}, Step: 5 * time.Minute, Window: 15 * time.Minute, Buffer: 48 * time.Hour, Scenario: "../../data/scenario.json"})
	if err != nil {
		t.Fatal(err)
	}
	testkit.Must(t, g.Init(t.Context()))
	_, err = p.Exec(t.Context(), `update game set tg_chat=-100, events_thread=10, admin_dm=900 where id=1`)
	testkit.Must(t, err)
	g.SetMessenger(&fakeMessenger{})
	// Test date resolver: the signature date is the current calendar day, so
	// posts keep flowing without the engine model.
	g.dateProbe = func(ctx context.Context, text string) (string, error) {
		var day string
		if err := p.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day); err != nil {
			return "", err
		}
		return day, nil
	}
	return g, b
}

func TestSecretsNeverEnterPublicTools(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	_, err := g.DB.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,audience,country_scopes,body,parties)
		values(1,$1,1,'1936-06-02',array[900,101]::bigint[],array['GB']::text[],'ТЕСТ_СЕКРЕТ_МЕТКА','{}')`, uuid.NewString())
	testkit.Must(t, err)
	var scope *pb.Scope
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		j, err := g.enqueue(ctx, tx, bus.Answer, uuid.NewString(), 1, &pb.Versions{}, Meta{Day: "1936-06-02"}, time.Now().Add(time.Hour))
		if err != nil {
			return err
		}
		r, err := g.Jobs.Load(ctx, tx, j.JobId)
		if err != nil {
			return err
		}
		r.Attempt = uuid.NewString()
		scope = &pb.Scope{JobId: j.JobId, AttemptId: r.Attempt, Grant: g.grant(r)}
		if _, err := tx.Exec(ctx, `update job set status='active',current_attempt=$2 where id=$1`, j.JobId, r.Attempt); err != nil {
			return err
		}
		if _, err := g.tool(ctx, tx, r, &pb.Read{Scope: scope, Query: &pb.Read_Search{Search: &pb.Search{Query: "ТЕСТ_СЕКРЕТ_МЕТКА", Entities: []string{}}}}); err != nil {
			return err
		}
		page, err := g.tool(ctx, tx, r, &pb.Read{Scope: scope, Query: &pb.Read_Sources{Sources: &pb.Sources{Ids: []string{"S1.1"}}}})
		if err != nil || strings.Contains(string(page), "ТЕСТ_СЕКРЕТ_МЕТКА") {
			t.Fatal("closed source leaked")
		}
		return nil
	})
	testkit.Must(t, err)
	reply := g.Jobs.ReadRequest(ctx, &pb.Read{Scope: scope, Query: &pb.Read_Restrictions{Restrictions: &pb.RestrictedChoice{}}})
	if reply.Code != bus.Rejected {
		t.Fatal("ANSWER received restrictions")
	}
}

func TestRevocationInvalidatesAttempt08(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	thread := int64(20)
	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version) values(1,$1,1,1,'GB','DE','open',0)`, thread)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
		values(1,$1,1,5,1,-100,'A','200 человек',now(),5,900)`, thread)
	testkit.Must(t, err)
	var job *pb.Job
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		job, err = g.freezeRound(ctx, tx, thread, 900)
		return err
	})
	testkit.Must(t, err)
	begin := &pb.Begin{Job: job, JobId: job.JobId, AttemptId: uuid.NewString(), StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}
	g.Jobs.Prepare = func(context.Context, pgx.Tx, *Run) ([]byte, error) { return []byte(`{}`), nil }
	reply := g.start(ctx, begin)
	if reply.Code != bus.OK {
		t.Fatalf("begin %v", reply.Code)
	}
	_, err = g.DB.Exec(ctx, `insert into restricted_note(game_id,id,rev,start_day,audience,body,parties,arbiter)
		values(1,$1,1,'1936-06-02',array[900]::bigint[],'закрыто','{GB}',true)`, uuid.NewString())
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `update game set access_revision=access_revision+1`)
	testkit.Must(t, err)
	rec := g.receipt(ctx, job.JobId, begin.AttemptId, "", &pb.Deliver{
		Scope: reply.Scope, Bound: job.Expected, Payload: &pb.Deliver_BattleJson{BattleJson: []byte(`{}`)},
	})
	if rec.Code != bus.Stale {
		t.Fatalf("receipt %v", rec.Code)
	}
	var status string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status from job where id=$1`, job.JobId).Scan(&status))
	if status != "superseded" {
		t.Fatalf("status %s", status)
	}
	for _, out := range g.Messenger.(*fakeMessenger).sent {
		if strings.Contains(out.Text, "нет данных") {
			t.Fatal("stale battle result reached Telegram")
		}
	}
	var delivery int
	_ = g.DB.QueryRow(ctx, `select count(*) from delivery where job_id=$1 and status in ('sent','sending')`, job.JobId).Scan(&delivery)
	if delivery != 0 {
		t.Fatal("stale attempt created a delivery")
	}
}

var battleJSON = []byte(`{"outcome":"insufficient","summary":"нет данных","sides":[
	{"side":"A","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":["E1.1"]},
	{"side":"B","achieved":[],"failed":[],"breakthroughs":[],"losses":[],"refs":[]}],
	"damage":[],"changes":[],"caveats":["нет сведений"],"refs":["E1.1"]}`)

func TestUnknownDeliveryNoRetry07(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	thread := int64(21)
	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version) values(1,$1,1,2,'GB','DE','open',0)`, thread)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
		values(1,$1,1,6,1,-100,'A','200 человек',now(),6,900)`, thread)
	testkit.Must(t, err)
	var job *pb.Job
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		job, err = g.freezeRound(ctx, tx, thread, 900)
		return err
	})
	testkit.Must(t, err)
	begin := &pb.Begin{Job: job, JobId: job.JobId, AttemptId: uuid.NewString(), StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}
	g.Jobs.Prepare = func(context.Context, pgx.Tx, *Run) ([]byte, error) { return []byte(`{}`), nil }
	reply := g.start(ctx, begin)
	if reply.Code != bus.OK {
		t.Fatal("begin refused")
	}
	_, err = g.DB.Exec(ctx, `insert into public_evidence(job_id,attempt_id,source_id) values($1,$2,'E1.1')`, job.JobId, begin.AttemptId)
	testkit.Must(t, err)
	fm := &fakeMessenger{fail: errors.New("network unknown")}
	g.SetMessenger(fm)
	rec := g.receipt(ctx, job.JobId, begin.AttemptId, "", &pb.Deliver{Scope: reply.Scope, Bound: job.Expected, Payload: &pb.Deliver_BattleJson{BattleJson: battleJSON}})
	if rec.Code != bus.Unknown {
		t.Fatalf("receipt %v", rec.Code)
	}
	var status string
	testkit.Must(t, g.DB.QueryRow(ctx, `select status from job where id=$1`, job.JobId).Scan(&status))
	if status != "unknown" {
		t.Fatalf("status %s", status)
	}
	if len(fm.sent) != 0 {
		t.Fatal("unknown send was recorded as sent")
	}
}

func TestNPCCancelOnPlayer20(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	// A fresh game starts with an empty NPC list; enable ES as the host would.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, err := g.setNPCEnabled(ctx, tx, 900, "ES", true)
		return err
	}))
	var head, access, config int64
	testkit.Must(t, g.DB.QueryRow(ctx, `select head,access_revision,config_revision from game where id=1`).Scan(&head, &access, &config))
	var job *pb.Job
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		j, err := g.enqueueWithInput(ctx, tx, bus.NPC, "slot-1", uuid.NewString(), 1, &pb.Versions{Snapshot: uint64(head), AccessRevision: uint64(access), ConfigRevision: uint64(config)}, Meta{Country: "ES", Day: "1936-06-02", Thread: 10}, time.Now().Add(time.Hour))
		if err != nil {
			return err
		}
		job = j
		_, err = tx.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status,job_id,generation)
			values(1,'2026-12-26',0,'ES',now(),'active',$1,1)`, j.JobId)
		return err
	})
	testkit.Must(t, err)
	begin := &pb.Begin{Job: job, JobId: job.JobId, AttemptId: uuid.NewString(), StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}
	g.Jobs.Prepare = func(context.Context, pgx.Tx, *Run) ([]byte, error) { return []byte(`{}`), nil }
	if g.start(ctx, begin).Code != bus.OK {
		t.Fatal("begin")
	}
	_, err = g.DB.Exec(ctx, `update job set status='accepted' where id=$1`, job.JobId)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `update npc_slot set status='prepared' where job_id=$1`, job.JobId)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into delivery(job_id,mode,status,public_text) values($1,'npc','prepared','Испания · тест')`, job.JobId)
	testkit.Must(t, err)
	fm := &fakeMessenger{}
	g.SetMessenger(fm)
	// The player receives the country before the prepared post is sent.
	_, err = g.DB.Exec(ctx, `update country set player_id=101, npc_order=null where game_id=1 and code='ES'`)
	if err != nil {
		// A unique npc_order may fail; clearing it is part of the transfer.
		t.Log("transfer sql:", err)
	}
	g.publishPrepared(ctx)
	if len(fm.sent) != 0 {
		t.Fatal("prepared NPC post survived the player transfer")
	}
	var status string
	_ = g.DB.QueryRow(ctx, `select status from npc_slot where country_code='ES'`).Scan(&status)
	if status != "cancelled" {
		t.Fatalf("slot %s", status)
	}
}

var _ = json.Marshal

func TestNPCPublishHappyPath(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	// A fresh game starts with an empty NPC list; enable ES as the host would.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		_, eerr := g.setNPCEnabled(ctx, tx, 900, "ES", true)
		return eerr
	}))
	_, err := g.DB.Exec(ctx, `update game set enabled_at=now()`)
	testkit.Must(t, err)
	g.Now = func() time.Time { return time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC) }
	_, err = g.DB.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status,generation)
		values(1,'2036-01-01',0,'ES',now(),'waiting',0)`)
	testkit.Must(t, err)
	g.startSlots(ctx)

	var job *pb.Job
	var jobID string
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select id::text,wire from job where kind='npc' limit 1`).Scan(&jobID, &[]byte{})
	})
	testkit.Must(t, err)
	var wire []byte
	testkit.Must(t, g.DB.QueryRow(ctx, `select wire from job where id=$1`, jobID).Scan(&wire))
	job = new(pb.Job)
	testkit.Must(t, proto.Unmarshal(wire, job))
	begin := &pb.Begin{Job: job, JobId: job.JobId, AttemptId: uuid.NewString(), StreamName: bus.Jobs, StreamSequence: 1, DeliveryNo: 1}
	g.Jobs.Prepare = func(context.Context, pgx.Tx, *Run) ([]byte, error) { return []byte(`{}`), nil }
	reply := g.start(ctx, begin)
	if reply.Code != bus.OK {
		t.Fatalf("begin %v", reply.Code)
	}
	_, err = g.DB.Exec(ctx, `insert into public_evidence(job_id,attempt_id,source_id) values($1,$2,'SC.ES')`, job.JobId, begin.AttemptId)
	testkit.Must(t, err)
	res := &pb.PublicResult{
		JobId: job.JobId, AttemptId: begin.AttemptId, ResultId: uuid.NewString(),
		Bound: job.Expected, BundleVersion: bus.Bundle,
		Result: &pb.PublicResult_Npc{Npc: &pb.PublicPost{Text: "Испания · тест", Refs: []string{"SC.ES"}, Thread: "ES.ports", Action: "шаг", Kind: "continue"}},
	}
	testkit.Must(t, g.accept(ctx, res))
	fm := &fakeMessenger{}
	g.SetMessenger(fm)
	var dStatus, sStatus, jStatus string
	_ = g.DB.QueryRow(ctx, `select status from delivery where job_id=$1`, jobID).Scan(&dStatus)
	_ = g.DB.QueryRow(ctx, `select status from npc_slot where job_id=$1`, jobID).Scan(&sStatus)
	_ = g.DB.QueryRow(ctx, `select status from job where id=$1`, jobID).Scan(&jStatus)
	t.Logf("before publish delivery=%s slot=%s job=%s", dStatus, sStatus, jStatus)
	g.publishPrepared(ctx)
	_ = g.DB.QueryRow(ctx, `select status from delivery where job_id=$1`, jobID).Scan(&dStatus)
	_ = g.DB.QueryRow(ctx, `select status from npc_slot where job_id=$1`, jobID).Scan(&sStatus)
	_ = g.DB.QueryRow(ctx, `select status from job where id=$1`, jobID).Scan(&jStatus)
	var posts int
	_ = g.DB.QueryRow(ctx, `select count(*) from pub_revision where origin='npc'`).Scan(&posts)
	t.Logf("after publish delivery=%s slot=%s job=%s posts=%d sent=%d", dStatus, sStatus, jStatus, posts, len(fm.sent))
	if len(fm.sent) != 1 || posts != 1 || jStatus != "done" {
		t.Fatal("npc not published")
	}
}

func TestBattleRerun24(t *testing.T) {
	g, _ := setup(t)
	ctx := t.Context()
	_, err := g.DB.Exec(ctx, `insert into battle(game_id,thread_id,round_no,battle_no,party_a,party_b,status,version) values(1,30,1,3,'GB','DE','open',0)`)
	testkit.Must(t, err)
	_, err = g.DB.Exec(ctx, `insert into battle_input(game_id,thread_id,round_no,msg_id,rev,source_chat,side,body,sent_at,update_id,author_id)
		values(1,30,1,7,1,-100,'A','200 человек',now(),7,900)`)
	testkit.Must(t, err)
	var first *pb.Job
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		first, err = g.freezeRound(ctx, tx, 30, 900)
		return err
	}))
	// A calculation in flight must not be duplicated.
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		if _, err := g.rerunRound(ctx, tx, 30, 900); err == nil || err.Error() != "already_running" {
			t.Fatalf("expected already_running, got %v", err)
		}
		return nil
	}))
	// After unknown/failed delivery a new explicit /resolve creates a new job.
	_, err = g.DB.Exec(ctx, `update job set status='unknown' where id=$1`, first.JobId)
	testkit.Must(t, err)
	var second *pb.Job
	testkit.Must(t, g.transaction(ctx, func(tx pgx.Tx) error {
		second, err = g.rerunRound(ctx, tx, 30, 900)
		return err
	}))
	if second == nil || second.JobId == first.JobId || second.InputId == first.InputId {
		t.Fatalf("rerun reused job: %+v", second)
	}
}
