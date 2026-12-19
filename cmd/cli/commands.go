package main

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/sonambharti/Ruvyra/pkg/auth"
	"github.com/sonambharti/Ruvyra/pkg/protocol"
	"github.com/sonambharti/Ruvyra/sdks/go/ruvyra"
)

// listFlag collects a repeatable string flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func (c *cli) table(header string, rows func(w *tabwriter.Writer)) error {
	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, header)
	rows(w)
	return w.Flush()
}

func unix(sec int64) string {
	if sec == 0 {
		return "-"
	}
	return time.Unix(sec, 0).Format("2006-01-02 15:04:05")
}

// ---- token ----

func (c *cli) tokenCreate(args []string) error {
	fs := c.flags("token create", "token create -room <room> -identity <identity> [flags]\n\nExamples:\n  ruvyra token create -room standup -identity alice\n  ruvyra token create -admin -room standup        # server-side admin token\n  ruvyra token create -list -create               # list/create rooms", false)
	key := fs.String("api-key", envOr("RUVYRA_API_KEY", "devkey"), "API key (env RUVYRA_API_KEY)")
	secret := fs.String("api-secret", envOr("RUVYRA_API_SECRET", "secret"), "API secret (env RUVYRA_API_SECRET)")
	room := fs.String("room", "", "room the token is for")
	identity := fs.String("identity", "", "participant identity (required to join)")
	name := fs.String("name", "", "display name")
	metadata := fs.String("metadata", "", "participant metadata")
	ttl := fs.Duration("ttl", 6*time.Hour, "validity (max 24h)")
	join := fs.Bool("join", true, "allow joining -room (needs -identity)")
	admin := fs.Bool("admin", false, "room_admin for -room (moderation API)")
	list := fs.Bool("list", false, "room_list grant")
	create := fs.Bool("create", false, "room_create grant")
	record := fs.Bool("record", false, "room_record grant (egress API)")
	pub := fs.Bool("can-publish", true, "may publish tracks")
	sub := fs.Bool("can-subscribe", true, "may subscribe to tracks")
	data := fs.Bool("can-publish-data", true, "may send data packets")
	sources := fs.String("sources", "", "allowed sources, comma separated: camera,microphone,screen_share,screen_share_audio (empty = all)")
	hidden := fs.Bool("hidden", false, "invisible to other participants")
	updateMeta := fs.Bool("can-update-metadata", false, "may update its own name/metadata")
	agentNames := fs.String("agent", "", "agents to dispatch when this token's holder creates the room, comma separated (room_config.agents)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	joining := *join && *room != "" && *identity != ""
	if !joining && !*admin && !*list && !*create && !*record {
		return usageError("nothing to grant: pass -room and -identity to join, or -admin/-list/-create/-record")
	}
	if *admin && *room == "" {
		return usageError("-admin needs -room")
	}
	g := &ruvyra.Grants{
		RoomJoin: joining, Room: *room, RoomAdmin: *admin, RoomList: *list, RoomCreate: *create, RoomRecord: *record,
		Hidden: *hidden, CanUpdateOwnMetadata: *updateMeta,
	}
	if joining {
		g.SetCanPublish(*pub)
		g.SetCanSubscribe(*sub)
		g.SetCanPublishData(*data)
		if *sources != "" {
			g.CanPublishSources = strings.Split(*sources, ",")
		}
	}
	at := ruvyra.NewAccessToken(*key, *secret).
		SetIdentity(*identity).SetName(*name).SetMetadata(*metadata).
		SetGrants(g).SetValidFor(*ttl)
	if *agentNames != "" {
		rc := &ruvyra.RoomConfiguration{}
		for _, n := range strings.Split(*agentNames, ",") {
			rc.Agents = append(rc.Agents, auth.RoomAgentDispatch{AgentName: strings.TrimSpace(n)})
		}
		at.SetRoomConfig(rc)
	}
	tok, err := at.ToJWT()
	if err != nil {
		return err
	}
	fmt.Fprintln(c.out, tok)
	return nil
}

// ---- rooms ----

func (c *cli) roomList(args []string) error {
	fs := c.flags("room list", "room list [names...] [flags]", true)
	names, err := parse(fs, args)
	if err != nil {
		return err
	}
	rooms, err := c.rooms().ListRooms(c.ctx, names...)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(rooms)
	}
	return c.table("NAME\tSID\tPARTICIPANTS\tPUBLISHERS\tCREATED\tMETADATA", func(w *tabwriter.Writer) {
		for _, r := range rooms {
			fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%s\t%s\n", r.Name, r.SID, r.NumParticipants, r.NumPublishers, unix(r.CreationTime), r.Metadata)
		}
	})
}

