# Tasks — Ruvyra

Legend: `[ ]` todo · `[~]` in progress / partial · `[x]` done (builds + tests pass) · `(→ ref)` = spec reference

Work top to bottom. Each phase ends in a runnable checkpoint.

---

## Phase 0 — Foundations
- [x] 0.1 Repo scaffold: `go.mod` (`github.com/sonambharti/Ruvyra`, go 1.26), `.gitignore`, `.editorconfig`, `Makefile` (build, test, lint, docker-test), `README.md`, `LICENSE` (Apache-2.0)
- [x] 0.2 Toolchain: local Go or `make docker-test` with the golang:1.26 image (→ ADR-020)
- [x] 0.3 `pkg/utils`: `NewGUID(prefix)`, base62. Tests.
- [x] 0.4 `pkg/logger`: slog setup (json/text, level), `Redact`, context helpers. Tests.
- [x] 0.5 `pkg/config`: struct, defaults, YAML load, env overrides, `--dev` mode, validation (secret length, port ranges). Tests. (→ Arch §12)

**Checkpoint:** `go test ./...` passes.

## Phase 1 — Auth and protocol
- [x] 1.1 `pkg/auth`: `AccessToken` builder, `ClaimGrants`, `Verifier`, `KeyProvider` (multiple keys), grant helpers, TTL caps. Tests: valid, expired, wrong key, wrong room, defaults. (→ Arch §7)
- [x] 1.2 `pkg/auth`: webhook signing/verification (sha256 claim). Tests.
- [x] 1.3 `pkg/protocol`: envelope, every signal message type (§5.3/5.4), shared objects (§5.2), enums. JSON fixtures in `testdata/` + round-trip tests.
- [x] 1.4 `pkg/protocol`: data packet binary codec (§5.6). Tests, including limits and malformed input.
- [x] 1.5 `pkg/protocol`: worker protocol messages (§8). Fixtures.

## Phase 2 — Core SFU (M1)
- [x] 2.1 `pkg/rtc/transport`: Pion API factory (MediaEngine codecs + extensions, interceptors, SettingEngine with UDP/TCP mux, NAT1To1), `PCTransport` with a serialized negotiation queue, ICE trickle buffering before remote description.
- [x] 2.2 `pkg/sfu`: `Receiver` (single layer first): read loop, fan-out snapshot, PLI with rate limit, bitrate stats.
- [x] 2.3 `pkg/sfu`: `DownTrack` (custom TrackLocal), SSRC/PT rewrite, RTCP handling (PLI/FIR → receiver), mute/pause.
- [x] 2.4 `pkg/sfu`: `Forwarder` SN/TS munging + codec keyframe detection (VP8, H264, VP9, AV1). Table tests.
- [x] 2.5 `pkg/rtc`: `Participant`: signal sink, publisher/subscriber PCs, add_track → pending → OnTrack matching (cid / mid), published/subscribed maps, permission checks.
- [x] 2.6 `pkg/rtc`: `Room`: join/leave, duplicate identity, auto-subscribe, broadcast `update`, `track_published`/`track_unpublished`, data channel relay with sender rewrite, timeouts (empty/departure).
- [x] 2.7 `pkg/rtc`: `RoomManager`: get/create, close, list, ticker.
- [x] 2.8 `pkg/service`: HTTP server, `/rtc` WS handler (auth, upgrade, read/write pumps, ping timeout), `/healthz`, `/readyz`, graceful shutdown.
- [x] 2.9 `cmd/server`: flags, config load, wiring, signal handling, `--dev`.
- [x] 2.10 `/sdks/go/client`: Go room client (connect, publish track, subscribe, data, events) — needed for tests and agents.
- [x] 2.11 Integration test: 2 Pion clients, A publishes VP8 + Opus, B receives RTP; data packet delivered; leave updates.
- [x] 2.12 Mute/unmute, `update_metadata`, `ping`/`pong`, `leave`.
- [x] 2.13 `deploy/Dockerfile.server`, `deploy/docker-compose.yml` (server + redis), `deploy/ruvyra.yaml` sample.

**Checkpoint (M1):** [~] server verified in Docker (health, dev token, test page); browser A/V check in two tabs at `http://localhost:7880/dev/` is still to do by hand. Goal: two browser tabs can video call through the server in Docker (`docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml up --build`).

