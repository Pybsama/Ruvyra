// Package protocol defines the Ruvyra wire protocol (Architecture §5 and §8).
// These Go types are canonical; SDKs mirror them. JSON field names are snake_case.
package protocol

// TrackType is the media kind of a track.
type TrackType string

const (
	TrackTypeAudio TrackType = "audio"
	TrackTypeVideo TrackType = "video"
	TrackTypeData  TrackType = "data"
)

// TrackSource identifies what a track captures.
type TrackSource string

const (
	SourceUnknown          TrackSource = "unknown"
	SourceCamera           TrackSource = "camera"
	SourceMicrophone       TrackSource = "microphone"
	SourceScreenShare      TrackSource = "screen_share"
	SourceScreenShareAudio TrackSource = "screen_share_audio"
)

// Encryption type of a track's frames.
type Encryption string

const (
	EncryptionNone   Encryption = "none"
	EncryptionGCM    Encryption = "gcm"
	EncryptionCustom Encryption = "custom"
)

// VideoQuality names a simulcast layer.
type VideoQuality string

const (
	QualityLow    VideoQuality = "low"
	QualityMedium VideoQuality = "medium"
	QualityHigh   VideoQuality = "high"
	QualityOff    VideoQuality = "off"
)

// QualityToLayer maps a quality to a spatial layer index (low=0..high=2, off=-1).
func QualityToLayer(q VideoQuality) int32 {
	switch q {
	case QualityLow:
		return 0
	case QualityMedium:
		return 1
	case QualityHigh:
		return 2
	default:
		return -1
	}
}

// LayerToQuality is the inverse of QualityToLayer.
func LayerToQuality(l int32) VideoQuality {
	switch l {
	case 0:
		return QualityLow
	case 1:
		return QualityMedium
	case 2:
		return QualityHigh
	default:
		return QualityOff
	}
}

// ParticipantState is the lifecycle state of a participant.
type ParticipantState string

const (
	StateJoining      ParticipantState = "joining"
	StateJoined       ParticipantState = "joined"
	StateActive       ParticipantState = "active"
	StateDisconnected ParticipantState = "disconnected"
)

// ParticipantKind distinguishes humans, agents, recorders.
type ParticipantKind string

const (
	KindStandard ParticipantKind = "standard"
	KindAgent    ParticipantKind = "agent"
	KindEgress   ParticipantKind = "egress"
	KindIngress  ParticipantKind = "ingress"
)

// ConnectionQuality buckets.
type ConnectionQuality string

const (
	QualityExcellent ConnectionQuality = "excellent"
	QualityGood      ConnectionQuality = "good"
	QualityPoor      ConnectionQuality = "poor"
	QualityLost      ConnectionQuality = "lost"
)

// StreamState of a subscribed track.
type StreamState string

const (
	StreamActive StreamState = "active"
	StreamPaused StreamState = "paused"
)

// SignalTarget selects which PeerConnection a candidate belongs to.
type SignalTarget string

const (
	TargetPublisher  SignalTarget = "publisher"
	TargetSubscriber SignalTarget = "subscriber"
)

// DisconnectReason explains a leave.
type DisconnectReason string

const (
	ReasonClientInitiated   DisconnectReason = "client_initiated"
	ReasonDuplicateIdentity DisconnectReason = "duplicate_identity"
	ReasonServerShutdown    DisconnectReason = "server_shutdown"
	ReasonRemoved           DisconnectReason = "removed"
	ReasonRoomDeleted       DisconnectReason = "room_deleted"
	ReasonStateMismatch     DisconnectReason = "state_mismatch"
	ReasonJoinFailure       DisconnectReason = "join_failure"
	ReasonSignalClose       DisconnectReason = "signal_close"
)

// LeaveAction tells the client what to do after a leave.
type LeaveAction string

const (
	ActionDisconnect LeaveAction = "disconnect"
	ActionResume     LeaveAction = "resume"
	ActionReconnect  LeaveAction = "reconnect"
)

// RequestReason is the result code of a request_response.
type RequestReason string

const (
	RequestOK            RequestReason = "ok"
	RequestNotFound      RequestReason = "not_found"
	RequestNotAllowed    RequestReason = "not_allowed"
	RequestLimitExceeded RequestReason = "limit_exceeded"
	RequestInvalid       RequestReason = "invalid"
)