func (c *cli) roomCreate(args []string) error {
	fs := c.flags("room create", "room create <name> [flags]", true)
	var req ruvyra.CreateRoomRequest
	fs.StringVar(&req.Metadata, "metadata", "", "room metadata")
	empty := fs.Uint("empty-timeout", 0, "seconds an empty room stays open (0 = server default)")
	departure := fs.Uint("departure-timeout", 0, "seconds the room stays open after the last participant leaves (0 = server default)")
	maxP := fs.Uint("max-participants", 0, "participant limit (0 = unlimited)")
	var agents listFlag
	fs.Var(&agents, "agent", "dispatch this agent when the room starts (repeatable)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageError("room create needs exactly one room name")
	}
	req.Name = pos[0]
	req.EmptyTimeout, req.DepartureTimeout, req.MaxParticipants = uint32(*empty), uint32(*departure), uint32(*maxP)
	for _, a := range agents {
		req.Agents = append(req.Agents, &ruvyra.RoomAgentDispatch{AgentName: a})
	}
	room, err := c.rooms().CreateRoom(c.ctx, &req)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(room)
	}
	fmt.Fprintf(c.out, "room %s ready (sid %s)\n", room.Name, room.SID)
	return nil
}

func (c *cli) roomDelete(args []string) error {
	fs := c.flags("room delete", "room delete <name> [flags]", true)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageError("room delete needs exactly one room name")
	}
	if err := c.rooms().DeleteRoom(c.ctx, pos[0]); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "room %s deleted\n", pos[0])
	return nil
}

// ---- participants ----

func (c *cli) participantList(args []string) error {
	fs := c.flags("participant list", "participant list -room <room> [flags]", true)
	room := fs.String("room", "", "room name (required)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *room == "" {
		return usageError("-room is required")
	}
	ps, err := c.rooms().ListParticipants(c.ctx, *room)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(ps)
	}
	return c.table("IDENTITY\tNAME\tSID\tSTATE\tKIND\tJOINED\tTRACKS", func(w *tabwriter.Writer) {
		for _, p := range ps {
			var tracks []string
			for _, t := range p.Tracks {
				s := fmt.Sprintf("%s:%s", t.SID, t.Source)
				if t.Muted {
					s += "(muted)"
				}
				tracks = append(tracks, s)
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", p.Identity, p.Name, p.SID, p.State, p.Kind, unix(p.JoinedAt), strings.Join(tracks, " "))
		}
	})
}

func (c *cli) participantRemove(args []string) error {
	fs := c.flags("participant remove", "participant remove -room <room> -identity <identity> [flags]", true)
	room := fs.String("room", "", "room name (required)")
	identity := fs.String("identity", "", "participant identity (required)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *room == "" || *identity == "" {
		return usageError("-room and -identity are required")
	}
	if err := c.rooms().RemoveParticipant(c.ctx, *room, *identity); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "%s removed from %s\n", *identity, *room)
	return nil
}