## Phase 3 — Media quality (M2)
- [x] 3.1 Simulcast: Receiver with 3 RID layers, layer bitrate tracking, Forwarder keyframe-gated switching. Tests.
- [x] 3.2 Adaptive stream: `track_setting` → max quality per DownTrack based on rendered dimensions.
- [x] 3.3 Dynacast: aggregate subscriber demand → `subscribed_quality_update` to the publisher.
- [x] 3.4 Congestion control: GCC interceptor on the subscriber, `StreamAllocator` (priority, pause/resume, `stream_state_update`). Tests with a fake BWE.
- [x] 3.5 Speaker detection: `audio.LevelObserver`, room ticker, `speakers_changed`. Tests.
- [x] 3.6 Connection quality scoring → `connection_quality` (every 5 s, on change). Loss-based (upstream SN gaps, downstream RTCP RR); jitter/RTT inputs deferred to 8.x.
- [x] 3.7 Embedded TURN (`pkg/turn`, pion/turn): UDP + TLS, HMAC time-limited credentials in `join.ice_servers`, deny private peers.
- [x] 3.8 Reconnection: resume (`reconnect=1&sid`) within 15 s keeps the SID and server state (no `sync_state` needed); ICE restart only when the transport is unhealthy; `leave.action`. Go SDK auto-resumes.
- [x] 3.9 Manual subscription, `subscription_permission` (+ `subscription_permission_update`, auto-subscribe on grant), `refresh_token` (Go SDK stores it for resume).

## Phase 4 — Control plane (M3)
- [x] 4.1 `pkg/service` API framework: `/api/<Service>/<Method>`, auth middleware, error codes. Request/response types in `pkg/protocol/api.go`.
- [x] 4.2 RoomService: all methods (→ Arch §6), including moderation (remove, mute, update permissions/metadata, subscriptions, send data, room metadata). `CreateRoom.agents` is stored on the room for Phase 7.
- [x] 4.3 `pkg/webhook`: notifier, per-URL queue, retries, signing; room/participant/track events wired (egress events come with Phase 6).
- [x] 4.4 `pkg/telemetry`: Prometheus metrics (→ Arch §13), `/metrics`.
- [x] 4.5 `pkg/routing`: Router interface, LocalRouter, RedisRouter (node registry, room→node HSETNX, rooms hash), node selector (sysload). Server registers the node, claims rooms on join/CreateRoom (a room owned elsewhere → 503 until 4.6), mirrors room records, releases rooms on close. Tests: `pkg/routing` (miniredis), `test/cluster_test.go`.
- [x] 4.6 Multi-node: internal WS signal proxy (`/internal/rtc`), internal API forwarding (`/internal/api/...`), internal HMAC auth (`X-Ruvyra-Internal`), cluster-wide `ListRooms`. Tests: `test/cluster_test.go` (2 nodes + miniredis: proxied join, media, resume, forwarded moderation, forged internal requests), `pkg/auth` (signature); `deploy/docker-compose.cluster.yml` + `TestLiveCluster` (2 containers + Redis).
- [x] 4.7 Drain mode on SIGTERM: `/readyz` 503, node DRAINING (no new rooms placed here), existing rooms keep running and accept joins; ends when the last room closes, at `shutdown_timeout`, or on a second signal; remaining rooms are released in Redis *before* clients get `leave{server_shutdown, reconnect}`; proxied connections are dropped so clients resume via another node. Tests: `test/drain_test.go`; verified with SIGTERM on the compose cluster (`stop_grace_period: 45s`).

