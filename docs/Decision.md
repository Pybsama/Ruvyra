# Decision Log — Ruvyra

Architecture Decision Records (ADRs). Append new ones; don't rewrite history. To reverse a decision, add a new ADR that supersedes the old one and set the old one's status to `Superseded by ADR-N`.

Format: **Context → Decision → Consequences**. Status: Proposed | Accepted | Superseded.

---

## ADR-001 SFU topology (not MCU, not mesh)
**Status:** Accepted
**Context:** Multi-party video needs to scale past 4–5 users. Mesh costs O(n²) client uplink. An MCU decodes and re-encodes everything, which is CPU-heavy and adds latency.
**Decision:** Selective Forwarding Unit. The server forwards RTP without decoding. Mixing and compositing happen only in egress workers.
**Consequences:** Low server CPU, low latency, works with E2EE. Clients decode N streams, which we limit with simulcast, adaptive stream and pagination in the UI.

## ADR-002 Go + Pion WebRTC v4
**Status:** Accepted
**Context:** The brief asks for a Go core. Pion is the mature pure-Go WebRTC stack (ICE, DTLS, SRTP, SCTP, interceptors).
**Decision:** Use `github.com/pion/webrtc/v4` with `pion/interceptor`, `pion/rtp`, `pion/rtcp`, `pion/ice/v4`, `pion/turn/v4`. CGO stays off in the server.
**Consequences:** A static binary and easy cross-compiling. We write our own forwarding (DownTrack/Forwarder) because `TrackLocalStaticRTP` shares state between subscribers.

## ADR-003 Two PeerConnections per participant
**Status:** Accepted
**Context:** One PC with both directions needs perfect-negotiation glare handling on every client SDK, and the server often has to renegotiate when others publish.
**Decision:** A publisher PC (client offers) and a subscriber PC (server offers).
**Consequences:** No glare. Simpler SDKs. One extra ICE/DTLS handshake per participant, which is acceptable.

## ADR-004 JSON over WebSocket for signaling (protocol v1)
**Status:** Accepted
**Context:** Protobuf gives compact, typed messages, but it needs protoc/buf codegen in four languages and makes debugging harder. Signaling traffic is small; media goes over RTP.
**Decision:** JSON text frames `{type, payload}`, snake_case, unknown fields ignored. The Go types in `pkg/protocol` are canonical. TypeScript types are hand-kept in `sdks/js/packages/client/src/protocol.ts`, checked by a JSON fixtures test that both sides read.
**Consequences:** Every platform can implement it with its standard JSON library. Messages are ~2–3× larger than protobuf, which doesn't matter at signaling rates. A `protocol` version number allows a later binary encoding (v2) behind negotiation.

## ADR-005 Binary framing for data packets
**Status:** Accepted
**Context:** User data can be binary (files, game state, encrypted payloads). Base64 in JSON adds 33% and costs CPU.
**Decision:** `ver | kind | header_len | JSON header | raw payload` (Architecture §5.6).
**Consequences:** Raw binary payloads, a header that can be extended, and the server rewrites the sender fields.

## ADR-006 JWT (HS256) access tokens with API key/secret pairs
**Status:** Accepted
**Context:** App backends must mint tokens offline without calling the media server.
**Decision:** HS256 JWT. `iss`=API key, which picks the secret. A `grants` object holds the permissions. The same scheme signs webhooks and authenticates the server API.
**Consequences:** Stateless auth. Revocation only through short TTLs or key rotation. Several keys can be active at once.

## ADR-007 Rooms pinned to one node; Redis for routing only
**Status:** Accepted
**Context:** Cascading one room across nodes is complex. Most rooms have fewer than 100 participants.
**Decision:** A room lives on exactly one node. Redis stores the node registry, room→node (`HSETNX`) and room listings. Signaling that lands on the wrong node is proxied to the owner over an internal WebSocket; room API calls are forwarded over internal HTTP.
**Consequences:** Simple, and no shared media state. A room's maximum size is one node's capacity. A node failure drops its rooms (clients do a full reconnect and the room is re-created elsewhere).

