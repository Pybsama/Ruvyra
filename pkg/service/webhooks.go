package service

import (
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
	"github.com/sonambharti/Ruvyra/pkg/webhook"
)

// webhookListener turns room lifecycle callbacks into webhook events (PRD FR-80).
// Callbacks run on room goroutines; Notify never blocks.
type webhookListener struct {
	n *webhook.Notifier
}

var _ rtc.RoomListener = webhookListener{}

func (l webhookListener) OnRoomStarted(r *rtc.Room) {
	l.n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomStarted, Room: r.ToProto()})
}

func (l webhookListener) OnRoomFinished(r *rtc.Room) {
	l.n.Notify(&protocol.WebhookEvent{Event: protocol.EventRoomFinished, Room: r.ToProto()})
}

func (l webhookListener) OnParticipantJoined(r *rtc.Room, p *rtc.Participant) {
	l.n.Notify(&protocol.WebhookEvent{Event: protocol.EventParticipantJoined, Room: r.ToProto(), Participant: p.ToProto()})
}

func (l webhookListener) OnParticipantLeft(r *rtc.Room, p *rtc.Participant) {
	l.n.Notify(&protocol.WebhookEvent{Event: protocol.EventParticipantLeft, Room: r.ToProto(), Participant: p.ToProto()})
}

func (l webhookListener) OnTrackPublished(r *rtc.Room, p *rtc.Participant, t *protocol.TrackInfo) {
	l.n.Notify(&protocol.WebhookEvent{Event: protocol.EventTrackPublished, Room: r.ToProto(), Participant: p.ToProto(), Track: t})
}

func (l webhookListener) OnTrackUnpublished(r *rtc.Room, p *rtc.Participant, t *protocol.TrackInfo) {
	l.n.Notify(&protocol.WebhookEvent{Event: protocol.EventTrackUnpublished, Room: r.ToProto(), Participant: p.ToProto(), Track: t})
}