## Phase 5 — SDKs and CLI (M4)
- [x] 5.1 `/sdks/go`: server SDK — `RoomServiceClient`, `EgressClient`, `AgentDispatchClient`, token helpers, webhook receiver. Package `sdks/go/ruvyra`; Egress/AgentDispatch wire types in `pkg/protocol/egress.go`. Tests: `sdks/go/ruvyra` (fake server: paths, per-method grants, errors, webhooks), `test/sdk_test.go` (every RoomService method + SDK tokens + webhooks against a real server).
- [x] 5.2 `cmd/cli`: `token create`, `room list|create|delete`, `participant list|remove|mute`, `egress start|stop|list`, `load-test` (`pkg/loadtest`: join latency, track delivery, congestion pauses, loss). Tests: `cmd/cli/main_test.go` (in-process server), `test/loadtest_test.go`.
- [x] 5.3 `/sdks/js` workspace (pnpm, tsup, vitest). `@ruvyra/client`: SignalClient, PCTransport, Room, LocalParticipant, RemoteParticipant, Track publications, events, data (codec), simulcast publish, adaptive stream, reconnection. Tests: `test/room.test.ts` (fake WebSocket/PC: join, negotiation, parking, versions, publish + dynacast, data, resume, full reconnect, leave), `test/signal.test.ts` (real `ws` server), `e2e/call.spec.ts` (two Chromium pages against a running server: media both ways, data, mute, resume, leave).
- [x] 5.4 `@ruvyra/client` E2EE: key provider, encoded-transform worker, frame codec (→ Arch §5.7, ADR-027). Tests: `test/e2ee.test.ts` (layout, round trip, wrong key / tampering / missing key, PBKDF2, per-codec prefixes); `e2e/call.spec.ts` (two keyed browsers decode each other; a browser with the wrong key decodes 0 frames).
- [x] 5.5 `@ruvyra/react`: `RuvyraRoom` context, hooks (`useRoom`, `useParticipants`, `useLocalParticipant`, `useTracks`, `useActiveSpeakers`, `useConnectionState`, `useDataChannel`, `useChat`), components (`VideoTrack`, `AudioTrack`, `GridLayout`, `ControlBar`; also `ParticipantTile`, `RoomAudioRenderer`). Tests: `packages/react/test/react.test.tsx` (happy-dom; a real Room driven by the client fakes and Go fixtures).
- [x] 5.6 `examples/react-meet`: Vite React demo (join form, grid, speaker highlight, chat, screen share, E2EE toggle) + a token endpoint (tiny Go server in `examples/token-server`, which also serves the built app). Docker: `deploy/Dockerfile.meet`, compose profile `demo` (port 8080; was `docker-compose.meet.yml` until 7.6). Tests: `examples/token-server/main_test.go`; `examples/react-meet/e2e/meet.spec.ts` (two people through the real UI: video, chat, mute, leave; encrypted meeting).
- [x] 5.7 `/sdks/swift` and `/sdks/kotlin`: reference signaling clients (WS, message types, join flow) + README integration guides with Google WebRTC. Tests: Swift `Tests/RuvyraSignalingTests` (fixtures, codec, version rule, SignalClient on a fake socket; live tests macOS only); Kotlin `src/test` (fixtures, codec, version rule, SignalClient on MockWebServer, live join + refused token against the dev stack).
- [x] 5.8 Protocol fixtures shared: JS tests read `pkg/protocol/testdata/*.json` (`test/protocol.test.ts`; `test/room.test.ts` drives Room with the server fixtures).

## Phase 6 — Egress (M5)
- [x] 6.1 Server: `pkg/egress` store + EgressService API + dispatch to egress workers + webhooks; refuse composite for E2EE rooms (and participant egress for encrypted tracks). Records in memory or Redis `ruvyra:egress`, cross-node Stop/UpdateStream forwarding, `active_recording`, recorders don't keep rooms open (ADR-028). Tests: `pkg/egress`, `test/egress_test.go` (real worker + fake pipeline: validation codes, lifecycle, webhooks, redaction, UpdateStream, room close, E2EE refusals, worker loss).
- [x] 6.2 `pkg/agent` worker registry + `/worker` endpoint (shared with agents; needed for egress dispatch). Protocol `update_stream` added (Arch §8, fixtures). Tests: `pkg/agent`.
- [x] 6.3 `cmd/egress` worker: register, job handling, capacity (cost units, 30 s reservations), reconnect with backoff.
- [x] 6.4 Track egress (Pion `oggwriter` for Opus; ffmpeg `-c copy` for VP8/VP9 → WebM, H.264 → MP4). Tests: `egress/pipeline/media_test.go` (in `ruvyra/egress-test:dev`).
- [x] 6.5 Participant egress (RTP → ffmpeg via SDP → MP4 / RTMP). Tests: media test with an ffmpeg RTMP listener.
- [x] 6.6 Room composite: web template (React, grid/speaker), Chromium + Xvfb + PulseAudio, ffmpeg capture → MP4/HLS/RTMP (one relay per URL); UpdateStream. Tests: media test (MP4 + HLS, picture and audio checks).
- [x] 6.7 Uploaders: local, S3 (minio-go). Filepath templates. Redaction of stream keys. Tests: `egress/upload` (gofakes3), `pkg/egress`.
- [x] 6.8 `deploy/Dockerfile.egress` (runtime + `test` target), compose service (profile `egress`). Checked live: CLI composite recording against the dev stack → 1280×720 H.264 + AAC MP4 in `deploy/recordings`.