## ADR-008 Internal WS proxy instead of Redis pub/sub for signal relay
**Status:** Accepted
**Context:** Relaying every signal message over Redis pub/sub adds latency, needs message ordering logic and makes Redis a hot path.
**Decision:** A direct node-to-node WebSocket proxy, authenticated with an HMAC built from a cluster secret (derived from the first API secret unless `internal_secret` is set).
**Consequences:** Nodes need private network reachability to each other. Redis load stays tiny.

## ADR-009 Custom DownTrack + Forwarder with keyframe-gated layer switching
**Status:** Accepted
**Context:** Simulcast switching needs per-subscriber SN/TS munging and must switch on keyframes so there are no decode artifacts.
**Decision:** Implement `webrtc.TrackLocal` ourselves. The forwarder keeps snOffset/tsOffset and switches only on a keyframe of the target layer, requesting a PLI when a switch is pending.
**Consequences:** More code to own and test (table-driven forwarder tests are required). Full control over pausing, dynacast and E2EE compatibility.
**Amendment (2026-12-08, implementation):** The DownTrack wraps one `webrtc.TrackLocalStaticRTP` **per subscriber** instead of a fully custom `TrackLocal`. Each instance has a single binding, so no state is shared, and we reuse Pion's codec matching and SSRC/PT rewriting. All SN/TS munging stays in our Forwarder. Incoming header extensions are stripped before forwarding (their IDs were negotiated with the publisher).

## ADR-010 Congestion control with Pion GCC + greedy allocator
**Status:** Accepted
**Context:** Subscribers on poor networks must degrade gracefully.
**Decision:** Pion's `interceptor/pkg/cc` + `gcc` on subscriber PCs for the send-side estimate. A per-subscriber `StreamAllocator` assigns layers greedily by priority (screen share > active speaker > others) and pauses video when the budget runs out.
**Consequences:** Good enough for v1. Probing (padding) for faster ramp-up is a v2 improvement.
**Amendment (2026-12-08, implementation):** Without padding probes, GCC can't estimate much past ~1.5× what we actually send, so a track stuck on a low layer would never be upgraded. The allocator therefore **explores**: when the estimate hasn't dropped for 8 s and some track is below its desired layer, it raises one track by one layer (at most once every 8 s). If that causes congestion, GCC lowers the estimate and the next pass downgrades. GCC uses a no-op pacer (no added latency). The GCC interceptor must be registered **before** the TWCC header-extension interceptor (see Memory gotchas).

## ADR-011 Speaker detection from RFC 6464 audio levels
**Status:** Accepted
**Context:** Decoding audio on the server for VAD costs CPU and is impossible with E2EE.
**Decision:** Use the client-provided `ssrc-audio-level` header extension. Activity = share of loud packets within a window, with smoothing.
**Consequences:** Near-zero CPU, works with E2EE (header extensions stay plaintext). It trusts the clients, so a malicious client could spoof its level, which is acceptable.

## ADR-012 E2EE with client-side encoded transforms; server stays codec-aware via unencrypted prefix
**Status:** Accepted
**Context:** True E2EE means the server never has keys. SFU features still need keyframe detection.
**Decision:** AES-GCM frame encryption in the clients that leaves a small codec-specific prefix unencrypted (Architecture §5.7). `TrackInfo.encryption` signals it. Server-side compositing is refused for encrypted rooms.
**Consequences:** Forwarding and simulcast still work. Recording an encrypted room needs a client-side recorder or a trusted agent that holds keys.

## ADR-013 One worker protocol for agents and egress
**Status:** Accepted
**Context:** Agents and egress workers both need registration, capacity reporting, job dispatch and status updates.
**Decision:** A single `/worker` WebSocket protocol with `worker_type`. The server dispatches jobs with an availability handshake.
**Consequences:** Single-node deployments don't need Redis or a queue. Workers can be scaled on their own. A worker that loses its connection fails its jobs; jobs are not persisted in v1.

