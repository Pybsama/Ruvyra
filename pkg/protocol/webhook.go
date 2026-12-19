package protocol

// Webhook event names (PRD FR-80).
const (
	EventRoomStarted       = "room_started"
	EventRoomFinished      = "room_finished"
	EventParticipantJoined = "participant_joined"
	EventParticipantLeft   = "participant_left"
	EventTrackPublished    = "track_published"
	EventTrackUnpublished  = "track_unpublished"
	EventEgressStarted     = "egress_started"
	EventEgressUpdated     = "egress_updated"
	EventEgressEnded       = "egress_ended"
)

// WebhookContentType is the Content-Type of webhook requests.
const WebhookContentType = "application/webhook+json"

// WebhookEvent is the body of a webhook request (Architecture §11).
type WebhookEvent struct {
	Event       string           `json:"event"`
	ID          string           `json:"id"`
	CreatedAt   int64            `json:"created_at"`
	Room        *Room            `json:"room,omitempty"`
	Participant *ParticipantInfo `json:"participant,omitempty"`
	Track       *TrackInfo       `json:"track,omitempty"`
	EgressInfo  *EgressInfo      `json:"egress_info,omitempty"`
}
