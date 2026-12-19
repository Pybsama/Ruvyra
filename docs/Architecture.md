# Architecture — Ruvyra

This document is the **source of truth** for how Ruvyra is built. Code that disagrees with it is a bug in one of them: fix the code or update this file in the same change.

---

## 1. System overview

```
                         ┌────────────────────────────────────────────────────┐
  Web / React SDK ──┐    │                 ruvyra-server (Go)                 │
  iOS (Swift)  ─────┼─WS─┤  HTTP mux :7880                                    │
  Android (Kotlin) ─┘    │   ├─ /rtc            signaling (WebSocket)         │
        │                │   ├─ /api/*          server API (JSON RPC)         │
        │  WebRTC        │   ├─ /worker         agent + egress workers (WS)   │
        └──(UDP 7882 /───┤   ├─ /healthz /readyz /metrics                     │
                         │   ├─ /dev/ /dev/token  (--dev only)                │
            TCP 7881 /   │   └─ /internal/*     node-to-node proxy            │
            TURN 3478)   │                                                    │
                         │  RoomManager ─ Room ─ Participant ─ SFU (Pion)     │
                         │  Router (local | redis)   Webhook notifier         │
                         └──────┬──────────────────────────────┬──────────────┘
                                │ node registry, room→node     │ /worker WS
                           ┌────▼────┐                 ┌───────┴─────────┐
                           │  Redis  │                 │ Workers          │
                           └─────────┘                 │ ├ ruvyra-egress  │──► MP4/HLS/S3/RTMP
                                                       │ └ agents (Go SDK)│──► OpenAI Realtime
                                                       └──────────────────┘
```

Ruvyra is a **Selective Forwarding Unit (SFU)**. Publishers send one upstream (optionally simulcast with 3 layers). The server forwards RTP packets to each subscriber without decoding, choosing a layer per subscriber. CPU cost grows with packet count, not with pixels.

## 2. Repository layout

```
/cmd
  /server            ruvyra-server main
  /egress            ruvyra-egress worker main
  /cli               ruvyra-cli (tokens, rooms, egress, load test)
/pkg
  /config            YAML+env config, defaults, validation
  /auth              JWT access tokens, grants, key provider, webhook signing
  /protocol          signaling messages, data packet codec, worker protocol (shared with SDKs)
  /logger            slog setup and helpers
  /rtc               Room, Participant, RoomManager, transports, signaling handlers
  /sfu               Receiver, DownTrack, Forwarder, codec helpers, layer selection, BWE allocator
  /sfu/audio         audio level observer (speaker detection)
  /routing           Router interface, LocalRouter, RedisRouter, node registry, node selector
  /service           HTTP server, WS handler, RoomService, EgressService, AgentDispatchService
  /webhook           notifier with queue, retries, signing
  /telemetry         Prometheus metrics
  /agent             worker registry, job dispatch, load balancing
  /egress            egress state store and dispatch (server side)
  /turn              embedded TURN server
/egress              egress worker internals (pipelines, ffmpeg, uploaders, web template)
/sdks
  /go                Go server SDK (token, API clients, webhook) + room client + agents framework
  /js                pnpm workspace: packages/client (@ruvyra/client), packages/react (@ruvyra/react)
  /swift             reference signaling client (Swift Package)
  /kotlin            reference signaling client (Gradle module)
/examples
  /react-meet        React video conference demo
  /voice-assistant   Go agent bridging the room to OpenAI Realtime
/deploy              Dockerfiles, docker-compose.yml, sample config, Caddy TLS example
/test                integration tests (Pion clients against an in-process server)
/docs                these documents
```

Go module: `github.com/sonambharti/Ruvyra` (one module for server, egress, cli and Go SDK; the SDK lives at `/sdks/go` as a package path in the same module).

## 3. Server internals

### 3.1 Request lifecycle (join)

1. The client opens `GET /rtc?access_token=<jwt>&auto_subscribe=1&protocol=1&sdk=js&version=0.1.0[&reconnect=1&sid=PA_xxx]`.
2. `service.SignalHandler` validates the JWT (`auth.Verifier`), checks the `roomJoin` grant and the room name.
3. `routing.Router` decides the owning node for the room:
   - Local, or no Redis: handle here.
   - Remote: proxy the WebSocket to the owning node (`/internal/rtc`, authenticated with an internal HMAC token). The media path goes straight to the owning node because SDP candidates carry its IP.
4. `rtc.RoomManager.GetOrCreateRoom` (when `room.auto_create` is on, or the room already exists).
5. `Room.Join(participant)`: checks capacity, replaces any duplicate identity, creates both PeerConnections, sends `join` to the client, and broadcasts `update` to the others.
6. The client sends `offer` for the publisher PC. The server answers. ICE candidates trickle both ways.
7. On each new published track the server creates an `sfu.Receiver`. Then it subscribes every eligible participant (auto-subscribe) by adding a `DownTrack` to their subscriber PC and renegotiating (server `offer`, client `answer`).

### 3.2 Core types (`pkg/rtc`)

```go
type RoomManager struct { rooms map[string]*Room; router routing.Router; cfg *config.Config; ... }
type Room struct {
    Name, SID string; Metadata string; CreatedAt time.Time
    participants map[ParticipantIdentity]*Participant
    audioObserver *audio.LevelObserver
    opts RoomOptions // empty_timeout, departure_timeout, max_participants
}
type Participant struct {
    SID, Identity, Name, Metadata string; Attributes map[string]string; Kind ParticipantKind
    grants *auth.ClaimGrants
    signal SignalSink             // writes protocol messages to the WS (or proxy)
    publisher  *PCTransport       // client offers, server answers; receives media + data
    subscriber *PCTransport       // server offers, client answers; sends media + data
    published  map[TrackSID]*PublishedTrack // owns sfu.Receiver
    subscribed map[TrackSID]*SubscribedTrack // owns sfu.DownTrack
    pendingTracks map[cid]*protocol.AddTrackRequest
    state ParticipantState         // JOINING → JOINED → ACTIVE → DISCONNECTED
}
```

**Concurrency model**: each `Room` has one mutex for membership, and each `Participant` has its own. Signal writes go through a buffered channel per participant drained by one writer goroutine. Media goroutines (one read loop per receiver layer) never take room locks. They fan out to an immutable snapshot (copy-on-write slice) of DownTracks.

### 3.3 Transports (`PCTransport`)

- One `webrtc.API` per server, built from:
  - `MediaEngine`: Opus (111) + RED (63), VP8 (96), H264 baseline/constrained-baseline packetization-mode=1 (125, 108), VP9 profile 0 (98), AV1 (35), each with RTX. Header extensions: `sdes:mid`, `sdes:rtp-stream-id`, `sdes:repaired-rtp-stream-id`, `ssrc-audio-level`, `abs-send-time`, `transport-wide-cc-01`, `playout-delay`, dependency descriptor (AV1).
  - `InterceptorRegistry`: NACK generator (publisher side), NACK responder (subscriber side), RTCP reports, TWCC sender, GCC bandwidth estimator (subscriber side, gives the BWE to the allocator), interval PLI is **off** (PLIs are on demand).
  - `SettingEngine`: UDP mux on `rtc.udp_port` (single port; on Linux `rtc.udp_send_sockets` sockets share the port with `SO_REUSEPORT`, a BPF program steers all incoming packets to the first, writes are spread by destination, ADR-030) or an ephemeral range, TCP mux on `rtc.tcp_port`, `NAT1To1IPs` from `rtc.node_ip` / external IP discovery, ICE lite **off** (full ICE so clients behind NAT work with TURN).