## ADR-014 Egress: direct RTP→ffmpeg for track/participant, headless Chromium for room composite
**Status:** Accepted
**Context:** An ffmpeg filter graph can't re-layout dynamically when participants join or leave. Compositing in Go would need a decoder/encoder (cgo).
**Decision:** Track and participant egress pipe RTP into ffmpeg (or Pion writers) with no browser. Room composite renders a React template in Chromium on Xvfb and captures it with ffmpeg x11grab + PulseAudio.
**Consequences:** Composite layouts can be customized with web tech and reuse the React SDK. The egress image is large (~1 GB) and composite costs ~2 vCPU per 720p30 stream. The server image stays small because egress is separate.

## ADR-015 Go agent SDK first; OpenAI Realtime over WebRTC with Opus passthrough
**Status:** Accepted
**Context:** The agent needs room media. Transcoding Opus↔PCM in Go needs cgo libopus. OpenAI Realtime offers a WebRTC transport that speaks Opus.
**Decision:** The first agents SDK is in Go (it reuses `pkg/protocol` and the Go room client). The voice assistant bridges Opus RTP packets between the room and OpenAI without transcoding. The endpoint and model are configurable and must be checked against current OpenAI docs at implementation time.
**Consequences:** Very low latency and CPU, no cgo. A Python/Node agents SDK can follow later on the same worker protocol. A multi-user room needs a "linked participant" policy (v1: the first standard participant, or one named in dispatch metadata).

## ADR-016 JSON-RPC style HTTP server API
**Status:** Accepted
**Context:** It needs to be easy to call from any backend language and curl.
**Decision:** `POST /api/<Service>/<Method>` with JSON bodies and bearer JWT. The error shape is `{code, message}`.
**Consequences:** No codegen needed. The Go SDK wraps it, and other languages can call it with plain HTTP.

## ADR-017 Configuration: YAML + env + flags, dev mode
**Status:** Accepted
**Decision:** `pkg/config` merges defaults → file → `RUVYRA_CONFIG_BODY` → env → flags. `--dev` gives the key `devkey`/`secret`, auto-create and debug logs. **Dev keys are refused unless `--dev` is set.**
**Consequences:** Container-friendly, with safe defaults.

## ADR-018 Native mobile SDKs: protocol spec + reference signaling clients in v1
**Status:** Accepted
**Context:** Full iOS/Android SDKs (WebRTC binaries, capture, UI) are each a multi-month project.
**Decision:** v1 ships a precise protocol spec (Architecture §5), JSON fixtures, and reference Swift/Kotlin signaling clients (WebSocket + message types + token handling) that plug into the Google WebRTC native libraries.
**Consequences:** Mobile apps can integrate today. The SDKs become complete in later milestones.

## ADR-019 Logging with log/slog, metrics with Prometheus client_golang
**Status:** Accepted
**Decision:** Standard library `log/slog` (JSON handler in prod, text in dev). `prometheus/client_golang` for metrics.
**Consequences:** Few dependencies and structured logs.

## ADR-021 Development-only token endpoint and test page
**Status:** Accepted
**Context:** The M1 checkpoint needs a browser test without the JS SDK or an app backend.
**Decision:** With `--dev` only, the server registers `GET /dev/token?room=&identity=` (mints a join token with the first configured key) and serves an embedded single-page protocol test client at `/dev/`. These routes don't exist in non-dev mode.
**Consequences:** Zero-setup local testing. Anyone who can reach a dev server can join rooms, which is acceptable because dev mode already uses public credentials.

## ADR-020 Build toolchain via Docker when Go is not installed locally
**Status:** Accepted
**Context:** The development machine (Windows) may not have Go installed.
**Decision:** Builds and tests can run in `golang:1.26` containers (`make docker-test`). A local Go install is supported as well.
**Consequences:** One reproducible toolchain version, pinned in `go.mod` and the Dockerfiles.

## ADR-022 Resume keeps server state; ICE restart only when unhealthy
- **Status:** Accepted (Task 3.8)
- **Context:** Mobile and browser clients lose the WebSocket far more often than the media path. A full ICE restart on every resume made Pion drop the selected candidate pair, pausing media (seen as a flaky test).
- **Decision:** Keep the participant, its publications and subscriptions for a 15 s resume window after the WS closes. A resume returns `join` with the same SID; no `sync_state` replay. Each side restarts ICE only if its PC's ICE state is not connected/completed. Pending offers are re-sent.
- **Consequences:** Signaling blips are invisible to other participants and media keeps flowing. Network changes still recover via ICE restart. Resume is node-local until Phase 4 routing pins the participant to its node.

