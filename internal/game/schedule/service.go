package schedule

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/audit"
	"github.com/nrf24l01/rp-political-game-admin/internal/bus"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/delivery"
	"github.com/nrf24l01/rp-political-game-admin/internal/game/jobs"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"github.com/nrf24l01/rp-political-game-admin/internal/postgres"
)

// Service owns the NPC schedule and prepared posts.
type Service struct {
	Repo       *postgres.Repo
	Jobs       *jobs.Service
	Sender     delivery.Sender
	TZ         string
	Cycles     []string
	Step       time.Duration
	Window     time.Duration
	Now        func() time.Time
	AppendPost func(context.Context, pgx.Tx, int64, string, time.Time) error
}

type SlotPlan struct {
	Day     string
	Cycle   int
	Country string
	Due     time.Time
}

// scheduleSlots is pure so the 26-slot layout can be checked without sleeping.
func ScheduleSlots(loc *time.Location, now time.Time, cycles []string, step time.Duration, codes []string) []SlotPlan {
	day := now.Format("2006-01-02")
	var plans []SlotPlan
	for cycle, start := range cycles {
		h, m, err := parseClock(start)
		if err != nil {
			continue
		}
		base := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, loc)
		for order, code := range codes {
			plans = append(plans, SlotPlan{Day: day, Cycle: cycle, Country: code, Due: base.Add(time.Duration(order) * step)})
		}
	}
	return plans
}

// tickNPC creates due slots. A slot key is local date + cycle + country, so two
// scheduler instances and a restart cannot publish the same slot twice.
func (s *Service) Tick(ctx context.Context) {
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return
	}
	clock := time.Now
	if s.Now != nil {
		clock = s.Now
	}
	now := clock().In(loc)
	// Empty placeholders keep each country's original five-minute offset when a
	// neighbour is paused; the code, not a new ordinal, identifies the slot.
	seeds, err := s.Repo.NPCSeed(ctx, s.Repo.Pool())
	if err != nil {
		metrics.Error("db", "internal")
		return
	}
	var codes []string
	for _, seed := range seeds {
		if seed.Order <= 0 {
			continue
		}
		for len(codes) < seed.Order-1 {
			codes = append(codes, "")
		}
		if seed.Active && seed.Enabled {
			codes = append(codes, seed.Code)
		} else {
			codes = append(codes, "")
		}
	}
	for _, p := range ScheduleSlots(loc, now, s.Cycles, s.Step, codes) {
		if p.Country == "" {
			continue
		}
		if now.Before(p.Due) {
			continue
		}
		if now.After(p.Due.Add(s.Window)) {
			_ = s.Repo.InsertSlot(ctx, s.Repo.Pool(), p.Day, p.Cycle, p.Country, p.Due, "missed")
			continue
		}
		if err := s.Repo.InsertSlot(ctx, s.Repo.Pool(), p.Day, p.Cycle, p.Country, p.Due, "waiting"); err != nil {
			metrics.Error("db", "internal")
			slog.Warn("npc_slot_insert_failed", "code", p.Country, "cycle", p.Cycle)
		}
	}
	if err := s.Repo.ExpireWaitingSlots(ctx, s.Repo.Pool(), s.Window.Seconds()); err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_missed_update_failed")
	}
	if err := s.Repo.CancelDisabledSlots(ctx, s.Repo.Pool()); err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_cancel_disabled_failed")
	}
	s.StartSlots(ctx)
	s.PublishPrepared(ctx)
}

func parseClock(v string) (int, int, error) {
	var h, m int
	_, err := fmt.Sscanf(v, "%d:%d", &h, &m)
	return h, m, err
}

