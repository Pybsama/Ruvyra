package sfu

import (
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
)

// fakeReceiver builds a simulcast video receiver with measured layer bitrates.
func fakeReceiver(t *testing.T, sid string, bitrates ...uint64) *Receiver {
	t.Helper()
	r := NewReceiver(ReceiverParams{
		TrackSID: sid,
		Kind:     webrtc.RTPCodecTypeVideo,
		Codec:    webrtc.RTPCodecParameters{RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}},
	})
	t.Cleanup(r.Close)
	for i, b := range bitrates {
		ls := &layerState{}
		ls.lastPacket.Store(time.Now().UnixNano())
		ls.bitrate.Store(b)
		r.layers[i].Store(ls)
	}
	return r
}

func fakeDownTrack(t *testing.T, r *Receiver, prio int32) *DownTrack {
	t.Helper()
	d, err := NewDownTrack(r, "PA_sub", "PA_pub|"+r.TrackSID(), nil)
	if err != nil {
		t.Fatal(err)
	}
	d.SetPriority(prio)
	return d
}

func newAlloc(enabled bool, events map[*DownTrack]bool) *StreamAllocator {
	a := &StreamAllocator{p: AllocatorParams{Enabled: enabled, AllowPause: true, OnStreamStateChange: func(d *DownTrack, paused bool) {
		events[d] = paused
	}}, tracks: map[*DownTrack]struct{}{}, trigger: make(chan struct{}, 1), closed: make(chan struct{})}
	a.lastDropAt.Store(time.Now().UnixNano()) // suppress exploration
	return a
}

func TestAllocatorUnlimited(t *testing.T) {
	a := newAlloc(false, map[*DownTrack]bool{})
	d := fakeDownTrack(t, fakeReceiver(t, "TR_a", 150_000, 500_000, 1_500_000), 0)
	a.tracks[d] = struct{}{}
	a.Allocate()
	if d.Forwarder().TargetLayer() != 2 || d.Forwarder().IsStopped() {
		t.Fatalf("unlimited should give top layer, got %d", d.Forwarder().TargetLayer())
	}
}

func TestAllocatorBudgetAndPriority(t *testing.T) {
	a := newAlloc(true, map[*DownTrack]bool{})
	hi := fakeDownTrack(t, fakeReceiver(t, "TR_hi", 150_000, 500_000, 1_500_000), 2)
	lo := fakeDownTrack(t, fakeReceiver(t, "TR_lo", 150_000, 500_000, 1_500_000), 0)
	a.tracks[hi], a.tracks[lo] = struct{}{}, struct{}{}
	a.estimate.Store(800_000)
	a.Allocate()
	if hi.Forwarder().TargetLayer() != 1 || lo.Forwarder().TargetLayer() != 0 {
		t.Fatalf("got hi=%d lo=%d, want 1 and 0", hi.Forwarder().TargetLayer(), lo.Forwarder().TargetLayer())
	}
}

func TestAllocatorPausesWhenStarved(t *testing.T) {
	events := map[*DownTrack]bool{}
	a := newAlloc(true, events)
	d := fakeDownTrack(t, fakeReceiver(t, "TR_a", 150_000, 500_000, 1_500_000), 0)
	a.tracks[d] = struct{}{}
	a.estimate.Store(100_000)
	a.Allocate()
	if !d.Forwarder().IsStopped() || !d.AllocPaused() || events[d] != true {
		t.Fatal("expected paused with event")
	}
	a.estimate.Store(5_000_000)
	a.Allocate()
	if d.Forwarder().IsStopped() || events[d] != false || d.Forwarder().TargetLayer() != 2 {
		t.Fatal("expected resume at top layer")
	}
}

func TestAllocatorRespectsSubscriberPrefs(t *testing.T) {
	a := newAlloc(false, map[*DownTrack]bool{})
	capped := fakeDownTrack(t, fakeReceiver(t, "TR_c", 150_000, 500_000, 1_500_000), 0)
	capped.SetMaxLayer(1)
	off := fakeDownTrack(t, fakeReceiver(t, "TR_o", 150_000, 500_000, 1_500_000), 0)
	off.SetDisabled(true)
	single := fakeDownTrack(t, fakeReceiver(t, "TR_s", 800_000), 0)
	a.tracks[capped], a.tracks[off], a.tracks[single] = struct{}{}, struct{}{}, struct{}{}
	a.Allocate()
	if capped.Forwarder().TargetLayer() != 1 {
		t.Fatalf("cap ignored: %d", capped.Forwarder().TargetLayer())
	}
	if !off.Forwarder().IsStopped() {
		t.Fatal("disabled track should be stopped")
	}
	if single.Forwarder().TargetLayer() != 0 {
		t.Fatalf("non-simulcast should use layer 0, got %d", single.Forwarder().TargetLayer())
	}
}

