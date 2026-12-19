package sfu

import (
	"errors"
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// MaxLayers is the number of simulcast spatial layers supported.
const MaxLayers = 3

// AudioLevelURI is the RFC 6464 header extension URI.
const AudioLevelURI = "urn:ietf:params:rtp-hdrext:ssrc-audio-level"

const (
	pliMinInterval    = 500 * time.Millisecond
	layerActiveWindow = 2 * time.Second
	readBufferSize    = 1500
)

// ReceiverParams configures a Receiver.
type ReceiverParams struct {
	TrackSID string
	Kind     webrtc.RTPCodecType
	Codec    webrtc.RTPCodecParameters
	// RIDToLayer maps RIDs to spatial layers. nil = default q/h/f.
	RIDToLayer map[string]int32
	// Simulcast is true when the publisher declared more than one layer.
	Simulcast bool
	// SendPLI writes a PLI for ssrc to the publisher.
	SendPLI func(ssrc uint32)
	// OnAudioLevel is called for every audio packet carrying RFC 6464 level.
	OnAudioLevel func(level uint8, voice bool)
	Logger       *slog.Logger
}

type layerState struct {
	track      *webrtc.TrackRemote
	ssrc       uint32
	lastPacket atomic.Int64 // unix nanos
	bytes      atomic.Uint64
	lastPLI    atomic.Int64
	bitrate    atomic.Uint64 // bits/s, updated by stats tick
	lastBytes  uint64

	// Loss tracking: written only by the layer's read loop.
	started    bool
	highestExt uint32 // extended highest sequence number
	// Read by the stats tick.
	extHighest atomic.Uint32
	received   atomic.Uint32
	lastExp    uint32
	lastRecv   uint32
	loss       atomic.Uint32 // fraction lost in last window, x1000
}

// observeSeq updates extended sequence tracking (read loop only).
func (ls *layerState) observeSeq(sn uint16) {
	ls.received.Add(1)
	if !ls.started {
		ls.started = true
		ls.highestExt = uint32(sn)
		ls.extHighest.Store(ls.highestExt)
		return
	}
	cur := uint16(ls.highestExt)
	if seqNewer(sn, cur) {
		if sn < cur { // wrapped
			ls.highestExt += 1 << 16
		}
		ls.highestExt = ls.highestExt&0xFFFF0000 | uint32(sn)
		ls.extHighest.Store(ls.highestExt)
	}
}

// Receiver owns the incoming layers of one published track and fans packets out
// to DownTracks. The hot path takes no locks: DownTracks are an atomic snapshot.
type Receiver struct {
	p          ReceiverParams
	layers     [MaxLayers]atomic.Pointer[layerState]
	audioExtID atomic.Uint32

	dtMu       sync.Mutex
	downTracks atomic.Pointer[[]*DownTrack]

	closeOnce sync.Once
	closed    chan struct{}
	active    atomic.Int32 // running read loops
	onClose   func()

	// Dynacast: highest layer any subscriber wants.
	demandMu    sync.Mutex
	demand      int32
	demandTimer *time.Timer
	onDemand    func(maxLayer int32)
}

// demandDowngradeDelay avoids flapping publisher layers off and on.
const demandDowngradeDelay = 3 * time.Second

// OnDemandChange registers the dynacast callback (video only).
func (r *Receiver) OnDemandChange(f func(maxLayer int32)) { r.onDemand = f }

// UpdateDemand recomputes the highest wanted layer. Upgrades apply immediately,
// downgrades after demandDowngradeDelay (Architecture §3.4 Dynacast).
func (r *Receiver) UpdateDemand() {
	if r.p.Kind != webrtc.RTPCodecTypeVideo {
		return
	}
	want := InvalidLayer
	for _, d := range r.DownTracks() {
		if !d.Disabled() && d.MaxLayer() > want {
			want = d.MaxLayer()
		}
	}
	r.demandMu.Lock()
	defer r.demandMu.Unlock()
	if r.demandTimer != nil {
		r.demandTimer.Stop()
		r.demandTimer = nil
	}
	switch {
	case want > r.demand:
		r.demand = want
		if r.onDemand != nil {
			go r.onDemand(want)
		}
	case want < r.demand:
		r.demandTimer = time.AfterFunc(demandDowngradeDelay, func() {
			r.demandMu.Lock()
			r.demandTimer = nil
			changed := r.demand != want
			r.demand = want
			r.demandMu.Unlock()
			if changed && r.onDemand != nil {
				r.onDemand(want)
			}
		})
	}
}

// Demand returns the current dynacast demand.
func (r *Receiver) Demand() int32 {
	r.demandMu.Lock()
	defer r.demandMu.Unlock()
	return r.demand
}

// NewReceiver creates a receiver. Add layers with AddLayer.
func NewReceiver(p ReceiverParams) *Receiver {
	if p.Logger == nil {
		p.Logger = slog.Default()
	}
	r := &Receiver{p: p, closed: make(chan struct{}), demand: MaxLayers - 1}
	empty := []*DownTrack{}
	r.downTracks.Store(&empty)
	go r.statsLoop()
	return r
}

// TrackSID returns the published track SID.
func (r *Receiver) TrackSID() string { return r.p.TrackSID }

// Kind returns the media kind.
func (r *Receiver) Kind() webrtc.RTPCodecType { return r.p.Kind }

// Codec returns the negotiated publisher codec.
func (r *Receiver) Codec() webrtc.RTPCodecParameters { return r.p.Codec }

// OnClose registers a callback run once when all layers have ended or Close is called.
func (r *Receiver) OnClose(f func()) { r.onClose = f }

// LayerForRID maps a RID to a spatial layer index.
func (r *Receiver) LayerForRID(rid string) int32 {
	if rid == "" {
		return 0
	}
	if r.p.RIDToLayer != nil {
		if l, ok := r.p.RIDToLayer[rid]; ok {
			return l
		}
	}
	switch rid {
	case "q", "0":
		return 0
	case "h", "1":
		return 1
	case "f", "2":
		return 2
	}
	return 0
}

// SetAudioLevelExtID sets the negotiated RFC 6464 extension ID (0 = none).
func (r *Receiver) SetAudioLevelExtID(id uint8) { r.audioExtID.Store(uint32(id)) }

// AddLayer starts reading a TrackRemote as the given layer.
func (r *Receiver) AddLayer(track *webrtc.TrackRemote, layer int32) {
	if layer < 0 || layer >= MaxLayers {
		layer = 0
	}
	ls := &layerState{track: track, ssrc: uint32(track.SSRC())}
	ls.lastPacket.Store(time.Now().UnixNano())
	r.layers[layer].Store(ls)
	r.active.Add(1)
	go r.readLoop(layer, ls)
}

// Simulcast reports whether the track is simulcast (declared, or more than one layer seen).
func (r *Receiver) Simulcast() bool {
	if r.p.Simulcast {
		return true
	}
	n := 0
	for i := range r.layers {
		if r.layers[i].Load() != nil {
			n++
		}
	}
	return n > 1
}

// MaxActiveLayer returns the highest layer that received packets recently.
func (r *Receiver) MaxActiveLayer() int32 {
	now := time.Now().UnixNano()
	for l := int32(MaxLayers - 1); l >= 0; l-- {
		ls := r.layers[l].Load()
		if ls != nil && now-ls.lastPacket.Load() < int64(layerActiveWindow) {
			return l
		}
	}
	return InvalidLayer
}

// LayerBitrate returns the measured bitrate of a layer in bits/s.
func (r *Receiver) LayerBitrate(l int32) uint64 {
	if l < 0 || l >= MaxLayers {
		return 0
	}
	if ls := r.layers[l].Load(); ls != nil {
		return ls.bitrate.Load()
	}
	return 0
}

// LossFraction returns the worst upstream loss (0..1) over active layers in the last second.
func (r *Receiver) LossFraction() float64 {
	var worst uint32
	for i := range r.layers {
		if ls := r.layers[i].Load(); ls != nil {
			if l := ls.loss.Load(); l > worst {
				worst = l
			}
		}
	}
	return float64(worst) / 1000
}

// SendPLI requests a keyframe on layer (falls back to any existing layer), rate limited.
func (r *Receiver) SendPLI(layer int32) {
	if r.p.Kind != webrtc.RTPCodecTypeVideo || r.p.SendPLI == nil {
		return
	}
	if layer < 0 || layer >= MaxLayers || r.layers[layer].Load() == nil {
		layer = r.MaxActiveLayer()
		if layer < 0 {
			return
		}
	}
	ls := r.layers[layer].Load()
	if ls == nil {
		return
	}
	now := time.Now().UnixNano()
	last := ls.lastPLI.Load()
	if now-last < int64(pliMinInterval) || !ls.lastPLI.CompareAndSwap(last, now) {
		return
	}
	telemetry.IncPLI()
	r.p.SendPLI(ls.ssrc)
}

// AddDownTrack attaches a subscriber.
func (r *Receiver) AddDownTrack(d *DownTrack) {
	r.dtMu.Lock()
	defer r.dtMu.Unlock()
	old := *r.downTracks.Load()
	next := make([]*DownTrack, 0, len(old)+1)
	for _, x := range old {
		if x != d {
			next = append(next, x)
		}
	}
	next = append(next, d)
	r.downTracks.Store(&next)
}

// RemoveDownTrack detaches a subscriber.
func (r *Receiver) RemoveDownTrack(d *DownTrack) {
	r.dtMu.Lock()
	defer r.dtMu.Unlock()
	old := *r.downTracks.Load()
	next := make([]*DownTrack, 0, len(old))
	for _, x := range old {
		if x != d {
			next = append(next, x)
		}
	}
	r.downTracks.Store(&next)
}

// DownTracks returns the current subscriber snapshot.
func (r *Receiver) DownTracks() []*DownTrack { return *r.downTracks.Load() }

// Close stops the receiver and closes all its DownTracks.
func (r *Receiver) Close() {
	r.closeOnce.Do(func() {
		close(r.closed)
		r.demandMu.Lock()
		if r.demandTimer != nil {
			r.demandTimer.Stop()
		}
		r.demandMu.Unlock()
		for _, d := range r.DownTracks() {
			d.Close()
		}
		if r.onClose != nil {
			r.onClose()
		}
	})
}

// Closed returns a channel closed when the receiver stops.
func (r *Receiver) Closed() <-chan struct{} { return r.closed }

func (r *Receiver) readLoop(layer int32, ls *layerState) {
	defer func() {
		if r.active.Add(-1) == 0 {
			r.Close()
		}
	}()
	buf := make([]byte, readBufferSize)
	var pkt rtp.Packet
	isAudio := r.p.Kind == webrtc.RTPCodecTypeAudio
	for {
		select {
		case <-r.closed:
			return
		default:
		}
		n, _, err := ls.track.Read(buf)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				r.p.Logger.Debug("receiver read ended", "track", r.p.TrackSID, "layer", layer, "error", err)
			}
			return
		}
		if err := pkt.Unmarshal(buf[:n]); err != nil {
			continue
		}
		ls.lastPacket.Store(time.Now().UnixNano())
		ls.bytes.Add(uint64(n))
		ls.observeSeq(pkt.SequenceNumber)
		telemetry.AddPackets(telemetry.In, !isAudio, 1, len(pkt.Payload))

		if isAudio && r.p.OnAudioLevel != nil {
			if id := uint8(r.audioExtID.Load()); id != 0 {
				if ext := pkt.GetExtension(id); len(ext) > 0 {
					var al rtp.AudioLevelExtension
					if al.Unmarshal(ext) == nil {
						r.p.OnAudioLevel(al.Level, al.Voice)
					}
				}
			}
		}

		for _, d := range *r.downTracks.Load() {
			d.WriteRTP(layer, &pkt)
		}
	}
}

func (r *Receiver) statsLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.closed:
			return
		case <-t.C:
			for i := range r.layers {
				if ls := r.layers[i].Load(); ls != nil {
					b := ls.bytes.Load()
					ls.bitrate.Store((b - ls.lastBytes) * 8)
					ls.lastBytes = b
					exp, recv := ls.extHighest.Load(), ls.received.Load()
					dExp, dRecv := exp-ls.lastExp, recv-ls.lastRecv
					if ls.lastExp == 0 && ls.lastRecv == 0 {
						dExp = dRecv // first window: no baseline yet
					}
					ls.lastExp, ls.lastRecv = exp, recv
					if dExp > 0 && dRecv < dExp {
						ls.loss.Store((dExp - dRecv) * 1000 / dExp)
					} else {
						ls.loss.Store(0)
					}
				}
			}
		}
	}
}
