package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/oggwriter"

	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// subscribed is a track delivered by the room client.
type subscribed struct {
	track *webrtc.TrackRemote
	info  *protocol.TrackInfo
	p     *protocol.ParticipantInfo
}

// session is the recorder's room connection.
type session struct {
	room   *client.Room
	tracks chan subscribed
	gone   chan struct{} // the room connection ended
	onPart func(p *protocol.ParticipantInfo, left bool)
}

func join(ctx context.Context, p *Params, log *slog.Logger, onPart func(p *protocol.ParticipantInfo, left bool)) (*session, error) {
	s := &session{tracks: make(chan subscribed, 16), gone: make(chan struct{}), onPart: onPart}
	var once sync.Once
	opts := client.ConnectOptions{
		AutoSubscribe: false,
		SDK:           "egress",
		Logger:        log,
		Callbacks: client.Callbacks{
			OnTrackSubscribed: func(t *webrtc.TrackRemote, info *protocol.TrackInfo, pi *protocol.ParticipantInfo) {
				select {
				case s.tracks <- subscribed{t, info, pi}:
				default:
				}
			},
			OnParticipantUpdate: func(pi *protocol.ParticipantInfo) {
				if s.onPart != nil {
					s.onPart(pi, false)
				}
			},
			OnParticipantLeft: func(pi *protocol.ParticipantInfo) {
				if s.onPart != nil {
					s.onPart(pi, true)
				}
			},
			OnDisconnected: func(protocol.DisconnectReason) { once.Do(func() { close(s.gone) }) },
		},
	}
	jctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	room, err := client.Connect(jctx, p.URL, p.Token, opts)
	if err != nil {
		return nil, fmt.Errorf("join room: %w", err)
	}
	s.room = room
	go func() {
		<-room.Done()
		once.Do(func() { close(s.gone) })
	}()
	return s, nil
}

func (s *session) close() { s.room.Disconnect() }

// subscribe asks for the tracks and repeats the request until stop is
// closed: the server ignores a subscription to a track whose media hasn't
// arrived yet (announced, still pending), so one request can be lost.
func (s *session) subscribe(sids []string, stop <-chan struct{}) error {
	if err := s.room.SetSubscribed(sids, true); err != nil {
		return err
	}
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-s.gone:
				return
			case <-t.C:
				_ = s.room.SetSubscribed(sids, true)
			}
		}
	}()
	return nil
}

// trackPipeline records one track without transcoding.
type trackPipeline struct {
	cfg *Config
	p   *Params
	log *slog.Logger
}

func newTrackPipeline(cfg *Config, p *Params, log *slog.Logger) *trackPipeline {
	return &trackPipeline{cfg: cfg, p: p, log: log}
}

func (t *trackPipeline) UpdateStream(_, _ []string) error {
	return errors.New("track egress has no streams")
}

