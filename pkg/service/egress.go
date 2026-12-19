package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/agent"
	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/egress"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/pkg/rtc"
)

// egressTokenTTL bounds the recorder's join token. A running recorder keeps
// its session through refresh_token, so this only limits the join itself.
const egressTokenTTL = time.Hour

// EgressService implements /api/EgressService/* (Architecture §6). Every
// method needs the room_record grant.
type EgressService struct {
	s *Server
}

func (s *Server) registerEgressService() {
	es := &EgressService{s: s}
	const svc = "EgressService"
	s.registerAPI(svc, "StartRoomCompositeEgress", method(es.StartRoomCompositeEgress))
	s.registerAPI(svc, "StartTrackEgress", method(es.StartTrackEgress))
	s.registerAPI(svc, "StartParticipantEgress", method(es.StartParticipantEgress))
	s.registerAPI(svc, "UpdateStream", method(es.UpdateStream))
	s.registerAPI(svc, "ListEgress", method(es.ListEgress))
	s.registerAPI(svc, "StopEgress", method(es.StopEgress))
}

func requireRecord(c *auth.ClaimGrants) error {
	if c.Grants == nil || !c.Grants.RoomRecord {
		return errDenied("room_record grant required")
	}
	return nil
}

func errPrecondition(msg string) error {
	return &apiError{http.StatusPreconditionFailed, codeFailedPrecondition, msg}
}

func errUnavailable(msg string) error {
	return &apiError{http.StatusServiceUnavailable, codeUnavailable, msg}
}

// egressRoom returns the local room, a remoteRoomError when another node
// hosts it (the call is forwarded there, next to the room), or not_found.
func (es *EgressService) egressRoom(ctx context.Context, name string) (*rtc.Room, error) {
	if name == "" {
		return nil, errInvalid("room_name is required")
	}
	if r := es.s.rooms.GetRoom(name); r != nil {
		return r, nil
	}
	if err := es.s.remoteOwner(ctx, name); err != nil {
		return nil, err
	}
	return nil, errNotFound("room %q not found", name)
}

func encrypted(t *protocol.TrackInfo) bool {
	return t.Encryption != "" && t.Encryption != protocol.EncryptionNone
}

func validateFileOutput(o *protocol.EncodedFileOutput, allowed ...string) error {
	if o == nil {
		return errInvalid("file output is empty")
	}
	if o.FileType != "" && !contains(allowed, o.FileType) {
		return errInvalid("file_type %q not supported here (use %s)", o.FileType, strings.Join(allowed, ", "))
	}
	if _, err := egress.ResolvePath(o.Filepath, egress.PathVars{RoomName: "r", Time: time.Now()}, ".x"); err != nil {
		return errInvalid("invalid filepath")
	}
	return validateS3(o.S3)
}

func validateS3(s3 *protocol.S3Upload) error {
	if s3 != nil && s3.Bucket == "" {
		return errInvalid("s3.bucket is required")
	}
	return nil
}

