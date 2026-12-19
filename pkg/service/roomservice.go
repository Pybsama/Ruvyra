package service

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

// RoomService implements /api/RoomService/* (Architecture §6): room management
// and moderation. Every room-scoped method needs room_admin for that room.
type RoomService struct {
	s *Server
}

func (s *Server) registerRoomService() {
	rs := &RoomService{s: s}
	const svc = "RoomService"
	s.registerAPI(svc, "CreateRoom", method(rs.CreateRoom))
	s.registerAPI(svc, "ListRooms", method(rs.ListRooms))
	s.registerAPI(svc, "DeleteRoom", method(rs.DeleteRoom))
	s.registerAPI(svc, "ListParticipants", method(rs.ListParticipants))
	s.registerAPI(svc, "GetParticipant", method(rs.GetParticipant))
	s.registerAPI(svc, "RemoveParticipant", method(rs.RemoveParticipant))
	s.registerAPI(svc, "MutePublishedTrack", method(rs.MutePublishedTrack))
	s.registerAPI(svc, "UpdateParticipant", method(rs.UpdateParticipant))
	s.registerAPI(svc, "UpdateSubscriptions", method(rs.UpdateSubscriptions))
	s.registerAPI(svc, "SendData", method(rs.SendData))
	s.registerAPI(svc, "UpdateRoomMetadata", method(rs.UpdateRoomMetadata))
}

// CreateRoom creates a room (idempotent: an existing room is returned as is).
func (rs *RoomService) CreateRoom(ctx context.Context, c *auth.ClaimGrants, req *protocol.CreateRoomRequest) (any, error) {
	if c.Grants == nil || !c.Grants.RoomCreate {
		return nil, errDenied("room_create grant required")
	}
	if !rtc.ValidRoomName(req.Name) {
		return nil, errInvalid("invalid room name")
	}
	if len(req.Metadata) > rs.s.cfg.Limits.MaxMetadataSize {
		return nil, errInvalid("metadata too large")
	}
	opts := rs.s.rooms.ApplyRoomConfig(&auth.RoomConfiguration{
		EmptyTimeout: req.EmptyTimeout, DepartureTimeout: req.DepartureTimeout, MaxParticipants: req.MaxParticipants,
	})
	opts.Metadata = req.Metadata
	opts.Agents = req.Agents
	if _, err := rs.s.claimRoom(ctx, req.Name); err != nil {
		return nil, err
	}
	r, _, err := rs.s.rooms.CreateRoom(req.Name, &opts)
	if err != nil {
		rs.s.cluster.release(req.Name)
		return nil, err
	}
	return r.ToProto(), nil
}

