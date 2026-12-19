# Product Requirements Document — Ruvyra

> Working name: **Ruvyra**. An open-source, self-hostable platform for real-time video, audio and data. Think of it as a self-hosted alternative to Twilio Video or Agora.

## 1. Problem

Teams that need real-time media in their apps (telehealth, education, live events, support, AI voice agents) have two options today:

1. **Hosted CPaaS** (Twilio Video, Agora, Vonage). Fast to adopt, but priced per minute, closed source, with data residency limits and lock-in.
2. **Build on raw WebRTC.** Full control, but needs deep media expertise: SFU routing, congestion control, simulcast, TURN, recording pipelines and SDKs for every platform.

Ruvyra fills the gap: a production-grade, horizontally scalable media server written in Go, with documented protocols, client SDKs, recording and streaming, and first-class support for AI agents that join calls as participants.

## 2. Goals

| # | Goal | Measure of success |
|---|------|--------------------|
| G1 | Efficient multi-party conferencing | One 4-vCPU node serves a 50-person room (all publishing 720p simulcast) or 500 viewers of one publisher |
| G2 | Broad client support | Web (JS + React), iOS and Android clients connect over one documented protocol |
| G3 | Recording and live streaming | Record a room to MP4/HLS; stream to YouTube/Twitch over RTMP |
| G4 | Modern meeting features | Active speaker detection, moderation APIs, end-to-end encryption |
| G5 | AI agents as participants | A ChatGPT-powered voice assistant joins a room and talks with users in under 100 lines of user code |
| G6 | Easy deployment | `docker compose up` starts a working single-node stack; multi-node needs only Redis |

## 3. Non-goals (v1)

- Hosted SaaS control plane, billing or multi-tenant UI.
- SIP/PSTN telephony (planned for v2).
- MCU-style server-side mixing for every room. We are an **SFU**; mixing happens only inside egress.
- Shipping full native iOS/Android SDKs in v1. v1 ships the **protocol spec**, a complete **JS/React SDK**, and reference Swift/Kotlin signaling clients. Native SDKs follow the same spec.

## 4. Users and personas

- **App developer**: embeds video in a product with the SDKs and server APIs.
- **Platform operator / DevOps**: deploys, scales and monitors the cluster.
- **AI engineer**: builds voice/video agents that join rooms.
- **End user**: joins calls from a browser or mobile app.
- **Moderator**: a privileged end user who mutes, removes or promotes participants.

## 5. Core concepts

| Concept | Definition |
|---------|------------|
| **Room** | A session that participants join. Identified by a unique `name`. Created on demand or through the API. |
| **Participant** | A connected client (human, recorder or agent). Has a unique `identity` within the room, plus a server-assigned `sid`. |
| **Track** | One media stream (audio, video or screen share) published by a participant. Has a `sid`. |
| **Track publication** | A track's metadata (kind, source, simulcast layers, muted, encryption). Other participants can subscribe to it. |
| **Subscription** | One participant receiving another's track. |
| **Data packet** | An arbitrary payload sent reliably or lossily to all participants or chosen ones. |
| **Access token** | A JWT signed with an API secret. Carries identity and permissions (grants). |
| **Egress** | Exporting room media: recording to a file, HLS segments or an RTMP stream. |
| **Agent** | A server-side program that joins a room as a participant, with its own `kind=agent`. |
| **Webhook** | A signed HTTP callback sent to the customer backend on lifecycle events. |

## 6. Functional requirements

### 6.1 Rooms and participants
- FR-1 Create, list and delete rooms through the server API. Rooms are also auto-created on first join (configurable).
- FR-2 Room options: `empty_timeout`, `departure_timeout`, `max_participants`, `metadata`.
- FR-3 Join with an access token. Duplicate identity: the newer connection replaces the older one.
- FR-4 Participant metadata and attributes can be updated by the participant (if allowed) or by the server API, and are broadcast to the room.
- FR-5 Participant kinds: `standard`, `agent`, `egress`, `ingress`.
- FR-6 Hidden participants (recorders, some agents) are not announced to others.

