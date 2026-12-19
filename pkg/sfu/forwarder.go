package sfu

import (
	"sync"
	"time"
)

// InvalidLayer means "no layer".
const InvalidLayer int32 = -1

// ForwardResult tells the caller what to do with a packet.
type ForwardResult struct {
	Drop bool
	SN   uint16
	TS   uint32
	// Switched is true when this packet starts a new layer (or the first packet).
	Switched bool
	// NeedKeyframe asks the caller to request a keyframe on the target layer.
	NeedKeyframe bool
}

// Forwarder decides which packets of which layer go to one subscriber and rewrites
// sequence numbers and timestamps so the subscriber sees one continuous stream
// (Architecture §3.4, ADR-009).
type Forwarder struct {
	mu sync.Mutex

	mime      string
	clockRate uint32
	video     bool
	now       func() time.Time

	current, target int32
	muted, paused   bool

	started  bool
	lastSN   uint16
	lastTS   uint32
	lastAt   time.Time
	snOffset uint16
	tsOffset uint32
	// firstSN is the first output SN after the latest switch; older packets are dropped.
	firstSN uint16
}

// NewForwarder creates a forwarder. Audio starts targeting layer 0.
func NewForwarder(mime string, clockRate uint32, video bool) *Forwarder {
	f := &Forwarder{mime: mime, clockRate: clockRate, video: video, now: time.Now, current: InvalidLayer, target: InvalidLayer}
	if !video {
		f.target = 0
	}
	return f
}

// seqNewer reports whether a is after b in uint16 sequence space.
func seqNewer(a, b uint16) bool { return a != b && int16(a-b) > 0 }

// SetTargetLayer sets the desired spatial layer (InvalidLayer = forward nothing).
func (f *Forwarder) SetTargetLayer(l int32) {
	f.mu.Lock()
	f.target = l
	f.mu.Unlock()
}

// TargetLayer returns the desired layer.
func (f *Forwarder) TargetLayer() int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.target
}

// CurrentLayer returns the layer being forwarded (InvalidLayer if none).
func (f *Forwarder) CurrentLayer() int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.current
}

// SwitchPending reports whether the forwarder waits for a keyframe.
func (f *Forwarder) SwitchPending() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.target != InvalidLayer && f.current != f.target && !f.muted && !f.paused
}

// SetMuted stops/starts forwarding because the publisher muted.
func (f *Forwarder) SetMuted(m bool) { f.setStopped(&f.muted, m) }

// SetPaused stops/starts forwarding because of allocation or subscriber disable.
func (f *Forwarder) SetPaused(p bool) { f.setStopped(&f.paused, p) }

// IsStopped reports whether muted or paused.
func (f *Forwarder) IsStopped() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.muted || f.paused
}

func (f *Forwarder) setStopped(flag *bool, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if *flag == v {
		return
	}
	*flag = v
	if !f.muted && !f.paused {
		// Resuming: re-sync on the next keyframe with continuous numbering.
		f.current = InvalidLayer
	}
}

// Process handles one incoming packet from layer.
func (f *Forwarder) Process(layer int32, sn uint16, ts uint32, payload []byte) ForwardResult {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.muted || f.paused || f.target == InvalidLayer {
		return ForwardResult{Drop: true}
	}

	if layer != f.current {
		canSwitch := layer == f.target || (f.current == InvalidLayer && layer < f.target)
		if !canSwitch {
			return ForwardResult{Drop: true}
		}
		if f.video && !IsKeyframe(f.mime, payload) {
			return ForwardResult{Drop: true, NeedKeyframe: true}
		}
		now := f.now()
		if !f.started {
			f.snOffset, f.tsOffset = 0, 0
			f.started = true
		} else {
			f.snOffset = sn - (f.lastSN + 1)
			delta := uint32(now.Sub(f.lastAt).Seconds() * float64(f.clockRate))
			if delta == 0 {
				delta = 1
			}
			f.tsOffset = ts - (f.lastTS + delta)
		}
		f.current = layer
		outSN, outTS := sn-f.snOffset, ts-f.tsOffset
		f.lastSN, f.lastTS, f.lastAt, f.firstSN = outSN, outTS, now, outSN
		return ForwardResult{SN: outSN, TS: outTS, Switched: true, NeedKeyframe: f.current != f.target}
	}

	outSN, outTS := sn-f.snOffset, ts-f.tsOffset
	if len(payload) == 0 {
		// Padding-only packet (bandwidth probing by the publisher): drop it and
		// shift numbering so the subscriber sees no gap.
		if seqNewer(outSN, f.lastSN) {
			f.snOffset++
		}
		return ForwardResult{Drop: true}
	}
	if seqNewer(f.firstSN, outSN) {
		// Older than the switch point: would collide with the previous layer's numbering.
		return ForwardResult{Drop: true}
	}
	if seqNewer(outSN, f.lastSN) {
		f.lastSN, f.lastTS, f.lastAt = outSN, outTS, f.now()
	}
	return ForwardResult{SN: outSN, TS: outTS, NeedKeyframe: f.target != InvalidLayer && f.current != f.target}
}