func (s *Service) StartSlots(ctx context.Context) {
	enabled, err := s.Repo.ScheduleEnabled(ctx, s.Repo.Pool())
	if err != nil || !enabled {
		return
	}
	err = s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		state, err := s.Repo.State(ctx, tx)
		if err != nil {
			return err
		}
		slots, err := s.Repo.DueSlots(ctx, tx, s.Window.Seconds())
		if err != nil {
			return err
		}
		for _, slot := range slots {
			country, err := s.Repo.NPCCountryState(ctx, tx, slot.Country, true)
			if err != nil || country.Player != nil || country.Order == nil || !country.NPCEnabled {
				if err := s.Repo.CancelSlot(ctx, tx, slot.Day, slot.Cycle, slot.Country); err != nil {
					metrics.Error("db", "internal")
					slog.Warn("npc_slot_cancel_failed")
				}
				continue
			}
			generation, err := s.Repo.ActivateSlot(ctx, tx, slot.Day, slot.Cycle, slot.Country)
			if err != nil {
				return err
			}
			dedup := fmt.Sprintf("npc:%s:%d:%s", slot.Day, slot.Cycle, slot.Country)
			job, err := s.Jobs.Enqueue(ctx, tx, bus.NPC, dedup, generation,
				&pb.Versions{Snapshot: uint64(state.Head), AccessRevision: uint64(state.AccessRevision), ConfigRevision: uint64(state.ConfigRevision)},
				jobs.Meta{Country: slot.Country, Day: state.Day, Thread: state.Events}, time.Now().Add(30*time.Minute))
			if err != nil {
				return err
			}
			if err := s.Repo.SetSlotJob(ctx, tx, slot.Day, slot.Cycle, slot.Country, job.JobId); err != nil {
				return err
			}
			audit.NPC(slot.Day, slot.Cycle, slot.Country, "scheduled", job.JobId, int(generation), "")
		}
		return nil
	})
	if err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_schedule_failed", "code", "transaction")
	}
}

// publishPrepared rechecks versions and ownership, claims one sending slot, then
// sends outside the transaction. The real Telegram message becomes the source.
func (s *Service) PublishPrepared(ctx context.Context) {
	next, err := s.Repo.NextPreparedNPC(ctx, s.Repo.Pool())
	if err != nil {
		return
	}
	jobID, text, thread, chat := next.JobID, next.Text, next.Thread, next.Chat
	claimed := false
	err = s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		lastPost, err := s.Repo.LastPostAt(ctx, tx)
		if err != nil {
			return err
		}
		if lastPost != nil && time.Since(*lastPost) < 5*time.Minute {
			return nil
		}
		state, err := s.Repo.State(ctx, tx)
		if err != nil {
			return err
		}
		country, status, snapshot, expAccess, expConfig, err := s.Repo.InputDeliveryState(ctx, tx, jobID)
		if err != nil || status != "prepared" || snapshot != state.Head || expAccess != state.AccessRevision || expConfig != state.ConfigRevision {
			_ = s.Repo.CancelSlotAndDeliveryByJob(ctx, tx, jobID)
			return nil
		}
		free, err := s.Repo.NPCCountryState(ctx, tx, country, false)
		if err != nil || free.Player != nil || !free.Active || free.Order == nil || !free.NPCEnabled {
			_ = s.Repo.SupersedeNPCDelivery(ctx, tx, jobID)
			return nil
		}
		ok, err := s.Repo.ClaimPreparedNPC(ctx, tx, jobID)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		claimed = true
		audit.NPC(state.Day, 0, country, "sending", jobID, 0, "")
		return nil
	})
	if err != nil || !claimed {
		return
	}
	metrics.NPCPosts.WithLabelValues("sending").Inc()
	msgID, rejected, err := s.Sender.Send(ctx, chat, thread, 0, 0, text)
	if err != nil {
		metrics.NPCPosts.WithLabelValues("failed").Inc()
		status := "unknown"
		jobStatus := "unknown"
		if rejected {
			status = "failed"
			jobStatus = "failed"
		}
		if status == "unknown" {
			metrics.Error("delivery", "unknown_delivery")
		} else {
			metrics.Error("delivery", "rejected")
		}
		audit.Delivery(jobID, "npc", status, 1, nil)
		_ = s.Repo.MarkNPCDelivery(ctx, s.Repo.Pool(), jobID, status, jobStatus)
		return
	}
	metrics.NPCPosts.WithLabelValues("sent").Inc()
	audit.NPC("", 0, "", "published", jobID, 0, "")
	err = s.Repo.InTx(ctx, func(tx pgx.Tx) error {
		if err := s.AppendPost(ctx, tx, msgID, text, time.Now()); err != nil {
			return err
		}
		return s.Repo.CompleteNPCDelivery(ctx, tx, jobID, msgID)
	})
	if err != nil {
		metrics.Error("db", "internal")
		slog.Warn("npc_publish_commit_failed", "code", "commit")
	}
}
