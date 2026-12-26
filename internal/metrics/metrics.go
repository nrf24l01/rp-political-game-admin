// Package metrics exposes bounded technical metrics. No message text, names,
// secrets, draft bodies or model arguments may be used as labels.
package metrics

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var Registry = prometheus.NewRegistry()

var (
	TelegramUpdates = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_telegram_updates_total", Help: "Telegram updates by outcome.",
	}, []string{"result"})
	Messages = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_messages_total", Help: "Public revisions recorded by origin and event.",
	}, []string{"origin", "event"})
	JobsEnqueued = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_jobs_enqueued_total", Help: "Jobs written to the outbox by kind.",
	}, []string{"kind"})
	Deliveries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_deliveries_total", Help: "Telegram deliveries by mode and result.",
	}, []string{"mode", "result"})
	NPCPosts = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_npc_posts_total", Help: "Prepared NPC posts by result.",
	}, []string{"result"})

	LLMCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_llm_calls_total", Help: "Model calls by stage and result.",
	}, []string{"stage", "result"})
	LLMDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "world1936_llm_duration_seconds",
		Help:    "Model call duration by stage.",
		Buckets: []float64{0.5, 1, 2, 5, 10, 20, 30, 45, 60, 90, 120, 180, 240},
	}, []string{"stage"})
	LLMTokens = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_llm_tokens_total", Help: "Model tokens by stage and kind.",
	}, []string{"stage", "kind"})
	LLMRepairs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_llm_repairs_total", Help: "Semantic repairs by stage and result.",
	}, []string{"stage", "result"})
	LLMToolCalls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "world1936_llm_tool_calls_total", Help: "Tool calls requested by the model.",
	}, []string{"stage", "tool", "result"})
	LLMInflight = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "world1936_llm_inflight", Help: "Model stages currently executing.",
	}, []string{"stage"})
	LLMStageDeadline = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "world1936_llm_stage_deadline_seconds", Help: "Configured stage deadline.",
	}, []string{"stage"})
	ModelInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "world1936_llm_model_info", Help: "Configured model (labels contain no credentials).",
	}, []string{"model", "endpoint"})
)

func init() {
	Registry.MustRegister(
		TelegramUpdates, Messages, JobsEnqueued, Deliveries, NPCPosts,
		LLMCalls, LLMDuration, LLMTokens, LLMRepairs, LLMToolCalls,
		LLMInflight, LLMStageDeadline, ModelInfo,
	)
	Registry.MustRegister(collectors.NewGoCollector())
	Registry.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
}

func Handler() http.Handler {
	return promhttp.HandlerFor(Registry, promhttp.HandlerOpts{EnableOpenMetrics: true})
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
	Head, Ready       float64
	Jobs              []JobStat
	Slots             []SlotStat
	OutboxPending     float64
	Corrections       float64
	ActiveSecrets     float64
	PendingQuestions  float64
	ThreadBuffer      float64
	UnknownDeliveries float64
	AcceptedResults   float64
	ActiveAttempts    float64
	ConfigRevision    float64
	AccessRevision    float64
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

func (projectCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- prometheus.NewDesc("world1936_projection_head", "Last recorded public change.", nil, nil)
	ch <- prometheus.NewDesc("world1936_projection_ready", "Last fully assembled projection.", nil, nil)
	ch <- prometheus.NewDesc("world1936_projection_lag", "head minus ready.", nil, nil)
	ch <- prometheus.NewDesc("world1936_jobs", "Jobs by kind and status.", []string{"kind", "status"}, nil)
	ch <- prometheus.NewDesc("world1936_job_oldest_age_seconds", "Age of oldest job by kind and status.", []string{"kind", "status"}, nil)
	ch <- prometheus.NewDesc("world1936_npc_slots", "NPC slots by status.", []string{"status"}, nil)
	ch <- prometheus.NewDesc("world1936_outbox_pending", "Unpublished outbox rows.", nil, nil)
	ch <- prometheus.NewDesc("world1936_corrections_total", "Stored interpretation corrections.", nil, nil)
	ch <- prometheus.NewDesc("world1936_active_secrets", "Active restricted notes.", nil, nil)
	ch <- prometheus.NewDesc("world1936_pending_questions", "Temporary questions awaiting an answer.", nil, nil)
	ch <- prometheus.NewDesc("world1936_thread_buffer_rows", "Messages in the temporary topic buffer.", nil, nil)
	ch <- prometheus.NewDesc("world1936_unknown_deliveries", "Deliveries with unknown outcome.", nil, nil)
	ch <- prometheus.NewDesc("world1936_accepted_results", "Accepted result inbox rows.", nil, nil)
	ch <- prometheus.NewDesc("world1936_active_attempts", "Jobs with an active attempt.", nil, nil)
	ch <- prometheus.NewDesc("world1936_config_revision", "Game configuration revision.", nil, nil)
	ch <- prometheus.NewDesc("world1936_access_revision", "Game access revision.", nil, nil)
}

func (projectCollector) Collect(ch chan<- prometheus.Metric) {
	if statsFn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, err := statsFn(ctx)
	if err != nil {
		ch <- prometheus.NewInvalidMetric(prometheus.NewDesc("world1936_stats_error", "Scrape failed.", nil, nil), err)
		return
	}
	gauge := func(desc string, value float64) {
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc(desc, desc, nil, nil), prometheus.GaugeValue, value)
	}
	gauge("world1936_projection_head", s.Head)
	gauge("world1936_projection_ready", s.Ready)
	gauge("world1936_projection_lag", s.Head-s.Ready)
	for _, j := range s.Jobs {
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("world1936_jobs", "Jobs", []string{"kind", "status"}, nil), prometheus.GaugeValue, float64(j.Count), j.Kind, j.Status)
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("world1936_job_oldest_age_seconds", "Age", []string{"kind", "status"}, nil), prometheus.GaugeValue, j.OldestSeconds, j.Kind, j.Status)
	}
	for _, sl := range s.Slots {
		ch <- prometheus.MustNewConstMetric(prometheus.NewDesc("world1936_npc_slots", "Slots", []string{"status"}, nil), prometheus.GaugeValue, float64(sl.Count), sl.Status)
	}
	gauge("world1936_outbox_pending", s.OutboxPending)
	gauge("world1936_corrections_total", s.Corrections)
	gauge("world1936_active_secrets", s.ActiveSecrets)
	gauge("world1936_pending_questions", s.PendingQuestions)
	gauge("world1936_thread_buffer_rows", s.ThreadBuffer)
	gauge("world1936_unknown_deliveries", s.UnknownDeliveries)
	gauge("world1936_accepted_results", s.AcceptedResults)
	gauge("world1936_active_attempts", s.ActiveAttempts)
	gauge("world1936_config_revision", s.ConfigRevision)
	gauge("world1936_access_revision", s.AccessRevision)
}
