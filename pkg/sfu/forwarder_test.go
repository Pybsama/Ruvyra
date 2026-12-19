package sfu

import (
	"testing"
	"time"
)

var (
	vp8Key   = []byte{0x10, 0x00}
	vp8Delta = []byte{0x10, 0x01}
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newVideoFwd() (*Forwarder, *clock) {
	c := &clock{t: time.Unix(1000, 0)}
	f := NewForwarder(MimeVP8, 90000, true)
	f.now = c.now
	return f, c
}

func TestForwarderWaitsForKeyframe(t *testing.T) {
	f, _ := newVideoFwd()
	if r := f.Process(0, 1, 100, vp8Key); !r.Drop {
		t.Fatal("must drop with no target")
	}
	f.SetTargetLayer(0)
	r := f.Process(0, 2, 100, vp8Delta)
	if !r.Drop || !r.NeedKeyframe {
		t.Fatalf("delta before keyframe: %+v", r)
	}
	r = f.Process(0, 3, 200, vp8Key)
	if r.Drop || !r.Switched || r.SN != 3 || r.TS != 200 {
		t.Fatalf("keyframe start: %+v", r)
	}
	r = f.Process(0, 4, 300, vp8Delta)
	if r.Drop || r.SN != 4 || r.TS != 300 || r.NeedKeyframe {
		t.Fatalf("continuation: %+v", r)
	}
}

func TestForwarderLayerSwitchContinuity(t *testing.T) {
	f, c := newVideoFwd()
	f.SetTargetLayer(0)
	f.Process(0, 100, 9000, vp8Key)
	f.Process(0, 101, 12000, vp8Delta)

	f.SetTargetLayer(2)
	// Packets of layer 2 without keyframe are dropped; layer 0 keeps flowing.
	if r := f.Process(2, 5000, 777000, vp8Delta); !r.Drop || !r.NeedKeyframe {
		t.Fatalf("expected drop + keyframe request: %+v", r)
	}
	r := f.Process(0, 102, 15000, vp8Delta)
	if r.Drop || r.SN != 102 || !r.NeedKeyframe {
		t.Fatalf("current layer should continue while switch pending: %+v", r)
	}
	c.t = c.t.Add(33 * time.Millisecond)
	r = f.Process(2, 5001, 780000, vp8Key)
	if r.Drop || !r.Switched || r.SN != 103 {
		t.Fatalf("switch must continue SN at 103: %+v", r)
	}
	wantTS := uint32(15000 + 2970) // 33ms * 90kHz
	if r.TS != wantTS {
		t.Fatalf("ts after switch = %d want %d", r.TS, wantTS)
	}
	// Old layer now dropped.
	if r := f.Process(0, 103, 18000, vp8Delta); !r.Drop {
		t.Fatal("old layer must be dropped after switch")
	}
	r = f.Process(2, 5002, 783000, vp8Delta)
	if r.SN != 104 || r.TS != wantTS+3000 {
		t.Fatalf("post-switch munging: %+v", r)
	}
	// A late packet from before the switch point is dropped.
	if r := f.Process(2, 5000, 777000, vp8Delta); !r.Drop {
		t.Fatal("pre-switch packet must be dropped")
	}
}

func TestForwarderFallbackLowerLayer(t *testing.T) {
	f, _ := newVideoFwd()
	f.SetTargetLayer(2)
	r := f.Process(0, 10, 100, vp8Key)
	if r.Drop || !r.NeedKeyframe {
		t.Fatalf("lower layer keyframe should start stream while waiting for target: %+v", r)
	}
	if f.CurrentLayer() != 0 || !f.SwitchPending() {
		t.Fatal("expected current=0 with pending switch")
	}
}

func TestForwarderSequenceWrap(t *testing.T) {
	f, _ := newVideoFwd()
	f.SetTargetLayer(0)
	f.Process(0, 65534, 0, vp8Key)
	f.Process(0, 65535, 1, vp8Delta)
	r := f.Process(0, 0, 2, vp8Delta)
	if r.Drop || r.SN != 0 {
		t.Fatalf("wrap: %+v", r)
	}
	if !seqNewer(0, 65535) || seqNewer(65535, 0) {
		t.Fatal("seqNewer wrap broken")
	}
}

func TestForwarderMuteResume(t *testing.T) {
	f, c := newVideoFwd()
	f.SetTargetLayer(0)
	f.Process(0, 1, 1000, vp8Key)
	f.SetMuted(true)
	if r := f.Process(0, 2, 2000, vp8Key); !r.Drop {
		t.Fatal("muted must drop")
	}
	f.SetMuted(false)
	if r := f.Process(0, 50, 50000, vp8Delta); !r.Drop {
		t.Fatal("must wait for keyframe after resume")
	}
	c.t = c.t.Add(time.Second)
	r := f.Process(0, 51, 51000, vp8Key)
	if r.Drop || r.SN != 2 || r.TS != 1000+90000 {
		t.Fatalf("resume continuity: %+v", r)
	}
}

func TestForwarderAudio(t *testing.T) {
	f := NewForwarder(MimeOpus, 48000, false)
	r := f.Process(0, 7, 960, []byte{0x01})
	if r.Drop || r.SN != 7 || r.TS != 960 {
		t.Fatalf("audio should forward immediately: %+v", r)
	}
	if r := f.Process(0, 8, 1920, []byte{0x01}); r.Drop || r.NeedKeyframe {
		t.Fatalf("audio continuation: %+v", r)
	}
}

func TestForwarderDropsPaddingWithoutGap(t *testing.T) {
	f, _ := newVideoFwd()
	f.SetTargetLayer(0)
	f.Process(0, 10, 100, vp8Key)
	if r := f.Process(0, 11, 100, nil); !r.Drop {
		t.Fatal("padding must be dropped")
	}
	if r := f.Process(0, 12, 200, vp8Delta); r.Drop || r.SN != 11 {
		t.Fatalf("expected SN 11 after padding, got %+v", r)
	}
}

func TestLayerStateLossTracking(t *testing.T) {
	ls := &layerState{}
	for _, sn := range []uint16{65530, 65531, 65533, 65535, 0, 1} { // 65532, 65534 lost; wraps
		ls.observeSeq(sn)
	}
	if ls.highestExt != 1<<16|1 {
		t.Fatalf("extended highest = %d", ls.highestExt)
	}
	if exp := ls.highestExt - 65530 + 1; exp-ls.received.Load() != 2 {
		t.Fatalf("expected 2 lost, got %d", exp-ls.received.Load())
	}
	ls.observeSeq(65535) // late packet must not move highest
	if ls.highestExt != 1<<16|1 {
		t.Fatal("late packet moved highest")
	}
}
