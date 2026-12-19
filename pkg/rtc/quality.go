package rtc

import (
	"github.com/sonambharti/Ruvyra/pkg/telemetry"
	"math"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

const connectionQualityInterval = 5 * time.Second

// scoreForLoss maps packet loss (0..1) to a MOS-like score (1..5) and a bucket.
func scoreForLoss(loss float64) (float32, protocol.ConnectionQuality) {
	score := 5 - 40*loss // 2.5% loss -> 4.0, 10% -> 1.0
	score = math.Max(1, math.Min(5, score))
	q := protocol.QualityExcellent
	switch {
	case loss >= 0.10:
		q = protocol.QualityPoor
	case loss >= 0.03:
		q = protocol.QualityGood
	}
	return float32(math.Round(score*10) / 10), q
}

// ConnectionQuality computes a participant's quality from the worst upstream
// (publisher SN gaps) and downstream (subscriber RTCP RR) loss.
func (p *Participant) ConnectionQuality() *protocol.ConnectionQualityInfo {
	score, q := scoreForLoss(p.worstLoss())
	return &protocol.ConnectionQualityInfo{ParticipantSID: p.sid, Quality: q, Score: score}
}

func (p *Participant) worstLoss() float64 {
	var worst float64
	for _, t := range p.PublishedTracks() {
		if t.receiver != nil {
			worst = math.Max(worst, t.receiver.LossFraction())
		}
	}
	p.mu.RLock()
	for _, st := range p.subscribed {
		worst = math.Max(worst, st.downTrack.LossFraction())
	}
	p.mu.RUnlock()
	return worst
}

// runQualityLoop broadcasts connection_quality changes (Architecture §5.4).
func (r *Room) runQualityLoop() {
	t := time.NewTicker(connectionQualityInterval)
	defer t.Stop()
	last := map[string]protocol.ConnectionQuality{}
	for {
		select {
		case <-r.closedCh:
			return
		case <-t.C:
			var updates []*protocol.ConnectionQualityInfo
			seen := map[string]bool{}
			for _, p := range r.Participants() {
				if p.Hidden() {
					continue
				}
				loss := p.worstLoss()
				telemetry.ObservePacketLoss(loss)
				score, q := scoreForLoss(loss)
				cq := &protocol.ConnectionQualityInfo{ParticipantSID: p.sid, Quality: q, Score: score}
				seen[cq.ParticipantSID] = true
				if last[cq.ParticipantSID] != cq.Quality {
					last[cq.ParticipantSID] = cq.Quality
					updates = append(updates, cq)
				}
			}
			for sid := range last {
				if !seen[sid] {
					delete(last, sid)
				}
			}
			if len(updates) > 0 {
				r.broadcast(protocol.ServerConnectionQuality, &protocol.ConnectionQualityUpdate{Updates: updates}, nil)
			}
		}
	}
}
