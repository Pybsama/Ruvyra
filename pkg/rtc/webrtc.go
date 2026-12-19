// Package rtc implements rooms, participants and their WebRTC transports
// (Architecture §3.1–3.8).
package rtc

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime"
	"strings"
	"sync"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/webrtc/v4"

	"github.com/sonambharti/Ruvyra/pkg/config"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/sfu"
)

var videoFeedback = []webrtc.RTCPFeedback{
	{Type: webrtc.TypeRTCPFBGoogREMB},
	{Type: webrtc.TypeRTCPFBTransportCC},
	{Type: webrtc.TypeRTCPFBCCM, Parameter: "fir"},
	{Type: webrtc.TypeRTCPFBNACK},
	{Type: webrtc.TypeRTCPFBNACK, Parameter: "pli"},
}

type codecDef struct {
	mime  string
	pt    webrtc.PayloadType
	rtx   webrtc.PayloadType
	clock uint32
	ch    uint16
	fmtp  string
	kind  webrtc.RTPCodecType
}

var codecDefs = []codecDef{
	{mime: webrtc.MimeTypeOpus, pt: 111, clock: 48000, ch: 2, fmtp: "minptime=10;useinbandfec=1", kind: webrtc.RTPCodecTypeAudio},
	{mime: "audio/red", pt: 63, clock: 48000, ch: 2, fmtp: "111/111", kind: webrtc.RTPCodecTypeAudio},
	{mime: webrtc.MimeTypeVP8, pt: 96, rtx: 97, clock: 90000, kind: webrtc.RTPCodecTypeVideo},
	{mime: webrtc.MimeTypeH264, pt: 125, rtx: 107, clock: 90000, fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", kind: webrtc.RTPCodecTypeVideo},
	{mime: webrtc.MimeTypeH264, pt: 108, rtx: 109, clock: 90000, fmtp: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f", kind: webrtc.RTPCodecTypeVideo},
	{mime: webrtc.MimeTypeVP9, pt: 98, rtx: 99, clock: 90000, fmtp: "profile-id=0", kind: webrtc.RTPCodecTypeVideo},
	{mime: webrtc.MimeTypeAV1, pt: 35, rtx: 36, clock: 90000, kind: webrtc.RTPCodecTypeVideo},
}

// newMediaEngine registers enabled codecs and header extensions (Architecture §3.3).
func newMediaEngine(enabled []config.CodecSpec) (*webrtc.MediaEngine, error) {
	allowed := map[string]bool{}
	for _, c := range enabled {
		allowed[strings.ToLower(c.Mime)] = true
	}
	me := &webrtc.MediaEngine{}
	for _, d := range codecDefs {
		if !allowed[strings.ToLower(d.mime)] {
			continue
		}
		fb := videoFeedback
		if d.kind == webrtc.RTPCodecTypeAudio {
			fb = []webrtc.RTCPFeedback{{Type: webrtc.TypeRTCPFBTransportCC}}
		}
		if err := me.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: d.mime, ClockRate: d.clock, Channels: d.ch, SDPFmtpLine: d.fmtp, RTCPFeedback: fb},
			PayloadType:        d.pt,
		}, d.kind); err != nil {
			return nil, fmt.Errorf("register %s: %w", d.mime, err)
		}
		if d.rtx != 0 {
			if err := me.RegisterCodec(webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeRTX, ClockRate: d.clock, SDPFmtpLine: fmt.Sprintf("apt=%d", d.pt)},
				PayloadType:        d.rtx,
			}, d.kind); err != nil {
				return nil, fmt.Errorf("register rtx for %s: %w", d.mime, err)
			}
		}
	}
	for _, ext := range []struct {
		uri  string
		kind webrtc.RTPCodecType
	}{
		{"urn:ietf:params:rtp-hdrext:sdes:mid", webrtc.RTPCodecTypeAudio},
		{sfu.AudioLevelURI, webrtc.RTPCodecTypeAudio},
	} {
		if err := me.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: ext.uri}, ext.kind); err != nil {
			return nil, err
		}
	}
	return me, nil
}

// WebRTCConfig holds the shared Pion API and connection settings.
type WebRTCConfig struct {
	// API builds publisher PeerConnections.
	API *webrtc.API
	// SubscriberAPI builds subscriber PeerConnections (adds GCC when congestion control is on).
	SubscriberAPI *webrtc.API
	Configuration webrtc.Configuration
	// ICEServers are sent to clients in the join response.
	ICEServers []*protocol.ICEServer

	closers []io.Closer

	ccMu          sync.Mutex
	lastEstimator cc.BandwidthEstimator
}

