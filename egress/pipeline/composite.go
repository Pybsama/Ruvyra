package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// displays hands out X display numbers to concurrent composite jobs.
var displays atomic.Int32

func nextDisplay() int {
	for {
		n := 100 + int(displays.Add(1)%400)
		if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); os.IsNotExist(err) {
			return n
		}
	}
}

// compositePipeline renders the room with the web template in Chromium on
// a private Xvfb display and PulseAudio sink, and encodes the capture.
type compositePipeline struct {
	cfg *Config
	p   *Params
	log *slog.Logger

	mu  sync.Mutex
	enc *encoder
}

func newCompositePipeline(cfg *Config, p *Params, log *slog.Logger) *compositePipeline {
	return &compositePipeline{cfg: cfg, p: p, log: log}
}

func (c *compositePipeline) UpdateStream(add, remove []string) error {
	c.mu.Lock()
	enc := c.enc
	c.mu.Unlock()
	if enc == nil {
		return errors.New("not recording yet")
	}
	enc.updateStreams(add, remove)
	return nil
}

// bg is a helper process (Xvfb, Chromium) killed at the end.
type bg struct {
	cmd  *exec.Cmd
	done chan struct{}
	tail *tailBuffer
}

func startBG(name string, args []string, env []string) (*bg, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), env...)
	b := &bg{cmd: cmd, done: make(chan struct{}), tail: &tailBuffer{max: 2048}}
	cmd.Stdout, cmd.Stderr = b.tail, b.tail
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	go func() {
		_ = cmd.Wait()
		close(b.done)
	}()
	return b, nil
}

func (b *bg) kill() {
	if b == nil {
		return
	}
	_ = b.cmd.Process.Kill()
	<-b.done
}

