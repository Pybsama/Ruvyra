// Command token-server is the backend of the react-meet example: it hands out
// join tokens and (optionally) serves the built web app from the same origin.
//
//	GET /token?room=<room>&identity=<id>[&name=<display name>]
//	  → {"token": "<jwt>", "url": "<server URL for clients, or empty>"}
//
// It gives a token to anyone who asks. A real app must check who the user is
// (session, login) before calling ruvyra.NewAccessToken.
//
// Configuration (environment):
//
//	RUVYRA_API_KEY, RUVYRA_API_SECRET  keys of the Ruvyra server (-dev: devkey/secret)
//	RUVYRA_PUBLIC_URL                   server URL to give clients (empty: the app uses
//	                                     ws://<page host>:7880)
//	RUVYRA_API_URL                      server URL for API calls from here (e.g.
//	                                     http://ruvyra:7880); enables POST /dispatch
//	MEET_AGENTS                          agents the app may invite, comma separated
//	                                     (default voice-assistant)
//
//	POST /dispatch?room=<room>&agent=<name>  → {"id": "AD_..."}
//	  asks an agent into an open room (only names in MEET_AGENTS).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

type config struct {
	apiKey, apiSecret string
	publicURL         string
	staticDir         string
	ttl               time.Duration
	// apiURL enables agent invitations through AgentDispatchService.
	apiURL string
	agents []string
}

// dispatcher is the part of the Go SDK client /dispatch needs (tests fake it).
type dispatcher interface {
	CreateDispatch(ctx context.Context, req *ruvyra.CreateAgentDispatchRequest) (*ruvyra.AgentDispatch, error)
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	static := flag.String("static", "", "directory of the built web app to serve (optional)")
	dev := flag.Bool("dev", false, "use the dev server keys (devkey/secret) when none are set")
	flag.Parse()

	cfg := config{
		apiKey:    os.Getenv("RUVYRA_API_KEY"),
		apiSecret: os.Getenv("RUVYRA_API_SECRET"),
		publicURL: os.Getenv("RUVYRA_PUBLIC_URL"),
		staticDir: *static,
		ttl:       time.Hour,
		apiURL:    os.Getenv("RUVYRA_API_URL"),
	}
	for _, a := range strings.Split(envOr("MEET_AGENTS", "voice-assistant"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			cfg.agents = append(cfg.agents, a)
		}
	}
	if cfg.apiKey == "" && *dev {
		cfg.apiKey, cfg.apiSecret = "devkey", "secret"
	}
	if cfg.apiKey == "" || cfg.apiSecret == "" {
		slog.Error("set RUVYRA_API_KEY and RUVYRA_API_SECRET (or pass -dev for a dev server)")
		os.Exit(2)
	}
	slog.Info("token server listening", "addr", *addr, "static", cfg.staticDir, "public_url", cfg.publicURL)
	var d dispatcher
	if cfg.apiURL != "" {
		d = ruvyra.NewAgentDispatchClient(cfg.apiURL, cfg.apiKey, cfg.apiSecret)
	}
	srv := &http.Server{Addr: *addr, Handler: newHandler(cfg, d), ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server failed", "error", err)
		os.Exit(1)
	}
}

// Room names and identities: letters, digits and - _ . @, at most 64 characters.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,64}$`)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// newHandler serves /token, /dispatch (when d is set) and the app.
func newHandler(cfg config, d dispatcher) http.Handler {
	mux := http.NewServeMux()
	agents := []string{}
	if d != nil {
		agents = cfg.agents
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("GET /token", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		room, identity := q.Get("room"), q.Get("identity")
		name := strings.TrimSpace(q.Get("name"))
		if !nameRE.MatchString(room) || !nameRE.MatchString(identity) {
			httpError(w, http.StatusBadRequest, "room and identity: 1-64 letters, digits, - _ . @")
			return
		}
		if len(name) > 64 {
			httpError(w, http.StatusBadRequest, "name: at most 64 characters")
			return
		}
		tok, err := ruvyra.NewAccessToken(cfg.apiKey, cfg.apiSecret).
			SetIdentity(identity).
			SetName(name).
			SetGrants(&ruvyra.Grants{RoomJoin: true, Room: room}).
			SetValidFor(cfg.ttl).
			ToJWT()
		if err != nil {
			httpError(w, http.StatusInternalServerError, "could not create token")
			return
		}
		slog.Info("token issued", "room", room, "identity", identity) // never the token itself
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{"token": tok, "url": cfg.publicURL, "agents": agents})
	})
	// Like /token, anyone may call this: a real app checks who is asking.
	mux.HandleFunc("POST /dispatch", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		room, agent := q.Get("room"), q.Get("agent")
		if d == nil || !slices.Contains(agents, agent) {
			httpError(w, http.StatusNotFound, "this agent can't be invited here")
			return
		}
		if !nameRE.MatchString(room) {
			httpError(w, http.StatusBadRequest, "room: 1-64 letters, digits, - _ . @")
			return
		}
		ds, err := d.CreateDispatch(r.Context(), &ruvyra.CreateAgentDispatchRequest{Room: room, AgentName: agent})
		if err != nil {
			status := http.StatusBadGateway
			if ruvyra.IsNotFound(err) {
				status = http.StatusNotFound
			}
			slog.Warn("agent dispatch failed", "room", room, "agent", agent, "err", err)
			httpError(w, status, "could not invite the agent")
			return
		}
		slog.Info("agent invited", "room", room, "agent", agent, "dispatch", ds.ID)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": ds.ID})
	})
	if cfg.staticDir != "" {
		mux.Handle("GET /", spa(cfg.staticDir))
	}
	return mux
}

// spa serves files from dir and index.html for unknown paths (client routing).
func spa(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := filepath.Join(dir, filepath.FromSlash(filepath.Clean("/"+r.URL.Path)))
		if st, err := os.Stat(p); err != nil || st.IsDir() && r.URL.Path != "/" {
			http.ServeFile(w, r, filepath.Join(dir, "index.html"))
			return
		}
		files.ServeHTTP(w, r)
	})
}

func httpError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
