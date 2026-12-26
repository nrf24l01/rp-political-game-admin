package game

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
	menus "github.com/nrf24l01/rp-political-game-admin/internal/telegram/views"
)

type slotPlan struct {
	Day     string
	Cycle   int
	Country string
	Due     time.Time
}

// scheduleSlots is pure so the 26-slot layout can be checked without sleeping.
func scheduleSlots(loc *time.Location, now time.Time, cycles []string, step time.Duration, codes []string) []slotPlan {
	day := now.Format("2006-01-02")
	var plans []slotPlan
	for cycle, start := range cycles {
		h, m, err := parseClock(start)
		if err != nil {
			continue
		}
		base := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, loc)
		for order, code := range codes {
			plans = append(plans, slotPlan{Day: day, Cycle: cycle, Country: code, Due: base.Add(time.Duration(order) * step)})
		}
	}
	return plans
}

// tickNPC creates due slots. A slot key is local date + cycle + country, so two
// scheduler instances and a restart cannot publish the same slot twice.
func (g *Game) tickNPC(ctx context.Context) {
	loc, err := time.LoadLocation(g.Config.TZ)
	if err != nil {
		return
	}
	clock := time.Now
	if g.Now != nil {
		clock = g.Now
	}
	now := clock().In(loc)
	// Empty placeholders keep each country's original five-minute offset when a
	// neighbour is paused; the code, not a new ordinal, identifies the slot.
	rows, err := g.DB.Query(ctx, `select code,npc_order,active,npc_enabled from country where game_id=1 and player_id is null and npc_order is not null order by npc_order`)
	if err != nil {
		return
	}
	var codes []string
	for rows.Next() {
		var code string
		var order int
		var active, enabled bool
		if rows.Scan(&code, &order, &active, &enabled) == nil && order > 0 {
			for len(codes) < order-1 {
				codes = append(codes, "")
			}
			if active && enabled {
				codes = append(codes, code)
			} else {
				codes = append(codes, "")
			}
		}
	}
	rows.Close()
	for _, p := range scheduleSlots(loc, now, g.Config.Cycles, g.Config.Step, codes) {
		if p.Country == "" {
			continue
		}
		if now.Before(p.Due) {
			continue
		}
		if now.After(p.Due.Add(g.Config.Window)) {
			_, _ = g.DB.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status)
				values(1,$1,$2,$3,$4,'missed') on conflict do nothing`, p.Day, p.Cycle, p.Country, p.Due)
			continue
		}
		if _, err := g.DB.Exec(ctx, `insert into npc_slot(game_id,local_day,cycle,country_code,due_at,status)
			values(1,$1,$2,$3,$4,'waiting') on conflict do nothing`, p.Day, p.Cycle, p.Country, p.Due); err != nil {
			metrics.Error("db", "internal")
			slog.Warn("npc_slot_insert_failed", "code", p.Country, "cycle", p.Cycle)
		}
	}
	if _, err := g.DB.Exec(ctx, `update npc_slot set status='missed' where game_id=1 and status='waiting' and due_at < now() - make_interval(secs => $1)`, g.Config.Window.Seconds()); err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_missed_update_failed")
	}
	if _, err := g.DB.Exec(ctx, `update npc_slot s set status='cancelled' where s.game_id=1 and s.status='waiting'
		and exists (select 1 from country c where c.game_id=s.game_id and c.code=s.country_code
			and (c.player_id is not null or not c.npc_enabled or c.npc_order is null))`); err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_cancel_disabled_failed")
	}
	g.startSlots(ctx)
	g.publishPrepared(ctx)
}

func parseClock(v string) (int, int, error) {
	var h, m int
	_, err := fmt.Sscanf(v, "%d:%d", &h, &m)
	return h, m, err
}

func (g *Game) startSlots(ctx context.Context) {
	var enabled bool
	if err := g.DB.QueryRow(ctx, `select enabled_at is not null from game where id=1`).Scan(&enabled); err != nil || !enabled {
		return
	}
	err := g.transaction(ctx, func(tx pgx.Tx) error {
		var day, thread string
		_ = tx.QueryRow(ctx, `select game_day::text from game where id=1`).Scan(&day)
		var threadID int64
		if err := tx.QueryRow(ctx, `select events_thread from game where id=1`).Scan(&threadID); err != nil {
			return err
		}
		_ = thread
		rows, err := tx.Query(ctx, `select local_day::text,cycle,country_code from npc_slot s
			where game_id=1 and status='waiting' and due_at<=now() and due_at>now()-make_interval(secs => $1)
			and exists (select 1 from country c where c.game_id=s.game_id and c.code=s.country_code and c.active and c.npc_enabled and c.player_id is null and c.npc_order is not null)
			for update skip locked limit 1`, g.Config.Window.Seconds())
		if err != nil {
			return err
		}
		var slots []struct {
			day     string
			cycle   int
			country string
		}
		for rows.Next() {
			var s struct {
				day     string
				cycle   int
				country string
			}
			if err := rows.Scan(&s.day, &s.cycle, &s.country); err != nil {
				rows.Close()
				return err
			}
			slots = append(slots, s)
		}
		rows.Close()
		for _, s := range slots {
			var player *int64
			var npcOrder *int
			var npcEnabled bool
			if err := tx.QueryRow(ctx, `select player_id,npc_order,npc_enabled from country where game_id=1 and code=$1 and active`, s.country).Scan(&player, &npcOrder, &npcEnabled); err != nil || player != nil || npcOrder == nil || !npcEnabled {
				_, _ = tx.Exec(ctx, `update npc_slot set status='cancelled' where game_id=1 and local_day=$1 and cycle=$2 and country_code=$3`, s.day, s.cycle, s.country)
				continue
			}
			var head, access, config int64
			if err := tx.QueryRow(ctx, `select head,access_revision,config_revision from game where id=1`).Scan(&head, &access, &config); err != nil {
				return err
			}
			var generation int64
			if err := tx.QueryRow(ctx, `update npc_slot set status='active',generation=generation+1
				where game_id=1 and local_day=$1 and cycle=$2 and country_code=$3 returning generation`, s.day, s.cycle, s.country).Scan(&generation); err != nil {
				return err
			}
			dedup := fmt.Sprintf("npc:%s:%d:%s", s.day, s.cycle, s.country)
			job, err := enqueue(ctx, tx, bus.NPC, dedup, generation, &pb.Versions{Snapshot: uint64(head), AccessRevision: uint64(access), ConfigRevision: uint64(config)}, Meta{Country: s.country, Day: day, Thread: threadID}, time.Now().Add(30*time.Minute))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `update npc_slot set job_id=$4 where game_id=1 and local_day=$1 and cycle=$2 and country_code=$3`, s.day, s.cycle, s.country, job.JobId); err != nil {
				return err
			}
			audit.NPC(s.day, s.cycle, s.country, "scheduled", job.JobId, int(generation), "")
		}
		return nil
	})
	_ = err
}

// publishPrepared rechecks versions and ownership, claims one sending slot, then
// sends outside the transaction. The real Telegram message becomes the source.
func (g *Game) publishPrepared(ctx context.Context) {
	var jobID, text string
	var thread, chat int64
	err := g.DB.QueryRow(ctx, `select d.job_id,d.public_text,g.events_thread,g.tg_chat from delivery d
		join job j on j.id=d.job_id join game g on g.id=1
		where d.mode='npc' and d.status='prepared' and j.status='accepted' order by d.job_id limit 1`).Scan(&jobID, &text, &thread, &chat)
	if err != nil {
		return
	}
	claimed := false
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		var lastPost *time.Time
		if err := tx.QueryRow(ctx, `select last_post from game where id=1`).Scan(&lastPost); err != nil {
			return err
		}
		if lastPost != nil && time.Since(*lastPost) < 5*time.Minute {
			return nil
		}
		var day string
		var head, access, config int64
		if err := tx.QueryRow(ctx, `select game_day::text,head,access_revision,config_revision from game where id=1`).Scan(&day, &head, &access, &config); err != nil {
			return err
		}
		var country string
		var status string
		var snapshot int64
		var expAccess, expConfig int64
		err := tx.QueryRow(ctx, `select s.country_code,s.status,coalesce((j.expected->>'snapshot')::bigint,0),coalesce((j.expected->>'access_revision')::bigint,0),coalesce((j.expected->>'config_revision')::bigint,0)
			from npc_slot s join job j on j.id=s.job_id where j.id=$1`, jobID).Scan(&country, &status, &snapshot, &expAccess, &expConfig)
		if err != nil || status != "prepared" || snapshot != head || expAccess != access || expConfig != config {
			_, _ = tx.Exec(ctx, `update npc_slot set status='cancelled' where job_id=$1`, jobID)
			_, _ = tx.Exec(ctx, `update delivery set status='superseded' where job_id=$1 and status='prepared'`, jobID)
			_, _ = tx.Exec(ctx, `update job set status='superseded',error_code='stale',updated_at=now() where id=$1 and status='accepted'`, jobID)
			return nil
		}
		var player *int64
		var active, npcEnabled bool
		var npcOrder *int
		if err := tx.QueryRow(ctx, `select player_id,active,npc_order,npc_enabled from country where game_id=1 and code=$1`, country).Scan(&player, &active, &npcOrder, &npcEnabled); err != nil || player != nil || !active || npcOrder == nil || !npcEnabled {
			_, _ = tx.Exec(ctx, `update npc_slot set status='cancelled' where job_id=$1`, jobID)
			_, _ = tx.Exec(ctx, `update delivery set status='superseded' where job_id=$1`, jobID)
			_, _ = tx.Exec(ctx, `update job set status='superseded',error_code='stale',updated_at=now() where id=$1`, jobID)
			return nil
		}
		tag, err := tx.Exec(ctx, `update delivery set status='sending',started_at=now() where job_id=$1 and status='prepared'`, jobID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `update npc_slot set status='sending' where job_id=$1 and status='prepared'`, jobID); err != nil {
			// A concurrent publication holds the single-sender unique index.
			return err
		}
		claimed = true
		audit.NPC(day, 0, country, "sending", jobID, 0, "")
		return nil
	})
	if err != nil || !claimed {
		return
	}
	metrics.NPCPosts.WithLabelValues("sending").Inc()
	msg, err := g.Messenger.Send(ctx, telegram.Out{Chat: chat, Thread: thread, Text: text})
	if err != nil {
		metrics.NPCPosts.WithLabelValues("failed").Inc()
		status := "unknown"
		jobStatus := "unknown"
		if errors.Is(err, telegram.ErrRejected) {
			status = "failed"
			jobStatus = "failed"
		}
		if status == "unknown" {
			metrics.Error("delivery", "unknown_delivery")
		} else {
			metrics.Error("delivery", "rejected")
		}
		audit.Delivery(jobID, "npc", status, 1, nil)
		_, _ = g.DB.Exec(ctx, `update delivery set status=$2 where job_id=$1`, jobID, status)
		_, _ = g.DB.Exec(ctx, `update npc_slot set status=$2 where job_id=$1`, jobID, status)
		_, _ = g.DB.Exec(ctx, `update job set status=$2,error_code=$3,updated_at=now() where id=$1`, jobID, jobStatus, status)
		return
	}
	metrics.NPCPosts.WithLabelValues("sent").Inc()
	audit.NPC("", 0, "", "published", jobID, 0, "")
	err = g.transaction(ctx, func(tx pgx.Tx) error {
		if err := g.appendPost(ctx, tx, Post{ID: msg.ID, Body: msg.Text, Origin: "npc", Sent: msg.Sent}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update delivery set status='sent',sent_at=now(),tg_msg_ids=array[$2::bigint] where job_id=$1`, jobID, msg.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update npc_slot set status='sent' where job_id=$1`, jobID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `update game set last_post=now() where id=1`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `update job set status='done',updated_at=now() where id=$1`, jobID)
		return err
	})
	if err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_publish_commit_failed", "code", "commit")
	}
}

var _ = menus.Text
