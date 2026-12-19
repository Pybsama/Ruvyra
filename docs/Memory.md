# Memory — Ruvyra

The project's running memory: current state, what was learned, and what comes next. Update it at the end of every working session. Newest entries go at the top of the Session log.

## Current state

- **Phases 0–3 done** (foundations, auth/protocol, core SFU, media quality). `go test -race ./...` passes in Docker, including e2e tests in `/test`: publish/subscribe, data relay, duplicate identity, bad tokens, mute/metadata, active speaker, simulcast + dynacast, TURN relay, signal resume, subscription permissions, token refresh, connection quality.
- M1 checkpoint: the server runs in Docker (`docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml up --build`). **The browser A/V test in two tabs at http://localhost:7880/dev/ hasn't been done yet** (no browser automation available).
- **Phase 4 done** (M3): 4.1 API framework, 4.2 RoomService, 4.3 webhooks, 4.4 metrics, 4.5 routing, 4.6 multi-node, 4.7 drain (`test/drain_test.go`) done (e2e `test/api_test.go`, `test/cluster_test.go`; unit `pkg/webhook`, `pkg/routing`, `pkg/auth`). Two-node cluster in Docker: `deploy/docker-compose.cluster.yml` (nodes on 7880 and 7890), checked with `TestLiveCluster`.
- **Phase 5 in progress:** 5.1 Go server SDK (`sdks/go/ruvyra`, e2e `test/sdk_test.go`) and 5.2 CLI (`cmd/cli`: token/room/participant/egress) done. 5.3 `@ruvyra/client` (`sdks/js/packages/client`) and 5.8 (JS tests read the Go fixtures) done: 47 vitest tests + a Playwright browser e2e that passed 3/3 against the dev stack. JS tooling runs in Docker via `scripts/dnode.sh` (node:24, pnpm 12 via corepack, store + corepack cache in volume `ruvyra-pnpm-store`).
- 5.4 E2EE done (frame codec tests + browser e2e with right/wrong keys).
- 5.5 `@ruvyra/react` done (9 tests).
- 5.6 react-meet + token-server done (Docker image `ruvyra/meet:dev` on :8080; UI e2e 2/2 twice).
- 5.7 Swift (`sdks/swift`, 13 tests + 2 live skipped on Linux) and Kotlin (`sdks/kotlin`, 23 tests incl. live join against the dev stack) reference clients done. **Phase 5 complete.**
- **Phase 6 done** (M5, egress): `pkg/agent` worker registry + `/worker`, `pkg/egress` manager/store, EgressService, `cmd/egress` worker with track / participant / room composite pipelines (`egress/pipeline`), uploaders (`egress/upload`, local + S3), web template (`egress/template`), `deploy/Dockerfile.egress`, compose profile `egress`. Tests: `test/egress_test.go` (real worker, fake pipeline), `pkg/agent`, `pkg/egress`, `egress/upload` (gofakes3), `egress/pipeline/media_test.go` (real ffmpeg/Chromium in `ruvyra/egress-test:dev`).
- **Phase 7 done** (M6, agents + E2EE): `pkg/agent.Dispatcher` + AgentDispatchService, agents SDK (`sdks/go/agents`), `examples/voice-assistant` (OpenAI Realtime over WebRTC, tested against a fake OpenAI peer; **never run against the real service**: no key here), encrypted simulcast forwarding test, compose profiles `agents` + `demo` (meet app with "Invite assistant" and transcripts), CLI `dispatch` + `token create -agent`. Tests: `pkg/agent`, `test/agents_test.go`, `test/e2ee_test.go`, `examples/voice-assistant`, meet browser e2e 3/3, `TestLiveAgentDispatch` against compose.
- **Phase 8 done** (hardening): UDP mux send sockets (SO_REUSEPORT + CBPF steering, ADR-030), load-test media latency verdict, opt-in `TestLoadScale`, pprof listener (`pprof_port`), 9 fuzz targets (`scripts/fuzz.sh`), input limits (SDP 128 KiB, add_track/name caps), `TestAuthMatrix`, tokens in the `Authorization` header (Go SDK, proxy), govulncheck clean (pion/stun 3.1.7, x/net 0.65, `toolchain go1.26.12`), `.github/workflows/ci.yml` (passes on GitHub since 2026-12-19: gofmt, vet, staticcheck, actionlint, JS typecheck/audit), `docs/Deployment.md`, `docs/API.md`, `deploy/docker-compose.prod.yml` + `Caddyfile.example`.
- **Next / open:** GCC delay-based drops (~3–4 per subscriber per 40 s even on idle loopback; faster probing didn't help); migrate `SetNAT1To1IPs` to `SetICEAddressRewriteRules` with a LAN media test. Also open: the Go room client doesn't act on `leave{action: reconnect}` yet (it disconnects; a full rejoin with republish belongs in the SDK work).

## Key facts to remember

- Project name **Ruvyra**, Go module `github.com/sonambharti/Ruvyra`.
- Ports: 7880 HTTP/WS, 7881 TCP (ICE/TCP), 7882 UDP (ICE mux), 3478 UDP TURN, 5349 TURN/TLS.
- Dev credentials (only with `--dev`): API key `devkey`, secret `secret` (32-char minimum is waived in dev mode only).
- Signaling = JSON `{type, payload}` over WS `/rtc`. Two PCs per participant (publisher: client offers; subscriber: server offers).
- Subscriber track msid = `<participant_sid>|<track_sid>`.
- Data channels `_reliable`, `_lossy`. Binary frame format in Architecture §5.6.
- Code map: `pkg/sfu` (Receiver → DownTrack → Forwarder), `pkg/rtc` (Room, Participant, PCTransport, RoomManager, webrtc.go API factory), `pkg/service` (HTTP, `/rtc` WS handler, wssink, dev routes), `sdks/go/client` (Go room client), `test/` (e2e).
- Lock order is followed: Room methods snapshot participants and then call Participant methods without holding the room lock. **Never hold two participants' `mu` at once** (snapshot, release, then call the other participant), e.g. `reevaluatePermission`.
- Resume: WS close → 15 s window (`Room.OnSignalClosed`, generation-checked); resume reply is `join` with the same SID. ICE restart only when the PC's ICE state is unhealthy (ADR-022).
- `refresh_token` goes out at `min(10 min, ttl/2)` before expiry; the Go SDK stores it (`Room.Token()`) and resumes with it.

## Environment notes

- Dev machine: Windows 11. Shells available: PowerShell 5.1 and Git Bash.
- Project folder: `e:\Assignments\Ruvyra` (renamed from `Livekit-reverse-engineering`, noted 2026-12-19). Nothing in the repo depends on the folder name.
- **Local Go**: portable Go 1.27.4 at `C:\Users\Sonam\sdk\go\bin`. It's not on PATH, so prefix bash commands with `export PATH=/c/Users/Sonam/sdk/go/bin:$PATH`. Use it for `go build`, `go vet`, `go mod tidy`.
- **Windows Smart App Control is ON**: it blocks every unsigned executable we build (test binaries, `go run`, our binaries). **Run tests and binaries in Docker**: `scripts/dgo.sh test -race ./...` (golang:1.26 image, cached volumes `ruvyra-gomod`, `ruvyra-gocache`).
- Docker Desktop: `C:\Users\Sonam\AppData\Local\Programs\DockerDesktop\Docker Desktop.exe`. Start it if `docker info` fails.
- After adding a dependency, the first `scripts/dgo.sh test` downloads it into the `ruvyra-gomod` volume and can take several minutes. Run it in the background.
- `go.mod` pins `go 1.26.0` (prometheus/client_golang and go-redis need ≥ 1.26) and `toolchain go1.26.12` (stdlib vulns fixed there; the golang:1.26 image auto-downloads it if older).

## Gotchas / lessons learned

- **Pass `RUVYRA_NODE_IP` on every `docker compose up`**, even `up -d <one service>`: compose recreates dependencies whose config changed, and the server came back with `127.0.0.1` (browsers then fail ICE after ~15 s with "peer connection failed ... state_mismatch").
- Participant updates only carry *published* tracks; a pending track's SID is known only to its publisher and the server API. Tests that need a pending SID must take it from `add_track`'s reply.
- Agents SDK: room-client callbacks run on the client's read loop, which `client.Connect` may still need. Never block in them (use `job.Room()`, which is nil until Connect returns).
- Long waits that look like test hangs may be the laptop sleeping: Docker uptime counts wall time. Check the test log before debugging; use `-timeout` so a real hang dumps goroutines.

- **ffmpeg with an RTP/SDP input**: once packets stop, ffmpeg ignores SIGINT until a ~10 s socket read timeout. Interrupt it *while RTP still flows*, then leave the room. Send only **one** SIGINT: a second aborts without writing the trailer (WebM with no duration, MP4 without moov). `q` on stdin, RTCP BYE and `-rw_timeout` did not help. Exit code 255 after an interrupt is a clean stop.
- The server ignores a subscription to a track that has no media yet (pending), but clients already got `track_published`. Recorders re-send the subscription every 1 s until the track arrives; server-side validation uses `Participant.TrackInfos()` (published + pending).
- Egress media tests skip unless ffmpeg/Chromium/Xvfb/PulseAudio exist: run them with `GO_IMAGE=ruvyra/egress-test:dev` (build it from `deploy/Dockerfile.egress --target test`; rebuild after template changes).
- Composite Chromium must run headful on Xvfb (headless doesn't draw to the X display or play into PulseAudio) and needs `shm_size` ≥ 1 GB in compose.

- Swift on Linux (official `swift` images): `URLSessionWebSocketTask` fails because libcurl lacks WebSocket support. The Swift client's transport is a protocol for that reason; live Swift tests run on macOS only.
- Kotlin live test: the first `update` after join can be the server's own joined→active snapshot, not the reply to your request. Wait for the state you expect, don't take the first message.
- `go test` on Windows here fails with "An Application Control policy has blocked this file". That's Smart App Control, not a code problem. Use `scripts/dgo.sh`.
- `go mod tidy` drops deps that nothing imports yet. `go get` a dep again once code imports it.
- Bash globbing over `$(go env GOMODCACHE)` fails (Windows backslashes). Use `/c/Users/Sonam/go/pkg/mod/...` to read dependency sources.
- Pion: OnTrack fires per simulcast RID; `TrackRemote.ID()` is the msid track id, which equals the browser's `MediaStreamTrack.id` (our `cid`). Strip incoming RTP header extensions before forwarding.
- **Interceptor order**: for outgoing packets the *last* registered interceptor runs first. GCC (`cc.NewInterceptor`) must be registered **before** `ConfigureTWCCHeaderExtensionSender`, or every write fails with "missing transport layer cc header extension" and subscribers get no media.
- A Pion *sender* doesn't add sdes:mid / rtp-stream-id extensions for simulcast (browsers do). Go publishers must set them (see `client.Room.SimulcastHeaderInfo`), or the server logs "failed Simulcast probing".
- `Receiver.Simulcast()` must use the *declared* layers (from add_track): layers arrive one by one and the allocator may run before all are seen.
- An unconditional ICE restart on resume pauses media in Pion (the selected pair is torn down); it made the resume test fail about 1 run in 3.
- `client.Room.WaitDataReady` must wait for the server-created *subscriber* DataChannels too, or packets sent right after join are dropped (the server's `SendData` is best-effort when the DC isn't open).
- Tests that need a token to really expire must set `auth: {clock_skew: 1ms}`: the default 30 s leeway hides expiry.
- Test servers built with `service.NewServer` + `httptest` must call `srv.StartWorkers()` when they need the router/cluster sync (Redis registration, room records); `Start()` does this and binds listeners.
- Multi-node: a handler that finds the room on another node returns `remoteRoomError`; `/rtc` then proxies the WebSocket and `/api` forwards the call to the owner's `/internal/*`. Requests that arrived over `/internal` never hop again (503 instead). The owner re-verifies the client token. Test nodes must listen on `0.0.0.0` at the port they register (`newClusterNode`), because the advertised address is the container's private IP, not 127.0.0.1.
- In the compose cluster each node needs its media ports equal inside and outside the container (node 2: 7891/7892), because the node announces its own ports in ICE candidates.
- Node stats refresh every 2 s, so rooms created in a fast burst go mostly to one node (seen 7/2 split for 10 rooms). Acceptable; revisit in 8.x if it matters.
- `Server.Close()` and `Stop(ctx)` share one `sync.Once` shutdown, so tests can call `Stop` and still have `Close` in `t.Cleanup`. Docker's default 10 s stop timeout would SIGKILL a 30 s drain: compose files set `stop_grace_period: 45s`.
- Room placement is by the selector, not by the node that received the request: a released room can land on any node (tests must not assume the caller wins).
- Docker Desktop: set `RUVYRA_NODE_IP` to the host's LAN IP (here 192.168.29.92). With 127.0.0.1 browsers time out (they send from the LAN interface).
- Dev mode used to add loopback candidates even with `node_ip` set; NAT1To1 remapped the loopback socket to node_ip and every check failed with `sendto: invalid argument` (only in containers; in-process tests share loopback so they passed). Loopback is now only added when `node_ip` is empty. `PION_LOG_DEBUG=ice,pc` on the server shows such failures.
- Browsers expose camera/mic only on HTTPS or localhost. A phone opening `http://<LAN IP>:7880/dev/` gets no `navigator.mediaDevices`; the dev page then joins as a viewer and says why (it also falls back to mic-only when the webcam is held by another browser, which Windows allows only one app at a time).
- Load-test findings (2026-12-09): fixed (1) join response not first when a broadcast raced the join (`expected join, got update`), (2) UDP mux socket buffer overflow (`RcvbufErrors` → 17% loss; now 4 MiB, capped by host `net.core.rmem_max`), (3) allocator probes lasting one tick so paused video never recovered (ADR-024). Reading UDP counters: `docker run --rm --network container:ruvyra-ruvyra-1 alpine grep -A1 Udp: /proc/net/snmp` (server image has no shell).
- On this laptop the load generator saturates first (~10 video calls of 4 or ~50 audio calls of 4 pass); the server used ≤ ~2.2 cores and dropped nothing.
- Python edit scripts written through a Bash heredoc lose backslash escapes (a `\n` inside a Go string turns into a real newline). Use the Edit tool for lines that contain backslash escapes.
- Load-test flake (about 1 in 10 under `-race`) had two client-side causes, both fixed: (1) the Go client could park a subscribed track between a failed participant lookup and the park, missing the update that described it (lookup and park are now under one lock); (2) participant snapshots were delivered out of order and stale info overwrote newer info (ADR-026, `version` field). `TestLoadTestSmall` then passed 30/30 at 3 s. `RUVYRA_TEST_LOG=warn|info|1` turns on server logs in tests (1 = debug); `loadtest` names each missing track as "not subscribed" or "subscribed, no packets".
- pnpm 12: build-script approval is `allowBuilds: {esbuild: true}` in `pnpm-workspace.yaml` (`onlyBuiltDependencies` was removed), and the store location env var is `pnpm_config_store_dir` (`npm_config_*` is ignored; it once put a 110 MB store in the repo root, now in `.dockerignore`/`.gitignore`). The Playwright image (Node 26) has no corepack; `dnode.sh` installs it.
- Chromium's Local Network Access check blocks a page on `localhost` from opening a WebSocket to a LAN IP (`ERR_BLOCKED_BY_LOCAL_NETWORK_ACCESS_CHECKS`). The e2e disables it; a real browser shows a permission prompt. Matters for 5.6 (Vite dev server on localhost talking to the LAN server): proxy through Vite or serve from the same origin.
- Browser e2e in Docker: three Chromium pages each encoding 3 simulcast layers starve the container (about 9 fps encoded, one run saw almost no video forwarded), so the E2EE test's third page only subscribes. Check `outbound-rtp` stats (`framesEncoded`, `qualityLimitationReason`) before suspecting the SFU.
- Recent Chrome returns a Promise from `scrollIntoView` (and other scroll methods): an expression-bodied `useEffect(() => el.scrollIntoView())` then hands React a Promise as cleanup → `TypeError: l is not a function` on re-render. Always use block bodies in effects.
- Playwright: `--unsafely-treat-insecure-origin-as-secure=<origin>` only works with `channel: 'chromium'` (full browser), not the default headless shell. `crypto.randomUUID` is missing on insecure pages (phones on `http://<LAN IP>`): use `crypto.getRandomValues`.
- `Room.connect` is cancel-safe: `disconnect()` during the join abandons that attempt without touching a newer `connect()` (React StrictMode mounts effects twice).
- **Go serializes writes per socket** (`poll.FD` write lock) and Pion's `gcc.NoOpPacer.Write` holds its mutex across the write: with one UDP mux socket, ~50 participants capped throughput and publisher packets queued for seconds in Pion's receive buffers *with no loss visible*. Only a latency measurement shows it (the load test now stamps packets). Fix: N SO_REUSEPORT send sockets, a CBPF program steering all receives to socket 0 (ICE mux needs one reader), writes hashed by destination. A probe bind without reuseport keeps "port in use" an error.
- Docker Desktop's LAN UDP path (host → VM) caps around 15–25k pps with ~36 µs per sendto; compose load tests on this laptop lose packets there, not in the server. In-process (`TestLoadScale`) is the clean measurement: ~18.5 µs CPU per forwarded packet.
- pprof: `RUVYRA_PPROF_PORT=6060` on compose, reach it from the compose network (`docker run --network ruvyra_default ... http://ruvyra:6060/debug/pprof/...`). Never publish the port.
- `use_external_ip: true` is rejected (was silently ignored); set `rtc.node_ip`.
- The first full `-race` run after big changes once failed two cluster/egress tests that passed alone and in 4 later full runs; likely load timing. Rerun before debugging, keep the log (`> file 2>&1`), grep `--- FAIL` with context.
- staticcheck runs via `scripts/dgo.sh run honnef.co/go/tools/cmd/staticcheck@latest ./...`; actionlint needs the file path without a `.git` dir (`docker run -v "$(pwd -W):/repo" -w /repo rhysd/actionlint:latest .github/workflows/ci.yml`).
- Pion `WriteRTP` on a sender returns `(0, nil)` before SRTP is ready (lazy SRTP since v4.2: it starts when DTLS is connected and media is wanted). Never update forwarding state from a write you can't confirm; DownTrack gates on bound + DTLS connected (found via a rare "first frame at bob is not a keyframe" in the E2EE test).
- Track egress on a pending track (no media yet, empty mime) is `failed_precondition` "track has no media yet"; tests wait with `waitMedia` (`test/egress_test.go`).
- `test/live_test.go` (`-tags live`) checks a running server end to end; run it from the host path (`-url=http://<LAN IP>:7880`) and inside the compose network (`--network ruvyra_default`, `-url=http://ruvyra:7880`).

## Session log

### 2026-12-19 (contributor docs)
- Added `CONTRIBUTING.md` and opened nine starter issues on GitHub (labels `good first issue`, `help wanted`). `CONTRIBUTING.md` points to GitHub private vulnerability reporting, enabled in the repo settings.
- Found while drafting: hiding the chat panel in react-meet unmounts it and loses the history (GitHub issue "closing the chat panel deletes the chat history", not fixed).

### 2026-12-19 (GitHub)
- Repo published at https://github.com/sonambharti/Ruvyra (public, `main`); the first CI run passed all five jobs.
- Go module path changed to `github.com/sonambharti/Ruvyra` to match it (ADR-032). The capital `R` matters in imports.

### 2026-12-19 (rename)
- Project renamed from Arcwave to **Ruvyra** everywhere (ADR-031); the repo folder name is unchanged. Docker caches were copied to `ruvyra-*` volumes; the old containers and images were removed and the stack now runs as compose project `ruvyra` (profiles `demo` + `agents`). The old `arcwave-*` cache volumes were deleted too.
- `TestCompositeEgress` failed once on a cold, slow run ("no volume", 26 s to finish instead of ~10 s), then passed on rerun, as did the pre-rename code. Rerun before debugging.
- Browser tests against a container: use its IP, not a bare hostname (Chromium upgrades `http://meet:8080` to HTTPS). The voice agent exits without `OPENAI_API_KEY`; a dummy value is enough for dispatch tests.

### 2026-12-12 (Phase 8, hardening)
- Load/profiling (send sockets, stats interceptor dropped, latency in load test, `ruvyra_bwe_drops_total`), fuzzing, security review fixes, CI workflow, deployment guide, API reference, prod compose override (ADR-030). Architecture §3/§5.1/§5.3/§12/§13 and Security.md §4/§5/§7 updated.

### 2026-12-12 (Phase 7, agents + E2EE)
- Agent dispatcher and API, agents SDK, voice assistant (OpenAI endpoints checked in the docs: client_secrets → realtime/calls, `gpt-realtime-2.1`), pending-track subscriptions remembered by the server, encrypted simulcast test, compose `agents`/`demo` profiles (meet compose file folded in), README walkthrough, ADR-029. Architecture §5.3/§5.6 (transcription payload)/§8/§10/§13/§14/§15 updated.

### 2026-12-12 (Phase 6, egress)
- Worker protocol `update_stream` (Arch §8 + fixtures), worker registry, egress manager (memory/Redis, forwarding, webhooks, `active_recording`), EgressService, egress worker and pipelines, uploaders, template, Dockerfile + compose profile (ADR-028). Recorders no longer keep rooms open. Found the ffmpeg quiet-RTP stop delay (see gotchas): stops went from ~16 s to ~1 s after the last packet. CLI test updated now that the egress service exists.

### 2026-12-10 (5.3–5.8, Phase 5 done)
- JS client finished (Room, reconnect, dynacast, cancel-safe connect), E2EE (ADR-027), React SDK, react-meet + token server (Docker on :8080), Swift and Kotlin reference clients with READMEs. Participant version rule (ADR-026) in Go, JS, Swift and Kotlin.

### 2026-12-09 (5.1, 5.2, start of 5.3)
- Go server SDK, CLI commands, egress/agent-dispatch protocol types. Fixed the load-test flake (see gotchas, ADR-026). JS client SDK (5.3) with unit tests, shared fixtures (5.8) and a browser e2e against the dev stack.

### 2026-12-09 (4.7)
- Drain on SIGTERM (`Server.Stop(ctx)`, `Drain`, synchronous room release before `leave{reconnect}`, proxied connections dropped). Tests `test/drain_test.go` (deadline, early finish, cancel; a mutation check confirmed the release-before-leave assertion catches the async-release race). Verified on the compose cluster: SIGTERM on the node hosting 6 load-test calls kept them running for 30 s, then closed and released them; the node exited cleanly.

### 2026-12-09 (4.6)
- Signal proxy + API forwarding + internal HMAC (`pkg/service/proxy.go`, `pkg/auth/internal.go`); cluster-wide ListRooms; DeleteRoom and room-scoped methods find remote owners. Verified in-process (miniredis) and with two containers + Redis (live test 3/3, load test of 30 participants via node 2: PASS, 0% loss).

### 2026-12-08
- Created all planning docs and the task breakdown.
- Installed portable Go. Found Smart App Control blocking test binaries and switched to Docker for running tests (`scripts/dgo.sh`).
- Built Phases 0–2: config, logger, utils, auth (JWT + webhook signing), protocol (+fixtures, fuzz targets), SFU (forwarder with keyframe-gated switching, receiver, downtrack), rtc (transport, participant, room, manager), service (WS signaling, dev page), Go client SDK, e2e tests, Dockerfile + compose.
- Dev page: labels, "N in call", `?room=&name=` links, media fallback. `ruvyra load-test` (`cmd/cli`, `pkg/loadtest`); fixed three server bugs it found (see gotchas).
- Built Phase 4.1–4.5: Server API + RoomService, webhooks, Prometheus metrics, `pkg/routing` (LocalRouter, RedisRouter, selector) wired into the server.
- Built Phase 3: simulcast receiver/forwarder, adaptive stream, dynacast, GCC + StreamAllocator, speaker detection, connection quality, embedded TURN, resume (server + Go SDK auto-resume), subscription permissions, token refresh. Fixed a flaky resume (made the ICE restart conditional, ADR-022) and a `refresh_token` spam bug for tokens shorter than 10 min.