func validateStreams(outs []*protocol.StreamOutput) error {
	for _, o := range outs {
		if o == nil || len(o.URLs) == 0 {
			return errInvalid("stream output without urls")
		}
		if o.Protocol != "" && o.Protocol != "rtmp" {
			return errInvalid("stream protocol %q not supported (rtmp)", o.Protocol)
		}
		for _, u := range o.URLs {
			if err := egress.ValidateStreamURL(u); err != nil {
				return errInvalid("%v", err)
			}
		}
	}
	return nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// StartRoomCompositeEgress records or streams the whole room through the
// web template. Refused for rooms with encrypted tracks: the server can't
// decrypt them (Security.md, E2EE).
func (es *EgressService) StartRoomCompositeEgress(ctx context.Context, c *auth.ClaimGrants, req *protocol.RoomCompositeEgressRequest) (any, error) {
	if err := requireRecord(c); err != nil {
		return nil, err
	}
	room, err := es.egressRoom(ctx, req.RoomName)
	if err != nil {
		return nil, err
	}
	switch req.Layout {
	case "":
		req.Layout = protocol.LayoutGrid
	case protocol.LayoutGrid, protocol.LayoutSpeaker:
	default:
		return nil, errInvalid("layout must be grid or speaker")
	}
	if req.AudioOnly && req.VideoOnly {
		return nil, errInvalid("audio_only and video_only are exclusive")
	}
	if len(req.FileOutputs)+len(req.StreamOutputs)+len(req.SegmentOutputs) == 0 {
		return nil, errInvalid("at least one output is required")
	}
	fileTypes := []string{"mp4"}
	if req.AudioOnly {
		fileTypes = append(fileTypes, "ogg")
	}
	for _, o := range req.FileOutputs {
		if err := validateFileOutput(o, fileTypes...); err != nil {
			return nil, err
		}
	}
	if err := validateStreams(req.StreamOutputs); err != nil {
		return nil, err
	}
	for _, o := range req.SegmentOutputs {
		if o == nil {
			return nil, errInvalid("segment output is empty")
		}
		if err := validateS3(o.S3); err != nil {
			return nil, err
		}
	}
	for _, p := range room.Participants() {
		for _, t := range p.TrackInfos() {
			if encrypted(t) {
				return nil, errPrecondition("room has end-to-end encrypted tracks; composite recording can't decrypt them")
			}
		}
	}
	return es.start(ctx, protocol.EgressRoomComposite, room, req)
}

// StartTrackEgress writes one track to a file without transcoding.
func (es *EgressService) StartTrackEgress(ctx context.Context, c *auth.ClaimGrants, req *protocol.TrackEgressRequest) (any, error) {
	if err := requireRecord(c); err != nil {
		return nil, err
	}
	room, err := es.egressRoom(ctx, req.RoomName)
	if err != nil {
		return nil, err
	}
	if req.TrackID == "" {
		return nil, errInvalid("track_id is required")
	}
	var info *protocol.TrackInfo
find:
	for _, p := range room.Participants() {
		for _, t := range p.TrackInfos() {
			if t.SID == req.TrackID {
				info = t
				break find
			}
		}
	}
	if info == nil {
		return nil, errNotFound("track %q not found", req.TrackID)
	}
	if req.FileOutput == nil {
		req.FileOutput = &protocol.EncodedFileOutput{}
	}
	if info.MimeType == "" {
		return nil, errPrecondition("track has no media yet; retry once it is published")
	}
	ft := trackFileType(info.MimeType)
	if ft == "" {
		return nil, errPrecondition("codec " + info.MimeType + " can't be recorded")
	}
	if err := validateFileOutput(req.FileOutput, ft); err != nil {
		return nil, err
	}
	req.FileOutput.FileType = ft
	return es.start(ctx, protocol.EgressTrack, room, req)
}

// trackFileType is the container a track's codec is copied into.
func trackFileType(mime string) string {
	switch strings.ToLower(mime) {
	case "audio/opus":
		return "ogg"
	case "video/vp8", "video/vp9":
		return "webm"
	case "video/h264":
		return "mp4"
	}
	return ""
}

// StartParticipantEgress records one participant's camera and microphone.
func (es *EgressService) StartParticipantEgress(ctx context.Context, c *auth.ClaimGrants, req *protocol.ParticipantEgressRequest) (any, error) {
	if err := requireRecord(c); err != nil {
		return nil, err
	}
	room, err := es.egressRoom(ctx, req.RoomName)
	if err != nil {
		return nil, err
	}
	if req.Identity == "" {
		return nil, errInvalid("identity is required")
	}
	p := room.GetParticipant(req.Identity)
	if p == nil || p.Hidden() {
		return nil, errNotFound("participant %q not found", req.Identity)
	}
	if len(req.FileOutputs)+len(req.StreamOutputs) == 0 {
		return nil, errInvalid("at least one output is required")
	}
	for _, o := range req.FileOutputs {
		if err := validateFileOutput(o, "mp4"); err != nil {
			return nil, err
		}
	}
	if err := validateStreams(req.StreamOutputs); err != nil {
		return nil, err
	}
	for _, t := range p.TrackInfos() {
		if encrypted(t) {
			return nil, errPrecondition("participant publishes end-to-end encrypted tracks; they can't be transcoded")
		}
	}
	return es.start(ctx, protocol.EgressParticipant, room, req)
}

func (es *EgressService) start(ctx context.Context, kind string, room *rtc.Room, req any) (any, error) {
	info, err := es.s.egress.Start(ctx, egress.StartParams{
		Kind: kind, Room: room.ToProto(), Request: req,
		Assign: func(w *agent.Worker, egressID string) (string, string, error) {
			key, secret := es.s.signingKey()
			tok, err := auth.NewAccessToken(key, secret).
				SetIdentity(egressID).SetName("Recorder").SetKind(auth.KindEgress).
				SetGrants(egressGrants(room.Name())).SetValidFor(egressTokenTTL).ToJWT()
			return w.JoinURL, tok, err
		},
	})
	if errors.Is(err, agent.ErrNoWorkers) {
		return nil, errUnavailable("no egress worker available")
	}
	if err != nil {
		return nil, err
	}
	es.s.updateRecording(room.Name())
	return info, nil
}

// UpdateStream adds or removes stream URLs of a running egress.
func (es *EgressService) UpdateStream(ctx context.Context, c *auth.ClaimGrants, req *protocol.UpdateStreamRequest) (any, error) {
	if err := requireRecord(c); err != nil {
		return nil, err
	}
	if req.EgressID == "" {
		return nil, errInvalid("egress_id is required")
	}
	for _, u := range req.AddOutputURLs {
		if err := egress.ValidateStreamURL(u); err != nil {
			return nil, errInvalid("%v", err)
		}
	}
	info, err := es.s.egress.UpdateStream(ctx, req)
	return info, es.mapErr(ctx, err)
}

// ListEgress lists egresses (cluster-wide with Redis).
func (es *EgressService) ListEgress(ctx context.Context, c *auth.ClaimGrants, req *protocol.ListEgressRequest) (any, error) {
	if err := requireRecord(c); err != nil {
		return nil, err
	}
	items, err := es.s.egress.List(ctx, req.RoomName, req.Active)
	if err != nil {
		return nil, err
	}
	return &protocol.ListEgressResponse{Items: items}, nil
}

// StopEgress stops a running egress; it completes once the worker has
// finalized and uploaded its outputs.
func (es *EgressService) StopEgress(ctx context.Context, c *auth.ClaimGrants, req *protocol.StopEgressRequest) (any, error) {
	if err := requireRecord(c); err != nil {
		return nil, err
	}
	if req.EgressID == "" {
		return nil, errInvalid("egress_id is required")
	}
	info, err := es.s.egress.Stop(ctx, req.EgressID)
	return info, es.mapErr(ctx, err)
}

// mapErr turns manager errors into API errors; an egress owned by another
// node becomes a remoteRoomError so serveAPI forwards the call there.
func (es *EgressService) mapErr(ctx context.Context, err error) error {
	var re *egress.RemoteError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, egress.ErrNotFound):
		return errNotFound("egress not found")
	case errors.Is(err, egress.ErrEnded):
		return errPrecondition("egress has ended")
	case errors.Is(err, egress.ErrNoStreams):
		return errPrecondition("egress has no stream outputs")
	case errors.As(err, &re):
		nodes, lerr := es.s.router.ListNodes(ctx)
		if lerr == nil {
			for _, n := range nodes {
				if n.ID == re.NodeID {
					return &remoteRoomError{node: n}
				}
			}
		}
		return errUnavailable("the node running this egress is unavailable")
	}
	return err
}

// updateRecording sets the room's active_recording flag from the running egresses.
func (s *Server) updateRecording(room string) {
	if r := s.rooms.GetRoom(room); r != nil {
		r.SetActiveRecording(s.egress.Active(room))
	}
}

// onEgressEvent sends egress webhooks and keeps active_recording current.
func (s *Server) onEgressEvent(ev egress.Event) {
	s.updateRecording(ev.Info.RoomName)
	if s.webhooks != nil {
		s.webhooks.Notify(&protocol.WebhookEvent{Event: ev.Name, EgressInfo: ev.Info})
	}
}

// egressListener stops a closed room's egresses.
type egressListener struct {
	rtc.NopRoomListener
	s *Server
}

func (l egressListener) OnRoomFinished(r *rtc.Room) { go l.s.egress.StopRoom(r.Name()) }
