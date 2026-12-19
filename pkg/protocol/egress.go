package protocol

import "encoding/json"

// EgressService request/response bodies (Architecture §6). The server side
// arrives with Phase 6; the Go SDK uses these types already.

// EgressStatus is the lifecycle state of an egress.
type EgressStatus string

// Egress states.
const (
	EgressStarting EgressStatus = "starting"
	EgressActive   EgressStatus = "active"
	EgressEnding   EgressStatus = "ending"
	EgressComplete EgressStatus = "complete"
	EgressFailed   EgressStatus = "failed"
	EgressAborted  EgressStatus = "aborted"
)

// Composite layouts.
const (
	LayoutGrid    = "grid"
	LayoutSpeaker = "speaker"
)

// S3Upload uploads an output to S3 or an S3-compatible store.
type S3Upload struct {
	Bucket         string `json:"bucket"`
	Region         string `json:"region,omitempty"`
	Endpoint       string `json:"endpoint,omitempty"`
	AccessKey      string `json:"access_key,omitempty"`
	Secret         string `json:"secret,omitempty"`
	ForcePathStyle bool   `json:"force_path_style,omitempty"`
}

// EncodedFileOutput records to one file. Filepath may use the templates
// {room_name}, {room_id}, {time}, {publisher_identity}, {track_id}, {track_type}.
type EncodedFileOutput struct {
	Filepath string    `json:"filepath,omitempty"`
	FileType string    `json:"file_type,omitempty"` // mp4 | ogg | webm
	S3       *S3Upload `json:"s3,omitempty"`
}

// StreamOutput streams live to one or more URLs.
type StreamOutput struct {
	Protocol string   `json:"protocol,omitempty"` // rtmp
	URLs     []string `json:"urls"`
}

// SegmentedFileOutput writes HLS segments and a playlist.
type SegmentedFileOutput struct {
	FilenamePrefix  string    `json:"filename_prefix,omitempty"`
	PlaylistName    string    `json:"playlist_name,omitempty"`
	SegmentDuration uint32    `json:"segment_duration,omitempty"` // seconds, default 4
	S3              *S3Upload `json:"s3,omitempty"`
}

// RoomCompositeEgressRequest is EgressService/StartRoomCompositeEgress.
type RoomCompositeEgressRequest struct {
	RoomName       string                 `json:"room_name"`
	Layout         string                 `json:"layout,omitempty"` // grid | speaker
	AudioOnly      bool                   `json:"audio_only,omitempty"`
	VideoOnly      bool                   `json:"video_only,omitempty"`
	FileOutputs    []*EncodedFileOutput   `json:"file_outputs,omitempty"`
	StreamOutputs  []*StreamOutput        `json:"stream_outputs,omitempty"`
	SegmentOutputs []*SegmentedFileOutput `json:"segment_outputs,omitempty"`
}

// TrackEgressRequest is EgressService/StartTrackEgress.
type TrackEgressRequest struct {
	RoomName   string             `json:"room_name"`
	TrackID    string             `json:"track_id"`
	FileOutput *EncodedFileOutput `json:"file_output"`
}

// ParticipantEgressRequest is EgressService/StartParticipantEgress.
type ParticipantEgressRequest struct {
	RoomName      string               `json:"room_name"`
	Identity      string               `json:"identity"`
	FileOutputs   []*EncodedFileOutput `json:"file_outputs,omitempty"`
	StreamOutputs []*StreamOutput      `json:"stream_outputs,omitempty"`
}

// UpdateStreamRequest is EgressService/UpdateStream.
type UpdateStreamRequest struct {
	EgressID         string   `json:"egress_id"`
	AddOutputURLs    []string `json:"add_output_urls,omitempty"`
	RemoveOutputURLs []string `json:"remove_output_urls,omitempty"`
}

// ListEgressRequest is EgressService/ListEgress.
type ListEgressRequest struct {
	RoomName string `json:"room_name,omitempty"`
	Active   bool   `json:"active,omitempty"`
}

// ListEgressResponse lists egresses.
type ListEgressResponse struct {
	Items []*EgressInfo `json:"items"`
}

// StopEgressRequest is EgressService/StopEgress.
type StopEgressRequest struct {
	EgressID string `json:"egress_id"`
}

// EgressInfo describes an egress and its results.
type EgressInfo struct {
	EgressID       string          `json:"egress_id"`
	RoomName       string          `json:"room_name"`
	RoomID         string          `json:"room_id,omitempty"`
	Status         EgressStatus    `json:"status"`
	StartedAt      int64           `json:"started_at,omitempty"` // unix ms
	EndedAt        int64           `json:"ended_at,omitempty"`   // unix ms
	Error          string          `json:"error,omitempty"`
	Request        json.RawMessage `json:"request,omitempty"` // the start request, secrets removed
	FileResults    []*FileInfo     `json:"file_results,omitempty"`
	StreamResults  []*StreamInfo   `json:"stream_results,omitempty"`
	SegmentResults []*SegmentsInfo `json:"segment_results,omitempty"`
}

// FileInfo is a finished file output.
type FileInfo struct {
	Filename string `json:"filename"`
	Location string `json:"location,omitempty"`
	Size     int64  `json:"size,omitempty"`     // bytes
	Duration int64  `json:"duration,omitempty"` // ms
}

// Stream output states.
const (
	StreamOutputActive   = "active"
	StreamOutputFinished = "finished"
	StreamOutputFailed   = "failed"
)

// StreamInfo is the state of one stream URL (stream key redacted).
type StreamInfo struct {
	URL    string `json:"url"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// SegmentsInfo is a segmented output's playlist.
type SegmentsInfo struct {
	PlaylistName     string `json:"playlist_name"`
	PlaylistLocation string `json:"playlist_location,omitempty"`
	SegmentCount     int64  `json:"segment_count,omitempty"`
}

// AgentDispatchService request/response bodies (Architecture §6). The server
// side arrives with Phase 7.

// CreateAgentDispatchRequest is AgentDispatchService/CreateDispatch.
type CreateAgentDispatchRequest struct {
	Room      string `json:"room"`
	AgentName string `json:"agent_name"`
	Metadata  string `json:"metadata,omitempty"`
}

// DeleteAgentDispatchRequest is AgentDispatchService/DeleteDispatch.
type DeleteAgentDispatchRequest struct {
	DispatchID string `json:"dispatch_id"`
	Room       string `json:"room"`
}

// ListAgentDispatchRequest is AgentDispatchService/ListDispatch.
type ListAgentDispatchRequest struct {
	Room string `json:"room"`
}

// ListAgentDispatchResponse lists a room's dispatches.
type ListAgentDispatchResponse struct {
	AgentDispatches []*AgentDispatch `json:"agent_dispatches"`
}

// AgentDispatch asks for one agent in a room.
type AgentDispatch struct {
	ID        string `json:"id"` // AD_ prefix
	AgentName string `json:"agent_name"`
	Room      string `json:"room"`
	Metadata  string `json:"metadata,omitempty"`
	CreatedAt int64  `json:"created_at,omitempty"` // unix ms
}
