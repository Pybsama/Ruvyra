package pipeline_test

// Media tests: real pipelines against an in-process server, with a Go
// publisher sending real VP8 and Opus (made by ffmpeg). They need ffmpeg
// (and Chromium, Xvfb and PulseAudio for the composite test), so they run in
// the egress test image:
//
//	docker build -f deploy/Dockerfile.egress --target test -t ruvyra/egress-test:dev .
//	GO_IMAGE=ruvyra/egress-test:dev scripts/dgo.sh test ./egress/...

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/ivfreader"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"

	"github.com/sonambharti/Ruvyra/egress/pipeline"
	"github.com/sonambharti/Ruvyra/egress/upload"
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/service"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

func logger() *slog.Logger {
	if os.Getenv("RUVYRA_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func need(t *testing.T, bins ...string) {
	t.Helper()
	for _, b := range bins {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed (run in the egress test image)", b)
		}
	}
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// mediaFiles makes test media once per test: a VP8 test pattern and an Opus tone.
func mediaFiles(t *testing.T) (ivf, ogg string) {
	t.Helper()
	dir := t.TempDir()
	ivf, ogg = filepath.Join(dir, "v.ivf"), filepath.Join(dir, "a.ogg")
	run(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30", "-t", "30",
		"-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "8", "-g", "30", "-b:v", "800k", "-f", "ivf", ivf)
	run(t, "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "30",
		"-ac", "2", "-c:a", "libopus", "-b:a", "64k", "-page_duration", "20000", ogg)
	return ivf, ogg
}

func newServer(t *testing.T) string {
	t.Helper()
	cfg, err := config.Load(config.LoadOptions{Dev: true, SkipEnv: true, Body: "rtc: {udp_port: 0, tcp_port: 0, stun_servers: []}\n"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := service.NewServer(cfg, logger())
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

func joinToken(t *testing.T, room, identity string, recorder bool) string {
	t.Helper()
	g := &auth.Grants{RoomJoin: true, Room: room}
	b := auth.NewAccessToken(config.DevAPIKey, config.DevAPISecret).SetIdentity(identity).SetName(identity)
	if recorder {
		g.Hidden, g.Recorder = true, true
		g.SetCanPublish(false)
		b.SetKind(auth.KindEgress)
	}
	tok, err := b.SetGrants(g).SetValidFor(time.Hour).ToJWT()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// publish joins as identity and plays the files in a loop until ctx ends.
func publish(t *testing.T, ctx context.Context, url, room, identity, ivf, ogg string) (audio, video *protocol.TrackInfo) {
	t.Helper()
	r, err := client.Connect(ctx, url, joinToken(t, room, identity, false), client.ConnectOptions{Logger: logger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Disconnect)
	vt, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}, "cam", identity)
	at, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "mic", identity)
	video, _, err = r.PublishTrack(ctx, vt, client.PublishOptions{Name: "camera", Source: protocol.SourceCamera, Width: 640, Height: 360})
	if err != nil {
		t.Fatal(err)
	}
	audio, _, err = r.PublishTrack(ctx, at, client.PublishOptions{Name: "mic", Source: protocol.SourceMicrophone})
	if err != nil {
		t.Fatal(err)
	}
	go playIVF(ctx, ivf, vt)
	go playOgg(ctx, ogg, at)
	return audio, video
}

func playIVF(ctx context.Context, path string, track *webrtc.TrackLocalStaticSample) {
	tick := time.NewTicker(time.Second / 30)
	defer tick.Stop()
	for ctx.Err() == nil {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		r, _, err := ivfreader.NewWith(f)
		if err != nil {
			f.Close()
			return
		}
		for ctx.Err() == nil {
			frame, _, err := r.ParseNextFrame()
			if err != nil {
				break
			}
			<-tick.C
			_ = track.WriteSample(media.Sample{Data: frame, Duration: time.Second / 30})
		}
		f.Close()
	}
}

func playOgg(ctx context.Context, path string, track *webrtc.TrackLocalStaticSample) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		r, _, err := oggreader.NewWith(f)
		if err != nil {
			f.Close()
			return
		}
		var last uint64
		for ctx.Err() == nil {
			page, hdr, err := r.ParseNextPage()
			if err != nil {
				break
			}
			if hdr.GranulePosition == 0 || len(page) < 2 {
				continue // id/comment headers
			}
			d := time.Duration(hdr.GranulePosition-last) * time.Second / 48000
			last = hdr.GranulePosition
			if d <= 0 || d > time.Second {
				d = 20 * time.Millisecond
			}
			<-tick.C
			_ = track.WriteSample(media.Sample{Data: page, Duration: d})
		}
		f.Close()
	}
}

type probe struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
		CodecName string `json:"codec_name"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func ffprobe(t *testing.T, path string) probe {
	t.Helper()
	out := run(t, "ffprobe", "-v", "error", "-show_entries", "stream=codec_type,codec_name,width,height:format=duration", "-of", "json", path)
	var p probe
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("ffprobe json: %v\n%s", err, out)
	}
	return p
}

func (p probe) duration() float64 {
	d, _ := strconv.ParseFloat(p.Format.Duration, 64)
	return d
}

func (p probe) codec(kind string) string {
	for _, s := range p.Streams {
		if s.CodecType == kind {
			return s.CodecName
		}
	}
	return ""
}

func factory(t *testing.T, out string, tmpl *pipeline.TemplateServer) pipeline.Factory {
	return pipeline.NewFactory(pipeline.Config{TmpDir: t.TempDir(), Uploads: upload.Defaults{LocalRoot: out},
		Template: tmpl, Logger: logger(), JoinWait: 10 * time.Second})
}

// record runs a pipeline for d, then stops it.
func record(t *testing.T, f pipeline.Factory, p *pipeline.Params, d time.Duration) (*protocol.EgressInfo, []*protocol.EgressInfo) {
	t.Helper()
	pipe, err := f(p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	begin := time.Now()
	var mu sync.Mutex
	var reports []*protocol.EgressInfo
	activeAt := make(chan struct{}, 1)
	go func() {
		select {
		case <-activeAt:
			t.Logf("%s: active after %v", p.EgressID, time.Since(begin).Round(time.Millisecond))
			time.Sleep(d)
		case <-time.After(45 * time.Second):
		}
		cancel()
	}()
	info, err := pipe.Run(ctx, func(i *protocol.EgressInfo) {
		mu.Lock()
		reports = append(reports, i)
		mu.Unlock()
		if i.Status == protocol.EgressActive {
			select {
			case activeAt <- struct{}{}:
			default:
			}
		}
	})
	cancel()
	t.Logf("%s: finished after %v", p.EgressID, time.Since(begin).Round(time.Millisecond))
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reports) == 0 || reports[0].Status != protocol.EgressActive {
		t.Fatalf("never reported active: %+v", reports)
	}
	return info, reports
}

func TestTrackEgress(t *testing.T) {
	need(t, "ffmpeg", "ffprobe")
	ivf, ogg := mediaFiles(t)
	url := newServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	audio, video := publish(t, ctx, url, "tracks", "alice", ivf, ogg)
	out := t.TempDir()
	f := factory(t, out, nil)
	room := &protocol.Room{Name: "tracks", SID: "RM_test"}

	for _, c := range []struct {
		track  *protocol.TrackInfo
		ft     string
		codec  string
		kind   string
		width  int
		suffix string
	}{
		{audio, "ogg", "opus", "audio", 0, ".ogg"},
		{video, "webm", "vp8", "video", 640, ".webm"},
	} {
		t.Run(c.ft, func(t *testing.T) {
			info, _ := record(t, f, &pipeline.Params{EgressID: "EG_" + c.ft, Kind: protocol.EgressTrack, Room: room, URL: url,
				Token: joinToken(t, "tracks", "EG_"+c.ft, true),
				Track: &protocol.TrackEgressRequest{RoomName: "tracks", TrackID: c.track.SID, FileOutput: &protocol.EncodedFileOutput{Filepath: "{room_name}/{track_type}", FileType: c.ft}},
			}, 4*time.Second)
			if len(info.FileResults) != 1 {
				t.Fatalf("results: %+v", info)
			}
			fi := info.FileResults[0]
			if fi.Filename != "tracks/"+c.kind+c.suffix || fi.Size == 0 || fi.Duration < 2500 {
				t.Fatalf("file info: %+v", fi)
			}
			p := ffprobe(t, fi.Location)
			if p.codec(c.kind) != c.codec || p.duration() < 2.5 {
				t.Fatalf("probe: %+v", p)
			}
			if c.width != 0 && p.Streams[0].Width != c.width {
				t.Fatalf("width %d", p.Streams[0].Width)
			}
		})
	}
}

// rtmpListener is ffmpeg acting as an RTMP server, saving what it receives.
func rtmpListener(t *testing.T) (url, file string, done chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	file = filepath.Join(t.TempDir(), "live.flv")
	url = fmt.Sprintf("rtmp://127.0.0.1:%d/live/streamkey123", port)
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-listen", "1", "-timeout", "30", "-i", url, "-c", "copy", "-y", file)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done = make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	time.Sleep(300 * time.Millisecond) // listening
	return url, file, done
}

func TestParticipantEgress(t *testing.T) {
	need(t, "ffmpeg", "ffprobe")
	ivf, ogg := mediaFiles(t)
	url := newServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	publish(t, ctx, url, "people", "bob", ivf, ogg)
	rtmp, flv, rtmpDone := rtmpListener(t)
	out := t.TempDir()

	info, reports := record(t, factory(t, out, nil), &pipeline.Params{EgressID: "EG_part", Kind: protocol.EgressParticipant,
		Room: &protocol.Room{Name: "people"}, URL: url, Token: joinToken(t, "people", "EG_part", true),
		Participant: &protocol.ParticipantEgressRequest{RoomName: "people", Identity: "bob",
			FileOutputs:   []*protocol.EncodedFileOutput{{Filepath: "{publisher_identity}.mp4"}},
			StreamOutputs: []*protocol.StreamOutput{{URLs: []string{rtmp}}}},
	}, 6*time.Second)

	if len(info.FileResults) != 1 || info.FileResults[0].Filename != "bob.mp4" {
		t.Fatalf("results: %+v", info)
	}
	p := ffprobe(t, info.FileResults[0].Location)
	if p.codec("video") != "h264" || p.codec("audio") != "aac" || p.duration() < 4 {
		t.Fatalf("mp4 probe: %+v", p)
	}
	if len(info.StreamResults) != 1 || info.StreamResults[0].URL != strings.Replace(rtmp, "streamkey123", "{redacted}", 1) || info.StreamResults[0].Status != protocol.StreamOutputFinished {
		t.Fatalf("stream results: %+v", info.StreamResults)
	}
	for _, r := range reports {
		for _, s := range r.StreamResults {
			if strings.Contains(s.URL, "streamkey123") {
				t.Fatal("stream key in a report")
			}
		}
	}
	select {
	case <-rtmpDone:
	case <-time.After(10 * time.Second):
		t.Fatal("rtmp receiver still running")
	}
	lp := ffprobe(t, flv)
	if lp.codec("video") != "h264" || lp.codec("audio") != "aac" || lp.duration() < 3 {
		t.Fatalf("rtmp probe: %+v", lp)
	}
}

func startPulse(t *testing.T) {
	t.Helper()
	if exec.Command("pactl", "info").Run() == nil {
		return
	}
	out, err := exec.Command("pulseaudio", "--daemonize=yes", "--exit-idle-time=-1", "--disallow-exit", "--system=false").CombinedOutput()
	if err != nil {
		t.Fatalf("pulseaudio: %v %s", err, out)
	}
	for range 50 {
		if exec.Command("pactl", "info").Run() == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("pulseaudio did not start")
}

var reStat = regexp.MustCompile(`lavfi\.signalstats\.SATAVG=([0-9.]+)`)
var reVol = regexp.MustCompile(`mean_volume: (-?[0-9.]+) dB`)

func TestCompositeEgress(t *testing.T) {
	need(t, "ffmpeg", "ffprobe", "chromium", "Xvfb", "pulseaudio", "pactl")
	dir := os.Getenv("RUVYRA_EGRESS_TEMPLATE")
	if dir == "" {
		t.Skip("RUVYRA_EGRESS_TEMPLATE not set")
	}
	startPulse(t)
	tmpl, err := pipeline.NewTemplateServer(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer tmpl.Close()
	ivf, ogg := mediaFiles(t)
	url := newServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	publish(t, ctx, url, "meeting", "carol", ivf, ogg)
	out := t.TempDir()

	info, _ := record(t, factory(t, out, tmpl), &pipeline.Params{EgressID: "EG_comp", Kind: protocol.EgressRoomComposite,
		Room: &protocol.Room{Name: "meeting"}, URL: url, Token: joinToken(t, "meeting", "EG_comp", true),
		Composite: &protocol.RoomCompositeEgressRequest{RoomName: "meeting", Layout: protocol.LayoutGrid,
			FileOutputs:    []*protocol.EncodedFileOutput{{Filepath: "meeting.mp4"}},
			SegmentOutputs: []*protocol.SegmentedFileOutput{{FilenamePrefix: "hls/meeting", PlaylistName: "index.m3u8", SegmentDuration: 2}}},
	}, 8*time.Second)

	if len(info.FileResults) != 1 || len(info.SegmentResults) != 1 {
		t.Fatalf("results: %+v", info)
	}
	mp4 := info.FileResults[0].Location
	p := ffprobe(t, mp4)
	if p.codec("video") != "h264" || p.codec("audio") != "aac" || p.duration() < 6 || p.Streams[0].Width != 1280 && p.Streams[1].Width != 1280 {
		t.Fatalf("mp4 probe: %+v", p)
	}
	// The colorful test pattern is on screen (the empty page is gray-black).
	stats := run(t, "ffmpeg", "-hide_banner", "-ss", "5", "-i", mp4, "-frames:v", "1", "-vf", "signalstats,metadata=print", "-f", "null", "-")
	m := reStat.FindStringSubmatch(stats)
	if m == nil {
		t.Fatalf("no signalstats:\n%s", stats)
	}
	if sat, _ := strconv.ParseFloat(m[1], 64); sat < 15 {
		t.Fatalf("frame saturation %.1f: the participant's video isn't rendered", sat)
	}
	// The tone is audible.
	vol := run(t, "ffmpeg", "-hide_banner", "-ss", "3", "-t", "3", "-i", mp4, "-vn", "-af", "volumedetect", "-f", "null", "-")
	if m := reVol.FindStringSubmatch(vol); m == nil {
		t.Fatalf("no volume:\n%s", vol)
	} else if v, _ := strconv.ParseFloat(m[1], 64); v < -45 {
		t.Fatalf("mean volume %.1f dB: audio not captured", v)
	}
	seg := info.SegmentResults[0]
	if seg.PlaylistName != "hls/meeting/index.m3u8" || seg.SegmentCount < 2 {
		t.Fatalf("segments: %+v", seg)
	}
	pl, err := os.ReadFile(filepath.Join(out, "hls", "meeting", "index.m3u8"))
	if err != nil || !strings.Contains(string(pl), "seg_00000.ts") {
		t.Fatalf("playlist: %v %s", err, pl)
	}
}