// GCC bounds (bits/s).
const (
	gccInitialBitrate = 1_500_000
	gccMinBitrate     = 100_000
	gccMaxBitrate     = 20_000_000
)

// NewSubscriberPeerConnection creates a subscriber PC and returns its bandwidth
// estimator (nil when congestion control is off). The cc interceptor reports the
// estimator synchronously during NewPeerConnection, so creation is serialized.
func (w *WebRTCConfig) NewSubscriberPeerConnection() (*webrtc.PeerConnection, cc.BandwidthEstimator, error) {
	w.ccMu.Lock()
	defer w.ccMu.Unlock()
	w.lastEstimator = nil
	pc, err := w.SubscriberAPI.NewPeerConnection(w.Configuration)
	est := w.lastEstimator
	w.lastEstimator = nil
	return pc, est, err
}

// NewWebRTCConfig builds the Pion API from configuration.
func NewWebRTCConfig(cfg *config.Config, logger *slog.Logger) (*WebRTCConfig, error) {
	wc := &WebRTCConfig{}
	buildRegistry := func(withCC bool) (*webrtc.MediaEngine, *interceptor.Registry, error) {
		me, err := newMediaEngine(cfg.Room.EnabledCodecs)
		if err != nil {
			return nil, nil, err
		}
		ir := &interceptor.Registry{}
		// Order matters: for outgoing packets the LAST registered interceptor runs
		// first. GCC must see packets after the TWCC header extension is added, so
		// it is registered BEFORE the TWCC header extension sender.
		if withCC {
			f, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
				return gcc.NewSendSideBWE(
					gcc.SendSideBWEInitialBitrate(gccInitialBitrate),
					gcc.SendSideBWEMinBitrate(gccMinBitrate),
					gcc.SendSideBWEMaxBitrate(gccMaxBitrate),
					gcc.SendSideBWEPacer(gcc.NewNoOpPacer()), // no added latency
				)
			})
			if err != nil {
				return nil, nil, err
			}
			f.OnNewPeerConnection(func(_ string, e cc.BandwidthEstimator) { wc.lastEstimator = e })
			ir.Add(f)
		}
		// Pion's defaults (RegisterDefaultInterceptors) minus the stats
		// interceptor: the server never reads PeerConnection stats, and it
		// cost ~7% of forwarding CPU per packet (Task 8.1 profile).
		// NACK generator+responder, RTCP reports, simulcast extensions, TWCC feedback.
		if err := webrtc.ConfigureNack(me, ir); err != nil {
			return nil, nil, err
		}
		if err := webrtc.ConfigureRTCPReports(ir); err != nil {
			return nil, nil, err
		}
		if err := webrtc.ConfigureSimulcastExtensionHeaders(me); err != nil {
			return nil, nil, err
		}
		if err := webrtc.ConfigureTWCCSender(me, ir); err != nil {
			return nil, nil, err
		}
		// Transport-wide sequence numbers on packets we send (subscriber side).
		if err := webrtc.ConfigureTWCCHeaderExtensionSender(me, ir); err != nil {
			return nil, nil, err
		}
		return me, ir, nil
	}
	me, ir, err := buildRegistry(false)
	if err != nil {
		return nil, err
	}
	subME, subIR, err := buildRegistry(cfg.RTC.CongestionControl.Enabled)
	if err != nil {
		return nil, err
	}

	se := webrtc.SettingEngine{}
	se.SetLite(false)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	// Loopback candidates help local development, but only without node_ip:
	// NAT1To1 would remap the loopback socket to node_ip too, and checks sent
	// from 127.0.0.1 to a remote address fail with EINVAL.
	loopback := cfg.Development && cfg.RTC.NodeIP == ""
	se.SetIncludeLoopbackCandidate(loopback)

	var ifFilter func(string) bool
	if len(cfg.RTC.Interfaces) > 0 {
		allowedIf := map[string]bool{}
		for _, n := range cfg.RTC.Interfaces {
			allowedIf[n] = true
		}
		ifFilter = func(n string) bool { return allowedIf[n] }
		se.SetInterfaceFilter(ifFilter)
	}

	networkTypes := []webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6}
	if cfg.RTC.UDPPort != 0 {
		// One socket carries every participant's media, so the kernel's
		// default ~208 KB buffer overflows under load (RcvbufErrors, seen as
		// packet loss). The kernel caps this at net.core.rmem_max/wmem_max.
		opts := []ice.UDPMuxFromPortOption{
			ice.UDPMuxFromPortWithReadBufferSize(udpMuxBufferSize),
			ice.UDPMuxFromPortWithWriteBufferSize(udpMuxBufferSize),
		}
		if loopback {
			opts = append(opts, ice.UDPMuxFromPortWithLoopback())
		}
		if ifFilter != nil {
			opts = append(opts, ice.UDPMuxFromPortWithInterfaceFilter(ifFilter))
		}
		sockets := udpSendSockets(cfg.RTC.UDPSendSockets)
		var mux *ice.MultiUDPMuxDefault
		if sendNet, nerr := newSendSocketsNet(sockets); nerr == nil && sendNet != nil {
			mux, err = ice.NewMultiUDPMuxFromPort(int(cfg.RTC.UDPPort), append(opts, ice.UDPMuxFromPortWithNet(sendNet))...)
			if err != nil {
				logger.Warn("udp send sockets unavailable, using one socket", "sockets", sockets, "error", err)
				mux = nil
			}
		}
		if mux == nil {
			sockets = 1
			if mux, err = ice.NewMultiUDPMuxFromPort(int(cfg.RTC.UDPPort), opts...); err != nil {
				return nil, fmt.Errorf("rtc: udp mux on port %d: %w", cfg.RTC.UDPPort, err)
			}
		}
		logger.Info("udp mux", "port", cfg.RTC.UDPPort, "send_sockets", sockets)
		se.SetICEUDPMux(mux)
		wc.closers = append(wc.closers, mux)
	} else {
		if err := se.SetEphemeralUDPPortRange(uint16(cfg.RTC.PortRangeStart), uint16(cfg.RTC.PortRangeEnd)); err != nil {
			return nil, err
		}
	}
	if cfg.RTC.TCPPort != 0 {
		ln, err := net.ListenTCP("tcp", &net.TCPAddr{Port: int(cfg.RTC.TCPPort)})
		if err != nil {
			return nil, fmt.Errorf("rtc: tcp mux on port %d: %w", cfg.RTC.TCPPort, err)
		}
		mux := ice.NewTCPMuxDefault(ice.TCPMuxParams{Listener: ln, ReadBufferSize: 8, WriteBufferSize: 4 * 1024 * 1024})
		se.SetICETCPMux(mux)
		wc.closers = append(wc.closers, mux)
		networkTypes = append(networkTypes, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6)
	}
	se.SetNetworkTypes(networkTypes)
	if cfg.RTC.NodeIP != "" {
		// Still supported in pion/webrtc v4.2. Moving to SetICEAddressRewriteRules
		// changes candidate publication and needs a LAN media test first.
		//lint:ignore SA1019 deliberate until migrated with a media test
		se.SetNAT1To1IPs([]string{cfg.RTC.NodeIP}, webrtc.ICECandidateTypeHost)
	}

	wc.API = webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	wc.SubscriberAPI = webrtc.NewAPI(webrtc.WithMediaEngine(subME), webrtc.WithInterceptorRegistry(subIR), webrtc.WithSettingEngine(se))
	wc.Configuration = webrtc.Configuration{SDPSemantics: webrtc.SDPSemanticsUnifiedPlan}

	if len(cfg.RTC.STUNServers) > 0 {
		wc.ICEServers = append(wc.ICEServers, &protocol.ICEServer{URLs: cfg.RTC.STUNServers})
	}
	logger.Info("webrtc configured", "udp_port", cfg.RTC.UDPPort, "tcp_port", cfg.RTC.TCPPort, "node_ip", cfg.RTC.NodeIP)
	return wc, nil
}

// udpSendSockets resolves rtc.udp_send_sockets: 0 picks one per CPU, up to 8.
func udpSendSockets(n int) int {
	if n > 0 {
		return n
	}
	return min(runtime.NumCPU(), 8)
}

// udpMuxBufferSize is the socket buffer requested for the single-port UDP mux.
const udpMuxBufferSize = 4 << 20

// Close releases listeners.
func (w *WebRTCConfig) Close() error {
	var errs []error
	for _, c := range w.closers {
		errs = append(errs, c.Close())
	}
	return errors.Join(errs...)
}
