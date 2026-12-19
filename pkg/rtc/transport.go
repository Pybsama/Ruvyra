package rtc

import (
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

const negotiationDebounce = 50 * time.Millisecond

// ErrTransportClosed is returned after Close.
var ErrTransportClosed = errors.New("rtc: transport closed")

// TransportParams configures a PCTransport.
type TransportParams struct {
	Target         protocol.SignalTarget
	WebRTC         *WebRTCConfig
	OnICECandidate func(c webrtc.ICECandidateInit, target protocol.SignalTarget)
	// OnOffer is called with server-generated offers (subscriber transport only).
	OnOffer func(sd webrtc.SessionDescription)
	Logger  *slog.Logger
}

type negState int

const (
	negIdle negState = iota
	negAwaitingAnswer
)

// PCTransport wraps a PeerConnection with candidate buffering and a serialized,
// coalescing negotiation queue (Architecture §3.3).
type PCTransport struct {
	p         TransportParams
	pc        *webrtc.PeerConnection
	estimator cc.BandwidthEstimator

	mu                sync.Mutex
	pendingCandidates []webrtc.ICECandidateInit
	state             negState
	renegotiate       bool
	restartICE        bool
	timer             *time.Timer
	closed            bool
}

// NewPCTransport creates the PeerConnection.
func NewPCTransport(p TransportParams) (*PCTransport, error) {
	if p.Logger == nil {
		p.Logger = slog.Default()
	}
	var (
		pc  *webrtc.PeerConnection
		est cc.BandwidthEstimator
		err error
	)
	if p.Target == protocol.TargetSubscriber {
		pc, est, err = p.WebRTC.NewSubscriberPeerConnection()
	} else {
		pc, err = p.WebRTC.API.NewPeerConnection(p.WebRTC.Configuration)
	}
	if err != nil {
		return nil, err
	}
	t := &PCTransport{p: p, pc: pc, estimator: est}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || p.OnICECandidate == nil {
			return
		}
		p.OnICECandidate(c.ToJSON(), p.Target)
	})
	return t, nil
}

// Estimator returns the bandwidth estimator (subscriber with congestion control only).
func (t *PCTransport) Estimator() cc.BandwidthEstimator { return t.estimator }

// PC returns the underlying PeerConnection.
func (t *PCTransport) PC() *webrtc.PeerConnection { return t.pc }

// AddICECandidate adds a remote candidate, buffering until the remote description is set.
func (t *PCTransport) AddICECandidate(c webrtc.ICECandidateInit) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return ErrTransportClosed
	}
	if t.pc.RemoteDescription() == nil {
		t.pendingCandidates = append(t.pendingCandidates, c)
		return nil
	}
	return t.pc.AddICECandidate(c)
}

// must hold t.mu
func (t *PCTransport) flushCandidatesLocked() {
	for _, c := range t.pendingCandidates {
		if err := t.pc.AddICECandidate(c); err != nil {
			t.p.Logger.Debug("add buffered candidate failed", "error", err)
		}
	}
	t.pendingCandidates = nil
}

// HandleRemoteOffer applies a client offer and returns the answer (publisher transport).
func (t *PCTransport) HandleRemoteOffer(sd webrtc.SessionDescription) (webrtc.SessionDescription, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return webrtc.SessionDescription{}, ErrTransportClosed
	}
	if err := t.pc.SetRemoteDescription(sd); err != nil {
		return webrtc.SessionDescription{}, err
	}
	t.flushCandidatesLocked()
	answer, err := t.pc.CreateAnswer(nil)
	if err != nil {
		return webrtc.SessionDescription{}, err
	}
	if err := t.pc.SetLocalDescription(answer); err != nil {
		return webrtc.SessionDescription{}, err
	}
	return answer, nil
}

// HandleRemoteAnswer applies the client's answer to our offer (subscriber transport).
func (t *PCTransport) HandleRemoteAnswer(sd webrtc.SessionDescription) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrTransportClosed
	}
	if t.state != negAwaitingAnswer {
		t.mu.Unlock()
		return errors.New("rtc: unexpected answer")
	}
	err := t.pc.SetRemoteDescription(sd)
	t.state = negIdle
	if err == nil {
		t.flushCandidatesLocked()
	}
	again := t.renegotiate
	t.renegotiate = false
	t.mu.Unlock()
	if again {
		t.Negotiate(false)
	}
	return err
}

// Negotiate schedules a (debounced) server offer. iceRestart forces an ICE restart.
func (t *PCTransport) Negotiate(iceRestart bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	if iceRestart {
		t.restartICE = true
	}
	if t.timer == nil {
		t.timer = time.AfterFunc(negotiationDebounce, t.createOffer)
	}
}

func (t *PCTransport) createOffer() {
	t.mu.Lock()
	t.timer = nil
	if t.closed {
		t.mu.Unlock()
		return
	}
	if t.state == negAwaitingAnswer {
		// One offer at a time: re-offer as soon as the pending answer arrives.
		t.renegotiate = true
		t.mu.Unlock()
		return
	}
	restart := t.restartICE
	t.restartICE = false
	offer, err := t.pc.CreateOffer(&webrtc.OfferOptions{ICERestart: restart})
	if err == nil {
		err = t.pc.SetLocalDescription(offer)
	}
	if err != nil {
		t.mu.Unlock()
		t.p.Logger.Warn("create offer failed", "target", t.p.Target, "error", err)
		return
	}
	t.state = negAwaitingAnswer
	t.mu.Unlock()
	if t.p.OnOffer != nil {
		t.p.OnOffer(offer)
	}
}

// Resume is called after the signal connection was replaced. An offer that may
// have been lost is re-sent, and an ICE restart follows.
func (t *PCTransport) Resume() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	// Restart ICE only when media is actually unhealthy: a pure signaling drop
	// leaves the selected candidate pair working, and a restart would pause media.
	restart := !iceHealthy(t.pc.ICEConnectionState())
	var resend *webrtc.SessionDescription
	if t.state == negAwaitingAnswer {
		resend = t.pc.LocalDescription()
		t.renegotiate = true
		t.restartICE = t.restartICE || restart
	}
	t.mu.Unlock()
	if resend != nil {
		if t.p.OnOffer != nil {
			t.p.OnOffer(*resend)
		}
		return
	}
	if restart {
		t.Negotiate(true)
	}
}

func iceHealthy(s webrtc.ICEConnectionState) bool {
	return s == webrtc.ICEConnectionStateConnected || s == webrtc.ICEConnectionStateCompleted
}

// Close closes the PeerConnection.
func (t *PCTransport) Close() {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.closed = true
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	t.mu.Unlock()
	_ = t.pc.Close()
}

// toICECandidateInit converts a protocol candidate.
func toICECandidateInit(c protocol.ICECandidate) webrtc.ICECandidateInit {
	return webrtc.ICECandidateInit{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex, UsernameFragment: c.UsernameFragment}
}

// fromICECandidateInit converts to a protocol candidate.
func fromICECandidateInit(c webrtc.ICECandidateInit) protocol.ICECandidate {
	return protocol.ICECandidate{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex, UsernameFragment: c.UsernameFragment}
}
