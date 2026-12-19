package webhook

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

const (
	key    = "APIkey"
	secret = "0123456789abcdef0123456789abcdef"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func fast() Options { return Options{Backoff: 5 * time.Millisecond, Timeout: time.Second} }

func TestDeliverSigned(t *testing.T) {
	v := auth.NewVerifier(auth.MapKeyProvider{key: secret}, 0, time.Second)
	got := make(chan *protocol.WebhookEvent, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != protocol.WebhookContentType {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		if k, err := v.VerifyWebhook(r.Header.Get("Authorization"), body); err != nil || k != key {
			t.Errorf("signature: %v", err)
		}
		var ev protocol.WebhookEvent
		_ = json.Unmarshal(body, &ev)
		got <- &ev
	}))
	defer srv.Close()

	n := New([]string{srv.URL}, key, secret, fast(), quiet)
	defer n.Stop(context.Background())
	n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted, Room: &protocol.Room{Name: "r"}})
	select {
	case ev := <-got:
		if ev.Event != protocol.EventRoomStarted || ev.Room.Name != "r" || len(ev.ID) < 4 || ev.ID[:3] != "EV_" || ev.CreatedAt == 0 {
			t.Fatalf("bad event %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("not delivered")
	}
}

func TestRetriesThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	n := New([]string{srv.URL}, key, secret, fast(), quiet)
	n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted})
	n.Stop(context.Background()) // drains the queue
	if d, f, _ := n.Stats(); d != 1 || f != 0 || calls.Load() != 3 {
		t.Fatalf("delivered=%d failed=%d calls=%d", d, f, calls.Load())
	}
}

func TestGivesUpAndSkipsClientErrors(t *testing.T) {
	var calls5xx, calls4xx atomic.Int32
	s5 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls5xx.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer s5.Close()
	s4 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls4xx.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer s4.Close()
	n := New([]string{s5.URL, s4.URL}, key, secret, fast(), quiet)
	n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted})
	n.Stop(context.Background())
	if calls5xx.Load() != 4 { // first attempt + 3 retries
		t.Fatalf("5xx attempts = %d", calls5xx.Load())
	}
	if calls4xx.Load() != 1 {
		t.Fatalf("4xx attempts = %d", calls4xx.Load())
	}
	if _, f, _ := n.Stats(); f != 2 {
		t.Fatalf("failed = %d", f)
	}
}

func TestQueueFullDrops(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer once.Do(func() { close(release) })
	opts := fast()
	opts.QueueSize = 2
	n := New([]string{srv.URL}, key, secret, opts, quiet)
	for i := 0; i < 10; i++ { // 1 in flight + 2 queued, the rest dropped
		n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted})
		time.Sleep(time.Millisecond)
	}
	if _, _, dropped := n.Stats(); dropped < 7 {
		t.Fatalf("dropped = %d, want >= 7", dropped)
	}
	once.Do(func() { close(release) })
	n.Stop(context.Background())
	// Notify after Stop is a no-op, not a panic.
	n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted})
}

func TestNilNotifier(t *testing.T) {
	var n *Notifier = New(nil, key, secret, Options{}, quiet)
	n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted})
	n.Stop(context.Background())
}
