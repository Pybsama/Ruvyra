# Security — Ruvyra

## 1. Threat model

| Asset | Threat | Mitigation |
|-------|--------|------------|
| API secrets | Leak through logs, images or repo | Never logged. Loaded from env/secret files. Must be ≥ 32 chars. Dev keys only with `--dev`. |
| Room access | Unauthorized join | JWT required for `/rtc`. `room_join` grant + `room` claim must match. Short TTL. |
| Participant impersonation | Spoofed sender in data packets / metadata | The server overwrites sender identity fields. Identity comes only from the token `sub`. |
| Media confidentiality | Eavesdropping in transit | DTLS-SRTP is mandatory (WebRTC). WSS/TLS for signaling in production. |
| Media confidentiality from the operator | Server operator watching streams | Optional E2EE (AES-GCM, client-held keys). The server never sees keys. |
| Moderation abuse | Normal participant mutes or kicks others | Moderation is only through the server API with `room_admin` for that room. Clients can't moderate others over signaling. |
| Resource exhaustion | Track/data floods, huge metadata, many connections | Per-participant limits (tracks, data size, metadata size), WS read limits, ping timeout, max participants, rate-limited PLI. |
| TURN abuse | Open relay | TURN credentials are HMAC-based, time-limited (`username = expiry:participantSID`), and issued only in `join`. Relaying to private/loopback peer addresses is denied. |
| Webhook forgery | Fake events to the customer backend | Signed JWT with a body SHA-256. The SDK verifies signature, expiry and hash. |
| Internal endpoints | External callers hitting `/internal/*` | HMAC-SHA256 over timestamp, method and path with the cluster secret (`X-Ruvyra-Internal`), ±30 s window. The owner still verifies the client's token, so the header grants nothing on its own. Optionally bound to a private interface. |
| Egress outputs | Leaked RTMP stream keys / S3 credentials | Stream keys are redacted in EgressInfo, logs and webhooks. S3 secrets are never echoed back. |
| Agent workers | Rogue worker gets join tokens | Workers authenticate with API-key-signed JWTs (`agent`/`room_record` grant). Join tokens they receive are scoped to one room and short-lived (1 h). |
| Supply chain | Malicious dependencies | Minimal deps, pinned in go.sum / lockfile, `govulncheck` in CI, distroless runtime image, non-root user. |

## 2. Authentication and authorization rules

1. Every `/rtc`, `/worker` and `/api/*` request needs a valid JWT. Check, in order: signature (key from `iss`), `exp`/`nbf` (30 s skew), and the grants needed.
2. Grant matrix:
   - `/rtc`: `room_join` and `room` == the requested room (from the token, never from the query).
   - RoomService room-scoped methods: `room_admin` and `room` == request.room.
   - CreateRoom/DeleteRoom: `room_create`. ListRooms: `room_list`.
   - EgressService: `room_record`.
   - `/worker` agent: `agent`. `/worker` egress: `room_record`.
3. Publishing checks `can_publish` and that the source is in `can_publish_sources` (empty = all). Data checks `can_publish_data`. Metadata self-update checks `can_update_own_metadata`.
4. Permission changes from the API apply right away: revoking a permission unpublishes or unsubscribes immediately.
5. `hidden` participants are never included in `update` messages, `ListParticipants` for non-admins, or speaker lists.
6. Token TTL ≤ 24 h. The server sends `refresh_token` before expiry to connected clients (the identity and grants stay the same).
7. Signature comparisons use constant time (`hmac.Equal`).
8. `/dev/token` and `/dev/` exist **only** in development mode (ADR-021). Production configs must never set `development: true`.

## 3. Transport security

- Production must terminate TLS for 7880 (`wss://`, `https://`). The docs and compose file include a Caddy example.
- DTLS 1.2 with ECDHE suites (Pion defaults). SRTP AES-GCM is preferred, AES-CM-HMAC-SHA1-80 is the fallback.
- TURN/TLS on 5349 (or 443) with real certificates for restrictive networks.

## 4. Input validation