- Negotiation queue: renegotiations are serialized and coalesced (debounce ~50 ms). A new offer is not sent while a previous one is unanswered (`negotiationState`).
- Publisher PC: data channels `_reliable` (ordered) and `_lossy` (unordered, `maxRetransmits=0`) are created **by the client**.
- Subscriber PC: the server creates `_reliable` and `_lossy` to deliver data to the client.

### 3.4 SFU (`pkg/sfu`)

```
Publisher RTP ─► TrackRemote (per RID) ─► Receiver ─► Buffer/Layer stats
                                              │ fan-out (snapshot)
                                              ├─► DownTrack(sub A) ─► Forwarder ─► WriteRTP to sub A PC
                                              └─► DownTrack(sub B) ─► Forwarder ─► ...
```

- **Receiver**: wraps up to 3 `TrackRemote`s (simulcast layers q=0, h=1, f=2 by RID, or a single layer). Per layer: a read loop, bitrate measurement (1 s window), keyframe detection, and last-seen time. Exposes `SendPLI(layer)`, rate-limited to 1 per 500 ms per layer.
- **DownTrack**: implements `webrtc.TrackLocal` (custom, not `TrackLocalStatic*`) so every subscriber has its own SSRC, sequence and timestamp state. Handles RTCP from the subscriber: PLI/FIR → `Receiver.SendPLI(currentLayer)`, and REMB/TWCC is consumed by the BWE.
- **Forwarder** (per DownTrack):
  - `targetLayer` is set by the allocator. `currentLayer` switches **only on a keyframe** of the target layer. When a switch is pending, request a PLI.
  - Munging: output SN = input SN − snOffset (continuous across switches; gaps from loss are kept). Output TS = input TS − tsOffset, where on a switch `tsOffset` is computed so the new TS = lastTS + (elapsed × clockRate).
  - Codec-aware keyframe detection: VP8 (payload descriptor + `P` bit), H.264 (NAL type 5 / STAP-A containing IDR, or SPS), VP9 (`P` bit + `B` flag in descriptor), AV1 (dependency descriptor / OBU sequence header).
  - Mute or paused: stop forwarding. On resume, wait for a keyframe.
  - Not before the subscriber can receive: the DownTrack feeds the forwarder only once the track is bound **and** the subscriber PC's DTLS is connected (then requests a PLI). Pion drops earlier writes silently (no SRTP yet), and a forwarder that started on such a keyframe would send the subscriber delta frames first.
- **StreamAllocator** (per subscriber): runs every 1 s or on BWE change. Inputs: the GCC estimate, each DownTrack's requested max quality (from `track_setting` dimensions), and priority (screen share > active speaker > others). It greedily assigns layers from lowest to highest until the budget runs out. Video tracks that get nothing are `paused`. Each change is sent to the client as `stream_state_update`.
- **Dynacast**: each Receiver aggregates the max requested quality across its DownTracks. When it changes, it sends `subscribed_quality_update` to the publisher, which turns its simulcast encodings on or off.
- **Audio**: forwarded on a single layer. RED passthrough is used when the subscriber supports it, otherwise the primary Opus is used (v2: RED→Opus extraction).

### 3.5 Speaker detection (`pkg/sfu/audio`)

- Each audio Receiver parses the `ssrc-audio-level` extension (RFC 6464: 0–127 −dBov, voice-activity bit).
- `LevelObserver` per track: it counts packets where `level <= audio.active_level` (default 35 −dBov) during an `update_interval` window (default 500 ms). The track is active if the share of active packets ≥ `audio.min_percentile` (default 40%). Its linear level = `10^(-level/20)`, smoothed over `audio.smooth_intervals` windows.
- The room ticker (every `update_interval`) gathers levels, sorts them descending, and sends `speakers_changed` **only with participants whose state or level changed** (plus the full list on join).

### 3.6 Moderation hooks

Server API calls end up on these methods (local or forwarded to the owning node):

| API | Room/Participant method | Client-visible effect |
|-----|--------------------------|-----------------------|
| RemoveParticipant | `Room.RemoveParticipant(identity, reason=REMOVED)` | `leave{reason:"removed", action:"disconnect"}` |
| MutePublishedTrack | `Participant.SetTrackMuted(sid, muted, fromServer=true)` | server stops forwarding and sends `mute` to the publisher. Unmuting sends a `mute{muted:false}` request; the client decides. |
| UpdateParticipant | `Participant.SetPermission(...)`, `SetMetadata`, `SetName`, `SetAttributes` | `update` broadcast. Revoking `canPublish` unpublishes tracks; revoking `canSubscribe` unsubscribes all. |
| UpdateSubscriptions | `Participant.UpdateSubscriptions(trackSids, subscribe)` | renegotiation |
| SendData | `Room.SendData(packet)` | data packet on `_reliable` / `_lossy` |
| UpdateRoomMetadata | `Room.SetMetadata` | `room_update` |

### 3.7 Room lifecycle

- Created: by API (`CreateRoom`) or auto-created on first join → `room_started` webhook.
- Closed when: `DeleteRoom` is called, **or** it is empty for `empty_timeout` seconds (default 300) and nobody ever joined, **or** the last participant left `departure_timeout` seconds ago (default 20). → `room_finished` webhook. Active egress is stopped; agent jobs end.

### 3.8 Reconnection

- **Resume** (`reconnect=1&sid=PA_x`): when a participant's WS closes, the server keeps it for the resume window (15 s) without telling others. A resume within the window swaps the WS and the server replies with a `join` carrying the **same** participant SID; publications, subscriptions and both PeerConnections are kept. The server re-sends an unanswered subscriber offer; the client re-offers on the publisher PC. Each side requests an ICE restart only if its PC's ICE state is not `connected`/`completed` (a pure signaling drop must not pause media). If the window expired, the server answers a resume with `leave{reason:"state_mismatch", action:"reconnect"}`. `sync_state` is accepted but unused because the server keeps the state.
- **Full reconnect**: the participant is gone, so it rejoins as new. The client republishes its tracks.
- The server can tell clients which path to take with `leave{action:"resume"|"reconnect"|"disconnect"}`.
- Keepalive: client `ping` every `ping_interval` (default 10 s). The server closes after `ping_timeout` (default 20 s) without traffic.

## 4. Routing and multi-node (`pkg/routing`)

```go
type Router interface {
    RegisterNode(ctx) error; UnregisterNode(ctx) error
    GetNodeForRoom(ctx, roomName) (*NodeInfo, error)     // existing assignment or nil
    SetNodeForRoom(ctx, roomName, nodeID) error
    ClearRoomState(ctx, roomName) error
    ListNodes(ctx) ([]*NodeInfo, error)
    LocalNode() *NodeInfo
}
```

- **LocalRouter** (no Redis): everything is local.
- **RedisRouter**:
  - `ruvyra:nodes` (HASH nodeID → NodeInfo JSON; stats refreshed every 2 s; nodes with stale `updated_at` > 10 s are ignored).
  - `ruvyra:room_node` (HASH roomName → nodeID), set with `HSETNX` so two nodes racing for a new room agree.
  - `ruvyra:rooms` (HASH roomName → Room JSON) for `ListRooms` across the cluster.
