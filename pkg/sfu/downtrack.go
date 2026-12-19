package sfu

import (
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// bindTrack wraps TrackLocalStaticRTP to observe Bind (negotiation complete).
// Each subscriber gets its own instance, so SSRC/PT/SN state is never shared (ADR-009).
type bindTrack struct {
	*webrtc.TrackLocalStaticRTP
	onBind func()
}

func (b *bindTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	c, err := b.TrackLocalStaticRTP.Bind(ctx)
	if err == nil && b.onBind != nil {
		go b.onBind()
	}
	return c, err
}

// DownTrack forwards one published track to one subscriber.
type DownTrack struct {
	receiver      *Receiver
	local         *bindTrack
	fwd           *Forwarder
	subscriberSID string
	logger        *slog.Logger

	// writeMu keeps SN assignment and the write atomic: layers are read by
	// separate goroutines and would otherwise reorder packets around a switch.
	writeMu sync.Mutex
	// sending (under writeMu) turns true once writes really leave: the track
	// is bound and DTLS is connected. Before that Pion drops writes silently
	// (no SRTP yet), so the forwarder must not see packets: it would start on
	// a keyframe the subscriber never gets.
	sending   bool
	sender    atomic.Pointer[webrtc.RTPSender]
	bound     atomic.Bool
	closeOnce sync.Once
	closed    chan struct{}
	onClose   func()

	packetsSent atomic.Uint64
	bytesSent   atomic.Uint64

	// Subscriber preferences (adaptive stream) and allocator state.
	maxLayer    atomic.Int32
	disabled    atomic.Bool
	allocPaused atomic.Bool
	// Priority is set by the subscriber (screen share > active speaker > others).
	priority atomic.Int32
	// lossX1000 is the subscriber-reported fraction lost (RTCP RR), x1000.
	lossX1000 atomic.Uint32
}

// LossFraction returns the last loss fraction the subscriber reported (0..1).
func (d *DownTrack) LossFraction() float64 { return float64(d.lossX1000.Load()) / 1000 }

// NewDownTrack creates a DownTrack. streamID should be "<publisherSID>|<trackSID>".
func NewDownTrack(r *Receiver, subscriberSID, streamID string, logger *slog.Logger) (*DownTrack, error) {
	if logger == nil {
		logger = slog.Default()
	}
	codec := r.Codec()
	local, err := webrtc.NewTrackLocalStaticRTP(codec.RTPCodecCapability, r.TrackSID(), streamID)
	if err != nil {
		return nil, err
	}
	d := &DownTrack{
		receiver:      r,
		fwd:           NewForwarder(codec.MimeType, codec.ClockRate, r.Kind() == webrtc.RTPCodecTypeVideo),
		subscriberSID: subscriberSID,
		logger:        logger,
		closed:        make(chan struct{}),
	}
	d.local = &bindTrack{TrackLocalStaticRTP: local, onBind: d.handleBind}
	d.maxLayer.Store(MaxLayers - 1)
	if r.Kind() == webrtc.RTPCodecTypeVideo {
		d.fwd.SetTargetLayer(MaxLayers - 1) // best quality until the allocator says otherwise
	}
	return d, nil
}

// SetMaxLayer caps the layer this subscriber wants (adaptive stream).
func (d *DownTrack) SetMaxLayer(l int32) { d.maxLayer.Store(l) }

// MaxLayer returns the subscriber's requested max layer.
func (d *DownTrack) MaxLayer() int32 { return d.maxLayer.Load() }

// SetDisabled turns the track off at the subscriber's request.
func (d *DownTrack) SetDisabled(v bool) { d.disabled.Store(v) }

// Disabled reports the subscriber's disable flag.
func (d *DownTrack) Disabled() bool { return d.disabled.Load() }

// SetPriority sets the allocation priority.
func (d *DownTrack) SetPriority(p int32) { d.priority.Store(p) }

// Priority returns the allocation priority.
func (d *DownTrack) Priority() int32 { return d.priority.Load() }

// AllocPaused reports whether the allocator paused this track.
func (d *DownTrack) AllocPaused() bool { return d.allocPaused.Load() }

// applyAllocation sets the forwarding target. Returns true if the paused state changed.
func (d *DownTrack) applyAllocation(target int32, paused bool) bool {
	if !paused && target >= 0 {
		d.fwd.SetTargetLayer(target)
	}
	d.fwd.SetPaused(paused || d.disabled.Load())
	return d.allocPaused.Swap(paused) != paused
}

// TrackLocal returns the track to add to the subscriber PeerConnection.
func (d *DownTrack) TrackLocal() webrtc.TrackLocal { return d.local }

// Receiver returns the source receiver.
func (d *DownTrack) Receiver() *Receiver { return d.receiver }

// Forwarder exposes layer control (allocator, adaptive stream).
func (d *DownTrack) Forwarder() *Forwarder { return d.fwd }

// SubscriberSID returns the subscriber's participant SID.
func (d *DownTrack) SubscriberSID() string { return d.subscriberSID }

// Kind returns the media kind.
func (d *DownTrack) Kind() webrtc.RTPCodecType { return d.receiver.Kind() }

// SetSender records the RTPSender after AddTrack and starts reading its RTCP.
func (d *DownTrack) SetSender(s *webrtc.RTPSender) {
	d.sender.Store(s)
	go d.rtcpLoop(s)
}

// Sender returns the RTPSender (nil before SetSender).
func (d *DownTrack) Sender() *webrtc.RTPSender { return d.sender.Load() }

// OnClose registers a callback run once on Close.
func (d *DownTrack) OnClose(f func()) { d.onClose = f }

// Stats returns packets and bytes sent.
func (d *DownTrack) Stats() (packets, bytes uint64) { return d.packetsSent.Load(), d.bytesSent.Load() }

// Bound reports whether negotiation completed for this track (Bind called).
func (d *DownTrack) Bound() bool { return d.bound.Load() }

func (d *DownTrack) handleBind() {
	d.logger.Debug("downtrack bound", "track", d.receiver.TrackSID(), "target", d.fwd.TargetLayer())
	d.bound.Store(true)
	d.receiver.SendPLI(d.fwd.TargetLayer())
}

// WriteRTP is called by the Receiver for every incoming packet of any layer.
func (d *DownTrack) WriteRTP(layer int32, pkt *rtp.Packet) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if !d.sending {
		if !d.canSend() {
			return
		}
		d.sending = true
		d.receiver.SendPLI(d.fwd.TargetLayer())
	}
	res := d.fwd.Process(layer, pkt.SequenceNumber, pkt.Timestamp, pkt.Payload)
	if res.NeedKeyframe {
		d.receiver.SendPLI(d.fwd.TargetLayer())
	}
	if res.Drop {
		return
	}
	out := rtp.Packet{Header: pkt.Header, Payload: pkt.Payload}
	out.SequenceNumber = res.SN
	out.Timestamp = res.TS
	// Extension IDs were negotiated with the publisher; interceptors on the
	// subscriber PC add their own (TWCC, abs-send-time).
	out.Extension = false
	out.Extensions = nil
	out.ExtensionProfile = 0
	out.Padding = false
	out.PaddingSize = 0
	if err := d.local.WriteRTP(&out); err == nil {
		if d.packetsSent.Add(1) == 1 {
			d.logger.Debug("downtrack first packet", "track", d.receiver.TrackSID(), "layer", layer)
		}
		d.bytesSent.Add(uint64(len(pkt.Payload) + 12))
		telemetry.AddPackets(telemetry.Out, d.receiver.Kind() == webrtc.RTPCodecTypeVideo, 1, len(pkt.Payload))
	} else if d.packetsSent.Load() == 0 {
		d.logger.Debug("downtrack write failed", "track", d.receiver.TrackSID(), "error", err)
	}
}