- WebSocket: max message size 1 MiB (signaling), with read deadlines.
- JSON decoding into typed structs. Reject unknown `type` with `request_response{reason:"not_allowed"}` without crashing.
- Strings: room names `^[A-Za-z0-9_\-.:@]{1,256}$`, identity ≤ 256 bytes, name ≤ 256, metadata ≤ `limits.max_metadata_size`, attributes ≤ `limits.max_attributes_size`.
- SDP: sizes capped (128 KiB, `request_response{limit_exceeded}`). Offers with no media or unsupported codecs are refused through the answer.
- `add_track`: `type` must be `audio` or `video`; `cid` and `name` ≤ 256 bytes; at most 3 simulcast layers. A participant name over 256 bytes is refused at join (token) and on update.
- Egress filepaths: no `..`, they must stay under the output root. Templates are expanded server-side with sanitized values.
- RTMP URLs: only `rtmp://` and `rtmps://`. S3 endpoints: only `https://` (or `http://` when `egress.allow_insecure_s3`).

## 5. Secrets handling

- Config keys can come from `RUVYRA_KEYS` or a `key_file` (YAML map). The key file must not be world-readable (a warning is logged otherwise).
- Logging uses `logger.Redact` for tokens (only the first 6 chars are kept), secrets and stream keys.
- Tokens in URLs: the server writes no access log. Clients that can set headers (Go SDK, agents and egress workers, the signal proxy between nodes) send `Authorization: Bearer` instead of `?access_token=`, because HTTP client errors quote the full URL and callers log errors. Browsers can't set WebSocket headers and keep the query parameter.
- Docker images: no secrets baked in. Compose reads them from `.env` (git-ignored); `.env.example` is provided.

## 6. End-to-end encryption details

- Encoded transform per sender/receiver. Frame = `prefix | AES-GCM-128(ciphertext) | IV(12) | key_index(1) | trailer_len(1)`.
- IV = `SSRC(4) ‖ timestamp(4) ‖ frame_counter(4)`, unique for each frame under each key.
- Key ring of 16 slots (`key_index`) for rotation without gaps. A participant leaving should trigger rotation (an app policy, which the SDK helper supports).
- Key derivation from a passphrase: PBKDF2-SHA256, 100,000 iterations, salt `"RuvyraFrameEncryptionKey"`. A unique salt per room is recommended (`salt = "Ruvyra:" + roomName`).
- Decryption failure → `encryption_error` event in the SDK, and the frame is dropped (no crash, no plaintext fallback).
- What the server can still see: participant identities, metadata, timing, packet sizes, audio levels (RFC 6464), and data packet headers. This is documented for users.

## 7. Operational security

- Run as a non-root user (`65532` distroless). Read-only root filesystem works for the server.
- Network: expose only 7880 (behind TLS), 7881/tcp, 7882/udp, 3478/udp, 5349/tcp. Keep Redis and `/internal` on the private network.
- `/metrics` is unauthenticated. With `prometheus.port: 0` it is served on 7880; in production set `prometheus.port` and keep that port private (or block `/metrics` at the proxy).
- `pprof_port` (off by default) serves Go profiles on its own listener. Never publish it.
- HTTP servers set `ReadHeaderTimeout` (10 s) and `IdleTimeout` (2 min); WebSockets have read limits (1 MiB) and ping deadlines (20 s clients, 30 s workers).
- Redis: password/ACL plus TLS when it crosses hosts.
- `govulncheck ./...` and `npm audit` run in CI. Dependabot/renovate for updates. `go.mod` sets `toolchain` to the oldest Go patch release without known reachable vulnerabilities (go1.26.12 as of 2026-12).
- Fuzzing (`scripts/fuzz.sh`): data packet codec, signaling/worker JSON decoding, token and internal-signature verification, and the participant message handler in a live room. Crashers land in `testdata/fuzz/` and are replayed by `go test`.
- Vulnerability reports go through GitHub private vulnerability reporting (`CONTRIBUTING.md`). Fixes ship as patch releases.

## 8. Security checklist for every PR

- [ ] New endpoints/messages check auth and grants.
- [ ] No secrets, tokens or stream keys in logs or errors.
- [ ] External input has a size limit and is validated.
- [ ] Goroutines stop on context cancel (no leaks that could become DoS).
- [ ] Tests cover rejecting unauthorized access.
