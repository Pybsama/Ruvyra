# Engineering Rules — Ruvyra

These rules are binding for every contributor, human or AI agent.

## 1. Process

1. **Docs first.** A change to protocol, API, config or architecture updates `docs/Architecture.md` in the same change. A new trade-off gets an ADR in `docs/Decision.md`.
2. **Tasks are tracked** in `docs/Tasks.md`. Mark a task `[x]` only when its code is written, compiles, and its tests pass. Mark it `[~]` when it is partly done, with a note.
3. **Memory.** After a working session, update `docs/Memory.md` with current state, gotchas found and next steps.
4. Work in small, reviewable units: one task (or sub-task) per change.
5. Never commit secrets. `.env` and `*.key` are git-ignored.

## 2. Go code

- Go version is pinned in `go.mod` (1.26). Format with `gofmt`/`goimports`. Must pass `go vet` and `staticcheck`.
- Package names are short and lowercase, with no stutter (`auth.Verifier`, not `auth.AuthVerifier`).
- Errors: wrap with `fmt.Errorf("context: %w", err)`. Sentinel errors are `var ErrX = errors.New(...)` in the owning package. Never `panic` on input from clients.
- Context: every blocking or long-lived function takes `ctx context.Context` first. Goroutines must have a clear owner and an exit path (ctx or a close channel).
- Concurrency:
  - Never hold a Room lock while calling into a Participant that might call back into the Room (lock order: RoomManager → Room → Participant; never the reverse).
  - The media hot path (RTP read/forward) takes no Room or Participant locks. Fan-out uses atomic snapshots. The only locks allowed are per-DownTrack ones (forwarder state and write ordering), which are uncontended except at layer switches. Avoid allocating per packet where possible (reuse buffers).
  - Prefer `atomic.Pointer[T]` snapshots for fan-out lists.
- Logging: `log/slog` only, through `logger.FromContext` / component loggers. Keys are snake_case. No `fmt.Println`.
- Config: no hard-coded ports, timeouts or limits in logic. They come from `config.Config` (defaults live in `config/defaults.go`).
- Public APIs get doc comments. Internal helpers are documented when they aren't obvious.
- Dependencies: add only when needed and record notable ones in Decision.md. Prefer stdlib.
- IDs: generate with `utils.NewGUID(prefix)` (crypto/rand base62).

## 3. Protocol and API compatibility

- Fields are snake_case JSON. Adding fields is fine. Removing or renaming them needs a protocol version bump.
- Every new signaling message gets a Go type in `pkg/protocol`, a TS type in the JS SDK, a row in Architecture §5, and a fixture in `pkg/protocol/testdata`.
- Server API errors always use `{code, message}` with the standard codes.

## 4. Testing

- Unit tests next to the code (`*_test.go`), table-driven. Required for: auth, config, protocol codec, forwarder munging, keyframe detection, allocator, audio level observer, routing selection, webhook signing, worker dispatch.
- Integration tests in `/test`: an in-process server plus Pion clients that publish and subscribe and check that RTP arrives.
- `go test -race ./...` must pass.
- JS: `vitest` for the SDK logic (signal client, data packet codec, E2EE frame codec).
- Don't mock what you can run in-process (use a real server on a random port).

## 5. TypeScript / JS SDK

- TypeScript strict mode, ESM output, no default exports in library code.
- `@ruvyra/client` doesn't depend on React. `@ruvyra/react` peer-depends on React ≥ 18.
- Events through a typed EventEmitter. Public API changes are noted in the package CHANGELOG.

## 6. Docker and deployment

- Multi-stage builds, distroless or slim runtime, non-root user, `HEALTHCHECK` where the base image supports it.
- Images are tagged with a version plus the git sha. No `latest` in production compose examples.

## 7. Git conventions

- Conventional Commits: `feat(sfu): ...`, `fix(auth): ...`, `docs: ...`, `test: ...`, `chore: ...`.
- Branch per milestone/task: `m1/signaling`, `m2/simulcast`.

## 8. Definition of done

A task is done when:
1. The code is implemented as specified in Architecture.md.
2. It builds (`go build ./...` / `pnpm build`) and the tests pass.
3. Docs are updated (Architecture, Tasks, Memory, and Decision if relevant).
4. The security checklist (Security.md §8) has been reviewed.
