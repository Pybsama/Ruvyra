package ruvyra

import (
	"context"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
)

// Each call mints a short-lived token with only the grant that method needs
// (Architecture §6).

func grantCreate() *auth.Grants           { return &auth.Grants{RoomCreate: true} }
func grantList() *auth.Grants             { return &auth.Grants{RoomList: true} }
func grantRecord() *auth.Grants           { return &auth.Grants{RoomRecord: true} }
func grantAdmin(room string) *auth.Grants { return &auth.Grants{RoomAdmin: true, Room: room} }

// RoomServiceClient manages rooms and moderates participants.
type RoomServiceClient struct{ c apiClient }

// NewRoomServiceClient returns a RoomService client. serverURL may be
// http(s):// or ws(s)://.
func NewRoomServiceClient(serverURL, apiKey, apiSecret string, opts ...Option) *RoomServiceClient {
	return &RoomServiceClient{c: newAPIClient(serverURL, apiKey, apiSecret, opts)}
}

// CreateRoom creates a room, or returns it unchanged if it already exists.
func (r *RoomServiceClient) CreateRoom(ctx context.Context, req *CreateRoomRequest) (*Room, error) {
	out := new(Room)
	return out, r.c.call(ctx, "RoomService/CreateRoom", grantCreate(), req, out)
}

// ListRooms lists open rooms (all of them, or those named in names).
func (r *RoomServiceClient) ListRooms(ctx context.Context, names ...string) ([]*Room, error) {
	var out protocol.ListRoomsResponse
	err := r.c.call(ctx, "RoomService/ListRooms", grantList(), &ListRoomsRequest{Names: names}, &out)
	return out.Rooms, err
}

// DeleteRoom disconnects everyone and closes the room.
func (r *RoomServiceClient) DeleteRoom(ctx context.Context, room string) error {
	return r.c.call(ctx, "RoomService/DeleteRoom", grantCreate(), &protocol.DeleteRoomRequest{Room: room}, nil)
}

// ListParticipants lists a room's participants, hidden ones included.
func (r *RoomServiceClient) ListParticipants(ctx context.Context, room string) ([]*ParticipantInfo, error) {
	var out protocol.ListParticipantsResponse
	err := r.c.call(ctx, "RoomService/ListParticipants", grantAdmin(room), &protocol.RoomRequest{Room: room}, &out)
	return out.Participants, err
}

// GetParticipant returns one participant.
func (r *RoomServiceClient) GetParticipant(ctx context.Context, room, identity string) (*ParticipantInfo, error) {
	out := new(ParticipantInfo)
	return out, r.c.call(ctx, "RoomService/GetParticipant", grantAdmin(room), &protocol.ParticipantRequest{Room: room, Identity: identity}, out)
}

// RemoveParticipant disconnects a participant with leave reason "removed";
// clients do not reconnect automatically after it.
func (r *RoomServiceClient) RemoveParticipant(ctx context.Context, room, identity string) error {
	return r.c.call(ctx, "RoomService/RemoveParticipant", grantAdmin(room), &protocol.ParticipantRequest{Room: room, Identity: identity}, nil)
}

// MutePublishedTrack mutes a published track. Unmuting only asks the
// publisher; the client decides.
func (r *RoomServiceClient) MutePublishedTrack(ctx context.Context, room, identity, trackSID string, muted bool) (*TrackInfo, error) {
	var out protocol.MuteTrackResponse
	err := r.c.call(ctx, "RoomService/MutePublishedTrack", grantAdmin(room),
		&MuteTrackRequest{Room: room, Identity: identity, TrackSID: trackSID, Muted: muted}, &out)
	return out.Track, err
}

// UpdateParticipant changes a participant's name, metadata, attributes or
// permissions. Nil fields are left unchanged.
func (r *RoomServiceClient) UpdateParticipant(ctx context.Context, req *UpdateParticipantRequest) (*ParticipantInfo, error) {
	out := new(ParticipantInfo)
	return out, r.c.call(ctx, "RoomService/UpdateParticipant", grantAdmin(req.Room), req, out)
}

// UpdateSubscriptions subscribes or unsubscribes a participant to tracks.
func (r *RoomServiceClient) UpdateSubscriptions(ctx context.Context, room, identity string, trackSIDs []string, subscribe bool) error {
	return r.c.call(ctx, "RoomService/UpdateSubscriptions", grantAdmin(room),
		&UpdateSubscriptionsRequest{Room: room, Identity: identity, TrackSIDs: trackSIDs, Subscribe: subscribe}, nil)
}

// SendData sends a data packet to the room (or to DestinationIdentities).
func (r *RoomServiceClient) SendData(ctx context.Context, req *SendDataRequest) error {
	return r.c.call(ctx, "RoomService/SendData", grantAdmin(req.Room), req, nil)
}