## ADR-023 Room placement by HSETNX with lazy stale-owner release
- **Status:** Accepted (Task 4.5)
- **Context:** Two nodes can receive the first join for the same room at the same time, and a node can die without cleaning up its rooms.
- **Decision:** Room ownership is a single `HSETNX ruvyra:room_node`; every node re-reads the winner after writing. Ownership is not leased: a node whose stats are older than 10 s is treated as dead by whoever next looks the room up, which releases it with a compare-and-delete Lua script so a new owner's state is never removed. When every node is above `sysload_limit` the least-loaded one still gets the room instead of rejecting it. Room records are refreshed every 2 s from local state rather than on every event.
- **Consequences:** No background reaper and no lease renewals per room. Rooms of a crashed node become reachable again ~10 s after its last heartbeat. Room records in `ListRooms` can be up to 2 s stale; records whose owner is gone are hidden. A busy cluster degrades by running hot rather than refusing calls.

## ADR-032 Go module path follows the GitHub repository
**Status:** Accepted (2026-12-19). Replaces the module path in ADR-031.
**Context:** The repository was published at `github.com/sonambharti/Ruvyra`. `go get` resolves a module from its path, so `github.com/ruvyra/ruvyra` could not be fetched.
**Decision:** The Go module is `github.com/sonambharti/Ruvyra`. Every other name from ADR-031 stays (npm, Swift, Kotlin, env vars, images, metrics).
**Consequences:** Go import paths are case-sensitive, so the capital `R` is required. Moving the repository to an organization later means changing the path again.

## ADR-031 Project renamed from Arcwave to Ruvyra
**Status:** Accepted (2026-12-19)
**Context:** The project got a new name. Nothing had been released, so there were no outside users to keep compatible.
**Decision:** Rename everything at once, with no aliases for the old name: Go module `github.com/ruvyra/ruvyra`, Go SDK package `sdks/go/ruvyra`, npm packages `@ruvyra/client` and `@ruvyra/react`, Swift `RuvyraSignaling`, Kotlin `io.ruvyra.signaling`, `RUVYRA_*` env vars, `deploy/ruvyra.yaml`, Docker images and compose project, Prometheus metrics `ruvyra_*`, Redis keys `ruvyra:*`, the `X-Ruvyra-Internal` header (and its HMAC prefix) and the default E2EE salt `RuvyraFrameEncryptionKey`.
**Consequences:** Old and new builds don't mix: cluster nodes reject each other's internal calls, and passphrase-based E2EE derives different keys. Existing `.env` files, dashboards and imports must switch to the new names.

## ADR-030 Media sending: several sockets on the UDP port; load-test verdict includes media latency
**Status:** Accepted (2026-12-12)
**Context:** Task 8.1 profiled a 50-person audio room (2,450 forwarded tracks, ~122k packets/s out). In single-port mode (`rtc.udp_port`, the compose default) all media went through one UDP socket, and Go serializes writes on a socket (`poll.FD.writeLock`). The forwarding loops spent ~94% of their time blocked (block profile: Pion's `gcc.NoOpPacer` holds its lock across the write, so a subscriber's streams queue behind it while it waits for the socket). Publishers' packets then waited up to ~50 s in Pion's ~1 MB per-track receive buffers. Loss stayed near 0 (sequence numbers had no gaps), so the load test reported PASS. With one socket per peer connection (port-range mode) the same room ran at full rate.
**Decision:**
- On Linux, single-port mode binds `rtc.udp_send_sockets` sockets (0 = one per CPU, up to 8) to the port with `SO_REUSEPORT`. A classic BPF program on the reuseport group (`ret #0`) steers every incoming packet to the first socket, the only one read. Writes pick a socket by hashing the destination, so one destination's packets keep their order. Pion uses the sockets through `UDPMuxFromPortWithNet` (a `transport.Net` whose `ListenUDP` returns the socket set). If setup fails the server logs it and uses one socket; other OSes always use one.
- The stats interceptor is no longer registered: the server never reads PeerConnection stats.
- `ruvyra load-test` stamps a send time into synthetic payloads and reports media latency (send → receive through the server). A run with p95 ≥ 1 s fails: media is queuing, which loss alone cannot show.
- GCC probing stays as in ADR-024 (8 s after a drop, then one step per 3 s): 4 s / 1.5 s made no measurable difference over 3 runs each, because the delay-based estimate drops (~3–4 per subscriber per 40 s on loopback, see `ruvyra_bwe_drops_total`) are what hold video back.
**Consequences:** In-process, the 50-person audio room on one port went from 1.85M to 3.66M packets delivered in 30 s (equal to port-range mode). The remaining per-packet cost is Pion's send path (~18 µs CPU per forwarded packet in-process, ~7 µs of it `sendto`); batching (`sendmmsg`/GSO) would need Pion changes. Before forming the group the server binds the port once without `SO_REUSEPORT`, so a second server on the same port still fails with "address in use" instead of silently joining the group (a process of the same user that binds later with `SO_REUSEPORT` could still join; the server is the only process expected on the port). Docker Desktop's LAN path costs ~36 µs per `sendto` and caps around 15–25k packets/s on the test laptop, so capacity numbers need Linux hosts.