## Phase 7 — Agents and E2EE completion (M6)
- [x] 7.1 `pkg/agent` dispatch (`Dispatcher`): availability handshake, load balancing, timeouts/retries (registry), job tokens, room-start + token `room_config` + API + automatic dispatch triggers, waiting dispatches retried on worker registration/job end, lost jobs re-dispatched, job terminate on room close; agents don't keep rooms open; server remembers subscriptions to pending tracks (ADR-029). Tests: `pkg/agent/dispatch_test.go`, `test/agents_test.go`, `test/integration_test.go` TestSubscribeBeforeMedia.
- [x] 7.2 AgentDispatchService API (`pkg/service/agents.go`; roomAdmin, forwarding) + CLI `dispatch create|list|delete`, `token create -agent`. Tests: `test/agents_test.go`, `cmd/cli/main_test.go`.
- [x] 7.3 `/sdks/go/agents`: Worker, JobContext (`Connect`/`ConnectWith`, auto-subscribe modes, `WaitForParticipant`, `Shutdown`, shutdown callbacks), reconnecting worker WS, entrypoint lifecycle. Tests: `test/agents_test.go` (room_config, API dispatch + delete, permissions, room close, automatic dispatch, worker loss → re-dispatch).
- [x] 7.4 `examples/voice-assistant`: OpenAI Realtime WebRTC bridge (client secret → `/realtime/calls`, Opus passthrough both ways), session config (instructions, voice, server VAD, input transcription), transcripts → `transcription` data packets (payload in Arch §5.6), linked participant policy. Tests: `examples/voice-assistant/main_test.go` (fake OpenAI peer: echo proves passthrough, transcripts, session config, job ends when the person leaves; key never in errors). Not run against the real OpenAI service (no key here).
- [x] 7.5 E2EE end to end: demo toggle (5.6), encrypted tracks marked `gcm` (5.4), forwarding + simulcast verified with encrypted frames (`test/e2ee_test.go`: byte-identical payloads, gcm announced, layer switches only on keyframes found through the clear prefix); assistant not offered in encrypted calls.
- [x] 7.6 Compose profiles `agents` (`deploy/Dockerfile.agent`, voice-agent) and `demo` (meet app with "Invite assistant" via token-server `POST /dispatch`, transcripts in the chat panel; replaces `docker-compose.meet.yml`); README section 6 full walkthrough + "AI agents". Checked live: agent registered in compose, `TestLiveAgentDispatch` passed, meet browser e2e 3/3 (incl. invite).

## Phase 8 — Hardening
- [x] 8.1 Load test: 50-participant room, measure CPU and latency; profile with pprof; fix hot spots. Notes from the first runs (README "Load testing"): one laptop is client-bound (a simulated video client costs more CPU than the server); measure from separate machines. Check GCC delay-based drops under CPU jitter (videos paused on an unconstrained Docker network), the ~2 core server plateau, and `-ramp` for 100+ joins.
- [x] 8.2 `go test -race`, fuzz the data packet codec and signal JSON decoding.
- [x] 8.3 Security review against Security.md §8; `govulncheck`.
- [x] 8.4 CI (GitHub Actions): lint, test, build images, JS tests.
- [x] 8.5 Docs: README quick start, deployment guide (TLS, TURN, multi-node), API reference.
  - Done (2026-12-12): UDP mux send sockets with SO_REUSEPORT and CBPF steering (ADR-030; one socket had queued publisher media for up to ~50 s), load-test media latency with a P95 < 1 s verdict, opt-in `TestLoadScale`, pprof (`pprof_port`), and `ruvyra_bwe_drops_total`. 9 fuzz targets (`scripts/fuzz.sh`, 60 s each, no crashers). Input limits, `TestAuthMatrix`, tokens in the `Authorization` header, govulncheck clean. The DownTrack now waits for the subscriber's DTLS (found by a rare E2EE test failure). `.github/workflows/ci.yml` (steps pass locally, never run on GitHub), `docs/Deployment.md`, `docs/API.md`, prod compose override with Caddy.
  - Open: GCC delay-based drops (~3–4 per subscriber per 40 s even when idle); migrate `SetNAT1To1IPs` to `SetICEAddressRewriteRules` with a LAN media test; 50 people from separate machines (this laptop's Docker Desktop UDP path caps around 15–25k pps).