func TestAllocatorExploresWhenStable(t *testing.T) {
	a := newAlloc(true, map[*DownTrack]bool{})
	a.lastDropAt.Store(time.Now().Add(-time.Minute).UnixNano())
	d := fakeDownTrack(t, fakeReceiver(t, "TR_a", 150_000, 500_000, 1_500_000), 0)
	a.tracks[d] = struct{}{}
	a.estimate.Store(300_000) // fits layer 0 only
	a.Allocate()
	if d.Forwarder().TargetLayer() != 1 {
		t.Fatalf("expected exploratory upgrade to 1, got %d", d.Forwarder().TargetLayer())
	}
	// The probe is held while the estimate doesn't drop: GCC needs the extra
	// traffic to raise its estimate (found by the load tester: probes that
	// lasted one tick never recovered paused video).
	a.Allocate()
	if d.Forwarder().TargetLayer() != 1 {
		t.Fatalf("probe not held, got layer %d", d.Forwarder().TargetLayer())
	}
	// The estimate drops after the probe: back to what fits.
	time.Sleep(time.Millisecond)
	a.SetEstimate(250_000)
	a.Allocate()
	if d.Forwarder().TargetLayer() != 0 {
		t.Fatalf("expected 0 after a drop, got %d", d.Forwarder().TargetLayer())
	}
}

func TestAllocatorResumesPausedTrack(t *testing.T) {
	events := map[*DownTrack]bool{}
	a := newAlloc(true, events)
	a.lastDropAt.Store(time.Now().Add(-time.Minute).UnixNano())
	hi := fakeDownTrack(t, fakeReceiver(t, "TR_a", 500_000), 1)
	lo := fakeDownTrack(t, fakeReceiver(t, "TR_b", 500_000), 0)
	a.tracks[hi], a.tracks[lo] = struct{}{}, struct{}{}
	a.estimate.Store(600_000) // room for one track only
	a.Allocate()
	if hi.Forwarder().TargetLayer() != 0 || lo.Forwarder().TargetLayer() != 0 {
		t.Fatalf("expected probe to resume the paused track: hi=%d lo=%d", hi.Forwarder().TargetLayer(), lo.Forwarder().TargetLayer())
	}
	for range 3 {
		a.Allocate()
	}
	if lo.Forwarder().TargetLayer() != 0 || events[lo] {
		t.Fatalf("resumed track paused again without an estimate drop")
	}
	// Once the estimate grows to cover both, the probe is retired and stays on.
	a.estimate.Store(2_000_000)
	a.Allocate()
	if len(a.probes) != 0 || lo.Forwarder().TargetLayer() != 0 {
		t.Fatalf("probes=%d lo=%d", len(a.probes), lo.Forwarder().TargetLayer())
	}
}

func TestReceiverDemand(t *testing.T) {
	r := fakeReceiver(t, "TR_d", 1, 1, 1)
	got := make(chan int32, 4)
	r.OnDemandChange(func(l int32) { got <- l })
	d := fakeDownTrack(t, r, 0)
	r.AddDownTrack(d)
	d.SetMaxLayer(0)
	r.UpdateDemand() // downgrade 2 -> 0 is delayed
	select {
	case l := <-got:
		t.Fatalf("downgrade should be delayed, got %d", l)
	case <-time.After(100 * time.Millisecond):
	}
	d.SetMaxLayer(2)
	r.UpdateDemand() // back to current demand: cancels the pending downgrade, no event
	d.SetDisabled(true)
	r.UpdateDemand()
	select {
	case l := <-got:
		if l != InvalidLayer {
			t.Fatalf("want -1, got %d", l)
		}
	case <-time.After(demandDowngradeDelay + time.Second):
		t.Fatal("no demand event")
	}
	d.SetDisabled(false)
	r.UpdateDemand() // upgrade is immediate
	select {
	case l := <-got:
		if l != 2 {
			t.Fatalf("want 2, got %d", l)
		}
	case <-time.After(time.Second):
		t.Fatal("upgrade should be immediate")
	}
}
