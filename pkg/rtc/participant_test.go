package rtc

import (
	"log/slog"
	"sync"
	"testing"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

type recordSink struct {
	mu    sync.Mutex
	types []protocol.MessageType
}

func (s *recordSink) Send(t protocol.MessageType, _ any) error {
	s.mu.Lock()
	s.types = append(s.types, t)
	s.mu.Unlock()
	return nil
}
func (s *recordSink) Close() {}

// A room broadcast can reach a participant between its insertion into the
// room and its join response; the join must still be sent first (found by
// the load tester: "expected join, got update").
func TestJoinIsFirstMessage(t *testing.T) {
	sink := &recordSink{}
	p := &Participant{logger: slog.Default()}
	p.sink.Store(&sinkBox{s: sink})

	p.SendMessage(protocol.ServerUpdate, &protocol.ParticipantUpdate{})
	p.SendMessage(protocol.ServerSpeakersChanged, &protocol.SpeakersChanged{})
	if len(sink.types) != 0 {
		t.Fatalf("sent before join: %v", sink.types)
	}
	p.sendJoin(&protocol.JoinResponse{})
	p.SendMessage(protocol.ServerUpdate, &protocol.ParticipantUpdate{})

	want := []protocol.MessageType{protocol.ServerJoin, protocol.ServerUpdate, protocol.ServerSpeakersChanged, protocol.ServerUpdate}
	if len(sink.types) != len(want) {
		t.Fatalf("got %v, want %v", sink.types, want)
	}
	for i := range want {
		if sink.types[i] != want[i] {
			t.Fatalf("got %v, want %v", sink.types, want)
		}
	}
}
