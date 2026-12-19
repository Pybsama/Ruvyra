package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

func TestToken(t *testing.T) {
	cfg := config{apiKey: "key", apiSecret: "a-secret-that-is-long-enough-0123", publicURL: "wss://ruvyra.example.com", ttl: time.Hour}
	h := newHandler(cfg, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/token?room=standup&identity=alice&name=Alice%20A", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("token responses must not be cached")
	}
	var body struct{ Token, URL string }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.URL != cfg.publicURL {
		t.Errorf("url %q", body.URL)
	}
	v := ruvyra.NewTokenVerifier(map[string]string{cfg.apiKey: cfg.apiSecret})
	_, claims, err := v.Verify(body.Token)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Identity != "alice" || claims.Name != "Alice A" || !claims.Grants.RoomJoin || claims.Grants.Room != "standup" {
		t.Errorf("claims %+v grants %+v", claims, claims.Grants)
	}
	if claims.Grants.RoomAdmin || claims.Grants.RoomCreate || claims.Grants.RoomList {
		t.Error("join token carries admin grants")
	}
	if d := time.Until(claims.Expiry); d < 59*time.Minute || d > 61*time.Minute {
		t.Errorf("expiry in %s", d)
	}
}

func TestTokenRejectsBadInput(t *testing.T) {
	h := newHandler(config{apiKey: "k", apiSecret: "s", ttl: time.Hour}, nil)
	for _, q := range []string{
		"", "room=r", "identity=a", "room=has%20space&identity=a", "room=r&identity=" + strings.Repeat("a", 65),
		"room=r&identity=a&name=" + strings.Repeat("a", 65),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/token?"+q, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status %d", q, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/token?room=r&identity=a", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", rec.Code)
	}
}

func TestStaticApp(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "index.html"), []byte("<app>"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "assets", "app.js"), []byte("js"), 0o644)
	srv := httptest.NewServer(newHandler(config{apiKey: "k", apiSecret: "s", staticDir: dir, ttl: time.Hour}, nil))
	defer srv.Close()

	get := func(path string) (int, string) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	for path, want := range map[string]string{"/": "<app>", "/assets/app.js": "js", "/room/standup": "<app>", "/../../etc/passwd": "<app>", "/healthz": "ok"} {
		if code, body := get(path); code != 200 || body != want {
			t.Errorf("%s: %d %q", path, code, body)
		}
	}
	if code, _ := get("/token?room=r&identity=a"); code != 200 {
		t.Errorf("/token next to the app: %d", code)
	}
}

type fakeDispatcher struct {
	got []*ruvyra.CreateAgentDispatchRequest
}

func (f *fakeDispatcher) CreateDispatch(_ context.Context, req *ruvyra.CreateAgentDispatchRequest) (*ruvyra.AgentDispatch, error) {
	f.got = append(f.got, req)
	if req.Room == "closed" {
		return nil, &ruvyra.Error{Status: 404, Code: "not_found", Message: "room not found"}
	}
	return &ruvyra.AgentDispatch{ID: "AD_test", Room: req.Room, AgentName: req.AgentName}, nil
}

func TestDispatch(t *testing.T) {
	cfg := config{apiKey: "k", apiSecret: "s", ttl: time.Hour, agents: []string{"voice-assistant"}}

	// Without an API URL nothing is offered.
	h := newHandler(cfg, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/token?room=r&identity=a", nil))
	var tok struct{ Agents []string }
	_ = json.Unmarshal(rec.Body.Bytes(), &tok)
	if len(tok.Agents) != 0 {
		t.Fatalf("agents offered without dispatcher: %v", tok.Agents)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/dispatch?room=r&agent=voice-assistant", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("dispatch without dispatcher: %d", rec.Code)
	}

	fd := &fakeDispatcher{}
	h = newHandler(cfg, fd)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/token?room=r&identity=a", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &tok)
	if strings.Join(tok.Agents, ",") != "voice-assistant" {
		t.Fatalf("agents %v", tok.Agents)
	}
	for _, c := range []struct {
		query string
		code  int
	}{
		{"room=standup&agent=voice-assistant", 200},
		{"room=standup&agent=other", 404},
		{"room=bad%20room&agent=voice-assistant", 400},
		{"room=closed&agent=voice-assistant", 404},
	} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/dispatch?"+c.query, nil))
		if rec.Code != c.code {
			t.Errorf("%s: %d %s", c.query, rec.Code, rec.Body)
		}
	}
	if len(fd.got) != 2 || fd.got[0].Room != "standup" || fd.got[0].AgentName != "voice-assistant" {
		t.Fatalf("dispatches %+v", fd.got)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/dispatch?room=standup&agent=voice-assistant", nil))
	if rec.Code == 200 {
		t.Fatal("GET must not dispatch")
	}
}
