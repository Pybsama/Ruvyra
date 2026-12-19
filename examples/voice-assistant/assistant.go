package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/agents"
	"github.com/sonambharti/Ruvyra/sdks/go/client"
)

// Transcript is the payload of a transcription data packet (Architecture
// §5.6): one finished segment of speech, by the user or the assistant.
type Transcript struct {
	ParticipantIdentity string `json:"participant_identity"`
	SegmentID           string `json:"segment_id"`
	Text                string `json:"text"`
	Final               bool   `json:"final"`
}

// jobMetadata is the optional dispatch metadata: which participant the
// assistant serves.
type jobMetadata struct {
	Participant string `json:"participant"`
}

// Assistant bridges one room participant to an OpenAI Realtime session.
type Assistant struct {
	Realtime RealtimeConfig
	Log      *slog.Logger
}

// Entrypoint runs one job.
//
// Linked participant: the assistant talks to one person, named in the
// dispatch metadata ({"participant": "alice"}) or else the first person to
// join. It subscribes only to that person's microphone and leaves when they
// leave. Audio is Opus end to end: RTP from the room goes to the model and
// the model's RTP is published to the room unchanged.
func (a *Assistant) Entrypoint(ctx context.Context, job *agents.JobContext) error {
	log := a.Log.With("job", job.Job.ID, "room", job.Job.Room.Name)
	var meta jobMetadata
	if job.Job.Metadata != "" {
		_ = json.Unmarshal([]byte(job.Job.Metadata), &meta)
	}

	var (
		linked  atomic.Value // string: identity once known
		call    atomic.Pointer[realtimeCall]
		started sync.Once
	)
	linked.Store(meta.Participant)

	// Callbacks run on the client's goroutines, possibly before ConnectWith
	// returns: read the room through job.Room().
	subscribeMic := func(p *protocol.ParticipantInfo) {
		room := job.Room()
		if p.Identity != linked.Load().(string) || room == nil {
			return
		}
		var sids []string
		for _, t := range p.Tracks {
			if t.Type == protocol.TrackTypeAudio && (t.Source == protocol.SourceMicrophone || t.Source == "") {
				sids = append(sids, t.SID)
			}
		}
		if len(sids) > 0 {
			_ = room.SetSubscribed(sids, true)
		}
	}

	room, err := job.ConnectWith(ctx, agents.AutoSubscribeNone, client.ConnectOptions{Logger: log, Callbacks: client.Callbacks{
		OnParticipantUpdate: func(p *protocol.ParticipantInfo) { subscribeMic(p) },
		OnParticipantLeft: func(p *protocol.ParticipantInfo) {
			if p.Identity == linked.Load().(string) {
				job.Shutdown("linked participant left")
			}
		},
		OnTrackSubscribed: func(t *webrtc.TrackRemote, info *protocol.TrackInfo, p *protocol.ParticipantInfo) {
			if p.Identity != linked.Load().(string) || t.Kind() != webrtc.RTPCodecTypeAudio {
				return
			}
			go func() {
				// The model connection may still be starting; drop audio until then.
				for {
					pkt, _, err := t.ReadRTP()
					if err != nil {
						return
					}
					if c := call.Load(); c != nil {
						_ = c.ToModel.WriteRTP(pkt)
					}
				}
			}()
		},
	}})
	if err != nil {
		return err
	}

	user, err := job.WaitForParticipant(ctx, meta.Participant)
	if err != nil {
		return err
	}
	linked.Store(user.Identity)
	log = log.With("participant", user.Identity)

	// The assistant's voice in the room.
	voice, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "assistant", "assistant")
	if err != nil {
		return err
	}
	if _, _, err := room.PublishTrack(ctx, voice, client.PublishOptions{Name: "assistant", Source: protocol.SourceMicrophone}); err != nil {
		return err
	}

	self := room.LocalParticipant().Identity
	publish := func(t Transcript) {
		b, _ := json.Marshal(t)
		if err := room.PublishData(b, client.DataOptions{Kind: protocol.DataKindTranscription, Reliable: true}); err != nil {
			log.Debug("transcript not sent", "err", err)
		}
	}
	c, err := dialRealtime(ctx, &a.Realtime,
		func(t *webrtc.TrackRemote) {
			started.Do(func() { log.Info("model audio connected") })
			buf := make([]byte, 1500)
			for {
				n, _, err := t.Read(buf)
				if err != nil {
					if !errors.Is(err, io.EOF) {
						log.Debug("model audio ended", "err", err)
					}
					return
				}
				if _, err := voice.Write(buf[:n]); err != nil && !errors.Is(err, io.ErrClosedPipe) {
					return
				}
			}
		},
		func(typ string, raw []byte) {
			var ev struct {
				ItemID     string `json:"item_id"`
				Transcript string `json:"transcript"`
				Error      *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(raw, &ev)
			switch typ {
			case "conversation.item.input_audio_transcription.completed":
				publish(Transcript{ParticipantIdentity: user.Identity, SegmentID: ev.ItemID, Text: ev.Transcript, Final: true})
			case "response.output_audio_transcript.done":
				publish(Transcript{ParticipantIdentity: self, SegmentID: ev.ItemID, Text: ev.Transcript, Final: true})
			case "error":
				if ev.Error != nil {
					log.Warn("realtime error", "message", ev.Error.Message)
				}
			}
		})
	if err != nil {
		return err
	}
	call.Store(c)
	job.AddShutdownCallback(func() { _ = c.Close() })
	log.Info("assistant ready")

	// Tracks published before we knew who to serve.
	for _, p := range room.RemoteParticipants() {
		subscribeMic(p)
	}
	return nil // the job lasts until the room or the linked participant goes away
}
