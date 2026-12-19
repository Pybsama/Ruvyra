package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
)

// MessageType is the envelope "type" field.
type MessageType string

// Client → server message types (Architecture §5.3).
const (
	ClientOffer                  MessageType = "offer"
	ClientAnswer                 MessageType = "answer"
	ClientTrickle                MessageType = "trickle"
	ClientAddTrack               MessageType = "add_track"
	ClientMute                   MessageType = "mute"
	ClientSubscription           MessageType = "subscription"
	ClientTrackSetting           MessageType = "track_setting"
	ClientUpdateMetadata         MessageType = "update_metadata"
	ClientUpdateLayers           MessageType = "update_layers"
	ClientSubscriptionPermission MessageType = "subscription_permission"
	ClientSyncState              MessageType = "sync_state"
	ClientLeave                  MessageType = "leave"
	ClientPing                   MessageType = "ping"
)

// Server → client message types (Architecture §5.4).
const (
	ServerJoin                         MessageType = "join"
	ServerAnswer                       MessageType = "answer"
	ServerOffer                        MessageType = "offer"
	ServerTrickle                      MessageType = "trickle"
	ServerUpdate                       MessageType = "update"
	ServerTrackPublished               MessageType = "track_published"
	ServerTrackUnpublished             MessageType = "track_unpublished"
	ServerMute                         MessageType = "mute"
	ServerSpeakersChanged              MessageType = "speakers_changed"
	ServerConnectionQuality            MessageType = "connection_quality"
	ServerStreamStateUpdate            MessageType = "stream_state_update"
	ServerSubscribedQualityUpdate      MessageType = "subscribed_quality_update"
	ServerRoomUpdate                   MessageType = "room_update"
	ServerSubscriptionResponse         MessageType = "subscription_response"
	ServerSubscriptionPermissionUpdate MessageType = "subscription_permission_update"
	ServerRefreshToken                 MessageType = "refresh_token"
	ServerRequestResponse              MessageType = "request_response"
	ServerLeave                        MessageType = "leave"
	ServerPong                         MessageType = "pong"
)

