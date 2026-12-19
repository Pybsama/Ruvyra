package pipeline

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sonambharti/Ruvyra/egress/upload"
	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// relayHub fans the encoder's MPEG-TS output out to one ffmpeg per stream
// URL (-c copy → FLV/RTMP). URLs come and go (UpdateStream) without touching
// the encoder or the recording; each URL has its own status.
type relayHub struct {
	ffmpeg   string
	log      *slog.Logger
	onChange func()

	mu     sync.Mutex
	relays map[string]*relay
	order  []string // URLs in the order they were added (results order)
	closed bool
}

type relay struct {
	url    string
	proc   *proc
	ch     chan []byte
	status string
	err    string
	stop   bool
}

func newRelayHub(ffmpeg string, log *slog.Logger, onChange func()) *relayHub {
	return &relayHub{ffmpeg: ffmpeg, log: log, onChange: onChange, relays: map[string]*relay{}}
}

func redactor(url string) func(string) string {
	red := egress.RedactStreamURL(url)
	return func(s string) string { return strings.ReplaceAll(s, url, red) }
}

// Add starts streaming to url.
func (h *relayHub) Add(url string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if r := h.relays[url]; r != nil && r.status == protocol.StreamOutputActive {
		h.mu.Unlock()
		return
	}
	r := &relay{url: url, ch: make(chan []byte, 512), status: protocol.StreamOutputActive}
	p, err := startFFmpeg(h.ffmpeg, []string{"-f", "mpegts", "-i", "pipe:0", "-c", "copy", "-f", "flv", url},
		procOptions{DataStdin: true, Redact: redactor(url)})
	if err != nil {
		r.status, r.err = protocol.StreamOutputFailed, err.Error()
	} else {
		r.proc = p
	}
	if _, seen := h.relays[url]; !seen {
		h.order = append(h.order, url)
	}
	h.relays[url] = r
	h.mu.Unlock()
	h.log.Info("stream output added", "url", egress.RedactStreamURL(url))
	if p != nil {
		go h.pump(r)
	}
	h.onChange()
}

// pump feeds one relay and records how it ended.
func (h *relayHub) pump(r *relay) {
	go func() {
		for b := range r.ch {
			if _, err := r.proc.stdin.Write(b); err != nil {
				for range r.ch { // drain until closed
				}
				return
			}
		}
		_ = r.proc.stdin.Close()
	}()
	<-r.proc.Done()
	h.mu.Lock()
	if r.stop || r.proc.err == nil {
		r.status = protocol.StreamOutputFinished
	} else {
		r.status, r.err = protocol.StreamOutputFailed, r.proc.Err().Error()
	}
	h.mu.Unlock()
	if r.status == protocol.StreamOutputFailed {
		h.log.Warn("stream output failed", "url", egress.RedactStreamURL(r.url), "err", r.err)
	}
	h.onChange()
}

// Remove stops streaming to url.
func (h *relayHub) Remove(url string) {
	h.mu.Lock()
	r := h.relays[url]
	if r == nil || r.stop || r.proc == nil {
		h.mu.Unlock()
		return
	}
	r.stop = true
	close(r.ch)
	h.mu.Unlock()
	h.log.Info("stream output removed", "url", egress.RedactStreamURL(url))
}

// Write fans out encoder output; a relay that can't keep up drops data
// rather than stall the recording.
func (h *relayHub) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.relays {
		if r.stop || r.proc == nil || r.status != protocol.StreamOutputActive {
			continue
		}
		select {
		case r.ch <- slices.Clone(p):
		default:
		}
	}
	return len(p), nil
}

// Close ends every relay and waits for them.
func (h *relayHub) Close() {
	h.mu.Lock()
	h.closed = true
	var procs []*proc
	for _, r := range h.relays {
		if !r.stop && r.proc != nil {
			r.stop = true
			close(r.ch)
		}
		if r.proc != nil {
			procs = append(procs, r.proc)
		}
	}
	h.mu.Unlock()
	for _, p := range procs {
		select {
		case <-p.Done():
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.Done()
		}
	}
}

// Results lists every URL ever added, keys redacted.
func (h *relayHub) Results() []*protocol.StreamInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*protocol.StreamInfo, 0, len(h.order))
	for _, u := range h.order {
		r := h.relays[u]
		out = append(out, &protocol.StreamInfo{URL: egress.RedactStreamURL(u), Status: r.status, Error: r.err})
	}
	return out
}

// segmentUploader uploads HLS segments as ffmpeg finishes them, plus the
// playlist after each round (Architecture §9).
type segmentUploader struct {
	dir      string // where ffmpeg writes
	prefix   string // object key prefix, e.g. "hls/demo"
	playlist string // playlist file name
	up       upload.Uploader
	log      *slog.Logger

	done     map[string]bool
	count    int64
	location string
}

func (s *segmentUploader) run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.sync(ctx, false)
		}
	}
}

// sync uploads finished segments (all but the newest unless final) and the playlist.
func (s *segmentUploader) sync(ctx context.Context, final bool) {
	segs, _ := filepath.Glob(filepath.Join(s.dir, "*.ts"))
	slices.Sort(segs)
	if !final && len(segs) > 0 {
		segs = segs[:len(segs)-1]
	}
	uploaded := false
	for _, f := range segs {
		name := filepath.Base(f)
		if s.done[name] {
			continue
		}
		if _, err := s.up.Upload(ctx, f, s.key(name)); err != nil {
			s.log.Warn("segment upload failed", "segment", name, "err", err)
			return
		}
		s.done[name] = true
		s.count++
		uploaded = true
	}
	if !uploaded && !final {
		return
	}
	pl := filepath.Join(s.dir, s.playlist)
	tmp := pl + ".up"
	if err := copyPlain(pl, tmp); err != nil {
		return
	}
	loc, err := s.up.Upload(ctx, tmp, s.key(s.playlist))
	if err != nil {
		s.log.Warn("playlist upload failed", "err", err)
		return
	}
	s.location = loc
}

func (s *segmentUploader) key(name string) string {
	if s.prefix == "" {
		return name
	}
	return s.prefix + "/" + name
}

func copyPlain(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func (s *segmentUploader) result() *protocol.SegmentsInfo {
	return &protocol.SegmentsInfo{PlaylistName: s.key(s.playlist), PlaylistLocation: s.location, SegmentCount: s.count}
}

// finishFile uploads a finished recording and describes it.
func finishFile(ctx context.Context, local, key string, durationMs int64, s3 *protocol.S3Upload, d upload.Defaults) (*protocol.FileInfo, error) {
	st, err := os.Stat(local)
	if err != nil {
		return nil, err
	}
	up, err := upload.New(s3, d)
	if err != nil {
		return nil, err
	}
	uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
	defer cancel()
	loc, err := up.Upload(uctx, local, key)
	if err != nil {
		return nil, err
	}
	return &protocol.FileInfo{Filename: key, Location: loc, Size: st.Size(), Duration: durationMs}, nil
}
