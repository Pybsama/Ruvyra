package sfu

import (
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/webrtc/v4"
)

// Default per-layer costs (bits/s) used before a layer's bitrate is measured.
var defaultLayerCost = [MaxLayers]uint64{150_000, 500_000, 1_500_000}

const (
	defaultAudioCost   = 50_000
	allocateInterval   = time.Second
	probeUpgradeAfter  = 8 * time.Second // quiet time after an estimate drop before probing
	probeInterval      = 3 * time.Second // between successive probes while the estimate holds
	estimateDropMargin = 0.9
)

// AllocatorParams configures a StreamAllocator.
type AllocatorParams struct {
	// Enabled turns bandwidth-based allocation on (rtc.congestion_control.enabled).
	Enabled bool
	// AllowPause lets the allocator pause video that doesn't fit.
	AllowPause bool
	// OnStreamStateChange is called when the allocator pauses or resumes a track.
	OnStreamStateChange func(d *DownTrack, paused bool)
	Logger              *slog.Logger
}

// StreamAllocator assigns simulcast layers to one subscriber's video tracks
// within the estimated bandwidth (Architecture §3.4, ADR-010).
type StreamAllocator struct {
	p AllocatorParams

	mu     sync.Mutex
	tracks map[*DownTrack]struct{}

	estimate    atomic.Int64 // bits/s, 0 = unknown
	lastDropAt  atomic.Int64 // unix nanos of the last estimate decrease
	lastProbeAt time.Time
	allocMu     sync.Mutex           // serializes Allocate; guards probes and lastProbeAt
	probes      map[*DownTrack]probe // upgrades granted beyond the estimate
	trigger     chan struct{}
	closed      chan struct{}
	closeOnce   sync.Once
}

// probe is an exploratory grant above the estimate. GCC only raises its
// estimate when we actually send more, so a probe is held until the estimate
// covers it or drops after the probe started.
type probe struct {
	layer int32
	at    time.Time
}

// NewStreamAllocator creates and starts an allocator.
func NewStreamAllocator(p AllocatorParams) *StreamAllocator {
	if p.Logger == nil {
		p.Logger = slog.Default()
	}
	a := &StreamAllocator{p: p, tracks: map[*DownTrack]struct{}{}, trigger: make(chan struct{}, 1), closed: make(chan struct{})}
	go a.run()
	return a
}

// SetEstimator subscribes to a GCC estimator.
func (a *StreamAllocator) SetEstimator(e cc.BandwidthEstimator) {
	if e == nil {
		return
	}
	a.estimate.Store(int64(e.GetTargetBitrate()))
	e.OnTargetBitrateChange(func(b int) { a.SetEstimate(int64(b)) })
}

// SetEstimate updates the bandwidth estimate (bits/s).
func (a *StreamAllocator) SetEstimate(bps int64) {
	prev := a.estimate.Swap(bps)
	telemetry.ObserveBWE(int(bps))
	if prev > 0 && float64(bps) < float64(prev)*estimateDropMargin {
		a.lastDropAt.Store(time.Now().UnixNano())
		telemetry.BWEDrop()
		a.Trigger()
	}
}

// Estimate returns the current estimate.
func (a *StreamAllocator) Estimate() int64 { return a.estimate.Load() }

// Add registers a down track.
func (a *StreamAllocator) Add(d *DownTrack) {
	a.mu.Lock()
	a.tracks[d] = struct{}{}
	a.mu.Unlock()
	a.Trigger()
}

// Remove unregisters a down track.
func (a *StreamAllocator) Remove(d *DownTrack) {
	a.mu.Lock()
	delete(a.tracks, d)
	a.mu.Unlock()
	a.Trigger()
}

// Trigger requests a reallocation soon.
func (a *StreamAllocator) Trigger() {
	select {
	case a.trigger <- struct{}{}:
	default:
	}
}

// Close stops the allocator.
func (a *StreamAllocator) Close() { a.closeOnce.Do(func() { close(a.closed) }) }

func (a *StreamAllocator) run() {
	t := time.NewTicker(allocateInterval)
	defer t.Stop()
	for {
		select {
		case <-a.closed:
			return
		case <-t.C:
		case <-a.trigger:
		}
		a.Allocate()
	}
}