// Room is the public view of a room.
type Room struct {
	SID              string `json:"sid"`
	Name             string `json:"name"`
	Metadata         string `json:"metadata"`
	CreationTime     int64  `json:"creation_time"`
	EmptyTimeout     uint32 `json:"empty_timeout"`
	DepartureTimeout uint32 `json:"departure_timeout"`
	MaxParticipants  uint32 `json:"max_participants"`
	NumParticipants  uint32 `json:"num_participants"`
	NumPublishers    uint32 `json:"num_publishers"`
	ActiveRecording  bool   `json:"active_recording"`
}

// ParticipantPermission mirrors the token grants that matter at runtime.
type ParticipantPermission struct {
	CanSubscribe      bool          `json:"can_subscribe"`
	CanPublish        bool          `json:"can_publish"`
	CanPublishData    bool          `json:"can_publish_data"`
	CanPublishSources []TrackSource `json:"can_publish_sources,omitempty"`
	CanUpdateMetadata bool          `json:"can_update_metadata"`
	Hidden            bool          `json:"hidden"`
	Recorder          bool          `json:"recorder"`
	Agent             bool          `json:"agent"`
}

// ParticipantInfo is the public view of a participant.
type ParticipantInfo struct {
	SID         string                 `json:"sid"`
	Identity    string                 `json:"identity"`
	Name        string                 `json:"name"`
	Metadata    string                 `json:"metadata"`
	Attributes  map[string]string      `json:"attributes,omitempty"`
	State       ParticipantState       `json:"state"`
	Kind        ParticipantKind        `json:"kind"`
	JoinedAt    int64                  `json:"joined_at"`
	IsPublisher bool                   `json:"is_publisher"`
	Permission  *ParticipantPermission `json:"permission,omitempty"`
	Tracks      []*TrackInfo           `json:"tracks"`
	// Version increases with every snapshot of this participant. Clients
	// ignore an info whose version is lower than the one they hold.
	Version uint32 `json:"version"`
}

// SimulcastLayer describes one encoding of a video track.
type SimulcastLayer struct {
	Quality VideoQuality `json:"quality"`
	Width   uint32       `json:"width"`
	Height  uint32       `json:"height"`
	Bitrate uint32       `json:"bitrate"`
	RID     string       `json:"rid,omitempty"`
}

// TrackInfo is the public view of a published track.
type TrackInfo struct {
	SID        string            `json:"sid"`
	Type       TrackType         `json:"type"`
	Source     TrackSource       `json:"source"`
	Name       string            `json:"name"`
	MimeType   string            `json:"mime_type"`
	Mid        string            `json:"mid"`
	Muted      bool              `json:"muted"`
	Width      uint32            `json:"width"`
	Height     uint32            `json:"height"`
	Simulcast  bool              `json:"simulcast"`
	DisableDTX bool              `json:"disable_dtx"`
	Stereo     bool              `json:"stereo"`
	Encryption Encryption        `json:"encryption"`
	Layers     []*SimulcastLayer `json:"layers,omitempty"`
}

// SessionDescription is an SDP offer/answer.
type SessionDescription struct {
	Type string `json:"type"` // offer|answer
	SDP  string `json:"sdp"`
}

// ICECandidate mirrors RTCIceCandidateInit.
type ICECandidate struct {
	Candidate        string  `json:"candidate"`
	SDPMid           *string `json:"sdp_mid,omitempty"`
	SDPMLineIndex    *uint16 `json:"sdp_mline_index,omitempty"`
	UsernameFragment *string `json:"username_fragment,omitempty"`
}

// ICEServer is a STUN/TURN server for the client.
type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// ServerInfo describes the node the client is connected to.
type ServerInfo struct {
	Version  string `json:"version"`
	Protocol int    `json:"protocol"`
	NodeID   string `json:"node_id"`
	Region   string `json:"region,omitempty"`
}

// ClientConfiguration lets the server tune client behaviour.
type ClientConfiguration struct {
	ForceRelay      bool `json:"force_relay,omitempty"`
	DisableDynacast bool `json:"disable_dynacast,omitempty"`
}