// UpdateRoomMetadata sets the room's metadata and notifies participants.
func (r *RoomServiceClient) UpdateRoomMetadata(ctx context.Context, room, metadata string) (*Room, error) {
	out := new(Room)
	return out, r.c.call(ctx, "RoomService/UpdateRoomMetadata", grantAdmin(room),
		&protocol.UpdateRoomMetadataRequest{Room: room, Metadata: metadata}, out)
}

// EgressClient starts and controls recordings and live streams.
type EgressClient struct{ c apiClient }

// NewEgressClient returns an EgressService client.
func NewEgressClient(serverURL, apiKey, apiSecret string, opts ...Option) *EgressClient {
	return &EgressClient{c: newAPIClient(serverURL, apiKey, apiSecret, opts)}
}

// StartRoomCompositeEgress records or streams the whole room in one layout.
func (e *EgressClient) StartRoomCompositeEgress(ctx context.Context, req *RoomCompositeEgressRequest) (*EgressInfo, error) {
	out := new(EgressInfo)
	return out, e.c.call(ctx, "EgressService/StartRoomCompositeEgress", grantRecord(), req, out)
}

// StartTrackEgress records one track without transcoding.
func (e *EgressClient) StartTrackEgress(ctx context.Context, req *TrackEgressRequest) (*EgressInfo, error) {
	out := new(EgressInfo)
	return out, e.c.call(ctx, "EgressService/StartTrackEgress", grantRecord(), req, out)
}

// StartParticipantEgress records or streams one participant's audio and video.
func (e *EgressClient) StartParticipantEgress(ctx context.Context, req *ParticipantEgressRequest) (*EgressInfo, error) {
	out := new(EgressInfo)
	return out, e.c.call(ctx, "EgressService/StartParticipantEgress", grantRecord(), req, out)
}

// UpdateStream adds or removes live stream URLs of a running egress.
func (e *EgressClient) UpdateStream(ctx context.Context, req *UpdateStreamRequest) (*EgressInfo, error) {
	out := new(EgressInfo)
	return out, e.c.call(ctx, "EgressService/UpdateStream", grantRecord(), req, out)
}

// ListEgress lists egresses, optionally for one room and/or only active ones.
func (e *EgressClient) ListEgress(ctx context.Context, req *ListEgressRequest) ([]*EgressInfo, error) {
	if req == nil {
		req = &ListEgressRequest{}
	}
	var out protocol.ListEgressResponse
	err := e.c.call(ctx, "EgressService/ListEgress", grantRecord(), req, &out)
	return out.Items, err
}

// StopEgress stops an egress; outputs are finalized and uploaded.
func (e *EgressClient) StopEgress(ctx context.Context, egressID string) (*EgressInfo, error) {
	out := new(EgressInfo)
	return out, e.c.call(ctx, "EgressService/StopEgress", grantRecord(), &protocol.StopEgressRequest{EgressID: egressID}, out)
}

// AgentDispatchClient asks agent workers to join rooms.
type AgentDispatchClient struct{ c apiClient }

// NewAgentDispatchClient returns an AgentDispatchService client.
func NewAgentDispatchClient(serverURL, apiKey, apiSecret string, opts ...Option) *AgentDispatchClient {
	return &AgentDispatchClient{c: newAPIClient(serverURL, apiKey, apiSecret, opts)}
}

// CreateDispatch dispatches the named agent to a room.
func (a *AgentDispatchClient) CreateDispatch(ctx context.Context, req *CreateAgentDispatchRequest) (*AgentDispatch, error) {
	out := new(AgentDispatch)
	return out, a.c.call(ctx, "AgentDispatchService/CreateDispatch", grantAdmin(req.Room), req, out)
}

// DeleteDispatch removes a dispatch (the agent leaves).
func (a *AgentDispatchClient) DeleteDispatch(ctx context.Context, room, dispatchID string) (*AgentDispatch, error) {
	out := new(AgentDispatch)
	return out, a.c.call(ctx, "AgentDispatchService/DeleteDispatch", grantAdmin(room),
		&protocol.DeleteAgentDispatchRequest{Room: room, DispatchID: dispatchID}, out)
}

// ListDispatch lists a room's dispatches.
func (a *AgentDispatchClient) ListDispatch(ctx context.Context, room string) ([]*AgentDispatch, error) {
	var out protocol.ListAgentDispatchResponse
	err := a.c.call(ctx, "AgentDispatchService/ListDispatch", grantAdmin(room), &protocol.ListAgentDispatchRequest{Room: room}, &out)
	return out.AgentDispatches, err
}