// Envelope is the JSON frame wrapper.
type Envelope struct {
	Type    MessageType     `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// ErrUnknownType is returned when decoding an unrecognised message type.
var ErrUnknownType = errors.New("protocol: unknown message type")

// Encode marshals a typed payload into an envelope.
func Encode(t MessageType, payload any) ([]byte, error) {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("protocol: encode %s: %w", t, err)
		}
		raw = b
	}
	return json.Marshal(Envelope{Type: t, Payload: raw})
}

// ---------- client → server payloads ----------

// TrickleRequest carries an ICE candidate (both directions).
type TrickleRequest struct {
	Candidate ICECandidate `json:"candidate"`
	Target    SignalTarget `json:"target"`
	Final     bool         `json:"final,omitempty"`
}

// AddTrackRequest announces a track before the offer carrying it.
type AddTrackRequest struct {
	CID        string            `json:"cid"`
	Name       string            `json:"name"`
	Type       TrackType         `json:"type"`
	Source     TrackSource       `json:"source"`
	Width      uint32            `json:"width,omitempty"`
	Height     uint32            `json:"height,omitempty"`
	Muted      bool              `json:"muted,omitempty"`
	DisableDTX bool              `json:"disable_dtx,omitempty"`
	Stereo     bool              `json:"stereo,omitempty"`
	Encryption Encryption        `json:"encryption,omitempty"`
	Layers     []*SimulcastLayer `json:"layers,omitempty"`
	SID        string            `json:"sid,omitempty"` // re-publish on resume
}

// MuteRequest mutes/unmutes a track (both directions).
type MuteRequest struct {
	SID   string `json:"sid"`
	Muted bool   `json:"muted"`
}

// SubscriptionRequest manually (un)subscribes tracks.
type SubscriptionRequest struct {
	TrackSIDs []string `json:"track_sids"`
	Subscribe bool     `json:"subscribe"`
}

// TrackSettingRequest carries adaptive-stream preferences.
type TrackSettingRequest struct {
	TrackSIDs []string     `json:"track_sids"`
	Disabled  bool         `json:"disabled,omitempty"`
	Quality   VideoQuality `json:"quality,omitempty"`
	Width     uint32       `json:"width,omitempty"`
	Height    uint32       `json:"height,omitempty"`
	FPS       uint32       `json:"fps,omitempty"`
}

// UpdateMetadataRequest updates the sender's own metadata.
type UpdateMetadataRequest struct {
	Metadata   *string           `json:"metadata,omitempty"`
	Name       *string           `json:"name,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// UpdateLayersRequest reports a publisher's changed simulcast layers.
type UpdateLayersRequest struct {
	TrackSID string            `json:"track_sid"`
	Layers   []*SimulcastLayer `json:"layers"`
}

// TrackPermission grants a participant access to tracks.
type TrackPermission struct {
	ParticipantIdentity string   `json:"participant_identity"`
	AllTracks           bool     `json:"all_tracks"`
	TrackSIDs           []string `json:"track_sids,omitempty"`
}

// SubscriptionPermissionRequest controls who may subscribe to my tracks.
type SubscriptionPermissionRequest struct {
	AllParticipants  bool               `json:"all_participants"`
	TrackPermissions []*TrackPermission `json:"track_permissions,omitempty"`
}

// PublishedTrackState is a track the client still publishes (resume).
type PublishedTrackState struct {
	CID   string     `json:"cid"`
	Track *TrackInfo `json:"track"`
}

// SyncStateRequest is sent on resume.
type SyncStateRequest struct {
	Answer        *SessionDescription    `json:"answer,omitempty"`
	Offer         *SessionDescription    `json:"offer,omitempty"`
	Subscription  *SubscriptionRequest   `json:"subscription,omitempty"`
	PublishTracks []*PublishedTrackState `json:"publish_tracks,omitempty"`
	DataChannels  []string               `json:"data_channels,omitempty"`
}

// LeaveRequest is sent by client (reason) and server (reason + action).
type LeaveRequest struct {
	Reason       DisconnectReason `json:"reason"`
	Action       LeaveAction      `json:"action,omitempty"`
	CanReconnect bool             `json:"can_reconnect,omitempty"`
}

// Ping is a client keepalive.
type Ping struct {
	Timestamp int64 `json:"timestamp"`
	RTT       int64 `json:"rtt,omitempty"`
}

// ---------- server → client payloads ----------

// JoinResponse is the first server message.
type JoinResponse struct {
	Room                *Room                `json:"room"`
	Participant         *ParticipantInfo     `json:"participant"`
	OtherParticipants   []*ParticipantInfo   `json:"other_participants"`
	ServerInfo          *ServerInfo          `json:"server_info"`
	ICEServers          []*ICEServer         `json:"ice_servers"`
	SubscriberPrimary   bool                 `json:"subscriber_primary"`
	PingInterval        int32                `json:"ping_interval"`
	PingTimeout         int32                `json:"ping_timeout"`
	ClientConfiguration *ClientConfiguration `json:"client_configuration,omitempty"`
}

// ParticipantUpdate lists changed participants.
type ParticipantUpdate struct {
	Participants []*ParticipantInfo `json:"participants"`
}

// TrackPublishedResponse acks an add_track.
type TrackPublishedResponse struct {
	CID   string     `json:"cid"`
	Track *TrackInfo `json:"track"`
}

// TrackUnpublishedResponse announces removal of one of the client's tracks.
type TrackUnpublishedResponse struct {
	TrackSID string `json:"track_sid"`
}

// SpeakerInfo is one entry of speakers_changed.
type SpeakerInfo struct {
	SID    string  `json:"sid"`
	Level  float32 `json:"level"`
	Active bool    `json:"active"`
}

// SpeakersChanged lists speakers whose state changed.
type SpeakersChanged struct {
	Speakers []*SpeakerInfo `json:"speakers"`
}

// ConnectionQualityInfo is one participant's quality.
type ConnectionQualityInfo struct {
	ParticipantSID string            `json:"participant_sid"`
	Quality        ConnectionQuality `json:"quality"`
	Score          float32           `json:"score"`
}

// ConnectionQualityUpdate batches quality changes.
type ConnectionQualityUpdate struct {
	Updates []*ConnectionQualityInfo `json:"updates"`
}

// StreamStateInfo is the state of one subscribed track.
type StreamStateInfo struct {
	ParticipantSID string      `json:"participant_sid"`
	TrackSID       string      `json:"track_sid"`
	State          StreamState `json:"state"`
}

// StreamStateUpdate batches stream state changes.
type StreamStateUpdate struct {
	StreamStates []*StreamStateInfo `json:"stream_states"`
}

// SubscribedQuality says whether a layer is needed.
type SubscribedQuality struct {
	Quality VideoQuality `json:"quality"`
	Enabled bool         `json:"enabled"`
}

// SubscribedQualityUpdate drives dynacast on the publisher.
type SubscribedQualityUpdate struct {
	TrackSID            string               `json:"track_sid"`
	SubscribedQualities []*SubscribedQuality `json:"subscribed_qualities"`
}

// RoomUpdate carries changed room state.
type RoomUpdate struct {
	Room *Room `json:"room"`
}

// SubscriptionResponse reports a failed subscription.
type SubscriptionResponse struct {
	TrackSID string `json:"track_sid"`
	Error    string `json:"error"`
}

// SubscriptionPermissionUpdate tells a subscriber its access changed.
type SubscriptionPermissionUpdate struct {
	ParticipantSID string `json:"participant_sid"`
	TrackSID       string `json:"track_sid"`
	Allowed        bool   `json:"allowed"`
}

// RefreshToken delivers a fresh token.
type RefreshToken struct {
	Token string `json:"token"`
}

// RequestResponse reports the outcome of a client request.
type RequestResponse struct {
	RequestID string        `json:"request_id,omitempty"`
	Reason    RequestReason `json:"reason"`
	Message   string        `json:"message,omitempty"`
}

// Pong answers a ping.
type Pong struct {
	Timestamp         int64 `json:"timestamp"`
	LastPingTimestamp int64 `json:"last_ping_timestamp"`
}

// ---------- typed decoding ----------

var clientFactories = map[MessageType]func() any{
	ClientOffer:                  func() any { return &SessionDescription{} },
	ClientAnswer:                 func() any { return &SessionDescription{} },
	ClientTrickle:                func() any { return &TrickleRequest{} },
	ClientAddTrack:               func() any { return &AddTrackRequest{} },
	ClientMute:                   func() any { return &MuteRequest{} },
	ClientSubscription:           func() any { return &SubscriptionRequest{} },
	ClientTrackSetting:           func() any { return &TrackSettingRequest{} },
	ClientUpdateMetadata:         func() any { return &UpdateMetadataRequest{} },
	ClientUpdateLayers:           func() any { return &UpdateLayersRequest{} },
	ClientSubscriptionPermission: func() any { return &SubscriptionPermissionRequest{} },
	ClientSyncState:              func() any { return &SyncStateRequest{} },
	ClientLeave:                  func() any { return &LeaveRequest{} },
	ClientPing:                   func() any { return &Ping{} },
}

var serverFactories = map[MessageType]func() any{
	ServerJoin:                         func() any { return &JoinResponse{} },
	ServerAnswer:                       func() any { return &SessionDescription{} },
	ServerOffer:                        func() any { return &SessionDescription{} },
	ServerTrickle:                      func() any { return &TrickleRequest{} },
	ServerUpdate:                       func() any { return &ParticipantUpdate{} },
	ServerTrackPublished:               func() any { return &TrackPublishedResponse{} },
	ServerTrackUnpublished:             func() any { return &TrackUnpublishedResponse{} },
	ServerMute:                         func() any { return &MuteRequest{} },
	ServerSpeakersChanged:              func() any { return &SpeakersChanged{} },
	ServerConnectionQuality:            func() any { return &ConnectionQualityUpdate{} },
	ServerStreamStateUpdate:            func() any { return &StreamStateUpdate{} },
	ServerSubscribedQualityUpdate:      func() any { return &SubscribedQualityUpdate{} },
	ServerRoomUpdate:                   func() any { return &RoomUpdate{} },
	ServerSubscriptionResponse:         func() any { return &SubscriptionResponse{} },
	ServerSubscriptionPermissionUpdate: func() any { return &SubscriptionPermissionUpdate{} },
	ServerRefreshToken:                 func() any { return &RefreshToken{} },
	ServerRequestResponse:              func() any { return &RequestResponse{} },
	ServerLeave:                        func() any { return &LeaveRequest{} },
	ServerPong:                         func() any { return &Pong{} },
}

func decode(data []byte, factories map[MessageType]func() any) (MessageType, any, error) {
	var env Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return "", nil, fmt.Errorf("protocol: bad envelope: %w", err)
	}
	f, ok := factories[env.Type]
	if !ok {
		return env.Type, nil, fmt.Errorf("%w: %q", ErrUnknownType, env.Type)
	}
	v := f()
	if len(env.Payload) > 0 && string(env.Payload) != "null" {
		if err := json.Unmarshal(env.Payload, v); err != nil {
			return env.Type, nil, fmt.Errorf("protocol: bad %s payload: %w", env.Type, err)
		}
	}
	return env.Type, v, nil
}

// DecodeClientMessage decodes a client → server frame into its typed payload pointer.
func DecodeClientMessage(data []byte) (MessageType, any, error) {
	return decode(data, clientFactories)
}

// DecodeServerMessage decodes a server → client frame into its typed payload pointer.
func DecodeServerMessage(data []byte) (MessageType, any, error) {
	return decode(data, serverFactories)
}