### 6.2 Media
- FR-10 Publish audio (Opus, RED) and video (VP8, H.264, VP9, AV1) tracks.
- FR-11 Simulcast: up to 3 spatial layers (q/h/f). The server forwards the best layer for each subscriber's bandwidth and requested dimensions.
- FR-12 Adaptive stream: subscribers report their rendered video size, and the server picks a matching layer.
- FR-13 Dynacast: pause publisher layers that nobody subscribes to.
- FR-14 Congestion control: TWCC/REMB-based bandwidth estimation for each subscriber, with layer downgrades under pressure.
- FR-15 Auto-subscribe (default) or manual selective subscription.
- FR-16 Mute/unmute signaled to others. Server-side mute through the moderation API.
- FR-17 Screen share tracks (`source=screen_share`, `screen_share_audio`).
- FR-18 NACK/RTX retransmission and PLI/FIR keyframe requests are relayed to publishers, with rate limits.
- FR-19 Connectivity: UDP (single port mux or range), TCP fallback, embedded TURN (UDP and TLS/443).

### 6.3 Data
- FR-20 Data packets, reliable (ordered SCTP) or lossy (unordered, no retransmit), up to 15 KiB.
- FR-21 Destination: whole room or a list of identities. Optional `topic`.
- FR-22 Text chat is built on data packets (topic `chat`). The server API can send data to a room.

### 6.4 Speaker detection
- FR-30 Audio levels come from the RFC 6464 header extension. They are smoothed, and active speakers are broadcast every ~500 ms (`speakers_changed`).
- FR-31 Each participant has an `is_speaking` flag and an `audio_level` value from 0.0 to 1.0.