func (c *cli) participantMute(args []string) error {
	fs := c.flags("participant mute", "participant mute -room <room> -identity <identity> -track <track sid> [-unmute] [flags]\n\nUnmuting only asks the participant's app; it decides.", true)
	room := fs.String("room", "", "room name (required)")
	identity := fs.String("identity", "", "participant identity (required)")
	track := fs.String("track", "", "track SID, TR_... (required; see participant list)")
	unmute := fs.Bool("unmute", false, "request unmute instead of muting")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *room == "" || *identity == "" || *track == "" {
		return usageError("-room, -identity and -track are required")
	}
	info, err := c.rooms().MutePublishedTrack(c.ctx, *room, *identity, *track, !*unmute)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(info)
	}
	state := "muted"
	switch {
	case *unmute && info.Muted:
		state = "unmute requested (the participant's app decides)"
	case !info.Muted:
		state = "unmuted"
	}
	fmt.Fprintf(c.out, "track %s of %s: %s\n", info.SID, *identity, state)
	return nil
}

// ---- egress ----

func (c *cli) egressStart(args []string) error {
	fs := c.flags("egress start", "egress start -room <room> (-file <path> | -stream <rtmp url>)... [flags]\n\nExamples:\n  ruvyra egress start -room standup -file 'recordings/{room_name}-{time}.mp4'\n  ruvyra egress start -room standup -stream rtmp://a.rtmp.youtube.com/live2/<key>\n  ruvyra egress start -room standup -identity alice -file 'alice-{time}.mp4'\n  ruvyra egress start -room standup -track TR_xxx -file 'track-{track_id}.ogg'", true)
	room := fs.String("room", "", "room name (required)")
	layout := fs.String("layout", protocol.LayoutGrid, "composite layout: grid|speaker")
	identity := fs.String("identity", "", "record one participant instead of the whole room")
	track := fs.String("track", "", "record one track (no transcoding) instead of the whole room")
	audioOnly := fs.Bool("audio-only", false, "audio only (room composite)")
	videoOnly := fs.Bool("video-only", false, "video only (room composite)")
	var files, streams listFlag
	fs.Var(&files, "file", "file output path; templates {room_name} {room_id} {time} {publisher_identity} {track_id} {track_type} (repeatable)")
	fs.Var(&streams, "stream", "RTMP URL to stream to (repeatable)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *room == "" {
		return usageError("-room is required")
	}
	if len(files) == 0 && len(streams) == 0 {
		return usageError("give at least one -file or -stream")
	}
	if *identity != "" && *track != "" {
		return usageError("use -identity or -track, not both")
	}
	var fileOuts []*ruvyra.EncodedFileOutput
	for _, f := range files {
		fileOuts = append(fileOuts, &ruvyra.EncodedFileOutput{Filepath: f})
	}
	var streamOuts []*ruvyra.StreamOutput
	if len(streams) > 0 {
		streamOuts = []*ruvyra.StreamOutput{{Protocol: "rtmp", URLs: streams}}
	}
	var (
		info *ruvyra.EgressInfo
		err  error
	)
	ec := c.egress()
	switch {
	case *track != "":
		if len(fileOuts) != 1 || len(streamOuts) > 0 {
			return usageError("track egress takes exactly one -file")
		}
		info, err = ec.StartTrackEgress(c.ctx, &ruvyra.TrackEgressRequest{RoomName: *room, TrackID: *track, FileOutput: fileOuts[0]})
	case *identity != "":
		info, err = ec.StartParticipantEgress(c.ctx, &ruvyra.ParticipantEgressRequest{RoomName: *room, Identity: *identity, FileOutputs: fileOuts, StreamOutputs: streamOuts})
	default:
		info, err = ec.StartRoomCompositeEgress(c.ctx, &ruvyra.RoomCompositeEgressRequest{
			RoomName: *room, Layout: *layout, AudioOnly: *audioOnly, VideoOnly: *videoOnly, FileOutputs: fileOuts, StreamOutputs: streamOuts,
		})
	}
	if err != nil {
		return egressErr(err)
	}
	if c.jsonOut {
		return c.printJSON(info)
	}
	fmt.Fprintf(c.out, "egress %s %s\n", info.EgressID, info.Status)
	return nil
}

