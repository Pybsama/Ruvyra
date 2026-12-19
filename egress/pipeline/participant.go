package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// participantPipeline records one participant's microphone and camera
// (screen share if there is no camera): RTP → ffmpeg (SDP) → H.264/AAC.
type participantPipeline struct {
	cfg *Config
	p   *Params
	log *slog.Logger

	mu  sync.Mutex
	enc *encoder
}

func newParticipantPipeline(cfg *Config, p *Params, log *slog.Logger) *participantPipeline {
	return &participantPipeline{cfg: cfg, p: p, log: log}
}

func (pp *participantPipeline) UpdateStream(add, remove []string) error {
	pp.mu.Lock()
	enc := pp.enc
	pp.mu.Unlock()
	if enc == nil {
		return errors.New("not recording yet")
	}
	enc.updateStreams(add, remove)
	return nil
}

// pickTracks chooses the microphone (or any audio) and the camera (or any video).
func pickTracks(tracks []*protocol.TrackInfo) (audio, video *protocol.TrackInfo) {
	for _, t := range tracks {
		switch {
		case t.Type == protocol.TrackTypeAudio && (audio == nil || t.Source == protocol.SourceMicrophone && audio.Source != protocol.SourceMicrophone):
			audio = t
		case t.Type == protocol.TrackTypeVideo && (video == nil || t.Source == protocol.SourceCamera && video.Source != protocol.SourceCamera):
			video = t
		}
	}
	return audio, video
}

func (pp *participantPipeline) Run(ctx context.Context, report Reporter) (*protocol.EgressInfo, error) {
	req := pp.p.Participant
	if req == nil || req.Identity == "" {
		return nil, errors.New("participant egress without identity")
	}
	found := make(chan *protocol.ParticipantInfo, 1)
	left := make(chan struct{})
	var leftOnce sync.Once
	var target string
	var tmu sync.Mutex
	s, err := join(ctx, pp.p, pp.log, func(pi *protocol.ParticipantInfo, gone bool) {
		if pi.Identity != req.Identity {
			return
		}
		tmu.Lock()
		defer tmu.Unlock()
		if gone || pi.State == protocol.StateDisconnected {
			if target != "" && pi.SID == target {
				leftOnce.Do(func() { close(left) })
			}
			return
		}
		if target == "" && len(pi.Tracks) > 0 {
			select {
			case found <- pi:
			default:
			}
		}
	})
	if err != nil {
		return nil, err
	}
	defer s.close()
	for _, pi := range s.room.RemoteParticipants() {
		if pi.Identity == req.Identity && len(pi.Tracks) > 0 {
			found <- pi
			break
		}
	}
	var who *protocol.ParticipantInfo
	select {
	case who = <-found:
	case <-time.After(pp.cfg.JoinWait):
		return nil, fmt.Errorf("participant %q has no published tracks", req.Identity)
	case <-s.gone:
		return nil, errors.New("disconnected before the participant was found")
	case <-ctx.Done():
		return &protocol.EgressInfo{}, nil
	}
	tmu.Lock()
	target = who.SID
	tmu.Unlock()

	at, vt := pickTracks(who.Tracks)
	var want []string
	for _, t := range []*protocol.TrackInfo{at, vt} {
		if t != nil {
			want = append(want, t.SID)
		}
	}
	subscribed := make(chan struct{})
	if err := s.subscribe(want, subscribed); err != nil {
		return nil, err
	}
	var inputs []*rtpInput
	deadline := time.After(pp.cfg.JoinWait)
collect:
	for len(inputs) < len(want) {
		select {
		case sub := <-s.tracks:
			in, err := newRTPInput(sub.track)
			if err != nil {
				pp.log.Warn("skipping track", "track", sub.info.SID, "err", err)
				want = want[:len(want)-1]
				continue
			}
			inputs = append(inputs, in)
		case <-deadline:
			break collect
		case <-s.gone:
			return nil, errors.New("disconnected while subscribing")
		case <-ctx.Done():
			return &protocol.EgressInfo{}, nil
		}
	}
	close(subscribed)
	if len(inputs) == 0 {
		return nil, errors.New("no tracks received")
	}

	dir, err := os.MkdirTemp(pp.cfg.TmpDir, pp.p.EgressID+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	sdp := filepath.Join(dir, "in.sdp")
	if err := os.WriteFile(sdp, []byte(buildSDP(inputs)), 0o600); err != nil {
		return nil, err
	}
	var hasA, hasV bool
	for _, in := range inputs {
		hasA = hasA || in.kind == webrtc.RTPCodecTypeAudio
		hasV = hasV || in.kind == webrtc.RTPCodecTypeVideo
	}
	vars := egress.PathVars{RoomName: pp.p.Room.Name, RoomID: pp.p.Room.SID, Time: time.Now(), PublisherIdentity: req.Identity}
	var started bool
	var smu sync.Mutex
	var enc *encoder
	enc, err = newEncoder(pp.cfg, pp.log, dir, vars, hasA, hasV,
		encoderOutputs{Files: req.FileOutputs, Streams: req.StreamOutputs}, func() {
			smu.Lock()
			ok := started
			smu.Unlock()
			if ok {
				report(&protocol.EgressInfo{StreamResults: enc.relays.Results()})
			}
		})
	if err != nil {
		return nil, err
	}
	if err := enc.start(sdpInputArgs(sdp), 1, 0, streamURLs(req.StreamOutputs), nil); err != nil {
		return nil, err
	}
	pp.mu.Lock()
	pp.enc = enc
	pp.mu.Unlock()

	rctx, stop := context.WithCancel(ctx)
	defer stop()
	// Forwarding outlives a stop request until ffmpeg has finished (see below).
	fwdCtx, fwdStop := context.WithCancel(context.Background())
	defer fwdStop()
	var once sync.Once
	for _, in := range inputs {
		if in.kind == webrtc.RTPCodecTypeVideo {
			go keyFrames(rctx, func() error { return s.room.RequestKeyFrame(in.track) })
		}
		go func() {
			_ = in.forward(fwdCtx, func() {
				once.Do(func() {
					smu.Lock()
					started = true
					smu.Unlock()
					report(&protocol.EgressInfo{Status: protocol.EgressActive, StartedAt: nowMs(), StreamResults: enc.relays.Results()})
				})
			})
		}()
	}
	var encErr error
	select {
	case <-ctx.Done():
	case <-left:
		pp.log.Info("participant left, finishing")
	case <-s.gone:
	case <-enc.proc.Done():
		encErr = enc.proc.Err()
	}
	// Interrupt ffmpeg before leaving the room, while packets still flow:
	// on a quiet RTP input it would wait out a 10 s socket timeout.
	if err := enc.stop(); err != nil && encErr == nil {
		encErr = err
	}
	stop()
	fwdStop()
	s.close()
	if encErr != nil {
		return nil, encErr
	}
	var dur int64
	for _, in := range inputs {
		dur = max(dur, in.durationMs())
	}
	return enc.results(ctx, dur)
}
