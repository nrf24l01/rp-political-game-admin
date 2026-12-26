package telegram_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nrf24l01/rp-political-game-admin/internal/telegram/client"
)

func TestPollRetriesFromFirstFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	client := bot(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Offset  int64    `json:"offset"`
			Timeout int      `json:"timeout"`
			Allowed []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/bot"+token+"/getUpdates" || req.Timeout <= 0 ||
			!slices.Contains(req.Allowed, "message") || !slices.Contains(req.Allowed, "edited_message") ||
			!slices.Contains(req.Allowed, "callback_query") {
			t.Errorf("invalid long poll: %+v", req)
		}
		i := calls.Add(1) - 1
		if i >= 3 || req.Offset != []int64{0, 42, 49}[i] {
			t.Errorf("request %d: unexpected offset %d", i, req.Offset)
			cancel()
			return
		}
		if i == 2 {
			cancel()
			return
		}
		var batch []string
		// Filtered update types can leave gaps between successive IDs.
		for _, id := range []int64{41, 47, 48} {
			if id < req.Offset {
				continue
			}
			batch = append(batch, fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"chat":{"type":"private","id":9},"text":"x"}}`, id, id))
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"result":[%s]}`, strings.Join(batch, ","))
	})
	var handled []int64
	err := client.Poll(ctx, func(_ context.Context, u telegram.Update) error {
		handled = append(handled, u.ID)
		if u.ID == 47 && len(handled) == 2 {
			return errors.New("private-marker")
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || !slices.Equal(handled, []int64{41, 47, 47, 48}) || calls.Load() != 3 {
		t.Fatalf("handled %v, calls=%d, err=%v", handled, calls.Load(), err)
	}
}

func TestPollStopsMidBatch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := bot(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"result":[
			{"update_id":1,"message":{"message_id":1,"chat":{"type":"supergroup","id":-5},"forum_topic_created":{"name":"Events"}}},
			{"update_id":2,"message":{"message_id":2,"text":"next"}}]}`)
	})
	var got []telegram.Update
	err := client.Poll(ctx, func(_ context.Context, u telegram.Update) error {
		got = append(got, u)
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(got) != 1 || !got[0].Service || got[0].Topic != "Events" {
		t.Fatalf("unexpected updates %+v err=%v", got, err)
	}
}

func TestPollMessageBoundary(t *testing.T) {
	const batch = `{"ok":true,"result":[
		{"update_id":11,"message":{"message_id":1,"chat":{"id":7,"type":"private"},"from":{"id":7},
			"text":"/reconcile","quote":{"text":"hidden"},"external_reply":{"text":"hidden"},
			"reply_to_message":{"message_id":99,"chat":{"id":7,"type":"private"},"text":"hidden","forum_topic_created":{"name":"hidden"}}}},
		{"update_id":12,"callback_query":{"id":"a","data":"choice","from":{"id":7},
			"message":{"message_id":2,"chat":{"id":7,"type":"private"},"from":{"id":123,"is_bot":true},
				"text":"hidden","reply_to_message":{"message_id":1,"text":"hidden"}}}},
		{"update_id":13,"edited_message":{"message_id":3,"message_thread_id":20,"date":100,"edit_date":101,
			"chat":{"id":-5,"type":"supergroup","title":"Game"},"from":{"id":7},"photo":[{}],"caption":"current",
			"reply_to_message":{"message_id":20,"forum_topic_created":{"name":"Events"}}}},
		{"update_id":14,"message":{"message_id":4,"chat":{"id":-5,"type":"supergroup"},
			"message_thread_id":20,"forum_topic_edited":{"name":"Events 2"}}},
		{"update_id":15,"message":{"message_id":5,"chat":{"id":-5,"type":"group"},"pinned_message":{"text":"hidden"}}},
		{"update_id":16,"message":{"message_id":6,"chat":{"id":-5,"type":"group"},"voice":{"file_id":"hidden"}}},
		{"update_id":17,"message":{"message_id":7,"chat":{"id":-5,"type":"supergroup"},"text":"/status",
			"reply_to_message":{"message_id":98,"chat":{"id":-5,"type":"supergroup"},"forum_topic_edited":{"name":"Renamed"},"text":"hidden"}}},
		{"update_id":18,"message":{"message_id":8,"chat":{"id":-5,"type":"supergroup"},"text":"/reconcile_extra",
			"reply_to_message":{"message_id":98,"chat":{"id":-5,"type":"supergroup"},"text":"hidden"}}},
		{"update_id":19,"message":{"message_id":9,"chat":{"id":-5,"type":"supergroup"},"text":"/reconcile",
			"reply_to_message":{"message_id":98,"chat":{"id":-5,"type":"supergroup"},"from":{"id":999,"is_bot":true},"date":100,"text":"hidden"}}},
		{"update_id":20,"message":{"message_id":10,"message_thread_id":20,"chat":{"id":-5,"type":"supergroup"},
			"text":"/reconcile@GameBot 3","reply_to_message":{"message_id":98,"message_thread_id":20,
				"chat":{"id":-5,"type":"supergroup"},"from":{"id":123,"is_bot":true},"date":100,"edit_date":105,"text":"published",
				"reply_to_message":{"message_id":97,"text":"hidden"},"quote":{"text":"hidden"}}}}
	]}`
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	client := bot(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, batch) })
	var got []telegram.Update
	err := client.Poll(ctx, func(_ context.Context, u telegram.Update) error {
		got = append(got, u)
		if u.ID == 20 || len(got) > 10 {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || len(got) != 10 {
		t.Fatalf("got %d updates, err=%v", len(got), err)
	}
	data, _ := json.Marshal(got)
	if strings.Contains(string(data), "hidden") {
		t.Fatal("previous message or attachment body escaped into update")
	}
	if u := got[0]; !u.Private || u.Text != "/reconcile" || u.User != 7 || u.Target != nil {
		t.Errorf("private message: %+v", u)
	}
	if u := got[1]; !u.Private || u.User != 7 || u.Bot || u.Message.ID != 2 || u.CallbackID != "a" || u.Callback != "choice" {
		t.Errorf("callback: %+v", u)
	}
	want := telegram.Message{ID: 3, Chat: -5, Thread: 20, User: 7, Reply: 20, Text: "current",
		Title: "Game", Topic: "Events", Sent: time.Unix(100, 0).UTC(), Edited: time.Unix(101, 0).UTC()}
	if !reflect.DeepEqual(got[2].Message, want) {
		t.Errorf("edit: %+v", got[2])
	}
	if !got[3].Service || got[3].Topic != "Events 2" || !got[4].Service || !got[5].Unsupported || got[5].Service {
		t.Errorf("service/media classification: %+v", got[3:6])
	}
	if got[6].Reply != 98 || got[6].Topic != "Renamed" || got[6].Target != nil || got[7].Target != nil || got[8].Target != nil {
		t.Error("unsafe reply projection")
	}
	target := telegram.Message{ID: 98, Chat: -5, Thread: 20, User: 123, Bot: true, Sent: time.Unix(100, 0).UTC(),
		Edited: time.Unix(105, 0).UTC(), Text: "published"}
	if !reflect.DeepEqual(got[9].Target, &target) {
		t.Errorf("reconcile target: %+v", got[9].Target)
	}
}