func (c *cli) egressList(args []string) error {
	fs := c.flags("egress list", "egress list [-room <room>] [-active] [flags]", true)
	room := fs.String("room", "", "only this room")
	active := fs.Bool("active", false, "only running egresses")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	items, err := c.egress().ListEgress(c.ctx, &ruvyra.ListEgressRequest{RoomName: *room, Active: *active})
	if err != nil {
		return egressErr(err)
	}
	if c.jsonOut {
		return c.printJSON(items)
	}
	return c.table("EGRESS ID\tROOM\tSTATUS\tSTARTED\tENDED\tERROR", func(w *tabwriter.Writer) {
		for _, e := range items {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", e.EgressID, e.RoomName, e.Status, unix(e.StartedAt/1000), unix(e.EndedAt/1000), e.Error)
		}
	})
}

func (c *cli) egressStop(args []string) error {
	fs := c.flags("egress stop", "egress stop <egress id> [flags]", true)
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageError("egress stop needs exactly one egress ID")
	}
	info, err := c.egress().StopEgress(c.ctx, pos[0])
	if err != nil {
		return egressErr(err)
	}
	if c.jsonOut {
		return c.printJSON(info)
	}
	fmt.Fprintf(c.out, "egress %s %s\n", info.EgressID, info.Status)
	return nil
}

// egressErr explains a server without the egress API (Phase 6).
func egressErr(err error) error {
	if ruvyra.IsNotFound(err) && strings.Contains(err.Error(), "unknown method") {
		return fmt.Errorf("%w (this server has no egress service)", err)
	}
	return err
}

// ---- agent dispatch ----

func (c *cli) dispatchCreate(args []string) error {
	fs := c.flags("dispatch create", "dispatch create -room <room> -agent <name> [-metadata <text>] [flags]\n\nExample:\n  ruvyra dispatch create -room support -agent voice-assistant -metadata '{\"participant\":\"alice\"}'", true)
	room := fs.String("room", "", "room name (required; the room must be open)")
	name := fs.String("agent", "", "agent name (empty: workers registered without a name)")
	metadata := fs.String("metadata", "", "job metadata passed to the agent")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *room == "" {
		return usageError("-room is required")
	}
	d, err := c.dispatch().CreateDispatch(c.ctx, &ruvyra.CreateAgentDispatchRequest{Room: *room, AgentName: *name, Metadata: *metadata})
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(d)
	}
	fmt.Fprintf(c.out, "dispatch %s created (agent %q)\n", d.ID, d.AgentName)
	return nil
}

func (c *cli) dispatchList(args []string) error {
	fs := c.flags("dispatch list", "dispatch list -room <room> [flags]", true)
	room := fs.String("room", "", "room name (required)")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	if *room == "" {
		return usageError("-room is required")
	}
	items, err := c.dispatch().ListDispatch(c.ctx, *room)
	if err != nil {
		return err
	}
	if c.jsonOut {
		return c.printJSON(items)
	}
	return c.table("DISPATCH ID\tAGENT\tCREATED\tMETADATA", func(w *tabwriter.Writer) {
		for _, d := range items {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", d.ID, d.AgentName, unix(d.CreatedAt/1000), d.Metadata)
		}
	})
}

func (c *cli) dispatchDelete(args []string) error {
	fs := c.flags("dispatch delete", "dispatch delete -room <room> <dispatch id> [flags]", true)
	room := fs.String("room", "", "room name (required)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if *room == "" || len(pos) != 1 {
		return usageError("dispatch delete needs -room and exactly one dispatch ID")
	}
	d, err := c.dispatch().DeleteDispatch(c.ctx, *room, pos[0])
	if err != nil {
		return err
	}
	fmt.Fprintf(c.out, "dispatch %s deleted\n", d.ID)
	return nil
}
