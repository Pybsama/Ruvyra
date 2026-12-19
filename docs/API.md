# Ruvyra API reference

This page is for developers who connect an application to a Ruvyra server. It covers:

- **Access tokens**: how your backend lets users into rooms and calls the API.
- **Server API**: rooms, participants, recording and agents over HTTP.
- **Webhooks**: events the server sends to your backend.

The wire protocol that client SDKs speak (signaling, data packets, encryption) is in [Architecture §5](Architecture.md#5-client-protocol-for-every-sdk-js-swift-kotlin-go). The worker protocol for agents and egress is in [Architecture §8](Architecture.md#8-worker-protocol-worker-agents-and-egress). To run a server, see [Deployment.md](Deployment.md).

## Access tokens

Every request to Ruvyra carries a JWT signed with one of the server's API keys. Your backend creates tokens; browsers and apps never see the API secret.

- Algorithm HS256, signed with the API secret. `iss` is the API key and `sub` is the participant identity.
- Maximum lifetime is 24 hours (`auth.max_ttl`). The server allows 30 s of clock skew.
- Send the token in an `Authorization: Bearer <token>` header. Browsers can't set headers on a WebSocket, so the signaling endpoint `/rtc` also accepts `?access_token=`. The JS and Go SDKs handle this.

### Claims

```jsonc
{
  "iss": "APIxxxx", "sub": "alice", "nbf": 1733650000, "exp": 1733671600,
  "name": "Alice",                    // display name, at most 256 characters
  "metadata": "{\"team\":\"blue\"}",   // free-form string other participants see
  "attributes": {"role": "host"},
  "grants": {
    "room_join": true, "room": "demo",
    "can_publish": true, "can_subscribe": true, "can_publish_data": true,
    "can_publish_sources": ["camera", "microphone"],
    "can_update_own_metadata": false, "hidden": false,
    "room_create": false, "room_list": false, "room_record": false, "room_admin": false
  },
  "room_config": { "agents": [{ "agent_name": "voice-assistant", "metadata": "" }] }
}
```

| Grant | Allows |
|---|---|
| `room_join` + `room` | Joining that room. Needs an identity (`sub`). |
| `can_publish`, `can_subscribe`, `can_publish_data` | Publishing tracks, receiving tracks, sending data. Default `true` when absent. |
| `can_publish_sources` | Limits publishing to these sources (`camera`, `microphone`, `screen_share`, `screen_share_audio`). Empty means all. |
| `can_update_own_metadata` | Changing your own name and metadata from the client. |
| `hidden` | Joining without being visible to other participants. |
| `room_create` | `CreateRoom`, `DeleteRoom`. |
| `room_list` | `ListRooms`. |
| `room_admin` + `room` | Moderation and agent dispatch for that room. |
| `room_record` | The egress (recording and streaming) API. |

`room_config.agents` dispatches these agents when the holder's join creates the room.

### Creating tokens

Go (`github.com/sonambharti/Ruvyra/sdks/go/ruvyra`):

```go
// Join token with the default permissions.
tok, err := ruvyra.JoinToken(apiKey, apiSecret, "standup", "alice", time.Hour)

// Or build one.
tok, err := ruvyra.NewAccessToken(apiKey, apiSecret).
    SetIdentity("alice").SetName("Alice").
    SetGrants(&ruvyra.Grants{RoomJoin: true, Room: "standup", CanUpdateOwnMetadata: true}).
    SetValidFor(time.Hour).
    ToJWT()
```

Command line (for testing; the key and secret also come from `RUVYRA_API_KEY` and `RUVYRA_API_SECRET`):

```bash
scripts/dgo.sh run ./cmd/cli token -api-key APIxxxx -api-secret <secret> \
  -room standup -identity alice -name Alice -ttl 1h
scripts/dgo.sh run ./cmd/cli token -api-key APIxxxx -api-secret <secret> \
  -create -list -record                 # server-side API token (no -identity: no join grant)
```

Any JWT library works as well: sign the claims above with HS256.

## Server API

`POST /api/<Service>/<Method>` with a JSON body and a token with the grant listed below. The response is JSON. The Go SDK wraps every method: `ruvyra.NewRoomServiceClient`, `NewEgressClient` and `NewAgentDispatchClient` take the server URL, API key and secret, and create a short-lived token for each call.

```bash
TOKEN=$(scripts/dgo.sh run ./cmd/cli token -api-key APIxxxx -api-secret <secret> -create -list)
curl -s https://rtc.example.com/api/RoomService/CreateRoom \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name": "standup", "empty_timeout": 300, "max_participants": 20}'
```

Request bodies are limited to 1 MiB. In a cluster, any node accepts any call and forwards it to the node that hosts the room.

### RoomService

| Method | Grant | Request → Response |
|---|---|---|
| `CreateRoom` | `room_create` | `{name, empty_timeout?, departure_timeout?, max_participants?, metadata?, agents?: [{agent_name, metadata}]}` → Room |
| `ListRooms` | `room_list` | `{names?: []}` → `{rooms: [Room]}` |
| `DeleteRoom` | `room_create` | `{room}` → `{}`. Disconnects everyone. |
| `ListParticipants` | `room_admin` | `{room}` → `{participants: [Participant]}` |
| `GetParticipant` | `room_admin` | `{room, identity}` → Participant |
| `RemoveParticipant` | `room_admin` | `{room, identity}` → `{}` |
| `MutePublishedTrack` | `room_admin` | `{room, identity, track_sid, muted}` → `{track: TrackInfo}` |
| `UpdateParticipant` | `room_admin` | `{room, identity, metadata?, name?, attributes?, permission?}` → Participant |
| `UpdateSubscriptions` | `room_admin` | `{room, identity, track_sids, subscribe}` → `{}` |
| `SendData` | `room_admin` | `{room, data (base64), kind: "reliable"\|"lossy", destination_identities?, topic?}` → `{}` |
| `UpdateRoomMetadata` | `room_admin` | `{room, metadata}` → Room |

Timeouts are in seconds; 0 means the server default. `room_admin` must name the same room as the request.

### EgressService

Recording and live streaming. These calls need an egress worker (compose profile `egress`).

| Method | Grant | Request → Response |
|---|---|---|
| `StartRoomCompositeEgress` | `room_record` | `{room_name, layout: "grid"\|"speaker", audio_only?, video_only?, file_outputs?, stream_outputs?, segment_outputs?}` → EgressInfo |
| `StartParticipantEgress` | `room_record` | `{room_name, identity, file_outputs?, stream_outputs?}` → EgressInfo |
| `StartTrackEgress` | `room_record` | `{room_name, track_id, file_output}` → EgressInfo |
| `UpdateStream` | `room_record` | `{egress_id, add_output_urls, remove_output_urls}` → EgressInfo |
| `ListEgress` | `room_record` | `{room_name?, active?}` → `{items: [EgressInfo]}` |
| `StopEgress` | `room_record` | `{egress_id}` → EgressInfo |

```jsonc
// file_output
{ "filepath": "recordings/{room_name}-{time}.mp4", "file_type": "mp4",
  "s3": { "bucket": "rec", "region": "us-east-1", "endpoint": "", "access_key": "...", "secret": "...", "force_path_style": false } }
// stream_output
{ "protocol": "rtmp", "urls": ["rtmp://a.rtmp.youtube.com/live2/<stream key>"] }
// segment_output (HLS)
{ "filename_prefix": "hls/{room_name}", "playlist_name": "index.m3u8", "segment_duration": 4 }
```

- Without `s3`, files are written under the worker's output directory.
- Filepath templates: `{room_name}`, `{room_id}`, `{time}` (UTC `2006-01-02T150405`), `{publisher_identity}`, `{track_id}`, `{track_type}`. Paths containing `..` are rejected.
- Stream keys are shown as `{redacted}` in responses, webhooks and logs.
- `status` goes `starting` → `active` → `ending` → `complete`, or ends as `failed` or `aborted`.
- Rooms with end-to-end encrypted tracks can't be composited or transcoded (`failed_precondition`). Track egress copies encrypted media as is.

### AgentDispatchService

Sends an AI agent into a room. The agent worker must be connected (see `sdks/go/agents` and `examples/voice-assistant`).

| Method | Grant | Request → Response |
|---|---|---|
| `CreateDispatch` | `room_admin` | `{room, agent_name, metadata}` → AgentDispatch. The room must be open. |
| `DeleteDispatch` | `room_admin` | `{dispatch_id, room}` → AgentDispatch. Ends the agent's job. |
| `ListDispatch` | `room_admin` | `{room}` → `{agent_dispatches: [AgentDispatch]}` |

### Objects

```jsonc
// Room
{ "sid": "RM_x", "name": "standup", "empty_timeout": 300, "departure_timeout": 20, "max_participants": 20,
  "creation_time": 1733650000, "metadata": "", "num_participants": 2, "num_publishers": 1, "active_recording": false }
// Participant
{ "sid": "PA_x", "identity": "alice", "name": "Alice", "state": "active", "metadata": "", "attributes": {},
  "joined_at": 1733650000, "kind": "standard", "tracks": [TrackInfo], "permission": {...} }
// TrackInfo
{ "sid": "TR_x", "type": "audio", "source": "microphone", "name": "", "mime_type": "audio/opus", "muted": false, "encryption": "none" }
// AgentDispatch
{ "id": "AD_x", "agent_name": "voice-assistant", "room": "standup", "metadata": "", "created_at": 1733650000000 }
// EgressInfo (times in unix ms, durations in ms, sizes in bytes)
{ "egress_id": "EG_x", "room_name": "standup", "room_id": "RM_x", "status": "complete",
  "started_at": 0, "ended_at": 0, "error": "", "request": {...},
  "file_results": [{ "filename": "...", "location": "...", "size": 0, "duration": 0 }],
  "stream_results": [{ "url": "rtmp://.../{redacted}", "status": "finished", "error": "" }],
  "segment_results": [{ "playlist_name": "...", "playlist_location": "...", "segment_count": 0 }] }
```

The exact field lists are in [Architecture §5.2](Architecture.md#52-shared-objects) and [§6](Architecture.md#6-server-api-api).

### Errors

A failed call returns an HTTP status and `{"code": "...", "message": "..."}`.

| HTTP | `code` | Meaning |
|---|---|---|
| 400 | `invalid_argument` | Missing or invalid field, or a value over a limit. |
| 401 | `unauthenticated` | Missing, expired or wrongly signed token. |
| 403 | `permission_denied` | The token lacks the grant, or names another room. |
| 404 | `not_found` | Room, participant, track, egress or dispatch doesn't exist. |
| 412 | `failed_precondition` | The request can't run in the current state (for example, recording an encrypted room or a track that has no media yet, or updating an egress that ended). |
| 413 | `invalid_argument` | Request body over 1 MiB. |
| 500 | `internal` | Server error; details are in the server log. |
| 503 | `unavailable` | The node is draining, no node can take the room, or no worker is available. Retry later. |

In Go, `ruvyra.IsNotFound(err)` and `ruvyra.IsUnavailable(err)` test for the common cases; `*ruvyra.Error` carries the code and message.

## Webhooks

Set `webhook.urls` and `webhook.api_key` in the server config (see [Deployment.md](Deployment.md)). The server then sends a `POST` to each URL for every event.

- `Content-Type: application/webhook+json`.
- `Authorization: <jwt>` (no `Bearer` prefix): a token signed with that API key whose `sha256` claim is the base64 SHA-256 of the body. Check the signature, the expiry and the hash before trusting the event.
- Body: `{ "event": "...", "id": "EV_x", "created_at": <unix seconds>, "room"?: Room, "participant"?: Participant, "track"?: TrackInfo, "egress_info"?: EgressInfo }`.

| Event | Fields |
|---|---|
| `room_started` | `room` |
| `room_finished` | `room` |
| `participant_joined` | `room`, `participant` |
| `participant_left` | `room`, `participant` |
| `track_published` | `room`, `participant`, `track` |
| `track_unpublished` | `room`, `participant`, `track` |
| `egress_started` | `egress_info` |
| `egress_updated` | `egress_info` |
| `egress_ended` | `egress_info` |

- **Order:** when a participant leaves, `track_unpublished` comes for each of its tracks, then `participant_left`. `room_finished` is last for a room.
- **Delivery:** at least once, up to 3 retries with backoff (1 s, 2 s, 4 s) on network errors, 5xx and 429. Use `id` to drop duplicates. Any other 4xx is final. Each URL has a queue of 1000 events; when it is full, new events are dropped and counted in metrics.
- **Speed:** respond within 5 s. Do slow work after responding.

Receiving in Go:

```go
recv := ruvyra.NewWebhookReceiver(map[string]string{apiKey: apiSecret})
http.Handle("/ruvyra/webhook", recv.Handler(func(ev *ruvyra.WebhookEvent) {
    log.Println(ev.Event, ev.ID) // ev.Room, ev.Participant, ev.Track, ev.EgressInfo as listed above
}))
```

`recv.Receive(r)` returns the event or an error if the request isn't authentic, for handlers that need to control the response.

## Client SDKs

| SDK | Location | Use |
|---|---|---|
| JavaScript | `sdks/js/packages/client` (`@ruvyra/client`) | Browser rooms, tracks, data, E2EE. |
| React | `sdks/js/packages/react` (`@ruvyra/react`) | Hooks and components on top of the JS SDK. |
| Go | `sdks/go/client` | Room client for bots, tests and services. |
| Go server | `sdks/go/ruvyra` | Tokens, Server API, webhooks. |
| Go agents | `sdks/go/agents` | AI agent workers. |
| Swift, Kotlin | `sdks/swift`, `sdks/kotlin` | Reference clients for the signaling protocol. |

The Swift and Kotlin directories have READMEs; the JS and Go packages are documented in their source and in `examples/` (`react-meet`, `token-server`, `voice-assistant`).
