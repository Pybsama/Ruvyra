package ruvyra

import (
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Aliases so SDK users need only this package. They are the exact wire types
// the server uses (pkg/protocol, pkg/auth).

// Rooms, participants and tracks.
type (
	Room                  = protocol.Room
	ParticipantInfo       = protocol.ParticipantInfo
	TrackInfo             = protocol.TrackInfo
	ParticipantPermission = protocol.ParticipantPermission
	RoomAgentDispatch     = protocol.RoomAgentDispatch
)

// RoomService bodies.
type (
	CreateRoomRequest          = protocol.CreateRoomRequest
	ListRoomsRequest           = protocol.ListRoomsRequest
	UpdateParticipantRequest   = protocol.UpdateParticipantRequest
	SendDataRequest            = protocol.SendDataRequest
	UpdateSubscriptionsRequest = protocol.UpdateSubscriptionsRequest
	MuteTrackRequest           = protocol.MuteTrackRequest
)

// EgressService bodies.
type (
	EgressInfo                 = protocol.EgressInfo
	EgressStatus               = protocol.EgressStatus
	RoomCompositeEgressRequest = protocol.RoomCompositeEgressRequest
	TrackEgressRequest         = protocol.TrackEgressRequest
	ParticipantEgressRequest   = protocol.ParticipantEgressRequest
	UpdateStreamRequest        = protocol.UpdateStreamRequest
	ListEgressRequest          = protocol.ListEgressRequest
	EncodedFileOutput          = protocol.EncodedFileOutput
	StreamOutput               = protocol.StreamOutput
	SegmentedFileOutput        = protocol.SegmentedFileOutput
	S3Upload                   = protocol.S3Upload
)

// AgentDispatchService bodies.
type (
	AgentDispatch              = protocol.AgentDispatch
	CreateAgentDispatchRequest = protocol.CreateAgentDispatchRequest
)

// Webhooks.
type WebhookEvent = protocol.WebhookEvent

// Tokens.
type (
	AccessToken       = auth.AccessToken
	Grants            = auth.Grants
	RoomConfiguration = auth.RoomConfiguration
)