// ListRooms lists open rooms across the cluster, optionally filtered by name.
// Local rooms come from memory (always current); rooms on other nodes come
// from the router's records, refreshed every routing.StatsInterval.
func (rs *RoomService) ListRooms(ctx context.Context, c *auth.ClaimGrants, req *protocol.ListRoomsRequest) (any, error) {
	if c.Grants == nil || !c.Grants.RoomList {
		return nil, errDenied("room_list grant required")
	}
	byName := map[string]*protocol.Room{}
	if remote, err := rs.s.router.ListRooms(ctx); err != nil {
		rs.s.logger.Warn("cluster room list failed, listing local rooms only", "err", err)
	} else {
		for _, r := range remote {
			byName[r.Name] = r
		}
	}
	for _, r := range rs.s.rooms.ListRooms() {
		byName[r.Name()] = r.ToProto()
	}
	out := &protocol.ListRoomsResponse{Rooms: []*protocol.Room{}}
	for name, r := range byName {
		if len(req.Names) == 0 || slices.Contains(req.Names, name) {
			out.Rooms = append(out.Rooms, r)
		}
	}
	slices.SortFunc(out.Rooms, func(a, b *protocol.Room) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// DeleteRoom disconnects everyone and closes the room.
func (rs *RoomService) DeleteRoom(ctx context.Context, c *auth.ClaimGrants, req *protocol.DeleteRoomRequest) (any, error) {
	if c.Grants == nil || !c.Grants.RoomCreate {
		return nil, errDenied("room_create grant required")
	}
	if req.Room == "" {
		return nil, errInvalid("room is required")
	}
	if rs.s.rooms.GetRoom(req.Room) == nil {
		if err := rs.s.remoteOwner(ctx, req.Room); err != nil {
			return nil, err
		}
	}
	return nil, rs.s.rooms.DeleteRoom(req.Room, protocol.ReasonRoomDeleted)
}

// ListParticipants lists all participants, hidden ones included (admin view).
func (rs *RoomService) ListParticipants(ctx context.Context, c *auth.ClaimGrants, req *protocol.RoomRequest) (any, error) {
	r, err := rs.room(ctx, c, req.Room)
	if err != nil {
		return nil, err
	}
	out := &protocol.ListParticipantsResponse{Participants: []*protocol.ParticipantInfo{}}
	for _, p := range r.Participants() {
		out.Participants = append(out.Participants, p.ToProto())
	}
	slices.SortFunc(out.Participants, func(a, b *protocol.ParticipantInfo) int {
		return cmp.Compare(a.Identity, b.Identity)
	})
	return out, nil
}

// GetParticipant returns one participant.
func (rs *RoomService) GetParticipant(ctx context.Context, c *auth.ClaimGrants, req *protocol.ParticipantRequest) (any, error) {
	_, p, err := rs.participant(ctx, c, req.Room, req.Identity)
	if err != nil {
		return nil, err
	}
	return p.ToProto(), nil
}

// RemoveParticipant kicks a participant (leave reason "removed", no reconnect).
func (rs *RoomService) RemoveParticipant(ctx context.Context, c *auth.ClaimGrants, req *protocol.ParticipantRequest) (any, error) {
	r, p, err := rs.participant(ctx, c, req.Room, req.Identity)
	if err != nil {
		return nil, err
	}
	r.RemoveParticipant(p.Identity(), p.SID(), protocol.ReasonRemoved)
	return nil, nil
}

// MutePublishedTrack mutes a track. Unmuting only asks the publisher (consent).
func (rs *RoomService) MutePublishedTrack(ctx context.Context, c *auth.ClaimGrants, req *protocol.MuteTrackRequest) (any, error) {
	_, p, err := rs.participant(ctx, c, req.Room, req.Identity)
	if err != nil {
		return nil, err
	}
	if err := p.SetTrackMuted(req.TrackSID, req.Muted, true); err != nil {
		return nil, err
	}
	info := p.TrackInfo(req.TrackSID)
	if info == nil {
		return nil, errNotFound("track %q not published", req.TrackSID)
	}
	return &protocol.MuteTrackResponse{Track: info}, nil
}

// UpdateParticipant changes name/metadata/attributes and permissions.
func (rs *RoomService) UpdateParticipant(ctx context.Context, c *auth.ClaimGrants, req *protocol.UpdateParticipantRequest) (any, error) {
	_, p, err := rs.participant(ctx, c, req.Room, req.Identity)
	if err != nil {
		return nil, err
	}
	if req.Name != nil && len(*req.Name) > 256 {
		return nil, errInvalid("name too long")
	}
	if req.Name != nil || req.Metadata != nil || len(req.Attributes) > 0 {
		if err := p.UpdateInfo(req.Name, req.Metadata, req.Attributes); err != nil {
			return nil, err
		}
	}
	if req.Permission != nil {
		p.SetPermission(req.Permission)
	}
	return p.ToProto(), nil
}

// UpdateSubscriptions (un)subscribes a participant to tracks.
func (rs *RoomService) UpdateSubscriptions(ctx context.Context, c *auth.ClaimGrants, req *protocol.UpdateSubscriptionsRequest) (any, error) {
	r, p, err := rs.participant(ctx, c, req.Room, req.Identity)
	if err != nil {
		return nil, err
	}
	r.UpdateSubscriptions(p, req.TrackSIDs, req.Subscribe)
	return nil, nil
}

// SendData sends a server-originated data packet (no sender fields).
func (rs *RoomService) SendData(ctx context.Context, c *auth.ClaimGrants, req *protocol.SendDataRequest) (any, error) {
	r, err := rs.room(ctx, c, req.Room)
	if err != nil {
		return nil, err
	}
	reliable := true
	switch req.Kind {
	case "", protocol.DataReliable:
	case protocol.DataLossy:
		reliable = false
	default:
		return nil, errInvalid("kind must be reliable or lossy")
	}
	pkt := &protocol.DataPacket{
		Kind: protocol.DataKindUser,
		Header: protocol.DataHeader{
			Topic:                 req.Topic,
			DestinationIdentities: req.DestinationIdentities,
			Timestamp:             time.Now().UnixMilli(),
		},
		Payload: req.Data,
	}
	if len(req.Data) > rs.s.cfg.Limits.MaxDataPacketSize {
		return nil, errInvalid("data too large")
	}
	r.SendDataPacket(pkt, reliable, nil)
	return nil, nil
}

// UpdateRoomMetadata sets room metadata and broadcasts room_update.
func (rs *RoomService) UpdateRoomMetadata(ctx context.Context, c *auth.ClaimGrants, req *protocol.UpdateRoomMetadataRequest) (any, error) {
	r, err := rs.room(ctx, c, req.Room)
	if err != nil {
		return nil, err
	}
	if len(req.Metadata) > rs.s.cfg.Limits.MaxMetadataSize {
		return nil, errInvalid("metadata too large")
	}
	r.SetMetadata(req.Metadata)
	return r.ToProto(), nil
}

// room returns a local room the caller administers. A room hosted on another
// node yields remoteRoomError (the call is forwarded there).
func (rs *RoomService) room(ctx context.Context, c *auth.ClaimGrants, name string) (*rtc.Room, error) {
	if err := requireAdmin(c, name); err != nil {
		return nil, err
	}
	r := rs.s.rooms.GetRoom(name)
	if r == nil || r.IsClosed() {
		if err := rs.s.remoteOwner(ctx, name); err != nil {
			return nil, err
		}
		return nil, errNotFound("room %q not found", name)
	}
	return r, nil
}

func (rs *RoomService) participant(ctx context.Context, c *auth.ClaimGrants, room, identity string) (*rtc.Room, *rtc.Participant, error) {
	r, err := rs.room(ctx, c, room)
	if err != nil {
		return nil, nil, err
	}
	if identity == "" {
		return nil, nil, errInvalid("identity is required")
	}
	p := r.GetParticipant(identity)
	if p == nil {
		return nil, nil, errNotFound("participant %q not found", identity)
	}
	return r, p, nil
}
