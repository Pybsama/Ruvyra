package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/sonambharti/Ruvyra/egress/upload"
	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// encoder is the transcoding ffmpeg shared by participant and composite
// egress: inputs → H.264/AAC → a tee of the file, HLS and an MPEG-TS pipe
// that feeds the stream relays.
type encoder struct {
	cfg  *Config
	log  *slog.Logger
	dir  string
	vars egress.PathVars

	files    []*fileOut
	segments []*segmentUploader
	segCtx   context.Context
	segStop  context.CancelFunc
	segWG    sync.WaitGroup
	relays   *relayHub
	proc     *proc
	audio    bool
	video    bool
	reportFn func()
}

type fileOut struct {
	out   *protocol.EncodedFileOutput
	key   string
	local string
}

type encoderOutputs struct {
	Files    []*protocol.EncodedFileOutput
	Streams  []*protocol.StreamOutput
	Segments []*protocol.SegmentedFileOutput
}

func newEncoder(cfg *Config, log *slog.Logger, dir string, vars egress.PathVars, audio, video bool, outs encoderOutputs, onStreamChange func()) (*encoder, error) {
	e := &encoder{cfg: cfg, log: log, dir: dir, vars: vars, audio: audio, video: video, reportFn: onStreamChange}
	e.relays = newRelayHub(cfg.FFmpeg, log, func() {
		if e.reportFn != nil {
			e.reportFn()
		}
	})
	for i, o := range outs.Files {
		ext := ".mp4"
		if o.FileType == "ogg" {
			ext = ".ogg"
		}
		key, err := egress.ResolvePath(o.Filepath, vars, ext)
		if err != nil {
			return nil, err
		}
		e.files = append(e.files, &fileOut{out: o, key: key, local: filepath.Join(dir, fmt.Sprintf("file%d%s", i, filepath.Ext(key)))})
	}
	e.segCtx, e.segStop = context.WithCancel(context.Background())
	for i, o := range outs.Segments {
		up, err := upload.New(o.S3, cfg.Uploads)
		if err != nil {
			return nil, err
		}
		segDir := filepath.Join(dir, fmt.Sprintf("hls%d", i))
		if err := os.MkdirAll(segDir, 0o755); err != nil {
			return nil, err
		}
		prefix := o.FilenamePrefix
		if prefix == "" {
			prefix = "{room_name}-{time}"
		}
		key, err := egress.ResolvePath(prefix, vars, "")
		if err != nil {
			return nil, err
		}
		playlist := o.PlaylistName
		if playlist == "" {
			playlist = "playlist.m3u8"
		}
		if !strings.HasSuffix(playlist, ".m3u8") {
			playlist += ".m3u8"
		}
		e.segments = append(e.segments, &segmentUploader{dir: segDir, prefix: key, playlist: filepath.Base(playlist), up: up, log: log, done: map[string]bool{}})
	}
	return e, nil
}

// teeSlaves builds the tee muxer targets.
func (e *encoder) teeSlaves(segDur uint32) string {
	var s []string
	for _, f := range e.files {
		if strings.HasSuffix(f.local, ".ogg") {
			s = append(s, "[f=ogg]"+f.local)
		} else {
			s = append(s, "[f=mp4:movflags=+faststart]"+f.local)
		}
	}
	if segDur == 0 {
		segDur = 4
	}
	for _, g := range e.segments {
		s = append(s, fmt.Sprintf("[f=hls:hls_time=%d:hls_list_size=0:hls_playlist_type=event:hls_segment_filename=%s]%s",
			segDur, filepath.Join(g.dir, "seg_%05d.ts"), filepath.Join(g.dir, g.playlist)))
	}
	s = append(s, "[f=mpegts]pipe:1")
	return strings.Join(s, "|")
}

// start runs ffmpeg with the given input arguments (nInputs -i flags).
func (e *encoder) start(inputArgs []string, nInputs int, segDur uint32, streamURLs []string, env []string) error {
	// The MPEG-TS pipe is always there so UpdateStream can add URLs later;
	// with no relays the hub discards it.
	args := append([]string{}, inputArgs...)
	for i := range nInputs {
		args = append(args, "-map", fmt.Sprintf("%d", i))
	}
	// An Ogg file (audio-only composite) needs Opus; every output shares one encode.
	oggOnly := len(e.files) > 0 && strings.HasSuffix(e.files[0].local, ".ogg")
	if e.video {
		args = append(args, "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-pix_fmt", "yuv420p",
			"-g", "60", "-keyint_min", "60", "-sc_threshold", "0", "-b:v", "3000k", "-maxrate", "3500k", "-bufsize", "6000k")
	} else {
		args = append(args, "-vn")
	}
	if e.audio {
		if oggOnly {
			args = append(args, "-c:a", "libopus", "-b:a", "96k")
		} else {
			args = append(args, "-c:a", "aac", "-b:a", "128k", "-ar", "48000")
		}
	} else {
		args = append(args, "-an")
	}
	args = append(args, "-flush_packets", "1", "-f", "tee", e.teeSlaves(segDur))
	p, err := startFFmpeg(e.cfg.FFmpeg, args, procOptions{Env: env, Stdout: e.relays})
	if err != nil {
		return err
	}
	e.proc = p
	for _, u := range streamURLs {
		e.relays.Add(u)
	}
	for _, g := range e.segments {
		e.segWG.Add(1)
		go func() {
			defer e.segWG.Done()
			g.run(e.segCtx)
		}()
	}
	return nil
}

// stop finalizes ffmpeg and the relays.
func (e *encoder) stop() error {
	var err error
	if e.proc != nil {
		err = e.proc.Stop(false)
	}
	e.relays.Close()
	e.segStop()
	e.segWG.Wait()
	return err
}

// results uploads files and the last segments.
func (e *encoder) results(ctx context.Context, durationMs int64) (*protocol.EgressInfo, error) {
	info := &protocol.EgressInfo{StreamResults: e.relays.Results()}
	if len(info.StreamResults) == 0 {
		info.StreamResults = nil
	}
	for _, f := range e.files {
		fi, err := finishFile(ctx, f.local, f.key, durationMs, f.out.S3, e.cfg.Uploads)
		if err != nil {
			return nil, err
		}
		info.FileResults = append(info.FileResults, fi)
	}
	for _, g := range e.segments {
		g.sync(context.WithoutCancel(ctx), true)
		info.SegmentResults = append(info.SegmentResults, g.result())
	}
	return info, nil
}

func streamURLs(outs []*protocol.StreamOutput) []string {
	var urls []string
	for _, o := range outs {
		if o != nil {
			urls = append(urls, o.URLs...)
		}
	}
	return urls
}

// updateStreams adds and removes relay URLs.
func (e *encoder) updateStreams(add, remove []string) {
	for _, u := range remove {
		e.relays.Remove(u)
	}
	for _, u := range add {
		e.relays.Add(u)
	}
}