// canSend reports whether a write now reaches the subscriber: the track is
// bound and the sender's DTLS transport is connected (Pion starts SRTP with
// it, so the first write after this succeeds).
func (d *DownTrack) canSend() bool {
	if !d.bound.Load() {
		return false
	}
	s := d.sender.Load()
	if s == nil {
		return false
	}
	t := s.Transport()
	return t != nil && t.State() == webrtc.DTLSTransportStateConnected
}

func (d *DownTrack) rtcpLoop(s *webrtc.RTPSender) {
	for {
		pkts, _, err := s.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch pk := p.(type) {
			case *rtcp.ReceiverReport:
				for _, rep := range pk.Reports {
					d.lossX1000.Store(uint32(rep.FractionLost) * 1000 / 256)
				}
			case *rtcp.TransportLayerNack:
				n := 0
				for _, pair := range pk.Nacks {
					n += len(pair.PacketList())
				}
				telemetry.IncNACK(n)
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				l := d.fwd.CurrentLayer()
				if l == InvalidLayer {
					l = d.fwd.TargetLayer()
				}
				d.receiver.SendPLI(l)
			}
		}
	}
}

// Close detaches from the receiver. Removing the sender from the PeerConnection is
// the subscriber's job (OnClose).
func (d *DownTrack) Close() {
	d.closeOnce.Do(func() {
		close(d.closed)
		d.receiver.RemoveDownTrack(d)
		if d.onClose != nil {
			d.onClose()
		}
	})
}