## ADR-029 Agent dispatch: dispatches wait for workers, lost jobs move, agents don't keep rooms open
**Status:** Accepted (2026-12-12)
**Context:** Phase 7 dispatches agents from three triggers (room config, API, automatic). Workers come and go independently of rooms; an agent can crash or lose its connection mid-call; rooms should not live on because an AI is still sitting in them.
**Decision:**
- A dispatch is a standing request on the room's node. If no worker takes it, it waits and is offered again when a matching worker registers or an agent job ends (no polling). `CreateDispatch` returns at once.
- A job lost to a worker disconnect is dispatched again; a job that ended (success or failed) is not, so a crashing agent can't loop. Workers stop their jobs when their connection drops, so a re-dispatched job never runs twice.
- Agents, like recorders, are not room occupants: a room left to agents closes after `departure_timeout`, which terminates their jobs.
- Automatic dispatch only for rooms that start without configured agents, and only if an unnamed worker is connected then.
- Dispatch state is per node (no Redis): dispatches live where the room lives and use the workers connected to that node. In a cluster, agent workers connect to every node (or behind a per-node address).
- The server remembers a subscription to a pending track (announced, no media yet) and applies it when media arrives, instead of answering `not_found`: agents and recorders learn track SIDs from the API or from the publisher before media flows.
- The demo invites the assistant through the token server calling `CreateDispatch` for an open room, not through `room_config`, which only applies to the participant whose join creates the room.
**Consequences:** No dispatch is lost while workers restart. A node restart drops its dispatches along with its rooms. Clusters need agent workers on each node. A subscription to a pending track that never gets media stays stored (one map entry) until the subscriber unsubscribes or leaves.

## ADR-028 Egress: server-tracked records, recorders as hidden participants, one relay per stream
**Status:** Accepted (2026-12-12)
**Context:** Phase 6 needs recordings and live streams that survive node boundaries, do not keep rooms alive, never leak stream keys, and let UpdateStream change outputs without restarting a recording. Room composite needs a real browser.
**Decision:**
- The server owns egress state: `pkg/egress.Manager` dispatches jobs through the shared worker registry and stores EgressInfo in memory or the Redis hash `ruvyra:egress` with the owning node. Stop/UpdateStream on another node's egress are forwarded like room API calls. A worker disconnect fails its egresses; the worker cancels them too, so a job never runs unowned.
- Recorders join as hidden `kind=egress` participants and are not room occupants: a room with only recorders left closes, and its egresses end with it.
- Participant egress is refused (`failed_precondition`) when the participant publishes encrypted tracks, like composite for E2EE rooms: the worker would only record ciphertext.
- One ffmpeg encoder writes the file and HLS directly and an MPEG-TS pipe; each RTMP URL is a separate `-c copy` relay fed from that pipe. A failing or removed stream doesn't touch the recording, and each URL has its own status.
- Chromium runs headful on Xvfb with `--no-sandbox`: the worker container runs as an unprivileged user without the user namespaces the sandbox needs, and the page it loads is our own template served on loopback. The recorder token reaches the page through a one-shot `/config` request, never a URL or command line.
- ffmpeg is stopped with one SIGINT while RTP is still flowing; the recorder leaves the room only after ffmpeg has exited.
**Consequences:** Egress state is lost on a single-node restart without Redis. Each RTMP URL costs a small extra process (no re-encode). The browser has no sandbox, so the template must not load third-party content. Recordings are not possible for E2EE content (by design).