### 6.5 Moderation (server API, requires `roomAdmin` grant)
- FR-40 Remove a participant.
- FR-41 Mute or unmute a published track (unmuting needs the client's consent).
- FR-42 Update participant permissions at runtime (`canPublish`, `canSubscribe`, `canPublishData`, `canPublishSources`).
- FR-43 Update participant metadata, name and attributes.
- FR-44 Update the subscriptions of a participant.
- FR-45 Send data to the room or chosen participants.
- FR-46 Lock the room (no new joins) through `max_participants` or metadata policy.

### 6.6 End-to-end encryption
- FR-50 Clients encrypt media frames with insertable streams / encoded transforms (AES-GCM, per-frame IV). Keys are shared-passphrase or per-participant, distributed by the app.
- FR-51 The server forwards encrypted frames without changes. It never has keys.
- FR-52 Track publications carry `encryption` type (`none`, `gcm`, `custom`) so clients know to decrypt.
- FR-53 Data packets may be encrypted by the client (opaque payload).

### 6.7 Egress (recording and streaming)
- FR-60 **Room composite**: grid layout of all video plus mixed audio → MP4 file, HLS or RTMP(S).
- FR-61 **Track egress**: one track → OGG/WebM/MP4 file without transcoding where possible.
- FR-62 **Participant egress**: one participant's audio and video → MP4.
- FR-63 Outputs: local volume, S3-compatible storage, RTMP URL list (YouTube, Twitch, custom).
- FR-64 API: Start, Stop, List, UpdateStream (add or remove RTMP URLs).
- FR-65 Egress status is reported through webhooks (`egress_started`, `egress_updated`, `egress_ended`).
- FR-66 E2EE rooms cannot be composited server-side. The API returns `FAILED_PRECONDITION`.

### 6.8 AI agents
- FR-70 Agent workers connect to the server over WebSocket and register (`agent_name`, capacity).
- FR-71 Dispatch: automatic (one agent per new room) or explicit through the API / token (`RoomAgentDispatch`).
- FR-72 The server load-balances jobs across workers. A worker accepts or rejects. On accept, the server issues a join token.
- FR-73 Agent SDK (Go): join a room, subscribe to audio, publish audio, send and receive data, handle job lifecycle.
- FR-74 Reference agent: **voice assistant** that bridges room audio to the OpenAI Realtime API, with turn-taking and interruptions.
- FR-75 Agents appear with `kind=agent` and can publish a transcription stream (topic `transcription`).

### 6.9 Webhooks
- FR-80 Events: `room_started`, `room_finished`, `participant_joined`, `participant_left`, `track_published`, `track_unpublished`, `egress_started`, `egress_updated`, `egress_ended`.
- FR-81 Signed with a JWT (`Authorization` header) that holds the SHA-256 of the body. Retried with backoff.

### 6.10 SDKs
- FR-90 **JS client SDK** (`@ruvyra/client`): connect, publish/subscribe, events, data, E2EE, reconnection.
- FR-91 **React SDK** (`@ruvyra/react`): `<RuvyraRoom>`, `useParticipants`, `useTracks`, `useActiveSpeakers`, `<VideoTrack>`, `<AudioTrack>`, `useDataChannel`, `useChat`.
- FR-92 **Go server SDK**: token minting, RoomService/EgressService/AgentDispatch clients, webhook verification.
- FR-93 **Protocol spec** (`docs/Architecture.md §5`) so iOS (Swift) and Android (Kotlin) SDKs can implement the same signaling. Reference minimal signaling clients for both.
- FR-94 CLI (`ruvyra-cli`): create tokens, list rooms, start egress, load test.

### 6.11 Operations
- FR-100 Single binary `ruvyra-server`, configured with YAML plus env vars.
- FR-101 Docker images for server and egress. `docker-compose.yml` with server, redis, egress and an optional demo app.
- FR-102 Multi-node: Redis for room→node routing and signal relay. Stateless nodes behind a load balancer.
- FR-103 Prometheus metrics at `/metrics`, health at `/healthz` (liveness) and `/readyz` (readiness).
- FR-104 Structured JSON logs (slog).
- FR-105 Graceful drain: on SIGTERM, stop accepting new rooms and wait for existing rooms (bounded).

## 7. Non-functional requirements

| Area | Requirement |
|------|-------------|
| Latency | Glass-to-glass < 250 ms within a region. Server forwarding adds < 5 ms p99. |
| Scale | Each room is pinned to one node in v1. Cluster scale comes from adding nodes. |
| Reliability | Client reconnect: ICE restart first, then full rejoin within 30 s without losing room state. |
| Security | See `Security.md`. TLS everywhere in prod, JWT auth, no plaintext secrets in logs. |
| Portability | Linux amd64/arm64 containers. Server builds on Windows/macOS for development. |
| Observability | Metrics for rooms, participants, tracks, bytes, packet loss, NACKs, bandwidth estimates. |
| Code quality | `go vet` and `staticcheck` clean, unit tests for all non-media packages, integration test with Pion clients. |

## 8. Release plan

| Milestone | Scope |
|-----------|-------|
| M1 Core SFU | Config, auth, signaling, rooms, publish/subscribe, data channels, Docker |
| M2 Media quality | Simulcast, adaptive stream, dynacast, congestion control, speaker detection, TURN |
| M3 Control plane | Room service API, moderation, webhooks, Redis multi-node, metrics |
| M4 SDKs | JS client, React, Go server SDK, CLI, demo app, mobile protocol references |
| M5 Egress | Recording, RTMP streaming, S3 upload |
| M6 Agents and E2EE | Agent dispatch, Go agent SDK, OpenAI voice assistant, E2EE end to end |

## 9. Open questions

- Room migration between nodes (v2).
- Cascading SFU (one room across nodes) for rooms with more than 1000 participants (v2).
- SIP gateway and WHIP/RTMP ingress (v2).
