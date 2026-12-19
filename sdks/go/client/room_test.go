package client

import (
	"testing"

	"github.com/pion/webrtc/v4"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

func info(sid string, v uint32, state protocol.ParticipantState, tracks ...string) *protocol.ParticipantInfo {
	p := &protocol.ParticipantInfo{SID: sid, State: state, Version: v}
	for _, t := range tracks {
		p.Tracks = append(p.Tracks, &protocol.TrackInfo{SID: t})
	}
	return p
}

func update(r *Room, ps ...*protocol.ParticipantInfo) {
	r.handleParticipantUpdate(&protocol.ParticipantUpdate{Participants: ps})
}

// Snapshots can arrive out of order. An older one must not overwrite a newer
// one: an update without a just-published track used to hide that track.
func TestParticipantUpdateOrdering(t *testing.T) {
	r := &Room{
		remotes:       map[string]*protocol.ParticipantInfo{},
		left:          map[string]uint32{},
		pendingTracks: map[string]*webrtc.TrackRemote{},
	}
	var left int
	r.opts.Callbacks.OnParticipantLeft = func(*protocol.ParticipantInfo) { left++ }

	update(r, info("PA_b", 3, protocol.StateActive, "TR_a", "TR_v"))
	update(r, info("PA_b", 2, protocol.StateActive, "TR_a")) // stale
	if got := len(r.remotes["PA_b"].Tracks); got != 2 {
		t.Fatalf("stale snapshot applied: %d tracks", got)
	}
	update(r, info("PA_b", 3, protocol.StateActive, "TR_a", "TR_v")) // same version is fine
	update(r, info("PA_b", 4, protocol.StateDisconnected))
	if _, ok := r.remotes["PA_b"]; ok || left != 1 {
		t.Fatalf("disconnect not applied: present=%v left=%d", ok, left)
	}
	update(r, info("PA_b", 3, protocol.StateActive, "TR_a")) // late snapshot of a gone participant
	if _, ok := r.remotes["PA_b"]; ok {
		t.Fatal("late snapshot resurrected a participant that left")
	}

	// Servers without versions (0) are always accepted.
	update(r, info("PA_c", 0, protocol.StateActive, "TR_x"))
	update(r, info("PA_c", 0, protocol.StateActive))
	if got := len(r.remotes["PA_c"].Tracks); got != 0 {
		t.Fatalf("unversioned update dropped: %d tracks", got)
	}

	// The local participant follows the same rule.
	r.local = info("PA_me", 5, protocol.StateActive, "TR_m")
	update(r, info("PA_me", 4, protocol.StateActive))
	if len(r.local.Tracks) != 1 {
		t.Fatal("stale local snapshot applied")
	}
}