func layerCost(d *DownTrack, l int32) uint64 {
	if l < 0 {
		return 0
	}
	if b := d.Receiver().LayerBitrate(l); b > 0 {
		return b
	}
	if !d.Receiver().Simulcast() {
		return defaultLayerCost[1]
	}
	return defaultLayerCost[l]
}

// desiredLayer is the best layer the subscriber wants and the publisher sends.
func desiredLayer(d *DownTrack) int32 {
	if d.Disabled() {
		return InvalidLayer
	}
	want := d.MaxLayer()
	if !d.Receiver().Simulcast() && want > 0 {
		want = 0
	}
	if active := d.Receiver().MaxActiveLayer(); active >= 0 && active < want {
		want = active
	}
	return want
}

// Allocate runs one allocation pass. Exported for tests.
func (a *StreamAllocator) Allocate() {
	a.allocMu.Lock()
	defer a.allocMu.Unlock()
	if a.probes == nil {
		a.probes = map[*DownTrack]probe{}
	}
	a.mu.Lock()
	var video []*DownTrack
	var audioCost uint64
	for d := range a.tracks {
		if d.Kind() == webrtc.RTPCodecTypeVideo {
			video = append(video, d)
		} else if b := d.Receiver().LayerBitrate(0); b > 0 {
			audioCost += b
		} else {
			audioCost += defaultAudioCost
		}
	}
	a.mu.Unlock()

	sort.SliceStable(video, func(i, j int) bool {
		if video[i].Priority() != video[j].Priority() {
			return video[i].Priority() > video[j].Priority()
		}
		return video[i].Receiver().TrackSID() < video[j].Receiver().TrackSID()
	})

	estimate := a.estimate.Load()
	unlimited := !a.p.Enabled || estimate <= 0
	budget := estimate - int64(audioCost)

	targets := make([]int32, len(video))
	paused := make([]bool, len(video))
	limited := false
	// Pass 1: the lowest layer for everyone, in priority order.
	for i, d := range video {
		want := desiredLayer(d)
		if want < 0 {
			targets[i], paused[i] = InvalidLayer, false
			continue
		}
		c := int64(layerCost(d, 0))
		if unlimited || budget >= c || !a.p.AllowPause {
			targets[i] = 0
			budget -= c
		} else {
			targets[i], paused[i] = InvalidLayer, true
			limited = true
		}
	}
	// Pass 2: upgrade layer by layer in priority order.
	for i, d := range video {
		if targets[i] < 0 {
			continue
		}
		want := desiredLayer(d)
		for l := targets[i] + 1; l <= want; l++ {
			c := int64(layerCost(d, l) - layerCost(d, l-1))
			if !unlimited && budget < c {
				limited = true
				break
			}
			budget -= c
			targets[i] = l
		}
	}
	// Hold earlier probes unless the estimate dropped since they started (the
	// network pushed back) or the budget now covers them.
	lastDrop := time.Unix(0, a.lastDropAt.Load())
	present := make(map[*DownTrack]bool, len(video))
	for i, d := range video {
		present[d] = true
		pr, ok := a.probes[d]
		if !ok {
			continue
		}
		want := desiredLayer(d)
		switch {
		case unlimited || want < 0 || lastDrop.After(pr.at) || targets[i] >= pr.layer:
			delete(a.probes, d)
		default:
			targets[i], paused[i] = min(pr.layer, want), false
		}
	}
	for d := range a.probes {
		if !present[d] {
			delete(a.probes, d)
		}
	}
	// Exploration: GCC cannot ramp past what we send, so when the estimate has
	// been stable, grant one more step to the highest-priority limited track.
	if limited && !unlimited && time.Since(lastDrop) > probeUpgradeAfter && time.Since(a.lastProbeAt) > probeInterval {
		for i, d := range video {
			if want := desiredLayer(d); paused[i] || targets[i] < want {
				if paused[i] {
					targets[i], paused[i] = 0, false
				} else {
					targets[i]++
				}
				a.probes[d] = probe{layer: targets[i], at: time.Now()}
				a.lastProbeAt = time.Now()
				break
			}
		}
	}

	for i, d := range video {
		if d.applyAllocation(targets[i], paused[i]) && a.p.OnStreamStateChange != nil {
			a.p.OnStreamStateChange(d, paused[i])
		}
	}
}
