package ruvyra

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

const (
	testKey    = "APIkey"
	testSecret = "a-test-secret-that-is-long-enough-123"
)

// fakeAPI records the last request and answers with resp (or an error).
type fakeAPI struct {
	path   string
	body   map[string]any
	claims *auth.ClaimGrants
	status int
	resp   any
}

func (f *fakeAPI) handler(t *testing.T) http.Handler {
	v := auth.NewVerifier(auth.MapKeyProvider{testKey: testSecret}, time.Hour, time.Second)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.path = r.URL.Path
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("bad request %s %s", r.Method, r.Header.Get("Content-Type"))
		}
		_, c, err := v.Verify(r.Header.Get("Authorization"))
		if err != nil {
			t.Errorf("token: %v", err)
		}
		f.claims = c
		data, _ := io.ReadAll(r.Body)
		f.body = map[string]any{}
		_ = json.Unmarshal(data, &f.body)
		if f.status != 0 {
			w.WriteHeader(f.status)
		}
		_ = json.NewEncoder(w).Encode(f.resp)
	})
}

func newFake(t *testing.T) (*fakeAPI, string) {
	f := &fakeAPI{}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func TestEgressClient(t *testing.T) {
	f, url := newFake(t)
	ec := NewEgressClient(strings.Replace(url, "http://", "ws://", 1)+"/", testKey, testSecret)
	ctx := context.Background()

	f.resp = &EgressInfo{EgressID: "EG_1", RoomName: "demo", Status: protocol.EgressStarting}
	info, err := ec.StartRoomCompositeEgress(ctx, &RoomCompositeEgressRequest{
		RoomName: "demo", Layout: protocol.LayoutGrid,
		FileOutputs: []*EncodedFileOutput{{Filepath: "rec/{room_name}.mp4"}},
	})
	if err != nil || info.EgressID != "EG_1" || info.Status != protocol.EgressStarting {
		t.Fatalf("start: %v %+v", err, info)
	}
	if f.path != "/api/EgressService/StartRoomCompositeEgress" || f.body["room_name"] != "demo" || f.body["layout"] != "grid" {
		t.Fatalf("request: %s %v", f.path, f.body)
	}
	if f.claims.Grants == nil || !f.claims.Grants.RoomRecord || f.claims.Grants.RoomAdmin || f.claims.Grants.RoomCreate {
		t.Fatalf("grants: %+v", f.claims.Grants)
	}

	f.resp = &protocol.ListEgressResponse{Items: []*EgressInfo{{EgressID: "EG_1"}, {EgressID: "EG_2"}}}
	items, err := ec.ListEgress(ctx, nil)
	if err != nil || len(items) != 2 || f.path != "/api/EgressService/ListEgress" {
		t.Fatalf("list: %v %d %s", err, len(items), f.path)
	}

	f.resp = &EgressInfo{EgressID: "EG_1", Status: protocol.EgressEnding}
	if info, err := ec.StopEgress(ctx, "EG_1"); err != nil || info.Status != protocol.EgressEnding || f.body["egress_id"] != "EG_1" {
		t.Fatalf("stop: %v %+v %v", err, info, f.body)
	}
	if _, err := ec.UpdateStream(ctx, &UpdateStreamRequest{EgressID: "EG_1", AddOutputURLs: []string{"rtmp://x/y"}}); err != nil || f.path != "/api/EgressService/UpdateStream" {
		t.Fatalf("update: %v %s", err, f.path)
	}
	if _, err := ec.StartTrackEgress(ctx, &TrackEgressRequest{RoomName: "demo", TrackID: "TR_1"}); err != nil || f.body["track_id"] != "TR_1" {
		t.Fatalf("track: %v %v", err, f.body)
	}
	if _, err := ec.StartParticipantEgress(ctx, &ParticipantEgressRequest{RoomName: "demo", Identity: "alice"}); err != nil || f.body["identity"] != "alice" {
		t.Fatalf("participant: %v %v", err, f.body)
	}
}

func TestAgentDispatchClient(t *testing.T) {
	f, url := newFake(t)
	ac := NewAgentDispatchClient(url, testKey, testSecret)
	ctx := context.Background()

	f.resp = &AgentDispatch{ID: "AD_1", AgentName: "helper", Room: "demo"}
	d, err := ac.CreateDispatch(ctx, &CreateAgentDispatchRequest{Room: "demo", AgentName: "helper"})
	if err != nil || d.ID != "AD_1" || f.path != "/api/AgentDispatchService/CreateDispatch" {
		t.Fatalf("create: %v %+v %s", err, d, f.path)
	}
	if g := f.claims.Grants; g == nil || !g.RoomAdmin || g.Room != "demo" {
		t.Fatalf("grants: %+v", g)
	}
	f.resp = &protocol.ListAgentDispatchResponse{AgentDispatches: []*AgentDispatch{{ID: "AD_1"}}}
	if ds, err := ac.ListDispatch(ctx, "demo"); err != nil || len(ds) != 1 {
		t.Fatalf("list: %v %d", err, len(ds))
	}
	f.resp = &AgentDispatch{ID: "AD_1"}
	if _, err := ac.DeleteDispatch(ctx, "demo", "AD_1"); err != nil || f.body["dispatch_id"] != "AD_1" || f.body["room"] != "demo" {
		t.Fatalf("delete: %v %v", err, f.body)
	}
}

func TestAPIErrors(t *testing.T) {
	f, url := newFake(t)
	rc := NewRoomServiceClient(url, testKey, testSecret)
	f.status, f.resp = http.StatusNotFound, &protocol.APIError{Code: protocol.APIErrNotFound, Message: "room \"x\" not found"}
	_, err := rc.GetParticipant(context.Background(), "x", "alice")
	if !IsNotFound(err) || IsUnavailable(err) {
		t.Fatalf("want not_found, got %v", err)
	}
	var e *Error
	if !strings.Contains(err.Error(), "404") || !errors.As(err, &e) || e.Status != 404 {
		t.Fatalf("error = %v", err)
	}
	f.status, f.resp = http.StatusServiceUnavailable, &protocol.APIError{Code: protocol.APIErrUnavailable, Message: "draining"}
	if err := rc.DeleteRoom(context.Background(), "x"); !IsUnavailable(err) {
		t.Fatalf("want unavailable, got %v", err)
	}
	// A non-JSON error body still yields an Error.
	f.status, f.resp = http.StatusBadGateway, "<html>"
	if err := rc.DeleteRoom(context.Background(), "x"); !errors.As(err, &e) || e.Status != http.StatusBadGateway {
		t.Fatalf("got %v", err)
	}
}

func TestTokens(t *testing.T) {
	tok, err := JoinToken(testKey, testSecret, "demo", "alice", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	key, c, err := NewTokenVerifier(map[string]string{testKey: testSecret}).Verify(tok)
	if err != nil || key != testKey || c.Identity != "alice" || !c.CanJoinRoom("demo") || c.CanJoinRoom("other") {
		t.Fatalf("verify: %v %s %+v", err, key, c)
	}
	if _, _, err := NewTokenVerifier(map[string]string{testKey: "wrong-secret-wrong-secret-wrong-123"}).Verify(tok); err == nil {
		t.Fatal("token verified with the wrong secret")
	}
}

func TestWebhookReceiver(t *testing.T) {
	recv := NewWebhookReceiver(map[string]string{testKey: testSecret})
	body, _ := json.Marshal(&WebhookEvent{Event: protocol.EventRoomStarted, ID: "EV_1", Room: &Room{Name: "demo"}})
	sig, _ := auth.SignWebhook(testKey, testSecret, body)

	got := make(chan *WebhookEvent, 1)
	srv := httptest.NewServer(recv.Handler(func(ev *WebhookEvent) { got <- ev }))
	defer srv.Close()
	post := func(sig string, body []byte) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(string(body)))
		req.Header.Set("Authorization", sig)
		req.Header.Set("Content-Type", protocol.WebhookContentType)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if st := post(sig, body); st != 200 {
		t.Fatalf("valid webhook: %d", st)
	}
	if ev := <-got; ev.Event != protocol.EventRoomStarted || ev.Room.Name != "demo" || ev.ID != "EV_1" {
		t.Fatalf("event %+v", ev)
	}
	tampered := []byte(strings.Replace(string(body), "demo", "evil", 1))
	if st := post(sig, tampered); st != http.StatusUnauthorized {
		t.Fatalf("tampered body: %d, want 401", st)
	}
	if st := post("", body); st != http.StatusUnauthorized {
		t.Fatalf("unsigned: %d, want 401", st)
	}
	other, _ := auth.SignWebhook("other", "another-secret-another-secret-12345", body)
	if st := post(other, body); st != http.StatusUnauthorized {
		t.Fatalf("unknown key: %d, want 401", st)
	}
}

func TestHTTPBase(t *testing.T) {
	for in, want := range map[string]string{
		"ws://h:7880":          "http://h:7880",
		"wss://a.example.com/": "https://a.example.com",
		"http://h:7880":        "http://h:7880",
		"https://h":            "https://h",
	} {
		if got := httpBase(in); got != want {
			t.Errorf("httpBase(%q) = %q, want %q", in, got, want)
		}
	}
}