- **Node selection** for new rooms: available nodes (state SERVING, fresh stats), sorted by `sysload` (CPU load / cores) under `node_selector.sysload_limit` (default 0.9), then by number of rooms. Region affinity (optional `region` label) is preferred.
- **Implementation (4.5)**: `routing.New` picks RedisRouter when `redis.address` is set. The interface also has `SetNodeState`, `StoreRoom` and `ListRooms`. `SetNodeForRoom` is HSETNX (first writer wins); `routing.AssignRoom` = get → select → HSETNX → get. `GetNodeForRoom` treats an owner with stale stats as gone and releases the room atomically (Lua: delete `room_node` + `rooms` entries only if still owned by that node); `ClearRoomState` uses the same script with the local node ID. `UnregisterNode` removes the node and releases all its rooms. The selector falls back to the least-loaded available node when all exceed `sysload_limit`. `sysload` = 1-min loadavg / NumCPU (Linux; 0 elsewhere). `NodeInfo.ip` = first non-loopback IPv4.
- **Signal proxy**: a non-owning node opens an internal WebSocket to `ws://<owner.private_ip>:<port>/internal/rtc?...`. It authenticates with `X-Ruvyra-Internal: <HMAC(node secret, timestamp)>`, then pipes frames both ways.
- **API forwarding**: room-scoped API calls received by a non-owner are forwarded over HTTP to the owner's `/internal/api/...` with the same internal auth.
- **Implementation (4.6)** (`pkg/service/proxy.go`, ADR-025): `X-Ruvyra-Internal: <unix ts>.<hex HMAC-SHA256(cluster secret, "ruvyra-internal|ts|METHOD|path")>`, accepted within ±30 s (`auth.SignInternal`/`VerifyInternal`). The query string and `Authorization` are passed through unchanged and the owner verifies the client token again; `X-Forwarded-For` carries the client IP. The proxy dials the owner **before** accepting the client WebSocket, so the owner's HTTP errors (401/403/404/503) reach the client as is; then it pipes frames until either side closes and passes the close code on. Reads from the owner time out after 40 s (2× ping timeout) to detect a dead owner. API bodies are forwarded byte for byte (body-bound tokens still verify). One hop at most: a request that arrived over `/internal` and still finds the room elsewhere gets 503 `unavailable`. `ListRooms` merges the router's room records (cluster) with local rooms (fresher). Resume works through the proxy (same query, same owner).
- **Drain**: on SIGTERM the node sets state DRAINING (no new rooms), waits up to `shutdown_timeout`, then closes rooms.
- **Implementation (4.7)**: `Server.Stop(ctx)` = `Drain()` (readyz 503, `RoomManager.SetDraining`, router state DRAINING) then waits until no rooms are left, `shutdown_timeout` passes, or ctx is cancelled (second SIGTERM/SIGINT; a third exits). During the drain existing rooms keep running and accept new participants (directly or proxied); new rooms are placed on other nodes, or refused with 503 when there is none. Then `Close()`: for each remaining room, clear its cluster state synchronously, then close it with `leave{reason:"server_shutdown", action:"reconnect"}`, so a client's immediate rejoin is placed on another node; proxied client connections are closed without a leave so those clients resume through another node; webhooks are flushed, the node unregisters. Containers need a stop grace period longer than `shutdown_timeout` (compose: `stop_grace_period: 45s`).

## 5. Client protocol (for every SDK: JS, Swift, Kotlin, Go)

### 5.1 Transport

