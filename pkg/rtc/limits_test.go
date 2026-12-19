package rtc

import (
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// replySink keeps the reasons of request_response messages.
type replySink struct {
	mu      sync.Mutex
	reasons []protocol.RequestReason
	tracks  int
}

func (s *replySink) Send(_ protocol.MessageType, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch m := v.(type) {
	case *protocol.RequestResponse:
		s.reasons = append(s.reasons, m.Reason)
	case *protocol.TrackPublishedResponse:
		s.tracks++
	}
	return nil
}
func (s *replySink) Close() {}

func (s *replySink) take() (protocol.RequestReason, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var r protocol.RequestReason
	if n := len(s.reasons); n > 0 {
		r = s.reasons[n-1]
	}
	s.reasons = nil
	t := s.tracks
	s.tracks = 0
	return r, t
}

// Security.md §4: oversized or malformed client input is refused with a
// request_response, and nothing is created.
func TestClientInputLimits(t *testing.T) {
	cfg := config.Default()
	cfg.RTC.UDPPort, cfg.RTC.TCPPort = 0, 0
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	wc, err := NewWebRTCConfig(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	rm := NewRoomManager(cfg, wc, "n", NopRoomListener{}, log)
	room, err := rm.GetOrCreateRoom("limits", true, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { room.Close(protocol.ReasonRoomDeleted) })
	sink := &replySink{}
	yes := true
	p, err := room.Join(ParticipantParams{
		Identity: "alice",
		Grants:   &auth.Grants{RoomJoin: true, Room: "limits", CanPublish: &yes, CanUpdateOwnMetadata: true},
		Sink:     sink, WebRTC: wc, Config: cfg, Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	sink.take()

	long := strings.Repeat("x", MaxNameLength+1)
	layers := make([]*protocol.SimulcastLayer, 4)
	for i := range layers {
		layers[i] = &protocol.SimulcastLayer{}
	}
	cases := []struct {
		name   string
		mt     protocol.MessageType
		msg    any
		reason protocol.RequestReason
	}{
		{"huge offer", protocol.ClientOffer, &protocol.SessionDescription{Type: "offer", SDP: strings.Repeat("a", MaxSDPSize+1)}, protocol.RequestLimitExceeded},
		{"huge answer", protocol.ClientAnswer, &protocol.SessionDescription{Type: "answer", SDP: strings.Repeat("a", MaxSDPSize+1)}, protocol.RequestLimitExceeded},
		{"no type", protocol.ClientAddTrack, &protocol.AddTrackRequest{CID: "c"}, protocol.RequestInvalid},
		{"bad type", protocol.ClientAddTrack, &protocol.AddTrackRequest{CID: "c", Type: "data"}, protocol.RequestInvalid},
		{"long cid", protocol.ClientAddTrack, &protocol.AddTrackRequest{CID: long, Type: protocol.TrackTypeAudio}, protocol.RequestLimitExceeded},
		{"long name", protocol.ClientAddTrack, &protocol.AddTrackRequest{CID: "c", Name: long, Type: protocol.TrackTypeAudio}, protocol.RequestLimitExceeded},
		{"4 layers", protocol.ClientAddTrack, &protocol.AddTrackRequest{CID: "c", Type: protocol.TrackTypeVideo, Layers: layers}, protocol.RequestLimitExceeded},
		{"long participant name", protocol.ClientUpdateMetadata, &protocol.UpdateMetadataRequest{Name: &long}, protocol.RequestLimitExceeded},
	}
	for _, tc := range cases {
		p.HandleMessage(tc.mt, tc.msg)
		if got, tracks := sink.take(); got != tc.reason || tracks != 0 {
			t.Errorf("%s: reason %q tracks %d, want %q and no track", tc.name, got, tracks, tc.reason)
		}
	}
	if p.ToProto().Name == long {
		t.Error("long name applied")
	}

	// The limits leave valid requests alone.
	p.HandleMessage(protocol.ClientAddTrack, &protocol.AddTrackRequest{CID: "ok", Name: "mic", Type: protocol.TrackTypeAudio})
	if got, tracks := sink.take(); got != "" || tracks != 1 {
		t.Errorf("valid add_track: reason %q tracks %d", got, tracks)
	}
}
