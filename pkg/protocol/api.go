package protocol

// Server API request/response bodies (Architecture §6). Shared by the server
// (pkg/service) and the Go server SDK.

// API error codes.
const (
	APIErrNotFound           = "not_found"
	APIErrInvalidArgument    = "invalid_argument"
	APIErrPermissionDenied   = "permission_denied"
	APIErrUnauthenticated    = "unauthenticated"
	APIErrFailedPrecondition = "failed_precondition"
	APIErrInternal           = "internal"
	APIErrUnavailable        = "unavailable"
)

// APIError is the body of every non-2xx API response.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

// RoomAgentDispatch asks for an agent when a room is created.
type RoomAgentDispatch struct {
	AgentName string `json:"agent_name"`
	Metadata  string `json:"metadata,omitempty"`
}

// CreateRoomRequest is RoomService/CreateRoom.
type CreateRoomRequest struct {
	Name             string               `json:"name"`
	EmptyTimeout     uint32               `json:"empty_timeout,omitempty"`
	DepartureTimeout uint32               `json:"departure_timeout,omitempty"`
	MaxParticipants  uint32               `json:"max_participants,omitempty"`
	Metadata         string               `json:"metadata,omitempty"`
	Agents           []*RoomAgentDispatch `json:"agents,omitempty"`
}

// ListRoomsRequest is RoomService/ListRooms.
type ListRoomsRequest struct {
	Names []string `json:"names,omitempty"`
}

// ListRoomsResponse lists rooms.
type ListRoomsResponse struct {
	Rooms []*Room `json:"rooms"`
}

// DeleteRoomRequest is RoomService/DeleteRoom.
type DeleteRoomRequest struct {
	Room string `json:"room"`
}

// Empty is an empty response body.
type Empty struct{}

// RoomRequest addresses a room (ListParticipants).
type RoomRequest struct {
	Room string `json:"room"`
}

// ListParticipantsResponse lists participants.
type ListParticipantsResponse struct {
	Participants []*ParticipantInfo `json:"participants"`
}

// ParticipantRequest addresses one participant (GetParticipant, RemoveParticipant).
type ParticipantRequest struct {
	Room     string `json:"room"`
	Identity string `json:"identity"`
}

// MuteTrackRequest is RoomService/MutePublishedTrack.
type MuteTrackRequest struct {
	Room     string `json:"room"`
	Identity string `json:"identity"`
	TrackSID string `json:"track_sid"`
	Muted    bool   `json:"muted"`
}

// MuteTrackResponse returns the track after the change.
type MuteTrackResponse struct {
	Track *TrackInfo `json:"track"`
}

// UpdateParticipantRequest is RoomService/UpdateParticipant. Nil fields are unchanged.
type UpdateParticipantRequest struct {
	Room       string                 `json:"room"`
	Identity   string                 `json:"identity"`
	Name       *string                `json:"name,omitempty"`
	Metadata   *string                `json:"metadata,omitempty"`
	Attributes map[string]string      `json:"attributes,omitempty"`
	Permission *ParticipantPermission `json:"permission,omitempty"`
}

// UpdateSubscriptionsRequest is RoomService/UpdateSubscriptions.
type UpdateSubscriptionsRequest struct {
	Room      string   `json:"room"`
	Identity  string   `json:"identity"`
	TrackSIDs []string `json:"track_sids"`
	Subscribe bool     `json:"subscribe"`
}

// Data delivery modes for SendDataRequest.
const (
	DataReliable = "reliable"
	DataLossy    = "lossy"
)

// SendDataRequest is RoomService/SendData. Data is base64 in JSON.
type SendDataRequest struct {
	Room                  string   `json:"room"`
	Data                  []byte   `json:"data"`
	Kind                  string   `json:"kind,omitempty"` // reliable (default) | lossy
	DestinationIdentities []string `json:"destination_identities,omitempty"`
	Topic                 string   `json:"topic,omitempty"`
}

// UpdateRoomMetadataRequest is RoomService/UpdateRoomMetadata.
type UpdateRoomMetadataRequest struct {
	Room     string `json:"room"`
	Metadata string `json:"metadata"`
}