- WebSocket at `/rtc`. Text frames, each one JSON message: `{"type": "<message type>", "payload": { ... }}`.
- Query params: `access_token` (required unless the token is sent as `Authorization: Bearer <jwt>`; browsers can't set WebSocket headers and use the query, clients that can set headers should use the header so the token never appears in URLs or URL-quoting errors), `auto_subscribe` (`1`|`0`, default 1), `protocol` (int, current **1**), `sdk` (`js`|`swift`|`kotlin`|`go`|`react`), `version`, `reconnect` (`1` to resume), `sid` (participant sid when resuming), `adaptive_stream` (`1`|`0`).
- On auth failure the HTTP upgrade is refused with 401 and a JSON body `{"error": "..."}`. A failed join after upgrade sends `leave` and closes.
- Field names are **snake_case**. Unknown fields must be ignored (forward compatibility). Enums are lowercase strings.

### 5.2 Shared objects

```jsonc
// Room
{ "sid": "RM_xxx", "name": "demo", "metadata": "", "creation_time": 1733650000,
  "empty_timeout": 300, "departure_timeout": 20, "max_participants": 0,
  "num_participants": 2, "num_publishers": 1, "active_recording": false }

// Participant
{ "sid": "PA_xxx", "identity": "alice", "name": "Alice", "metadata": "", "attributes": {"k":"v"},
  "state": "joining|joined|active|disconnected", "kind": "standard|agent|egress|ingress",
  "joined_at": 1733650000, "is_publisher": true,
  "permission": { "can_subscribe": true, "can_publish": true, "can_publish_data": true,
                  "can_publish_sources": ["camera","microphone","screen_share","screen_share_audio"],
                  "can_update_metadata": false, "hidden": false, "recorder": false, "agent": false },
  "tracks": [ /* TrackInfo */ ], "version": 12 }
// version grows with every snapshot of that participant. Snapshots can arrive
// out of order (join vs. a buffered update, two updates built concurrently), so
// a client keeps the info with the highest version and drops lower ones,
// including a late snapshot of a participant it has already seen disconnect.
// 0 (or absent) means the server sends no versions: accept it.

// TrackInfo
{ "sid": "TR_xxx", "type": "audio|video|data", "source": "camera|microphone|screen_share|screen_share_audio|unknown",
  "name": "", "mime_type": "video/VP8", "mid": "0", "muted": false, "width": 1280, "height": 720,
  "simulcast": true, "disable_dtx": false, "stereo": false,
  "encryption": "none|gcm|custom",
  "layers": [ { "quality": "low|medium|high", "width": 320, "height": 180, "bitrate": 150000, "rid": "q" } ] }

// SessionDescription
{ "type": "offer|answer", "sdp": "v=0..." }

// ICE candidate (same shape as RTCIceCandidateInit)
{ "candidate": "candidate:...", "sdp_mid": "0", "sdp_mline_index": 0, "username_fragment": "..." }
```

SID prefixes: `RM_` room, `PA_` participant, `TR_` track, `EG_` egress, `AJ_` agent job, `AW_` agent worker, `AD_` agent dispatch. The body is 12 base62 characters from crypto/rand.

### 5.3 Client → server messages

| type | payload | notes |
|------|---------|-------|
| `offer` | SessionDescription | publisher PC offer (initial + renegotiation). SDP ≤ 128 KiB, else `request_response{limit_exceeded}`. |
| `answer` | SessionDescription | answer to server's subscriber offer. SDP ≤ 128 KiB. |
| `trickle` | `{ "candidate": ICECandidate, "target": "publisher\|subscriber", "final": false }` | |
| `add_track` | `{ "cid", "name", "type", "source", "width", "height", "muted", "disable_dtx", "stereo", "encryption", "layers": [...], "sid"? }` | send **before** the offer that carries the track. `cid` = client MediaStreamTrack id. `type` must be `audio` or `video` (else `request_response{invalid}`); `cid` and `name` ≤ 256 bytes and at most 3 `layers` (else `limit_exceeded`). |
| `mute` | `{ "sid": "TR_x", "muted": true }` | |
| `subscription` | `{ "track_sids": [...], "subscribe": true }` | manual subscription. A track announced by `add_track` whose media hasn't arrived yet is remembered and subscribed when it does (no error); unknown SIDs get `subscription_response{error: "not_found"}`. |
| `track_setting` | `{ "track_sids": [...], "disabled": false, "quality": "high", "width": 640, "height": 360, "fps": 30 }` | adaptive stream: rendered size |
| `update_metadata` | `{ "metadata"?, "name"?, "attributes"? }` | needs `can_update_metadata`. `name` ≤ 256 bytes, metadata/attributes ≤ `limits.*` (else `limit_exceeded`). |
| `update_layers` | `{ "track_sid", "layers": [...] }` | publisher changed simulcast layers |
| `subscription_permission` | `{ "all_participants": true, "track_permissions": [{ "participant_identity", "all_tracks", "track_sids": [] }] }` | who may subscribe to my tracks |
| `sync_state` | `{ "answer": SD, "offer": SD, "subscription": {...}, "publish_tracks": [{cid, track}], "data_channels": [...] }` | on resume |
| `leave` | `{ "reason": "client_initiated" }` | |
| `ping` | `{ "timestamp": ms, "rtt": ms }` | |

### 5.4 Server → client messages

| type | payload |
|------|---------|
| `join` | `{ "room": Room, "participant": Participant, "other_participants": [Participant], "server_info": { "version", "protocol": 1, "node_id", "region" }, "ice_servers": [{ "urls": [], "username", "credential" }], "subscriber_primary": true, "ping_interval": 10, "ping_timeout": 20, "client_configuration": {...} }` |
| `answer` | SessionDescription (publisher PC) |
| `offer` | SessionDescription (subscriber PC) |
| `trickle` | `{ "candidate": ICECandidate, "target": "publisher\|subscriber" }` |
| `update` | `{ "participants": [Participant] }`. Partial: only changed participants. `state:"disconnected"` means they left. |
| `track_published` | `{ "cid": "...", "track": TrackInfo }`. Ack of `add_track`. |
| `track_unpublished` | `{ "track_sid": "TR_x" }` |
| `mute` | `{ "sid": "TR_x", "muted": true }`. The server muted (or asks to unmute) the client's track. |
| `speakers_changed` | `{ "speakers": [{ "sid": "PA_x", "level": 0.82, "active": true }] }` |
| `connection_quality` | `{ "updates": [{ "participant_sid", "quality": "excellent\|good\|poor\|lost", "score": 4.2 }] }` |
| `stream_state_update` | `{ "stream_states": [{ "participant_sid", "track_sid", "state": "active\|paused" }] }` |
| `subscribed_quality_update` | `{ "track_sid", "subscribed_qualities": [{ "quality": "low", "enabled": true }] }` (dynacast) |
| `room_update` | `{ "room": Room }` |
| `subscription_response` | `{ "track_sid", "error": "not_found\|not_allowed" }` |
| `subscription_permission_update` | `{ "participant_sid", "track_sid", "allowed": false }` |
| `refresh_token` | `{ "token": "<jwt>" }` (sent ~10 min before expiry) |
| `request_response` | `{ "request_id", "reason": "ok\|not_found\|not_allowed\|limit_exceeded", "message" }` |
| `leave` | `{ "reason": "client_initiated\|duplicate_identity\|server_shutdown\|removed\|room_deleted\|state_mismatch\|join_failure", "action": "disconnect\|resume\|reconnect" }` |
| `pong` | `{ "timestamp": ms, "last_ping_timestamp": ms }` |

### 5.5 Media mapping

- **Publisher**: the client sends `add_track{cid}` and then the offer. On `OnTrack`, the server matches the remote track to the pending request by **track id (`a=msid` track part) == cid**, falling back to `mid` and then kind-order. Simulcast layers come as RIDs `q`, `h`, `f`.
- **Subscriber**: the server sets `msid = "<participant_sid>|<track_sid> <track_sid>"`. Clients split the stream id on `|` to find the publisher and track.

### 5.6 Data packets (DataChannels `_reliable`, `_lossy`)

Binary frame:

```
 0        1        2        3
 +--------+--------+--------+--------+-----------------+----------------+
 | ver=1  | kind   | header_len (u16 BE)| header (JSON)  | payload (raw)  |
 +--------+--------+--------+--------+-----------------+----------------+
kind: 1=user, 2=chat, 3=transcription, 4=rpc_request, 5=rpc_response
header JSON: { "topic"?: str, "destination_identities"?: [str], "id"?: str,
               "participant_sid"?: str, "participant_identity"?: str, "timestamp"?: ms }
```

- The server **overwrites** `participant_sid` / `participant_identity` with the sender's real values (anti-spoofing). It drops packets over `limits.max_data_packet_size` (default 15360 bytes total). It needs `can_publish_data`.
- Delivery: to `destination_identities`, or to everyone except the sender. Reliable in → `_reliable` out; lossy in → `_lossy` out.
- With E2EE the payload is opaque bytes (the client encrypts it); the header stays plaintext so routing works.
- `transcription` payload (UTF-8 JSON), one finished segment of speech; agents send it reliable, to everyone:
  `{ "participant_identity": "alice", "segment_id": "item_x", "text": "…", "final": true }`. `participant_identity` is who spoke (the user or the agent itself), not the sender.

### 5.7 End-to-end encryption contract

- Clients use encoded transforms. Frame layout: `unencrypted_prefix | ciphertext (incl. 16-byte GCM tag) | IV(12) | key_index(1) | trailer_len(1)`. `trailer_len` holds the IV length (12). The IV is random per frame; the unencrypted prefix is the AES-GCM additional data (authenticated, not encrypted). A frame with nothing after the prefix (H.264 parameter sets only) is sent unchanged.
- Unencrypted prefix per codec, so the SFU can still find keyframes: VP8 keyframe 10 bytes / delta 3 bytes; Opus 1 byte; H.264 everything up to and including the NAL header of each slice; VP9/AV1 none (the SFU uses descriptors and header extensions).
- Cipher: AES-GCM-128. Key derivation: PBKDF2(SHA-256, 100k iterations, salt `"RuvyraFrameEncryptionKey"`) from a shared passphrase, or per-participant raw keys (16 bytes) distributed by the app. A receiver uses the sender's per-participant key ring if it has one, else the shared ring; `key_index` (0–255) selects the key, so keys rotate by adding the next index. A sender without a key drops its frames rather than send clear text. Data channel messages are not covered.
- `TrackInfo.encryption = "gcm"` tells subscribers to decrypt. The server never parses ciphertext. It rejects room-composite egress for rooms that have encrypted tracks.

## 6. Server API (`/api`)

- JSON-RPC over HTTP: `POST /api/<Service>/<Method>`, `Content-Type: application/json`, `Authorization: Bearer <jwt>`.
- Errors: HTTP status + `{ "code": "not_found|invalid_argument|permission_denied|unauthenticated|failed_precondition|internal|unavailable", "message": "..." }`.

| Service/Method | Grant | Request → Response |
|---|---|---|
| RoomService/CreateRoom | roomCreate | `{name, empty_timeout?, departure_timeout?, max_participants?, metadata?, agents?: [{agent_name, metadata}]}` → Room |
| RoomService/ListRooms | roomList | `{names?: []}` → `{rooms: [Room]}` |
| RoomService/DeleteRoom | roomCreate | `{room}` → `{}` |
| RoomService/ListParticipants | roomAdmin(room) | `{room}` → `{participants: []}` |
| RoomService/GetParticipant | roomAdmin(room) | `{room, identity}` → Participant |
| RoomService/RemoveParticipant | roomAdmin(room) | `{room, identity}` → `{}` |
| RoomService/MutePublishedTrack | roomAdmin(room) | `{room, identity, track_sid, muted}` → `{track: TrackInfo}` |
| RoomService/UpdateParticipant | roomAdmin(room) | `{room, identity, metadata?, name?, attributes?, permission?}` → Participant |
| RoomService/UpdateSubscriptions | roomAdmin(room) | `{room, identity, track_sids, subscribe}` → `{}` |
| RoomService/SendData | roomAdmin(room) | `{room, data (base64), kind: reliable\|lossy, destination_identities?, topic?}` → `{}` |
| RoomService/UpdateRoomMetadata | roomAdmin(room) | `{room, metadata}` → Room |
| EgressService/StartRoomCompositeEgress | roomRecord | `{room_name, layout: "grid\|speaker", audio_only?, video_only?, file_outputs?, stream_outputs?, segment_outputs?}` → EgressInfo |
| EgressService/StartTrackEgress | roomRecord | `{room_name, track_id, file_output}` → EgressInfo |
| EgressService/StartParticipantEgress | roomRecord | `{room_name, identity, file_outputs?, stream_outputs?}` → EgressInfo |
| EgressService/UpdateStream | roomRecord | `{egress_id, add_output_urls, remove_output_urls}` → EgressInfo |
| EgressService/ListEgress | roomRecord | `{room_name?, active?}` → `{items: [EgressInfo]}` |
| EgressService/StopEgress | roomRecord | `{egress_id}` → EgressInfo |
| AgentDispatchService/CreateDispatch | roomAdmin(room) | `{room, agent_name, metadata}` → AgentDispatch |
| AgentDispatchService/DeleteDispatch | roomAdmin(room) | `{dispatch_id, room}` → AgentDispatch |
| AgentDispatchService/ListDispatch | roomAdmin(room) | `{room}` → `{agent_dispatches: []}` |

```jsonc
// AgentDispatch
{ "id": "AD_x", "agent_name": "voice-assistant", "room": "demo", "metadata": "", "created_at": 0 /* unix ms */ }
// EgressInfo (started_at/ended_at unix ms; file_results[].duration ms, size bytes)
{ "egress_id": "EG_x", "room_name": "demo", "room_id": "RM_x", "status": "starting|active|ending|complete|failed|aborted",
  "started_at": 0, "ended_at": 0, "error": "", "request": {...},
  "file_results": [{ "filename", "location", "size", "duration" }],
  "stream_results": [{ "url" (redacted key), "status": "active|finished|failed", "error" }],
  "segment_results": [{ "playlist_name", "playlist_location", "segment_count" }] }
// file_output:   { "filepath": "recordings/{room_name}-{time}.mp4", "file_type": "mp4|ogg|webm", "s3"?: { "bucket","region","endpoint","access_key","secret","force_path_style" } }
// stream_output: { "protocol": "rtmp", "urls": ["rtmp://a.rtmp.youtube.com/live2/<key>"] }
// segment_output:{ "filename_prefix", "playlist_name", "segment_duration": 4, "s3"? }
```

Filepath templates: `{room_name}`, `{room_id}`, `{time}` (UTC `2006-01-02T150405`), `{publisher_identity}`, `{track_id}`, `{track_type}`.

## 7. Access tokens (`pkg/auth`)

JWT, HS256, signed with the API secret. `iss` = API key.

```jsonc
{
  "iss": "APIxxxx", "sub": "alice", "nbf": 1733650000, "exp": 1733671600, "jti": "alice",
  "name": "Alice", "metadata": "{...}", "attributes": {"role": "host"}, "kind": "standard",
  "grants": {
    "room_create": false, "room_list": false, "room_record": false, "room_admin": false,
    "room_join": true, "room": "demo",
    "can_publish": true, "can_subscribe": true, "can_publish_data": true,
    "can_publish_sources": ["camera", "microphone"],
    "can_update_own_metadata": false, "hidden": false, "recorder": false, "agent": false
  },
  "room_config": { "agents": [{ "agent_name": "voice-assistant", "metadata": "" }] },
  "sha256": "<base64 body hash, webhooks only>"
}
```

- Defaults when absent: `can_publish`, `can_subscribe`, `can_publish_data` = true. `can_publish_sources` empty = all.
- Max TTL 24 h (`auth.max_ttl`). Clock skew tolerance 30 s.
- Worker tokens (agents/egress) carry `grants.agent=true` (agent workers) or `grants.room_record=true` (egress workers).

## 8. Worker protocol (`/worker`, agents and egress)

WebSocket. Same JSON envelope as signaling. Auth: `Authorization: Bearer <jwt>` header or `access_token` query.

| Direction | type | payload |
|-----------|------|---------|
| W→S | `register` | `{ "worker_type": "agent\|egress", "agent_name": "voice-assistant", "version": "0.1.0", "max_jobs": 4, "namespace": "" }` |
| S→W | `registered` | `{ "worker_id": "AW_x", "server_info": {...} }` |
| S→W | `availability` | `{ "job": Job }`. The server asks: can you take it? |
| W→S | `availability_response` | `{ "job_id", "available": true, "participant_identity"?, "participant_name"?, "participant_metadata"? }` |
| S→W | `assignment` | `{ "job": Job, "url": "ws://host:7880", "token": "<join jwt>" }` |
| W→S | `update_job` | `{ "job_id", "status": "running\|success\|failed", "error"?, "egress_info"? }` |
| W→S | `update_worker` | `{ "status": "available\|full", "load": 0.3, "active_jobs": 1 }` |
| S→W | `terminate` | `{ "job_id", "reason" }` |
| S→W | `update_stream` | `{ "job_id", "add_output_urls": [...], "remove_output_urls": [...] }`. Egress only: change the live-stream outputs of a running job (UpdateStream API). |
| both | `ping` / `pong` | `{ "timestamp" }` |

```jsonc
// Job
{ "id": "AJ_x", "type": "room|participant|egress", "room": Room, "participant"?: Participant,
  "agent_name": "voice-assistant", "dispatch_id": "AD_x", "metadata": "",
  "egress"?: { "egress_id": "EG_x", "type": "room_composite|participant|track", "request": {...} } }
```

- **Dispatch algorithm**: candidates = workers with matching `worker_type` and `agent_name`, status `available`, `active_jobs < max_jobs`. Sort by load ascending. Send `availability` to the first. On timeout (5 s) or reject, try the next. After 3 failures, mark the job failed and log it.
- Agent dispatch triggers: (a) `room_config.agents` in the token of the participant whose join creates the room, or `CreateRoom.agents` → when the room starts; (b) `CreateDispatch` API (room must be open); (c) automatic: a room that starts without configured agents gets one dispatch with an empty `agent_name` if a worker registered with an empty `agent_name` is connected at that moment.
- **Agent jobs** (`pkg/agent.Dispatcher`, ADR-029): one job (`type: room`) per dispatch. A dispatch no worker takes waits and is offered again when a matching worker registers or an agent job ends. A job lost to a worker disconnect is dispatched again; a job that ends (`success` or `failed`) is not. Deleting a dispatch or closing the room sends `terminate`. Agent token: identity `availability_response.participant_identity` or `agent-<job id>`, name `participant_name` or the agent name, `kind=agent`, `agent` grant, publish/subscribe/data, may update its own metadata, 1 h. Agents are not room occupants: a room left to agents closes. Dispatches live on the node hosting the room and use the workers connected to that node.
- Egress jobs go to egress workers the same way. The worker reports status through `update_job` with `egress_info`. The server stores EgressInfo (in memory; also in Redis `ruvyra:egress` when present) and emits webhooks.
- `assignment.url` is the server URL as the worker reached it (scheme + `Host`, or `X-Forwarded-Proto`/`X-Forwarded-Host`), so a worker on a Docker network gets `ws://ruvyra:7880`. For egress the token is a recorder token: identity = egress ID, `kind=egress`, hidden, `recorder`, no publish, 1 h.
- A worker that disconnects loses its jobs: the server marks their egresses `failed` ("egress worker disconnected") and re-dispatches agent jobs; the worker cancels them locally, so a job never runs twice.
- Fixtures: `pkg/protocol/testdata/toworker/*.json` (S→W) and `testdata/worker/*.json` (W→S).

## 9. Egress worker (`/egress`, `cmd/egress`)

- Connects to the server's `/worker` as `worker_type=egress` with a `room_record` token, and reconnects with backoff. Capacity is in cost units (room composite = 3, participant = 2, track = 1; capacity = CPU count, or `-capacity`). Accepting an `availability` reserves the cost for 30 s until the `assignment` arrives.
- Recorders join through the Go room client as hidden `kind=egress` participants. They don't count as room occupants, so a room with only recorders left closes (and its egresses end). Subscriptions are re-sent every second until the tracks arrive (needed before the server remembered subscriptions to pending tracks; harmless now). Video keyframes are requested with PLI at 0.3, 1, 2, 3 and 5 s.
- **Track egress** (no transcoding): Opus → Ogg with Pion's `oggwriter`; VP8/VP9 → WebM and H.264 → MP4 by sending RTP to `ffmpeg -c copy` over loopback UDP with a generated SDP.
- **Participant egress**: subscribes to one identity's audio and video (refused with `failed_precondition` if any of its tracks is encrypted), sends RTP to ffmpeg over loopback UDP with a generated SDP (PT 111 Opus, 96 VP8, 98 VP9, 102 H.264), and encodes libx264 + AAC to MP4 / HLS / RTMP.
- **Room composite**: Xvfb (`:N`, N ≥ 100) + a PulseAudio null sink per job + Chromium *headful* in app mode on that display (`--no-sandbox`, `--autoplay-policy=no-user-gesture-required`; headless would not output to Xvfb/PulseAudio). Chromium loads the built-in **web template** (`/egress/template`, React on `@ruvyra/react`, `grid` or `speaker` layout) from a loopback template server. The page gets its config (URL, token, layout) from `/config` once, so the token never appears in a URL or process list, and posts `/status` `started` when it has joined and `ended` when the room ends. Capture: `ffmpeg -f x11grab` + `-f pulse` (sink monitor) → libx264/AAC. Refused for E2EE rooms.
- **Outputs**: one ffmpeg encoder writes `-f tee` to the file (`f=mp4:movflags=+faststart`), HLS (`f=hls`, `segment_duration`, default 4 s), and an MPEG-TS pipe. The pipe feeds one relay process per RTMP URL (`ffmpeg -c copy -f flv`), so each stream URL has its own status and **UpdateStream** adds or removes relays without touching the recording.
- Uploads: local path under `/out` (`-out`), or S3 (minio-go `FPutObject`, any S3-compatible endpoint) after the file is finalized. HLS segments upload as they are produced. Filepath templates: `{room_name}`, `{room_id}`, `{time}`, `{track_id}`, `{track_type}`, `{publisher_identity}`; `..` is rejected.
- Stop: one SIGINT to ffmpeg while RTP is still flowing (an RTP input that has gone quiet waits out a 10 s read timeout; a second SIGINT aborts without writing the trailer), then the recorder leaves, uploads finish, and the worker reports `success` with the file/stream/segment results.
- Stream keys are redacted everywhere they leave the worker (EgressInfo, logs, ffmpeg errors): the last path segment and any userinfo become `{redacted}`.

## 10. Agents framework (`/sdks/go/agents`)

```go
worker := agents.NewWorker(agents.WorkerOptions{
    URL: "ws://localhost:7880", APIKey: k, APISecret: s,
    AgentName: "voice-assistant", MaxJobs: 4,
    Entrypoint: func(ctx context.Context, job *agents.JobContext) error {
        room, err := job.Connect(ctx, agents.AutoSubscribeAudioOnly)
        ...
    },
})
worker.Run(ctx)
```

- `WorkerOptions`: `URL`, `APIKey`/`APISecret` (the worker mints its own `agent`-grant token), `AgentName` (empty = automatic dispatch), `Namespace`, `MaxJobs` (default CPU count), `Entrypoint`, `Request(job) (accept, ParticipantOptions)` (decline jobs, choose identity/name/metadata), `RoomOptions` (base `client.ConnectOptions`), `Logger`. `Run` reconnects with backoff (1 s → 30 s); a dropped connection shuts its jobs down (the server re-dispatches them).
- `JobContext`: `Job`, `Connect(ctx, AutoSubscribe)` / `ConnectWith(ctx, AutoSubscribe, client.ConnectOptions)` → `*client.Room`, `Room()`, `WaitForParticipant(ctx, identity)` (identity "" = first `standard` participant), `Shutdown(reason)`, `AddShutdownCallback(f)`, `Context()`. `AutoSubscribe`: `All`, `AudioOnly`, `VideoOnly`, `None`.
- Job lifetime: until the entrypoint returns an error, or, after it returned nil, until the room disconnects, `Shutdown` is called or the server sends `terminate`. An entrypoint that returns nil without connecting ends the job. On the way out: context cancelled, shutdown callbacks (newest first), room left, `update_job` success/failed.
- `/sdks/go/client`: a Go room client on Pion that speaks the protocol in §5 (publisher/subscriber PCs, data channels, events). Egress and tests use it too.
- **Voice assistant example** (`examples/voice-assistant`): OpenAI Realtime over **WebRTC** (endpoints checked against the OpenAI docs on 2026-12-12). `POST {base}/realtime/client_secrets` with the session config (`type: realtime`, model default `gpt-realtime-2.1`, instructions, `audio.input.turn_detection: server_vad`, `audio.input.transcription.model`, `audio.output.voice`) returns an ephemeral key; the agent's Pion PeerConnection (Opus only, one sendrecv audio m-line + `oai-events` data channel, complete offer, no trickle) is then posted to `POST {base}/realtime/calls` (`Content-Type: application/sdp`, ephemeral key) and the body is the SDP answer. The linked participant's Opus RTP is written straight into the OpenAI-bound track, and the model's RTP straight into the agent's published `assistant` track: **no transcoding**; interruption is the model's server VAD. `conversation.item.input_audio_transcription.completed` (user) and `response.output_audio_transcript.done` (assistant) become `transcription` packets (§5.6). **Linked participant**: the identity in the dispatch metadata `{"participant": "alice"}`, else the first standard participant; the agent subscribes only to that person's microphone and ends the job when they leave. The OpenAI key comes from `OPENAI_API_KEY` and is never logged.

## 11. Webhooks (`pkg/webhook`)

- `POST` to each `webhook.urls` with `Content-Type: application/webhook+json` and `Authorization: <jwt>`, where the JWT `iss`=api key and `sha256`=base64(SHA-256(body)).
- Body: `{ "event": "room_started", "id": "EV_x", "created_at": unix, "room"?: Room, "participant"?: Participant, "track"?: TrackInfo, "egress_info"?: EgressInfo }`.
- Queue: bounded per URL (1000), 3 retries with exponential backoff (1 s, 2 s, 4 s), 5 s timeout. A full queue drops the event with a warning metric.
- Retries happen on network errors, 5xx and 429. Other 4xx responses are final (the receiver rejected the event). `webhook.api_key` is required when `urls` is set.
- When a participant leaves (or the room closes), each of its tracks produces `track_unpublished` before `participant_left`; `room_finished` comes last. Queued events are flushed for up to 5 s on shutdown.
- The event type is `protocol.WebhookEvent` (`pkg/protocol/webhook.go`); the adapter from room callbacks lives in `pkg/service/webhooks.go`.

## 12. Configuration (`pkg/config`)

Order: defaults → YAML file (`--config` or `RUVYRA_CONFIG_FILE`) → `RUVYRA_CONFIG_BODY` (inline YAML) → env overrides (`RUVYRA_KEYS="key: secret"`, `RUVYRA_REDIS_ADDRESS`, `RUVYRA_NODE_IP`, `RUVYRA_PORT`, `RUVYRA_PPROF_PORT`) → flags (`--dev`, `--bind`, `--node-ip`).

```yaml
port: 7880
bind_addresses: [""]
region: ""
log_level: info            # debug|info|warn|error
pprof_port: 0              # net/http/pprof on its own listener (0 = off); keep private
development: false         # --dev: keys {devkey: secret}, debug logs, auto_create on
keys: { APIxxxxxxxx: "<secret at least 32 chars>" }
rtc:
  udp_port: 7882           # single-port UDP mux (0 → use port range)
  udp_send_sockets: 0      # Linux: sockets sharing udp_port for sending (0 = one per CPU, max 8; 1 = one socket)
  tcp_port: 7881
  port_range_start: 50000
  port_range_end: 60000
  node_ip: ""              # public IP announced in candidates
  use_external_ip: false   # reserved: discovery via STUN is not implemented, `true` is rejected (set node_ip)
  stun_servers: ["stun:stun.l.google.com:19302"]
  congestion_control: { enabled: true, allow_pause: true }
  packet_buffer_size: 500
turn:
  enabled: false
  domain: ""
  udp_port: 3478
  tls_port: 5349
  cert_file: ""
  key_file: ""
  relay_range_start: 30000
  relay_range_end: 40000
redis: { address: "", username: "", password: "", db: 0, use_tls: false }
internal_secret: ""         # node-to-node HMAC secret (default: secret of the smallest API key)
room:
  auto_create: true
  empty_timeout: 300
  departure_timeout: 20
  max_participants: 0
  enabled_codecs: [ {mime: audio/opus}, {mime: audio/red}, {mime: video/vp8}, {mime: video/h264}, {mime: video/vp9}, {mime: video/av1} ]
audio: { active_level: 35, min_percentile: 40, update_interval: 500, smooth_intervals: 2 }
limits: { num_tracks_per_participant: 16, max_data_packet_size: 15360, max_metadata_size: 65536, max_attributes_size: 65536 }
webhook: { api_key: "", urls: [] }
node_selector: { kind: sysload, sysload_limit: 0.9, sort_by: sysload }
prometheus: { port: 0 }    # 0 → serve /metrics on main port
shutdown_timeout: 30s
```

## 13. Observability

- Prometheus (`ruvyra_` prefix): `rooms_total` (gauge), `participants_total{kind}`, `tracks_published_total{kind}`, `tracks_subscribed_total{kind}`, `packets_total{direction,kind}`, `bytes_total{direction,kind}`, `nack_total`, `pli_total`, `packet_loss_ratio` (histogram), `bwe_bps` (histogram), `bwe_drops_total` (estimate decreases > 10%), `webhook_events_total{status}`, `egress_active`, `agent_jobs_total{status}`, `signal_messages_total{type,direction}`.
- Implementation (`pkg/telemetry`): a private registry with Go/process collectors. Media hot paths only add to atomics (`AddPackets`, `IncNACK`, `IncPLI`), turned into counters at scrape time. Room/participant/track gauges come from `RoomManager.Stats()`, registered via `SetSnapshotSource`, so telemetry doesn't import `rtc`. `bytes_total` counts RTP payload bytes. `/metrics` is on the main port when `prometheus.port` is 0, otherwise on its own listener. `egress_active` follows running egresses; `agent_jobs_total{status}` counts finished agent jobs (`success`, `failed`, `lost`).
- Logs: slog JSON with fields `room`, `room_sid`, `participant`, `pID`, `track`, `node`.
- `/healthz` = process alive; `/readyz` = node SERVING (not draining) and Redis reachable when configured.

## 14. Deployment

- `deploy/Dockerfile.server`: multi-stage `golang:1.26-alpine` → `gcr.io/distroless/static` (CGO off). Exposes 7880/tcp, 7881/tcp, 7882/udp, 3478/udp.
- `deploy/Dockerfile.egress`: template (node) + `golang` build → `debian:trixie-slim` + ffmpeg + chromium + xvfb + pulseaudio + the built web template (runs as user `egress`, output volume `/out`). Target `test` is the Go toolchain plus the same media tools, for the egress media tests.
- `deploy/docker-compose.yml`: `redis`, `ruvyra` (network_mode host on Linux for UDP; port mapping with `node_ip` otherwise), `egress` (profile `egress`, `shm_size: 1gb`, `deploy/recordings` → `/out`), `voice-agent` (profile `agents`, `deploy/Dockerfile.agent`, needs `OPENAI_API_KEY`), `meet` (profile `demo`: the react-meet app served by `examples/token-server` on :8080, `deploy/Dockerfile.meet`; "Invite assistant" calls AgentDispatchService through `RUVYRA_API_URL`).
- TLS: terminate at Caddy/nginx (`wss://`) for 7880. TURN/TLS on 5349 uses certificate files directly.

## 15. Implementation notes (kept in sync with code)

- **Signal sink**: each participant has a single writer goroutine with a 512-message queue (`pkg/service/wssink.go`). A full queue closes the connection (slow consumer) so media goroutines never block.
- **WebSocket**: `github.com/coder/websocket`. `/rtc` accepts any Origin because auth is a bearer token, not a cookie. Read limit is 1 MiB. A read idle for 20 s (no ping) closes the connection.
- **Interceptors**: `webrtc.RegisterDefaultInterceptors` (NACK generator + responder, RTCP reports, simulcast header extensions, stats, TWCC feedback) plus `ConfigureTWCCHeaderExtensionSender`. GCC is added per subscriber in Task 3.4.
- **Go room client** lives at `sdks/go/client` (package `client`). Integration tests in `/test` use it against an in-process server (`httptest`).
- **Subscription permissions**: a publisher's `subscription_permission` is stored on its participant (absent = everyone allowed). A denied subscription (auto, manual or revoked) is remembered per subscriber and announced with `subscription_permission_update{allowed:false}`; a later grant sends `allowed:true` and subscribes automatically. Revocation closes the DownTrack. The pending entry is dropped on unsubscribe or unpublish.
- **Server API** (`pkg/service/api.go`, `roomservice.go`): `method[Req]` decodes the JSON body (≤ 1 MiB, empty = `{}`) into the typed request from `pkg/protocol/api.go`. The token is checked on every call; a token with a `sha256` claim must match the body. Errors map to §6 codes (`rtc.ErrRoomNotFound` → 404 `not_found`, `ErrInvalidRoomName`/`ErrLimitExceeded` → 400, `ErrDraining` → 503, anything else → 500 `internal` with a generic message). Unknown `/api/*` paths → 404; non-POST → 405. `CreateRoom` is idempotent. `ListParticipants` includes hidden participants (admin view). `SendData` sends server-originated packets with empty sender fields. API calls address rooms on this node; Phase 4.6 forwards to the owning node.
- **Token refresh**: the server sends `refresh_token` at `min(10 min, ttl/2)` before expiry, signed with the participant's current grants. Clients must use the newest token for resume.
- **Join ordering**: messages sent to a participant before its join response (room broadcasts racing `Join`) are held in `Participant.early` and flushed right after `join` (`sendJoin`). Clients can rely on `join` being the first message.
- **UDP mux buffers**: the single-port mux requests 4 MiB read/write socket buffers (`udpMuxBufferSize`); the kernel caps them at `net.core.rmem_max`/`wmem_max`, so production hosts should raise those.
- **Allocator probing** (ADR-024): an exploratory grant (resume a paused track, or one layer up) is held until the estimate covers it or drops after the probe started; the next probe follows `probeInterval` (3 s) later while the estimate is stable; the first probe waits `probeUpgradeAfter` (8 s) after a drop.
- **Go server SDK** (`sdks/go/ruvyra`, package `ruvyra`): `NewRoomServiceClient`, `NewEgressClient`, `NewAgentDispatchClient` (URL may be http(s) or ws(s)); each call mints a 10-minute token with only the grant that method needs (§6 table). Non-200 answers become `*ruvyra.Error{Status, Code, Message}` (`IsNotFound`, `IsUnavailable`). Token helpers (`NewAccessToken`, `JoinToken`, `TokenVerifier`), `WebhookReceiver` (`Receive`, `Decode`, `Handler`: 401 bad signature, 400 bad body). Request/response types are aliases of `pkg/protocol`; Egress and AgentDispatch types (`pkg/protocol/egress.go`) are defined ahead of their servers (Phases 6–7).
- **CLI** (`cmd/cli`, binary `ruvyra`): `token create`, `room list|create|delete`, `participant list|remove|mute`, `egress start|list|stop`, `load-test`. Built on the Go server SDK; connection flags `-url/-api-key/-api-secret` (env `RUVYRA_URL/_API_KEY/_API_SECRET`, dev defaults), `-json` output; flags may follow positional arguments. Exit codes: 0 ok, 1 failed, 2 usage.
- **JS client SDK** (`sdks/js/packages/client`, `@ruvyra/client`): `Room` (connect, `localParticipant`, `remoteParticipants`, events), `SignalClient`, `PCTransport`, participants, tracks and publications. Publisher PC offers (data channels `_reliable`/`_lossy` trigger the first offer); subscriber tracks are matched by msid `PA|TR` and parked until the participant info arrives. Participant infos follow the §5.2 version rule. Camera tracks publish 3 simulcast layers (rids q/h/f at 1/4, 1/2, 1/1) when ≥ 320 px wide; dynacast toggles `encoding.active`. Reconnection: dropped socket or failed PC → resume with `reconnect=1&sid` for 15 s (publisher re-offers, ICE restart if unhealthy); `leave{reconnect}` or an expired session → new session, tracks republished. E2EE plugs in through `RoomOptions.e2ee` hooks (5.4). JS tooling runs in Docker (`scripts/dnode.sh`).
- **JS E2EE** (`src/e2ee`): `KeyProvider` (keys), `E2EEManager` (implements `RoomOptions.e2ee`), transform worker built as `dist/e2ee-worker.js` (package export `@ruvyra/client/e2ee-worker`). Uses `RTCRtpScriptTransform` where available; otherwise Chrome insertable streams (`encodedInsertableStreams: true`, every receiver piped, unencrypted tracks passed through). Decrypt errors are reported at most once per second per sender (`decryptionFailed`).
- **React SDK** (`sdks/js/packages/react`, `@ruvyra/react`): `RuvyraRoom` creates and connects a Room while mounted (`connect`, `audio`, `video` props); hooks read Room state through `useRoomValue(events, compute, deps)` (`useSyncExternalStore` on an event counter). `@ruvyra/client` is a dependency kept external; tests alias it to the client sources, the build resolves the workspace package (`tsconfig.build.json`).
- **Example app** (`examples/react-meet` + `examples/token-server`): the token server mints join-only tokens (1 h, identity/room validated, never logged) and serves the built app, so page and `/token` share an origin. The app connects to `RUVYRA_PUBLIC_URL` if the token server sets it, else `ws(s)://<page host>:7880`. Vite builds the app from the SDK sources (aliases + `dedupe: react`).
- **Swift / Kotlin reference clients** (`sdks/swift` Swift Package `RuvyraSignaling`, `sdks/kotlin` Gradle module `io.ruvyra.signaling`): signaling only: wire types (string-typed enums, unknown fields and message types tolerated), `/rtc` WebSocket client (join timeout, ping, leave on close), data packet codec, `ParticipantStore` with the §5.2 version rule and msid resolution. Media is left to Google WebRTC; each README is the integration guide. Swift's transport is a `WebSocketConnection` protocol (URLSession by default; on Linux URLSession WebSockets need a libcurl with WS support, so live tests run on macOS). Kotlin uses OkHttp + coroutines (`messages: Flow`). `sync_state` is not modelled (the server ignores it).
- **Load tester** (`pkg/loadtest`, `ruvyra load-test`): Go SDK clients; synthetic Opus-sized audio (20 ms) and VP8-shaped video (30 fps, keyframe every 2 s, ignores PLI). Loss from RTP sequence gaps per subscribed track; tracks paused by the server before their first packet count as paused, not missing.
- **Cluster wiring** (`pkg/service/cluster.go`): `/rtc` and `CreateRoom` call `claimRoom` before touching the RoomManager; room-scoped API methods and `DeleteRoom` call `remoteOwner` when the room is not open locally. Both return `remoteRoomError{node}` for a room owned elsewhere, which `serveRTC`/`serveAPI` turn into a proxy or forward (§4). `clusterSync` (a RoomListener) stores room records on start and every 2 s, and clears room state on finish, through one ordered worker goroutine; a clear is skipped if the room was reopened locally. Stop sets the node DRAINING, closes rooms, flushes the worker, then unregisters.
- **Dev mode extras** (ADR-021): `GET /dev/token?room=&identity=` and an embedded protocol test page at `/dev/` (`pkg/service/devui`).
- **Egress server side** (`pkg/egress`, `pkg/service/egress.go`, ADR-028): `Manager` starts an egress by dispatching an `egress` job through the worker registry (`pkg/agent`), then follows the worker's `update_job` reports: `starting → active → ending → complete | failed | aborted`. Records live in memory or the Redis hash `ruvyra:egress` (with the owning node) and are kept 24 h after they end. Stop/UpdateStream for an egress owned by another node are forwarded like room API calls. The room's `active_recording` flag follows its active egresses. Webhooks: `egress_started`, `egress_updated`, `egress_ended`. Requests are validated before dispatch (`invalid_argument`; track/participant not found → `not_found`; E2EE → `failed_precondition`; no worker → `unavailable`). Stored requests and infos have secrets and stream keys redacted.
- **Agents server side** (`pkg/agent/dispatch.go`, `pkg/service/agents.go`, ADR-029): `agentListener` dispatches a room's configured agents (or the automatic one) on `OnRoomStarted` and calls `Dispatcher.RoomFinished` on close. Registry hooks route `update_job`/lost jobs by job type (egress → egress manager, others → dispatcher); `OnWorkerRegistered` (fired after the `registered` reply) retries waiting dispatches. `agent_jobs_total{status}` counts `success`, `failed` and `lost`. AgentDispatchService reuses RoomService's `roomAdmin` check and forwarding.
- **Pending subscriptions** (`Participant.wanted`): `subscription` for a pending track (announced, no media yet) is stored and applied in `onTrackPublished`; unsubscribe or unpublish forgets it (a pending track that never gets media leaves the entry until the subscriber leaves).
