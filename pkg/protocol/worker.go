package protocol

import "encoding/json"

// Worker protocol message types (Architecture §8).
const (
	WorkerRegister             MessageType = "register"
	WorkerRegistered           MessageType = "registered"
	WorkerAvailability         MessageType = "availability"
	WorkerAvailabilityResponse MessageType = "availability_response"
	WorkerAssignment           MessageType = "assignment"
	WorkerUpdateJob            MessageType = "update_job"
	WorkerUpdateWorker         MessageType = "update_worker"
	WorkerTerminate            MessageType = "terminate"
	WorkerUpdateStream         MessageType = "update_stream"
	WorkerPing                 MessageType = "ping"
	WorkerPong                 MessageType = "pong"
)

// WorkerType distinguishes agent and egress workers.
type WorkerType string

const (
	WorkerTypeAgent  WorkerType = "agent"
	WorkerTypeEgress WorkerType = "egress"
)

// JobType is what a job is about.
type JobType string

const (
	JobTypeRoom        JobType = "room"
	JobTypeParticipant JobType = "participant"
	JobTypeEgress      JobType = "egress"
)

// JobStatus is reported by workers.
type JobStatus string

const (
	JobPending JobStatus = "pending"
	JobRunning JobStatus = "running"
	JobSuccess JobStatus = "success"
	JobFailed  JobStatus = "failed"
)

// WorkerStatus is reported by workers.
type WorkerStatus string

const (
	WorkerAvailable WorkerStatus = "available"
	WorkerFull      WorkerStatus = "full"
)

// RegisterWorkerRequest is the first worker message.
type RegisterWorkerRequest struct {
	WorkerType WorkerType `json:"worker_type"`
	AgentName  string     `json:"agent_name,omitempty"`
	Version    string     `json:"version,omitempty"`
	MaxJobs    int        `json:"max_jobs"`
	Namespace  string     `json:"namespace,omitempty"`
}

// RegisteredResponse acks registration.
type RegisteredResponse struct {
	WorkerID   string      `json:"worker_id"`
	ServerInfo *ServerInfo `json:"server_info"`
}

// Egress kinds (EgressJob.Type).
const (
	EgressRoomComposite = "room_composite"
	EgressTrack         = "track"
	EgressParticipant   = "participant"
)

// EgressJob is attached to egress jobs. Request is the full start request
// (RoomCompositeEgressRequest, TrackEgressRequest or
// ParticipantEgressRequest by Type), secrets included: it only travels to the
// worker, never to API clients.
type EgressJob struct {
	EgressID string          `json:"egress_id"`
	Request  json.RawMessage `json:"request"`
	// Type is room_composite|track|participant.
	Type string `json:"type"`
}

// Job is a unit of work dispatched to a worker.
type Job struct {
	ID          string           `json:"id"`
	Type        JobType          `json:"type"`
	Room        *Room            `json:"room"`
	Participant *ParticipantInfo `json:"participant,omitempty"`
	AgentName   string           `json:"agent_name,omitempty"`
	DispatchID  string           `json:"dispatch_id,omitempty"`
	Metadata    string           `json:"metadata,omitempty"`
	Egress      *EgressJob       `json:"egress,omitempty"`
}

// AvailabilityRequest asks a worker whether it can take a job.
type AvailabilityRequest struct {
	Job *Job `json:"job"`
}

// AvailabilityResponse answers an AvailabilityRequest.
type AvailabilityResponse struct {
	JobID               string `json:"job_id"`
	Available           bool   `json:"available"`
	ParticipantIdentity string `json:"participant_identity,omitempty"`
	ParticipantName     string `json:"participant_name,omitempty"`
	ParticipantMetadata string `json:"participant_metadata,omitempty"`
}

// JobAssignment hands a job (and a join token) to a worker.
type JobAssignment struct {
	Job   *Job   `json:"job"`
	URL   string `json:"url"`
	Token string `json:"token"`
}

// UpdateJobStatus is reported by workers.
type UpdateJobStatus struct {
	JobID  string    `json:"job_id"`
	Status JobStatus `json:"status"`
	Error  string    `json:"error,omitempty"`
	// EgressInfo carries an egress worker's status and results. The server
	// keeps its own room, request and ID fields.
	EgressInfo *EgressInfo `json:"egress_info,omitempty"`
}

// UpdateWorkerStatus reports load.
type UpdateWorkerStatus struct {
	Status     WorkerStatus `json:"status"`
	Load       float32      `json:"load"`
	ActiveJobs int          `json:"active_jobs"`
}

// JobTermination asks a worker to stop a job.
type JobTermination struct {
	JobID  string `json:"job_id"`
	Reason string `json:"reason,omitempty"`
}

// UpdateStreamJob changes a running egress's stream URLs (EgressService/UpdateStream).
type UpdateStreamJob struct {
	JobID            string   `json:"job_id"`
	AddOutputURLs    []string `json:"add_output_urls,omitempty"`
	RemoveOutputURLs []string `json:"remove_output_urls,omitempty"`
}

// WorkerPingMsg is a keepalive for workers (both directions).
type WorkerPingMsg struct {
	Timestamp int64 `json:"timestamp"`
}

var workerToServer = map[MessageType]func() any{
	WorkerRegister:             func() any { return &RegisterWorkerRequest{} },
	WorkerAvailabilityResponse: func() any { return &AvailabilityResponse{} },
	WorkerUpdateJob:            func() any { return &UpdateJobStatus{} },
	WorkerUpdateWorker:         func() any { return &UpdateWorkerStatus{} },
	WorkerPing:                 func() any { return &WorkerPingMsg{} },
	WorkerPong:                 func() any { return &WorkerPingMsg{} },
}

var serverToWorker = map[MessageType]func() any{
	WorkerRegistered:   func() any { return &RegisteredResponse{} },
	WorkerAvailability: func() any { return &AvailabilityRequest{} },
	WorkerAssignment:   func() any { return &JobAssignment{} },
	WorkerTerminate:    func() any { return &JobTermination{} },
	WorkerUpdateStream: func() any { return &UpdateStreamJob{} },
	WorkerPing:         func() any { return &WorkerPingMsg{} },
	WorkerPong:         func() any { return &WorkerPingMsg{} },
}

// DecodeWorkerMessage decodes a worker → server frame.
func DecodeWorkerMessage(data []byte) (MessageType, any, error) {
	return decode(data, workerToServer)
}

// DecodeServerWorkerMessage decodes a server → worker frame.
func DecodeServerWorkerMessage(data []byte) (MessageType, any, error) {
	return decode(data, serverToWorker)
}
