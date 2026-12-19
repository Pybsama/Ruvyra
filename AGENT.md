# AGENT.md — Guide for AI coding agents working on Ruvyra

Ruvyra is an open-source, self-hostable real-time video/audio/data platform: a Go SFU built on Pion WebRTC, with recording/streaming egress, AI agent workers, E2EE, and JS/React/Go SDKs.

## Read before writing code

| File | Use it for |
|------|------------|
| `docs/PRD.md` | What we're building and why (requirements FR-x) |
| `docs/Architecture.md` | **Source of truth**: layout, protocol (§5), API (§6), tokens (§7), workers (§8), config (§12) |
| `docs/Decision.md` | Why things are the way they are (ADRs). Don't undo a decision silently. |
| `docs/Rules.md` | Coding rules, testing rules, definition of done |
| `docs/Security.md` | Threat model, auth matrix, PR security checklist |
| `docs/Tasks.md` | The ordered task list. Pick the first unchecked task. |
| `docs/Memory.md` | Current state, environment notes, gotchas, session log |
| `docs/Deployment.md`, `docs/API.md` | Operator guide (TLS, TURN, multi-node) and the developer API reference. Update them when config, endpoints or webhooks change. |

## Workflow

1. Read `docs/Memory.md` → `docs/Tasks.md` and pick the next task.
2. Implement it as Architecture.md specifies. If the spec is wrong or missing something, fix the spec in the same change (and add an ADR for a real trade-off).
3. Build and test: `go build ./... && go vet ./... && go test ./...` (or `make docker-test` if Go isn't installed locally).
4. Update `docs/Tasks.md` (checkbox) and `docs/Memory.md` (state + gotchas).
5. Keep `AGENT.md` / `CLAUDE.md` current when the workflow, commands or layout change.

## Commands

```bash
make build          # go build ./... → bin/
make test           # go test -race ./...
make lint           # go vet + staticcheck
make docker-test    # run tests inside golang:1.26 (no local Go needed)
scripts/dgo.sh <go args>   # run any go command in the container, e.g. scripts/dgo.sh test ./pkg/auth/
make run-dev        # go run ./cmd/server --dev
scripts/dgo.sh run ./cmd/cli load-test -url http://<LAN-IP>:7880 -rooms 10 -publishers 4   # simulated calls
scripts/dgo.sh run ./cmd/cli room list -url http://<LAN-IP>:7880                          # CLI: token/room/participant/egress/dispatch (ruvyra help)
scripts/dgo.sh test -tags live -run TestLive ./test/ -args -url=http://<LAN-IP>:7880          # 2-client check of a running server
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.cluster.yml up -d --build   # 2 nodes + Redis (7880, 7890)
scripts/dgo.sh test -tags live -run TestLiveCluster ./test/ -args -url=http://<LAN-IP>:7880 -url2=http://<LAN-IP>:7890
docker compose -f deploy/docker-compose.yml up --build
scripts/dnode.sh install                         # JS SDKs (sdks/js) in node:24: install, then test / build / typecheck
scripts/dnode.sh test                            # vitest for every package (reads pkg/protocol/testdata)
scripts/dnode.sh -C packages/client exec tsc --noEmit
NODE_IMAGE=mcr.microsoft.com/playwright:v1.65.2-noble RUVYRA_URL=http://<LAN-IP>:7880 scripts/dnode.sh -C packages/client e2e   # browser e2e (build first)
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile demo up -d --build   # + meeting app on :8080
OPENAI_API_KEY=... RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile demo --profile agents up -d --build   # + voice assistant (pass RUVYRA_NODE_IP on every up)
scripts/dgo.sh test -tags live -run TestLiveAgentDispatch ./test/ -args -url=http://<LAN-IP>:7880   # dispatch an agent into a running server (-expect-voice with a real OpenAI key)
scripts/dgo.sh test ./examples/voice-assistant      # voice assistant against a fake OpenAI Realtime server (no key needed)
scripts/dnode.sh -C ../../examples/react-meet install|build       # the example is its own pnpm project
NODE_IMAGE=mcr.microsoft.com/playwright:v1.65.2-noble MEET_URL=http://<LAN-IP>:8080 DNODE_PORTS="-e MEET_URL" scripts/dnode.sh -C ../../examples/react-meet e2e
docker build -f deploy/Dockerfile.egress --target test -t ruvyra/egress-test:dev .   # Go + ffmpeg/chromium/xvfb/pulseaudio + built template
GO_IMAGE=ruvyra/egress-test:dev scripts/dgo.sh test ./egress/...                     # egress media tests (they skip without these tools)
scripts/dnode.sh -C ../../egress/template install|build                               # composite web template (own pnpm project)
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile egress up -d --build   # + egress worker, files in deploy/recordings
scripts/fuzz.sh [fuzztime] [regex]                 # 9 fuzz targets (default 30s each) in Docker; GO=go for native Go (CI)
scripts/dgo.sh run honnef.co/go/tools/cmd/staticcheck@latest ./...   # as in CI
scripts/dgo.sh run golang.org/x/vuln/cmd/govulncheck@latest ./...    # as in CI
MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd -W):/repo" -w /repo rhysd/actionlint:latest .github/workflows/ci.yml   # lint the CI workflow
scripts/dgo.sh test -run TestLoadScale ./test/ -args -scale-publishers 50 -scale-duration 30s   # opt-in in-process load test (flags: -scale-subscribers -scale-video -scale-udp-mux ...)
RUVYRA_PPROF_PORT=6060 RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml up -d --build ruvyra   # pprof on :6060 inside the compose network only
RUVYRA_DOMAIN=rtc.example.com docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.prod.yml up -d   # production: host network + Caddy TLS (docs/Deployment.md)
MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd -W):/src" -v ruvyra-swift-build:/src/sdks/swift/.build -w /src/sdks/swift swift:6.2 swift test   # Swift reference client
MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd -W):/src" -v ruvyra-gradle-cache:/home/gradle/.gradle -v ruvyra-kotlin-build:/src/sdks/kotlin/build -w /src/sdks/kotlin gradle:9-jdk21 gradle test --no-daemon --project-cache-dir /tmp/gradle-project   # Kotlin; add -e RUVYRA_URL -e RUVYRA_TOKEN for the live tests
```

## Hard rules (summary of Rules.md)

- Go 1.26, `log/slog`, no `panic` on client input, ctx-first, goroutines have an owner and an exit path.
- Lock order: RoomManager → Room → Participant. The RTP hot path takes no mutexes (use atomic snapshots).
- Protocol fields are snake_case JSON. New messages need a Go type, a TS type, an Architecture §5 row and a fixture.
- Every endpoint checks the JWT grants listed in Security.md §2.
- Never log secrets, full tokens or RTMP stream keys.
- Don't mark a task `[x]` unless it compiles and its tests pass.
