// Package metrics exposes bounded technical metrics. No message text, names,
// secrets, draft bodies, model arguments or credentials may be used as labels.
package metrics

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var Registry = prometheus.NewRegistry()

var (
	BuildInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "rp_admin_build_info", Help: "Build metadata (labels contain no secrets).",
	}, []string{"role", "version"})

	TelegramUpdates = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_telegram_updates_total", Help: "Telegram updates by outcome.",
	}, []string{"result"})
	TelegramIntents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_telegram_intents_total", Help: "Recoverable reply intents by outcome.",
	}, []string{"result"})
	Messages = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_messages_total", Help: "Public revisions recorded by origin and event.",
	}, []string{"origin", "event"})
	JobsEnqueued = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_jobs_enqueued_total", Help: "Jobs written to the outbox by kind.",
	}, []string{"kind"})
	JobsTerminal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_jobs_terminal_total", Help: "Jobs reaching a terminal state by kind, status and code.",
	}, []string{"kind", "status", "code"})
	Deliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_deliveries_total", Help: "Telegram deliveries by mode and result.",
	}, []string{"mode", "result"})
	NPCPosts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_npc_posts_total", Help: "Prepared NPC posts by result.",
	}, []string{"result"})
	BattleRounds = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_battle_rounds_total", Help: "Battle round lifecycle events.",
	}, []string{"event"})
	Secrets = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_secrets_total", Help: "Restricted note lifecycle events.",
	}, []string{"event"})
	Questions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_questions_total", Help: "Question lifecycle events.",
	}, []string{"event"})
	QuestionLatency = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "rp_admin_question_latency_seconds",
		Help:    "Time from /ask to private answer delivery.",
		Buckets: []float64{1, 2, 5, 10, 20, 30, 60, 120, 300},
	})
	ImportMessages = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_import_messages_total", Help: "Imported scenario messages by result.",
	}, []string{"result"})
	OutboxPublishFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_outbox_publish_failures_total", Help: "Outbox publish attempts that had to be deferred.",
	}, []string{"kind"})
	NATSEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_nats_events_total", Help: "Broker connection events.",
	}, []string{"event"})
	ExtractPartial = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rp_admin_extract_partial_total", Help: "Extractions accepted with unresolved fragments.",
	})
	CorrectionsApplied = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rp_admin_corrections_applied_total", Help: "Interpretation corrections applied to history.",
	})

	LLMCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_calls_total", Help: "Model calls by stage and result.",
	}, []string{"stage", "result"})
	LLMDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "rp_admin_llm_duration_seconds",
		Help:    "Model call duration by stage.",
		Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 45, 60, 90, 120, 180, 240},
	}, []string{"stage"})
	LLMTokens = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_tokens_total", Help: "Model tokens by stage and kind.",
	}, []string{"stage", "kind"})
	LLMRepairs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_repairs_total", Help: "Semantic repairs by stage and result.",
	}, []string{"stage", "result"})
	LLMToolCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_tool_calls_total", Help: "Tool calls requested by the model.",
	}, []string{"stage", "tool", "result"})
	LLMFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_failures_total", Help: "Stage failures by stage and code.",
	}, []string{"stage", "code"})
	LLMCost = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_cost_usd_total", Help: "Model cost in USD by stage and event kind.",
	}, []string{"stage", "kind"})
	LLMCostOverall = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rp_admin_llm_cost_usd_overall_total", Help: "Total model cost in USD.",
	})
	LLMCostSource = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_cost_source_total", Help: "Where the recorded cost came from.",
	}, []string{"source"})
	Errors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_errors_total", Help: "Errors by component and bounded code.",
	}, []string{"component", "code"})
	LLMReviewIssues = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_llm_review_issues_total", Help: "Review issues by task and code.",
	}, []string{"task", "code"})
	LLMContextBytes = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "rp_admin_llm_context_bytes",
		Help:    "System plus user prompt size per stage.",
		Buckets: []float64{1024, 4096, 16384, 65536, 262144, 1048576},
	}, []string{"stage"})
	LLMInflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "rp_admin_llm_inflight", Help: "Model stages currently executing.",
	}, []string{"stage"})
	LLMStageDeadline = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "rp_admin_llm_stage_deadline_seconds", Help: "Configured stage deadline.",
	}, []string{"stage"})
	ModelInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "rp_admin_llm_model_info", Help: "Configured model (labels contain no credentials).",
	}, []string{"model", "endpoint"})

	WorkerAcks = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "rp_admin_worker_ack_total", Help: "Engine JetStream acknowledgements by kind and result.",
	}, []string{"kind", "result"})
)

