// Package bus owns the fixed NATS protocol. No subject is constructed from model input.
package bus

import (
	"context"
	"errors"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
	pb "github.com/nrf24l01/rp-political-game-admin/contracts/v1"
	"github.com/nrf24l01/rp-political-game-admin/internal/metrics"
	"log/slog"
	"time"
)

const (
	Jobs       = "AI_JOBS_V1"
	Results    = "AI_RESULTS_V1"
	LLMLog     = "AI_LLMLOG_V1"
	Bundle     = "1936.v1"
	Extract    = pb.Kind_KIND_EXTRACT
	NPC        = pb.Kind_KIND_NPC
	Battle     = pb.Kind_KIND_BATTLE
	Answer     = pb.Kind_KIND_ANSWER
	MaxPayload = 900 << 10
)

var Kinds = []pb.Kind{Extract, NPC, Battle, Answer}
var Name = map[pb.Kind]string{Extract: "extract", NPC: "npc", Battle: "battle", Answer: "answer"}
var JobSubject = map[pb.Kind]string{Extract: "ai.v1.jobs.extract", NPC: "ai.v1.jobs.npc", Battle: "ai.v1.jobs.battle", Answer: "ai.v1.jobs.answer"}
var ResultSubject = map[pb.Kind]string{Extract: "ai.v1.results.extract", NPC: "ai.v1.results.npc"}

type Bus struct {
	NC        *nats.Conn
	JS        js.JetStream
	Consumers map[pb.Kind]js.Consumer
}

func Connect(ctx context.Context, role, url, user, password string) (*Bus, error) {
	nc, err := nats.Connect(url, nats.UserInfo(user, password), nats.CustomInboxPrefix("_INBOX."+role), nats.Name(role),
		nats.MaxReconnects(-1), nats.ReconnectBufSize(0), nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {
			metrics.Error("nats", "async")
			slog.Warn("nats_async_error")
		}),
		nats.DisconnectErrHandler(func(*nats.Conn, error) { metrics.NATSEvents.WithLabelValues("disconnected").Inc() }),
		nats.ReconnectHandler(func(*nats.Conn) { metrics.NATSEvents.WithLabelValues("reconnected").Inc() }))
	if err != nil {
		metrics.Error("nats", "unavailable")
		return nil, err
	}
	j, err := js.New(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	b := &Bus{nc, j, make(map[pb.Kind]js.Consumer)}
	if role == "game" {
		err = b.Setup(ctx, 90*time.Second)
	} else {
		for delay := time.Second; ctx.Err() == nil; delay = min(10*time.Second, 2*delay) {
			for _, k := range Kinds {
				b.Consumers[k], err = j.Consumer(ctx, Jobs, Name[k])
				if err != nil {
					break
				}
			}
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(delay):
			}
		}
	}
	if err != nil {
		nc.Close()
		return nil, err
	}
	return b, nil
}
func (b *Bus) Setup(ctx context.Context, wait time.Duration) error {
	for _, name := range []string{Jobs, Results} {
		subjects, prefix := JobSubject, ""
		if name == Results {
			subjects, prefix = ResultSubject, "result_"
		}
		var list []string
		for _, k := range Kinds {
			if s := subjects[k]; s != "" {
				list = append(list, s)
			}
		}
		stream, err := b.JS.CreateOrUpdateStream(ctx, js.StreamConfig{Name: name, Subjects: list, Retention: js.WorkQueuePolicy, Storage: js.FileStorage, Discard: js.DiscardNew, MaxBytes: 256 << 20, MaxMsgSize: MaxPayload, Duplicates: 2 * time.Minute})
		if err != nil {
			return err
		}
		for k, s := range subjects {
			consumer, err := stream.CreateOrUpdateConsumer(ctx, js.ConsumerConfig{Durable: prefix + Name[k], FilterSubject: s, AckPolicy: js.AckExplicitPolicy, AckWait: wait, MaxAckPending: 8, MaxDeliver: -1})
			if err != nil {
				return err
			}
			if name == Results {
				b.Consumers[k] = consumer
			}
		}
	}
	// The provider HTTP journal: a bounded closed workqueue so journal
	// entries survive a game restart and are removed once acknowledged.
	// The engine publishes with a per-message id, so its limited publish
	// retries deduplicate inside the Duplicates window.
	logStream, err := b.JS.CreateOrUpdateStream(ctx, js.StreamConfig{
		Name:       LLMLog,
		Subjects:   []string{LLMLogSubject},
		Retention:  js.WorkQueuePolicy,
		Storage:    js.FileStorage,
		Discard:    js.DiscardNew,
		MaxBytes:   256 << 20,
		MaxMsgSize: MaxPayload,
		Duplicates: 2 * time.Minute,
	})
	if err != nil {
		return err
	}
	_, err = logStream.CreateOrUpdateConsumer(ctx, js.ConsumerConfig{
		Durable:       "llmlog",
		FilterSubject: LLMLogSubject,
		AckPolicy:     js.AckExplicitPolicy,
		AckWait:       wait,
		MaxDeliver:    8,
		MaxAckPending: 4,
		MaxWaiting:    1,
	})
	return err
}

func (b *Bus) Publish(ctx context.Context, stream, subject, id string, wire []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ack, err := b.JS.Publish(ctx, subject, wire, js.WithMsgID(id), js.WithExpectStream(stream))
	if err != nil {
		return err
	}
	if ack.Stream != stream || ack.Sequence == 0 {
		return errors.New("invalid_ack")
	}
	return nil
}