func (t *trackPipeline) Run(ctx context.Context, report Reporter) (*protocol.EgressInfo, error) {
	req := t.p.Track
	if req == nil || req.TrackID == "" {
		return nil, errors.New("track egress without track_id")
	}
	ended := make(chan struct{})
	var endOnce sync.Once
	endSource := func() { endOnce.Do(func() { close(ended) }) }
	var publisher string
	var pubMu sync.Mutex
	s, err := join(ctx, t.p, t.log, func(pi *protocol.ParticipantInfo, left bool) {
		pubMu.Lock()
		defer pubMu.Unlock()
		if pi.SID != publisher {
			return
		}
		if left {
			endSource()
			return
		}
		for _, tr := range pi.Tracks {
			if tr.SID == req.TrackID {
				return
			}
		}
		endSource() // unpublished
	})
	if err != nil {
		return nil, err
	}
	defer s.close()
	got := make(chan struct{})
	if err := s.subscribe([]string{req.TrackID}, got); err != nil {
		return nil, err
	}
	var sub subscribed
	select {
	case sub = <-s.tracks:
	case <-time.After(t.cfg.JoinWait):
		return nil, fmt.Errorf("track %s not received", req.TrackID)
	case <-s.gone:
		return nil, errors.New("disconnected before the track arrived")
	case <-ctx.Done():
		return &protocol.EgressInfo{}, nil
	}
	close(got)
	pubMu.Lock()
	publisher = sub.p.SID
	pubMu.Unlock()

	in, err := newRTPInput(sub.track)
	if err != nil {
		return nil, err
	}
	vars := egress.PathVars{RoomName: t.p.Room.Name, RoomID: t.p.Room.SID, Time: time.Now(),
		PublisherIdentity: sub.p.Identity, TrackID: req.TrackID, TrackType: string(sub.info.Type)}
	out := req.FileOutput
	if out == nil {
		out = &protocol.EncodedFileOutput{}
	}
	ext := map[string]string{"audio/opus": ".ogg", "video/vp8": ".webm", "video/vp9": ".webm", "video/h264": ".mp4"}[in.codec]
	key, err := egress.ResolvePath(out.Filepath, vars, ext)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(t.cfg.TmpDir, t.p.EgressID+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	local := filepath.Join(dir, "out"+filepath.Ext(key))

	// rctx ends the recording: a stop request, or the source going away.
	rctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-ended:
		case <-s.gone:
		case <-rctx.Done():
		}
		stop()
	}()
	active := func() {
		report(&protocol.EgressInfo{Status: protocol.EgressActive, StartedAt: nowMs()})
	}

	var runErr error
	if in.codec == "audio/opus" {
		go func() {
			<-rctx.Done()
			s.close() // unblocks ReadRTP
		}()
		runErr = t.writeOgg(rctx, in, local, active)
	} else {
		runErr = t.copyVideo(rctx, in, s, local, dir, active)
	}
	if in.seen() == 0 {
		return nil, errors.New("no media received")
	}
	if runErr != nil {
		return nil, runErr
	}
	fi, err := finishFile(ctx, local, key, in.durationMs(), out.S3, t.cfg.Uploads)
	if err != nil {
		return nil, err
	}
	return &protocol.EgressInfo{FileResults: []*protocol.FileInfo{fi}}, nil
}

// writeOgg writes Opus RTP with Pion's ogg writer.
func (t *trackPipeline) writeOgg(ctx context.Context, in *rtpInput, local string, active func()) error {
	w, err := oggwriter.New(local, 48000, 2)
	if err != nil {
		return err
	}
	defer w.Close()
	for ctx.Err() == nil {
		pkt, _, err := in.track.ReadRTP()
		if err != nil {
			break // track ended or we disconnected
		}
		in.observe(pkt)
		if in.seen() == 1 {
			active()
		}
		if err := w.WriteRTP(pkt); err != nil {
			return err
		}
	}
	return nil
}

// copyVideo sends RTP to ffmpeg, which copies it into WebM or MP4.
func (t *trackPipeline) copyVideo(ctx context.Context, in *rtpInput, s *session, local, dir string, active func()) error {
	sdp := filepath.Join(dir, "in.sdp")
	if err := os.WriteFile(sdp, []byte(buildSDP([]*rtpInput{in})), 0o600); err != nil {
		return err
	}
	format := "webm"
	if strings.HasSuffix(local, ".mp4") {
		format = "mp4"
	}
	args := append(sdpInputArgs(sdp), "-map", "0", "-c", "copy", "-f", format, local)
	p, err := startFFmpeg(t.cfg.FFmpeg, args, procOptions{})
	if err != nil {
		return err
	}
	go keyFrames(ctx, func() error { return s.room.RequestKeyFrame(in.track) })
	// Forwarding outlives ctx: ffmpeg is interrupted while packets still
	// flow (it exits at once then), and only afterwards do we leave.
	fwdCtx, fwdStop := context.WithCancel(context.Background())
	defer fwdStop()
	fwdErr := make(chan error, 1)
	go func() { fwdErr <- in.forward(fwdCtx, active) }()
	defer s.close() // unblocks ReadRTP
	select {
	case <-ctx.Done():
	case <-fwdErr:
	case <-p.Done():
		return p.Err()
	}
	t0 := time.Now()
	err = p.Stop(false)
	t.log.Debug("ffmpeg stopped", "took", time.Since(t0))
	return err
}
