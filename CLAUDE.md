# CLAUDE.md

Project instructions for Claude Code. The full agent guide is in **[AGENT.md](AGENT.md)**. Follow it.

## Quick context

- **Ruvyra**: a self-hosted real-time communication platform (an alternative to Twilio Video or Agora). Go SFU (Pion v4), egress (recording/RTMP), AI agents, E2EE, JS/React/Go SDKs, Docker deployment.
- Go module: `github.com/sonambharti/Ruvyra`. Specs live in `docs/`.

## Every session

1. Read `docs/Memory.md` (state + environment notes) and `docs/Tasks.md` (next task).
2. Follow `docs/Architecture.md` exactly. Record trade-offs in `docs/Decision.md`.
3. After the work: update `docs/Tasks.md` checkboxes and `docs/Memory.md`. Update this file and `AGENT.md` when commands, layout or workflow change.

## Environment

- Windows 11 dev machine. PowerShell 5.1 and Git Bash are available.
- Local Go is at `C:\Users\Sonam\sdk\go\bin` (not on PATH). Use it for `go build`, `go vet` and `go mod tidy`.
- CLI against a running server: `scripts/dgo.sh run ./cmd/cli <command>` (`help` lists token, room, participant, egress, dispatch, load-test).
- Agents: Go SDK `sdks/go/agents`, example `examples/voice-assistant` (compose profile `agents`, needs `OPENAI_API_KEY`; tests use a fake OpenAI server). Meeting app: compose profile `demo` on :8080.
- Load test a running server: `scripts/dgo.sh run ./cmd/cli load-test -url http://<LAN-IP>:7880 -rooms N -publishers M` (see README "Load testing").
- JS SDKs (`sdks/js`, pnpm workspace) run in Docker too: `scripts/dnode.sh install|test|build`, browser e2e with the Playwright image (see AGENT.md).
- Egress media tests need ffmpeg/Chromium/Xvfb/PulseAudio: build `ruvyra/egress-test:dev` (`deploy/Dockerfile.egress --target test`) and run `GO_IMAGE=ruvyra/egress-test:dev scripts/dgo.sh test ./egress/...` (commands in AGENT.md). The worker runs in compose with `--profile egress`.
- Swift (`sdks/swift`) and Kotlin (`sdks/kotlin`) reference clients test in Docker with `swift:6.2` and `gradle:9-jdk21` (commands in AGENT.md).
- Hardening tools: `scripts/fuzz.sh [time] [regex]` (fuzz targets), `TestLoadScale` (opt-in in-process load test), `RUVYRA_PPROF_PORT` (pprof, internal only). CI is `.github/workflows/ci.yml`; operator and API docs are `docs/Deployment.md` and `docs/API.md`; production compose override is `deploy/docker-compose.prod.yml` (Caddy TLS).
- **Smart App Control blocks built executables**, so run tests and binaries in Docker: `scripts/dgo.sh test -race ./...`. Start Docker Desktop first if `docker info` fails. Details are in `docs/Memory.md`.

## Must not

- Mark tasks done without a passing build and tests.
- Change the wire protocol without updating Architecture §5 and the fixtures.
- Log secrets or tokens. Commit `.env` files.
