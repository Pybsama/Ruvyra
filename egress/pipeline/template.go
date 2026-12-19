package pipeline

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TemplateServer serves the web template (egress/template/dist) to Chromium
// on 127.0.0.1 and talks to the page: /config hands one page its join
// details once, /status receives started/ended.
type TemplateServer struct {
	dir string
	ln  net.Listener
	srv *http.Server

	mu   sync.Mutex
	jobs map[string]*templateJob
}

type templateConfig struct {
	URL       string `json:"url"`
	Token     string `json:"token"`
	Layout    string `json:"layout"`
	AudioOnly bool   `json:"audio_only,omitempty"`
	VideoOnly bool   `json:"video_only,omitempty"`
}

type templateStatus struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

type templateJob struct {
	nonce  string
	cfg    templateConfig
	served bool
	status chan templateStatus
}

// NewTemplateServer serves dir on a random loopback port.
func NewTemplateServer(dir string) (*TemplateServer, error) {
	if _, err := os.Stat(filepath.Join(dir, "index.html")); err != nil {
		return nil, errors.New("template dir has no index.html (build egress/template)")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	t := &TemplateServer{dir: dir, ln: ln, jobs: map[string]*templateJob{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /config", t.config)
	mux.HandleFunc("POST /status", t.statusHandler)
	mux.Handle("GET /", http.FileServer(http.Dir(dir)))
	t.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = t.srv.Serve(ln) }()
	return t, nil
}

// Close stops serving.
func (t *TemplateServer) Close() error { return t.srv.Close() }

// register adds a job and returns the page URL and its status reports.
func (t *TemplateServer) register(job string, cfg templateConfig) (string, <-chan templateStatus, func()) {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	j := &templateJob{nonce: hex.EncodeToString(b), cfg: cfg, status: make(chan templateStatus, 8)}
	t.mu.Lock()
	t.jobs[job] = j
	t.mu.Unlock()
	u := "http://" + t.ln.Addr().String() + "/?job=" + job + "&nonce=" + j.nonce
	return u, j.status, func() {
		t.mu.Lock()
		delete(t.jobs, job)
		t.mu.Unlock()
	}
}

func (t *TemplateServer) lookup(job, nonce string) *templateJob {
	t.mu.Lock()
	defer t.mu.Unlock()
	j := t.jobs[job]
	if j == nil || nonce == "" || j.nonce != nonce {
		return nil
	}
	return j
}

func (t *TemplateServer) config(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	j := t.lookup(q.Get("job"), q.Get("nonce"))
	if j == nil {
		http.Error(w, "unknown job", http.StatusNotFound)
		return
	}
	t.mu.Lock()
	served := j.served
	j.served = true
	t.mu.Unlock()
	if served {
		http.Error(w, "config already served", http.StatusGone)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(j.cfg)
}

func (t *TemplateServer) statusHandler(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Job   string `json:"job"`
		Nonce string `json:"nonce"`
		templateStatus
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	j := t.lookup(body.Job, body.Nonce)
	if j == nil {
		http.Error(w, "unknown job", http.StatusNotFound)
		return
	}
	body.State = strings.ToLower(body.State)
	select {
	case j.status <- body.templateStatus:
	default:
	}
	w.WriteHeader(http.StatusNoContent)
}
