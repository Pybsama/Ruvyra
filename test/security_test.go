package test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/service"
)

const (
	prodKey    = "APIprod"
	prodSecret = "prod-secret-prod-secret-prod-secret-0123"
)

// newProdServer runs a server in production mode (no --dev).
func newProdServer(t *testing.T) string {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{SkipEnv: true, Body: "keys: {" + prodKey + ": " + prodSecret + "}\n" +
		"rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := service.NewServer(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Close()
		hs.Close()
	})
	return hs.URL
}

func prodToken(t *testing.T, identity, name string, ttl time.Duration, g *auth.Grants) string {
	t.Helper()
	at := auth.NewAccessToken(prodKey, prodSecret).SetIdentity(identity).SetName(name).SetGrants(g)
	if ttl != 0 {
		at.SetValidFor(ttl)
	}
	tok, err := at.ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func status(t *testing.T, method, url, tok string) int {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader("{}"))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// TestAuthMatrix walks the grant rules of Security.md §2 against a server in
// production mode: every endpoint refuses missing, forged, over-long and
// under-privileged tokens (expiry is covered by the token refresh tests), and the dev routes don't exist.
func TestAuthMatrix(t *testing.T) {
	base := newProdServer(t)
	join := prodToken(t, "alice", "Alice", 0, &auth.Grants{RoomJoin: true, Room: "a"})
	adminA := prodToken(t, "ops", "", 0, &auth.Grants{RoomAdmin: true, Room: "a"})
	forged, _ := auth.NewAccessToken(prodKey, "forged-secret-forged-secret-forged-xx").SetIdentity("x").
		SetGrants(&auth.Grants{RoomAdmin: true, RoomList: true, RoomRecord: true, Agent: true, Room: "a"}).ToJWT()
	tooLong := prodToken(t, "x", "", 48*time.Hour, &auth.Grants{RoomList: true})
	longName := prodToken(t, "bob", strings.Repeat("n", 257), 0, &auth.Grants{RoomJoin: true, Room: "a"})

	api := func(m string) string { return base + "/api/" + m }
	cases := []struct {
		name, method, url, tok string
		want                   int
	}{
		{"dev page absent", http.MethodGet, base + "/dev/", "", http.StatusNotFound},
		{"dev token absent", http.MethodGet, base + "/dev/token?room=a&identity=x", "", http.StatusNotFound},
		{"pprof not on main port", http.MethodGet, base + "/debug/pprof/", "", http.StatusNotFound},
		{"rtc no token", http.MethodGet, base + "/rtc", "", http.StatusUnauthorized},
		{"rtc forged", http.MethodGet, base + "/rtc", forged, http.StatusUnauthorized},
		{"rtc admin-only token", http.MethodGet, base + "/rtc", adminA, http.StatusForbidden},
		{"rtc name too long", http.MethodGet, base + "/rtc", longName, http.StatusBadRequest},
		{"worker no token", http.MethodGet, base + "/worker", "", http.StatusUnauthorized},
		{"worker forged", http.MethodGet, base + "/worker", forged, http.StatusUnauthorized},
		{"worker join token", http.MethodGet, base + "/worker", join, http.StatusForbidden},
		{"api no token", http.MethodPost, api("RoomService/ListRooms"), "", http.StatusUnauthorized},
		{"api forged", http.MethodPost, api("RoomService/ListRooms"), forged, http.StatusUnauthorized},
		{"api ttl over max", http.MethodPost, api("RoomService/ListRooms"), tooLong, http.StatusUnauthorized},
		{"list rooms with join", http.MethodPost, api("RoomService/ListRooms"), join, http.StatusForbidden},
		{"create room with admin", http.MethodPost, api("RoomService/CreateRoom"), adminA, http.StatusForbidden},
		{"egress with admin", http.MethodPost, api("EgressService/ListEgress"), adminA, http.StatusForbidden},
		{"internal api unsigned", http.MethodPost, base + "/internal/api/RoomService/ListRooms", adminA, http.StatusUnauthorized},
	}
	for _, tc := range cases {
		if got := status(t, tc.method, tc.url, tc.tok); got != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, got, tc.want)
		}
	}

	// Room-scoped calls need room_admin for *that* room.
	if code, _ := call(t, base, "RoomService/ListParticipants", adminA, map[string]string{"room": "b"}, nil); code != http.StatusForbidden {
		t.Errorf("admin of a listing b: %d", code)
	}
	if code, _ := call(t, base, "AgentDispatchService/CreateDispatch", adminA, map[string]string{"room": "b", "agent_name": "x"}, nil); code != http.StatusForbidden {
		t.Errorf("admin of a dispatching to b: %d", code)
	}
	if code, _ := call(t, base, "AgentDispatchService/ListDispatch", join, map[string]string{"room": "a"}, nil); code != http.StatusForbidden {
		t.Errorf("join token listing dispatches: %d", code)
	}
	if code, _ := call(t, base, "RoomService/ListParticipants", join, map[string]string{"room": "a"}, nil); code != http.StatusForbidden {
		t.Errorf("join token listing participants: %d", code)
	}
}