func init() {
	Registry.MustRegister(
		BuildInfo,
		TelegramUpdates, TelegramIntents, Messages, JobsEnqueued, JobsTerminal, Deliveries, NPCPosts,
		BattleRounds, Secrets, Questions, QuestionLatency, ImportMessages,
		OutboxPublishFailures, NATSEvents, ExtractPartial, CorrectionsApplied,
		LLMCalls, LLMDuration, LLMTokens, LLMRepairs, LLMToolCalls, LLMFailures,
		LLMCost, LLMCostOverall, LLMCostSource, Errors,
		LLMReviewIssues, LLMContextBytes, LLMInflight, LLMStageDeadline, ModelInfo,
		WorkerAcks,
	)
	Registry.MustRegister(collectors.NewGoCollector())
	Registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

func Handler() http.Handler {
	return promhttp.HandlerFor(Registry, promhttp.HandlerOpts{EnableOpenMetrics: true})
}

// Error records a bounded technical error. Components and codes are an
// allowlist; message text, arguments and identifiers must never be labels.
func Error(component, code string) {
	if !knownComponent[component] {
		component = "other"
	}
	if !knownCode[code] {
		code = "internal"
	}
	Errors.WithLabelValues(component, code).Inc()
}

var knownComponent = map[string]bool{
	"game": true, "engine": true, "telegram": true, "nats": true, "db": true,
	"llm": true, "delivery": true, "job": true, "protocol": true, "other": true,
}

var knownCode = map[string]bool{
	"internal": true, "unavailable": true, "timeout": true, "rejected": true,
	"forbidden": true, "invalid": true, "stale": true, "provider": true,
	"publish": true, "scrape": true, "not_found": true, "rate_limit": true,
	"unknown_delivery": true, "migrate": true, "invalid_job": true, "gateway": true,
}

type stageKey struct{}

// WithStage carries the pipeline stage to the HTTP transport without exposing it
// to the model or to logs.
func WithStage(ctx context.Context, stage string) context.Context {
	return context.WithValue(ctx, stageKey{}, stage)
}

// Stage returns the current stage or "unknown".
func Stage(ctx context.Context) string {
	if v, ok := ctx.Value(stageKey{}).(string); ok && v != "" {
		return v
	}
	return "unknown"
}

// RecordCost stores one model call cost. It prefers the provider-reported cost
// and falls back to the explicit per-1M-token tariff of this process. There is
// no mutable package-level tariff.
func RecordCost(stage string, promptTokens, completionTokens int, actual, inputPer1M, outputPer1M float64) {
	kind := stageKind(stage)
	if actual > 0 {
		LLMCost.WithLabelValues(stage, kind).Add(actual)
		LLMCostOverall.Add(actual)
		LLMCostSource.WithLabelValues("provider").Inc()
		return
	}
	if inputPer1M <= 0 && outputPer1M <= 0 {
		LLMCostSource.WithLabelValues("unknown").Inc()
		return
	}
	cost := float64(promptTokens)/1e6*inputPer1M + float64(completionTokens)/1e6*outputPer1M
	LLMCost.WithLabelValues(stage, kind).Add(cost)
	LLMCostOverall.Add(cost)
	LLMCostSource.WithLabelValues("tariff").Inc()
}

func stageKind(stage string) string {
	switch {
	case stage == "extract":
		return "extract"
	case strings.HasPrefix(stage, "npc"):
		return "npc"
	case stage == "battle":
		return "battle"
	case stage == "answer":
		return "answer"
	case stage == "review":
		return "review"
	}
	return "other"
}

// JobStat is one (kind,status) aggregate.
type JobStat struct {
	Kind, Status  string
	Count         int64
	OldestSeconds float64
}

// SlotStat is one NPC slot status aggregate.
type SlotStat struct {
	Status string
	Count  int64
}

// ProjectStats is collected from Game's database at scrape time.
type ProjectStats struct {
	Head, Ready        float64
	Jobs               []JobStat
	Slots              []SlotStat
	Battles            []SlotStat
	Deliveries         []SlotStat
	Revisions          []SlotStat
	OutboxPending      float64
	OutboxOldest       float64
	Corrections        float64
	ActiveSecrets      float64
	DisabledSecrets    float64
	PendingQuestions   float64
	OldestQuestion     float64
	ThreadBuffer       float64
	UnknownDeliveries  float64
	AcceptedResults    float64
	ActiveAttempts     float64
	ConfigRevision     float64
	AccessRevision     float64
	SnapshotAgeSeconds float64
	VoidedRevisions    float64
}

var (
	statsOnce sync.Once
	statsFn   func(context.Context) (ProjectStats, error)
)

// RegisterProjectStats wires a scraper. It must be called once by Game.
func RegisterProjectStats(fn func(context.Context) (ProjectStats, error)) {
	statsOnce.Do(func() {
		statsFn = fn
		Registry.MustRegister(&projectCollector{})
	})
}

type projectCollector struct{}

func desc(name, help string, labels []string) *prometheus.Desc {
	return prometheus.NewDesc(name, help, labels, nil)
}

var (
	descHead     = desc("rp_admin_projection_head", "Last recorded public change.", nil)
	descReady    = desc("rp_admin_projection_ready", "Last fully assembled projection.", nil)
	descLag      = desc("rp_admin_projection_lag", "head minus ready.", nil)
	descJobs     = desc("rp_admin_jobs", "Jobs by kind and status.", []string{"kind", "status"})
	descJobAge   = desc("rp_admin_job_oldest_age_seconds", "Age of oldest job by kind and status.", []string{"kind", "status"})
	descSlots    = desc("rp_admin_npc_slots", "NPC slots by status.", []string{"status"})
	descBattles  = desc("rp_admin_battles", "Battles by status.", []string{"status"})
	descDelivery = desc("rp_admin_deliveries", "Deliveries by status.", []string{"status"})
	descRevs     = desc("rp_admin_public_revisions", "Latest public revisions by origin.", []string{"origin"})
	descDBUp     = desc("rp_admin_db_up", "Database scrape succeeded.", nil)
	descGauges   = map[string]*prometheus.Desc{
		"outbox_pending":     desc("rp_admin_outbox_pending", "Unpublished outbox rows.", nil),
		"outbox_oldest":      desc("rp_admin_outbox_oldest_age_seconds", "Age of oldest unpublished outbox row.", nil),
		"corrections":        desc("rp_admin_corrections_stored", "Stored interpretation corrections.", nil),
		"active_secrets":     desc("rp_admin_active_secrets", "Active restricted notes.", nil),
		"disabled_secrets":   desc("rp_admin_disabled_secrets", "Disabled restricted notes.", nil),
		"pending_questions":  desc("rp_admin_pending_questions", "Temporary questions awaiting an answer.", nil),
		"oldest_question":    desc("rp_admin_oldest_question_age_seconds", "Age of oldest pending question.", nil),
		"thread_buffer":      desc("rp_admin_thread_buffer_rows", "Messages in the temporary topic buffer.", nil),
		"unknown_deliveries": desc("rp_admin_unknown_deliveries", "Deliveries with unknown outcome.", nil),
		"accepted_results":   desc("rp_admin_accepted_results", "Accepted result inbox rows.", nil),
		"active_attempts":    desc("rp_admin_active_attempts", "Jobs with an active attempt.", nil),
		"config_revision":    desc("rp_admin_config_revision", "Game configuration revision.", nil),
		"access_revision":    desc("rp_admin_access_revision", "Game access revision.", nil),
		"snapshot_age":       desc("rp_admin_snapshot_age_seconds", "Age of the latest projection snapshot.", nil),
		"voided_revisions":   desc("rp_admin_voided_revisions", "Voided public revisions.", nil),
	}
)

func (projectCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- descDBUp
	ch <- descHead
	ch <- descReady
	ch <- descLag
	ch <- descJobs
	ch <- descJobAge
	ch <- descSlots
	ch <- descBattles
	ch <- descDelivery
	ch <- descRevs
	for _, d := range descGauges {
		ch <- d
	}
}

func (projectCollector) Collect(ch chan<- prometheus.Metric) {
	if statsFn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, err := statsFn(ctx)
	if err != nil {
		Error("db", "scrape")
		ch <- prometheus.MustNewConstMetric(descDBUp, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(descDBUp, prometheus.GaugeValue, 1)
	ch <- prometheus.MustNewConstMetric(descHead, prometheus.GaugeValue, s.Head)
	ch <- prometheus.MustNewConstMetric(descReady, prometheus.GaugeValue, s.Ready)
	ch <- prometheus.MustNewConstMetric(descLag, prometheus.GaugeValue, s.Head-s.Ready)
	for _, j := range s.Jobs {
		ch <- prometheus.MustNewConstMetric(descJobs, prometheus.GaugeValue, float64(j.Count), j.Kind, j.Status)
		ch <- prometheus.MustNewConstMetric(descJobAge, prometheus.GaugeValue, j.OldestSeconds, j.Kind, j.Status)
	}
	for _, sl := range s.Slots {
		ch <- prometheus.MustNewConstMetric(descSlots, prometheus.GaugeValue, float64(sl.Count), sl.Status)
	}
	for _, b := range s.Battles {
		ch <- prometheus.MustNewConstMetric(descBattles, prometheus.GaugeValue, float64(b.Count), b.Status)
	}
	for _, d := range s.Deliveries {
		ch <- prometheus.MustNewConstMetric(descDelivery, prometheus.GaugeValue, float64(d.Count), d.Status)
	}
	for _, r := range s.Revisions {
		ch <- prometheus.MustNewConstMetric(descRevs, prometheus.GaugeValue, float64(r.Count), r.Status)
	}
	gauges := map[string]float64{
		"outbox_pending":     s.OutboxPending,
		"outbox_oldest":      s.OutboxOldest,
		"corrections":        s.Corrections,
		"active_secrets":     s.ActiveSecrets,
		"disabled_secrets":   s.DisabledSecrets,
		"pending_questions":  s.PendingQuestions,
		"oldest_question":    s.OldestQuestion,
		"thread_buffer":      s.ThreadBuffer,
		"unknown_deliveries": s.UnknownDeliveries,
		"accepted_results":   s.AcceptedResults,
		"active_attempts":    s.ActiveAttempts,
		"config_revision":    s.ConfigRevision,
		"access_revision":    s.AccessRevision,
		"snapshot_age":       s.SnapshotAgeSeconds,
		"voided_revisions":   s.VoidedRevisions,
	}
	for key, value := range gauges {
		ch <- prometheus.MustNewConstMetric(descGauges[key], prometheus.GaugeValue, value)
	}
}

// WithTask carries the pipeline task (extract, npc, battle, answer, review,
// sandbox) next to the stage for the LLM call journal.
func WithTask(ctx context.Context, task string) context.Context {
	return context.WithValue(ctx, taskKey{}, task)
}

// Task returns the current task or "other".
func Task(ctx context.Context) string {
	if v, ok := ctx.Value(taskKey{}).(string); ok && v != "" {
		return v
	}
	return "other"
}

type taskKey struct{}