## ADR-027 E2EE frames: random IV, prefix as additional data, no clear-text fallback
**Status:** Accepted (2026-12-09)
**Context:** Task 5.4 fills in the §5.7 contract. The IV must never repeat under one key; the clear-text prefix (needed by the SFU) could be altered by a malicious server; a sender that has no key yet could leak media.
**Decision:** A fresh random 96-bit IV per frame (no counter state to keep in sync across simulcast layers or restarts; 2^32 frames per key keeps the collision risk negligible, about 4.5 years of 30 fps video). The prefix is passed as AES-GCM additional data, so changing it makes decryption fail. A sender without a key drops frames. The browser path is `RTCRtpScriptTransform`, with Chrome insertable streams as the fallback.
**Consequences:** 30 bytes of overhead per frame (16-byte tag + 14-byte trailer). Rotate keys well before 2^32 frames. A wrong key shows up as decode failures (and PLIs) on the receiver, never as garbage video.

## ADR-026 Versioned participant snapshots
**Status:** Accepted (2026-12-09, found by the load test)
**Context:** The server builds a ParticipantInfo snapshot (`ToProto`) and broadcasts it from whichever goroutine changed the participant. Two changes at the same moment (audio and video published together), or a join snapshot racing an update already queued for the joiner, can be delivered in the opposite order. The client then replaced newer info with older info, lost a just-published track, and parked its media forever (about 1 in 30 load-test runs).
**Decision:** ParticipantInfo carries `version`, a per-participant counter bumped inside `ToProto` under the participant's state lock, so a higher version never carries older state. Clients keep the highest version and drop lower ones, and remember the version of a disconnect so a late snapshot can't resurrect the participant. Version 0 means "no versioning" and is always accepted.
**Consequences:** No serialization of broadcasts needed. Additive wire field (Architecture §5.2); older clients ignore it. Every client SDK must apply the rule.

## ADR-025 Forward by handler error, one hop, owner re-verifies
**Status:** Accepted (2026-12-09)
**Context:** Task 4.6 needs room-scoped requests that reach the wrong node to run on the owner. Deciding "remote or local" before the handler runs would need a per-method room extractor and would claim rooms in Redis before permissions are checked.
**Decision:** Handlers check permissions first, then return `remoteRoomError{node}` when the room is owned elsewhere; `serveAPI`/`serveRTC` forward the untouched request (body, query, client `Authorization`) to the owner's `/internal/*` with an HMAC signature bound to timestamp, method and path. The owner verifies the client token again. A request that arrived over `/internal` is never forwarded again (503 instead), so a stale owner record cannot loop.
**Consequences:** No duplicated authorization logic; a forged or replayed internal header grants nothing beyond what the client token allows. Each forwarded call costs one extra hop and a second token check. Replays within the 30 s window on the same path are possible but harmless for the same reason.

## ADR-024 Bandwidth probes are held until the network pushes back
- **Status:** Accepted (found by `ruvyra load-test`)
- **Context:** The allocator pauses video that doesn't fit the GCC estimate. Its exploration step resumed a track for one 1 s allocation tick, then pass 1 paused it again. GCC raises its estimate only when we actually send more, so the estimate never grew and paused video never recovered (12 tracks stuck paused on an unconstrained Docker network).
- **Decision:** A probe (resume a paused track, or one layer up) is remembered and granted on every pass until the estimate drops after the probe started (revert) or the budget covers it (retire). While the estimate is stable, the next probe follows 3 s later; after a drop, probing waits 8 s.
- **Consequences:** Paused video recovers step by step on healthy networks. On a congested network a probe costs at most one estimate drop before it is reverted. Budget can be briefly overcommitted by the probed tracks.
