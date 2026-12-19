// Package telemetry holds Ruvyra's Prometheus metrics (Architecture §13).
//
// Media hot paths only touch atomic counters (Inc* helpers); they are turned
// into Prometheus samples at scrape time. Room/participant/track gauges come
// from a snapshot function registered by the server (SetSnapshotSource), so this
// package does not depend on pkg/rtc.
package telemetry

import (
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const ns = "ruvyra"

// Media kinds and directions used as label values.
const (
	KindAudio = "audio"
	KindVideo = "video"
	In        = "in"
	Out       = "out"
)

// Snapshot is the current node state, computed at scrape time.
type Snapshot struct {
	Rooms            int
	Participants     map[string]int // by participant kind
	TracksPublished  map[string]int // by media kind
	TracksSubscribed map[string]int // by media kind
}

var (
	registry = prometheus.NewRegistry()

	snapMu   sync.RWMutex
	snapshot func() Snapshot

	// counters[direction][kind]
	packets [2][2]atomic.Uint64
	bytes   [2][2]atomic.Uint64
	nacks   atomic.Uint64
	plis    atomic.Uint64

	packetLoss = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: ns, Name: "packet_loss_ratio",
		Help:    "Per-participant packet loss ratio, sampled every quality interval.",
		Buckets: []float64{0, 0.005, 0.01, 0.02, 0.03, 0.05, 0.1, 0.2, 0.5, 1},
	})
	bwe = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: ns, Name: "bwe_bps",
		Help:    "Subscriber bandwidth estimates used by the stream allocator.",
		Buckets: prometheus.ExponentialBuckets(100_000, 2, 9), // 100 kbps … 25.6 Mbps
	})
	bweDrops = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: ns, Name: "bwe_drops_total",
		Help: "Bandwidth estimate decreases of more than 10% (the network or delay-based detector pushed back).",
	})
	webhookEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "webhook_events_total", Help: "Webhook deliveries by outcome.",
	}, []string{"status"})
	egressActive = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: ns, Name: "egress_active", Help: "Egress jobs currently running.",
	})
	agentJobs = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "agent_jobs_total", Help: "Agent jobs by final status.",
	}, []string{"status"})
	signalMessages = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "signal_messages_total", Help: "Signaling messages by type and direction.",
	}, []string{"type", "direction"})
)

func init() {
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		packetLoss, bwe, bweDrops, webhookEvents, egressActive, agentJobs, signalMessages,
		stateCollector{},
	)
}

// Handler serves /metrics.
func Handler() http.Handler {
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// Gatherer exposes the registry (tests).
func Gatherer() prometheus.Gatherer { return registry }

// SetSnapshotSource registers the function that reports node state.
func SetSnapshotSource(f func() Snapshot) {
	snapMu.Lock()
	snapshot = f
	snapMu.Unlock()
}

func dirIdx(d string) int {
	if d == Out {
		return 1
	}
	return 0
}

func kindIdx(video bool) int {
	if video {
		return 1
	}
	return 0
}

// AddPackets counts forwarded RTP (hot path: atomics only).
func AddPackets(direction string, video bool, n, size int) {
	packets[dirIdx(direction)][kindIdx(video)].Add(uint64(n))
	bytes[dirIdx(direction)][kindIdx(video)].Add(uint64(size))
}

// IncNACK counts NACKs received from subscribers.
func IncNACK(n int) { nacks.Add(uint64(n)) }

// IncPLI counts PLIs sent to publishers.
func IncPLI() { plis.Add(1) }

// ObservePacketLoss records a loss ratio sample.
func ObservePacketLoss(ratio float64) { packetLoss.Observe(ratio) }

// ObserveBWE records a bandwidth estimate in bits per second.
func ObserveBWE(bps int) { bwe.Observe(float64(bps)) }

// BWEDrop counts a bandwidth estimate decrease of more than 10%.
func BWEDrop() { bweDrops.Inc() }

// WebhookEvent counts a webhook outcome: delivered, failed or dropped.
func WebhookEvent(status string) { webhookEvents.WithLabelValues(status).Inc() }

// EgressActive adjusts the running egress gauge.
func EgressActive(delta int) { egressActive.Add(float64(delta)) }

// AgentJob counts a finished agent job by status.
func AgentJob(status string) { agentJobs.WithLabelValues(status).Inc() }

// SignalMessage counts a signaling message.
func SignalMessage(msgType, direction string) {
	signalMessages.WithLabelValues(msgType, direction).Inc()
}

// stateCollector emits gauges and atomic counters at scrape time.
type stateCollector struct{}

var (
	descRooms        = prometheus.NewDesc(ns+"_rooms_total", "Open rooms on this node.", nil, nil)
	descParticipants = prometheus.NewDesc(ns+"_participants_total", "Connected participants by kind.", []string{"kind"}, nil)
	descPublished    = prometheus.NewDesc(ns+"_tracks_published_total", "Published tracks by media kind.", []string{"kind"}, nil)
	descSubscribed   = prometheus.NewDesc(ns+"_tracks_subscribed_total", "Subscribed tracks by media kind.", []string{"kind"}, nil)
	descPackets      = prometheus.NewDesc(ns+"_packets_total", "RTP packets forwarded.", []string{"direction", "kind"}, nil)
	descBytes        = prometheus.NewDesc(ns+"_bytes_total", "RTP payload bytes forwarded.", []string{"direction", "kind"}, nil)
	descNACK         = prometheus.NewDesc(ns+"_nack_total", "NACKs received from subscribers.", nil, nil)
	descPLI          = prometheus.NewDesc(ns+"_pli_total", "PLIs sent to publishers.", nil, nil)
)

func (stateCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descRooms, descParticipants, descPublished, descSubscribed, descPackets, descBytes, descNACK, descPLI} {
		ch <- d
	}
}

func (stateCollector) Collect(ch chan<- prometheus.Metric) {
	snapMu.RLock()
	f := snapshot
	snapMu.RUnlock()
	var s Snapshot
	if f != nil {
		s = f()
	}
	ch <- prometheus.MustNewConstMetric(descRooms, prometheus.GaugeValue, float64(s.Rooms))
	for k, v := range s.Participants {
		ch <- prometheus.MustNewConstMetric(descParticipants, prometheus.GaugeValue, float64(v), k)
	}
	for _, kind := range []string{KindAudio, KindVideo} {
		ch <- prometheus.MustNewConstMetric(descPublished, prometheus.GaugeValue, float64(s.TracksPublished[kind]), kind)
		ch <- prometheus.MustNewConstMetric(descSubscribed, prometheus.GaugeValue, float64(s.TracksSubscribed[kind]), kind)
	}
	for d, dir := range []string{In, Out} {
		for k, kind := range []string{KindAudio, KindVideo} {
			ch <- prometheus.MustNewConstMetric(descPackets, prometheus.CounterValue, float64(packets[d][k].Load()), dir, kind)
			ch <- prometheus.MustNewConstMetric(descBytes, prometheus.CounterValue, float64(bytes[d][k].Load()), dir, kind)
		}
	}
	ch <- prometheus.MustNewConstMetric(descNACK, prometheus.CounterValue, float64(nacks.Load()))
	ch <- prometheus.MustNewConstMetric(descPLI, prometheus.CounterValue, float64(plis.Load()))
}
