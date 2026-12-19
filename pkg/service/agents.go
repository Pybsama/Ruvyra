package service

import (
	"context"
	"errors"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/agent"
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

// agentTokenTTL bounds an agent's join token; the session then keeps itself
// alive through refresh_token.
const agentTokenTTL = time.Hour

// setupAgents creates the agent dispatcher on top of the worker registry.
func (s *Server) setupAgents() {
	s.agents = agent.NewDispatcher(s.workers, s.assignAgent, func(name string) *protocol.Room {
		if s.rooms == nil {
			return nil
		}
		if r := s.rooms.GetRoom(name); r != nil && !r.IsClosed() {
			return r.ToProto()
		}
		return nil
	}, s.logger.With("component", "agents"))
}

// assignAgent mints the agent participant's token. The worker may choose the
// identity, name and metadata in its availability answer; the default
// identity is "agent-<job id>".
func (s *Server) assignAgent(w *agent.Worker, job *protocol.Job, resp *protocol.AvailabilityResponse) (*protocol.JobAssignment, error) {
	identity := resp.ParticipantIdentity
	if identity == "" {
		identity = "agent-" + job.ID
	}
	name := resp.ParticipantName
	if name == "" {
		name = job.AgentName
	}
	g := &auth.Grants{RoomJoin: true, Room: job.Room.Name, Agent: true, CanUpdateOwnMetadata: true}
	g.SetCanPublish(true)
	g.SetCanSubscribe(true)
	g.SetCanPublishData(true)
	key, secret := s.signingKey()
	tok, err := auth.NewAccessToken(key, secret).
		SetIdentity(identity).SetName(name).SetMetadata(resp.ParticipantMetadata).
		SetKind(auth.KindAgent).SetGrants(g).SetValidFor(agentTokenTTL).ToJWT()
	if err != nil {
		return nil, err
	}
	return &protocol.JobAssignment{Job: job, URL: w.JoinURL, Token: tok}, nil
}

// agentListener starts a room's agents and ends them when it closes.
//
// On start: every agent in the room's configuration (CreateRoom agents or the
// creating token's room_config) is dispatched. A room without configured
// agents gets one automatic dispatch when a worker with an empty agent name
// is connected (Architecture §8, trigger c).
type agentListener struct {
	rtc.NopRoomListener
	s *Server
}

func (l agentListener) OnRoomStarted(r *rtc.Room) {
	d := l.s.agents
	if as := r.Agents(); len(as) > 0 {
		for _, a := range as {
			d.Create(r.Name(), a.AgentName, a.Metadata)
		}
		return
	}
	if l.s.workers.HasWorker(protocol.WorkerTypeAgent, "") {
		d.Create(r.Name(), "", "")
	}
}

func (l agentListener) OnRoomFinished(r *rtc.Room) { l.s.agents.RoomFinished(r.Name()) }

// AgentDispatchService implements /api/AgentDispatchService/* (Architecture
// §6). Every method needs roomAdmin for the room, which must be open; calls
// for a room on another node are forwarded there.
type AgentDispatchService struct {
	s  *Server
	rs *RoomService
}

func (s *Server) registerAgentDispatchService() {
	ds := &AgentDispatchService{s: s, rs: &RoomService{s: s}}
	const svc = "AgentDispatchService"
	s.registerAPI(svc, "CreateDispatch", method(ds.CreateDispatch))
	s.registerAPI(svc, "DeleteDispatch", method(ds.DeleteDispatch))
	s.registerAPI(svc, "ListDispatch", method(ds.ListDispatch))
}

// CreateDispatch asks for an agent in a room. It returns at once; the job is
// offered to workers in the background and waits for one if none is free.
func (ds *AgentDispatchService) CreateDispatch(ctx context.Context, c *auth.ClaimGrants, req *protocol.CreateAgentDispatchRequest) (any, error) {
	if req.Room == "" {
		return nil, errInvalid("room is required")
	}
	if len(req.AgentName) > 256 {
		return nil, errInvalid("agent_name too long")
	}
	if len(req.Metadata) > ds.s.cfg.Limits.MaxMetadataSize {
		return nil, errInvalid("metadata too large")
	}
	r, err := ds.rs.room(ctx, c, req.Room)
	if err != nil {
		return nil, err
	}
	return ds.s.agents.Create(r.Name(), req.AgentName, req.Metadata), nil
}

// DeleteDispatch removes a dispatch; its agent is asked to leave.
func (ds *AgentDispatchService) DeleteDispatch(ctx context.Context, c *auth.ClaimGrants, req *protocol.DeleteAgentDispatchRequest) (any, error) {
	if req.Room == "" || req.DispatchID == "" {
		return nil, errInvalid("room and dispatch_id are required")
	}
	r, err := ds.rs.room(ctx, c, req.Room)
	if err != nil {
		return nil, err
	}
	info, err := ds.s.agents.Delete(r.Name(), req.DispatchID)
	if errors.Is(err, agent.ErrDispatchNotFound) {
		return nil, errNotFound("dispatch %q not found", req.DispatchID)
	}
	return info, err
}

// ListDispatch lists a room's dispatches.
func (ds *AgentDispatchService) ListDispatch(ctx context.Context, c *auth.ClaimGrants, req *protocol.ListAgentDispatchRequest) (any, error) {
	if req.Room == "" {
		return nil, errInvalid("room is required")
	}
	r, err := ds.rs.room(ctx, c, req.Room)
	if err != nil {
		return nil, err
	}
	return &protocol.ListAgentDispatchResponse{AgentDispatches: ds.s.agents.List(r.Name())}, nil
}
