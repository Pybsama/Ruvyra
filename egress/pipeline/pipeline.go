// Package pipeline runs one egress on the worker (Architecture §9): it joins
// the room as a hidden recorder, captures media and writes or streams it.
//
//   - track:          one track, no transcoding (Pion ogg writer, or RTP → ffmpeg -c copy)
//   - participant:    one identity's camera + microphone, RTP → ffmpeg (H.264/AAC) → MP4 / RTMP
//   - room_composite: the web template in Chromium on Xvfb + PulseAudio → ffmpeg → MP4 / HLS / RTMP
package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/sonambharti/Ruvyra/egress/upload"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Params describe one egress job.
type Params struct {
	EgressID string
	Kind     string // protocol.EgressRoomComposite | EgressTrack | EgressParticipant
	Room     *protocol.Room
	URL      string // server URL to join
	Token    string // recorder join token

	Composite   *protocol.RoomCompositeEgressRequest
	Track       *protocol.TrackEgressRequest
	Participant *protocol.ParticipantEgressRequest
}

// ParseJob builds Params from an assignment.
func ParseJob(a *protocol.JobAssignment) (*Params, error) {
	if a.Job == nil || a.Job.Egress == nil {
		return nil, fmt.Errorf("assignment without egress job")
	}
	e := a.Job.Egress
	p := &Params{EgressID: e.EgressID, Kind: e.Type, Room: a.Job.Room, URL: a.URL, Token: a.Token}
	if p.Room == nil {
		p.Room = &protocol.Room{}
	}
	var err error
	switch e.Type {
	case protocol.EgressRoomComposite:
		p.Composite = &protocol.RoomCompositeEgressRequest{}
		err = json.Unmarshal(e.Request, p.Composite)
	case protocol.EgressTrack:
		p.Track = &protocol.TrackEgressRequest{}
		err = json.Unmarshal(e.Request, p.Track)
	case protocol.EgressParticipant:
		p.Participant = &protocol.ParticipantEgressRequest{}
		err = json.Unmarshal(e.Request, p.Participant)
	default:
		return nil, fmt.Errorf("unknown egress type %q", e.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("bad egress request: %w", err)
	}
	return p, nil
}

// Cost is the capacity units a job uses (Architecture §9).
func Cost(kind string) float64 {
	switch kind {
	case protocol.EgressRoomComposite:
		return 3
	case protocol.EgressParticipant:
		return 2
	default:
		return 1
	}
}

// Reporter receives progress: the first call with status active means
// recording started; later calls carry stream result changes.
type Reporter func(info *protocol.EgressInfo)

// Pipeline is one running egress.
type Pipeline interface {
	// Run records until ctx is cancelled (stop) or the source ends (room
	// closed, participant left, track unpublished). It returns the final
	// results; outputs are finalized and uploaded before it returns.
	Run(ctx context.Context, report Reporter) (*protocol.EgressInfo, error)
	// UpdateStream adds and removes stream URLs while running.
	UpdateStream(add, remove []string) error
}

// Factory creates pipelines.
type Factory func(p *Params) (Pipeline, error)

// Config is shared by all pipelines of a worker.
type Config struct {
	TmpDir    string          // scratch space for files being written
	Uploads   upload.Defaults // local output root and default S3 settings
	FFmpeg    string          // ffmpeg binary
	Chromium  string          // chromium binary (composite)
	Xvfb      string          // Xvfb binary (composite)
	Template  *TemplateServer // serves the web template (composite)
	Width     int             // composite video size
	Height    int
	JoinWait  time.Duration // how long to wait for tracks / the participant
	Logger    *slog.Logger
	PactlPath string // pactl binary (composite audio)
}

func (c *Config) withDefaults() *Config {
	out := *c
	if out.FFmpeg == "" {
		out.FFmpeg = "ffmpeg"
	}
	if out.Chromium == "" {
		out.Chromium = "chromium"
	}
	if out.Xvfb == "" {
		out.Xvfb = "Xvfb"
	}
	if out.PactlPath == "" {
		out.PactlPath = "pactl"
	}
	if out.Width == 0 || out.Height == 0 {
		out.Width, out.Height = 1280, 720
	}
	if out.JoinWait == 0 {
		out.JoinWait = 15 * time.Second
	}
	if out.Logger == nil {
		out.Logger = slog.Default()
	}
	return &out
}

// NewFactory returns the factory for real pipelines.
func NewFactory(cfg Config) Factory {
	c := cfg.withDefaults()
	return func(p *Params) (Pipeline, error) {
		log := c.Logger.With("egress", p.EgressID, "room", p.Room.Name, "kind", p.Kind)
		switch p.Kind {
		case protocol.EgressTrack:
			return newTrackPipeline(c, p, log), nil
		case protocol.EgressParticipant:
			return newParticipantPipeline(c, p, log), nil
		case protocol.EgressRoomComposite:
			if c.Template == nil {
				return nil, fmt.Errorf("room composite needs the web template (-template-dir)")
			}
			return newCompositePipeline(c, p, log), nil
		}
		return nil, fmt.Errorf("unknown egress type %q", p.Kind)
	}
}

func nowMs() int64 { return time.Now().UnixMilli() }