func (c *compositePipeline) Run(ctx context.Context, report Reporter) (*protocol.EgressInfo, error) {
	req := c.p.Composite
	if req == nil {
		return nil, errors.New("composite egress without request")
	}
	dir, err := os.MkdirTemp(c.cfg.TmpDir, c.p.EgressID+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	w, h := c.cfg.Width, c.cfg.Height

	// Display: the page size, or a tiny one for audio-only (Chromium still needs one).
	sw, sh := w, h
	if req.AudioOnly {
		sw, sh = 320, 240
	}
	var env []string
	n := nextDisplay()
	display := ":" + strconv.Itoa(n)
	xvfb, err := startBG(c.cfg.Xvfb, []string{display, "-screen", "0", fmt.Sprintf("%dx%dx24", sw, sh), "-nolisten", "tcp", "-ac"}, nil)
	if err != nil {
		return nil, err
	}
	defer xvfb.kill()
	if err := waitFile(fmt.Sprintf("/tmp/.X11-unix/X%d", n), 5*time.Second, xvfb.done); err != nil {
		return nil, fmt.Errorf("xvfb: %v: %s", err, xvfb.tail.String())
	}
	env = append(env, "DISPLAY="+display)

	// Audio sink.
	sink := ""
	if !req.VideoOnly {
		sink = "egress_" + strings.ToLower(strings.TrimPrefix(c.p.EgressID, "EG_"))
		out, err := exec.Command(c.cfg.PactlPath, "load-module", "module-null-sink", "sink_name="+sink,
			"sink_properties=device.description="+sink).CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("pulseaudio sink: %v: %s", err, strings.TrimSpace(string(out)))
		}
		module := strings.TrimSpace(string(out))
		defer func() { _ = exec.Command(c.cfg.PactlPath, "unload-module", module).Run() }()
		env = append(env, "PULSE_SINK="+sink)
	}

	// Browser.
	page, statusCh, unregister := c.cfg.Template.register(c.p.EgressID, templateConfig{
		URL: c.p.URL, Token: c.p.Token, Layout: req.Layout, AudioOnly: req.AudioOnly, VideoOnly: req.VideoOnly,
	})
	defer unregister()
	chrome, err := startBG(c.cfg.Chromium, []string{
		"--no-sandbox", // our own page on loopback; the container is the boundary
		"--disable-gpu", "--disable-dev-shm-usage", "--no-first-run", "--no-default-browser-check",
		"--disable-background-networking", "--disable-sync", "--disable-translate", "--hide-scrollbars",
		"--autoplay-policy=no-user-gesture-required",
		"--disable-features=WebRtcHideLocalIpsWithMdns,LocalNetworkAccessChecks,Translate,MediaRouter",
		"--user-data-dir=" + filepath.Join(dir, "chrome"),
		"--window-position=0,0", fmt.Sprintf("--window-size=%d,%d", sw, sh),
		"--kiosk", "--app=" + page,
	}, env)
	if err != nil {
		return nil, err
	}
	defer chrome.kill()

	select {
	case st := <-statusCh:
		if st.State != "started" {
			return nil, fmt.Errorf("template: %s %s", st.State, st.Error)
		}
	case <-chrome.done:
		return nil, fmt.Errorf("chromium exited: %s", chrome.tail.String())
	case <-time.After(30 * time.Second):
		return nil, errors.New("template did not connect to the room")
	case <-ctx.Done():
		return &protocol.EgressInfo{}, nil
	}

	// Capture.
	var inputs []string
	nIn := 0
	if !req.AudioOnly {
		inputs = append(inputs, "-thread_queue_size", "1024", "-f", "x11grab", "-draw_mouse", "0",
			"-video_size", fmt.Sprintf("%dx%d", w, h), "-framerate", "30", "-i", display+".0")
		nIn++
	}
	if !req.VideoOnly {
		inputs = append(inputs, "-thread_queue_size", "1024", "-f", "pulse", "-i", sink+".monitor")
		nIn++
	}
	var segDur uint32
	for _, s := range req.SegmentOutputs {
		if s != nil && s.SegmentDuration > 0 {
			segDur = s.SegmentDuration
		}
	}
	vars := egress.PathVars{RoomName: c.p.Room.Name, RoomID: c.p.Room.SID, Time: time.Now()}
	var started atomic.Bool
	var enc *encoder
	enc, err = newEncoder(c.cfg, c.log, dir, vars, !req.VideoOnly, !req.AudioOnly,
		encoderOutputs{Files: req.FileOutputs, Streams: req.StreamOutputs, Segments: req.SegmentOutputs}, func() {
			if started.Load() {
				report(&protocol.EgressInfo{StreamResults: enc.relays.Results()})
			}
		})
	if err != nil {
		return nil, err
	}
	begin := time.Now()
	if err := enc.start(inputs, nIn, segDur, streamURLs(req.StreamOutputs), env); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.enc = enc
	c.mu.Unlock()
	started.Store(true)
	report(&protocol.EgressInfo{Status: protocol.EgressActive, StartedAt: nowMs(), StreamResults: enc.relays.Results()})

	var runErr error
wait:
	for {
		select {
		case <-ctx.Done():
			break wait
		case st := <-statusCh:
			if st.State == "ended" {
				c.log.Info("room ended, finishing", "reason", st.Error)
				break wait
			}
		case <-chrome.done:
			runErr = fmt.Errorf("chromium exited during recording: %s", chrome.tail.String())
			break wait
		case <-enc.proc.Done():
			runErr = enc.proc.Err()
			break wait
		}
	}
	if err := enc.stop(); err != nil && runErr == nil {
		runErr = err
	}
	if runErr != nil {
		return nil, runErr
	}
	return enc.results(ctx, time.Since(begin).Milliseconds())
}

func waitFile(path string, d time.Duration, died <-chan struct{}) error {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		select {
		case <-died:
			return errors.New("process exited")
		case <-time.After(50 * time.Millisecond):
		}
	}
	return errors.New("timed out")
}
