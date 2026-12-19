# Contributing to Ruvyra

Thanks for your interest. Ruvyra is at an early stage, so bug reports, questions and small fixes are as useful as features. You don't need WebRTC experience for most of them.

## Pick something to work on

- **New here?** Start with the issues labelled [`good first issue`](https://github.com/sonambharti/Ruvyra/labels/good%20first%20issue).
- **Want something bigger?** See [`help wanted`](https://github.com/sonambharti/Ruvyra/labels/help%20wanted).
- **Have your own idea?** For anything larger than a small fix, open an issue first so we can agree on the approach before you spend time on it.

Comment on an issue before you start, so two people don't do the same work. If you get stuck, ask there.

You can also help without writing code: run Ruvyra on your own network and report what breaks.

## Run it

You need Git and Docker. Replace `<LAN-IP>` with your machine's LAN address, not `127.0.0.1`:

```bash
git clone https://github.com/sonambharti/Ruvyra.git
cd Ruvyra
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile demo up -d --build
```

Open http://localhost:8080 in two tabs and join the same room. If it doesn't work, see [Troubleshooting](README.md#troubleshooting).

On Windows, run the commands in this guide from Git Bash.

## Find your way around

| Path | What is there |
|---|---|
| `cmd/` | The server, the egress (recording) worker and the CLI |
| `pkg/sfu` | Media forwarding: receiving, layer switching, sending |
| `pkg/rtc` | Rooms, participants and peer connections |
| `pkg/service` | HTTP API and the WebSocket endpoint |
| `pkg/protocol` | Message types, and the test fixtures shared by every SDK |
| `egress/` | Recording and streaming pipelines |
| `sdks/` | Go, JavaScript/React, Swift and Kotlin |
| `examples/` | Meeting app, token server and voice assistant |
| `test/` | End-to-end tests with a real server and real clients |

[docs/Architecture.md](docs/Architecture.md) describes how the parts fit together, and [docs/Decision.md](docs/Decision.md) explains why they were built that way. You only need the sections about the part you are changing.

## Test your change

These commands run in Docker, so you don't need Go or Node installed. Run the ones for the parts you changed; CI runs all of them on your pull request.

**Go**

```bash
scripts/dgo.sh test ./pkg/auth/       # one package, while you work
scripts/dgo.sh vet ./...
scripts/dgo.sh test -race ./...       # everything, before you open the pull request
```

With Go 1.26 or newer installed, `make test` and `make lint` do the same natively.

**JavaScript and React SDKs**

```bash
scripts/dnode.sh install
scripts/dnode.sh typecheck
scripts/dnode.sh test
scripts/dnode.sh build
```

**Meeting app** (build the SDKs first)

```bash
scripts/dnode.sh -C ../../examples/react-meet install
scripts/dnode.sh -C ../../examples/react-meet build
```

**Swift and Kotlin:** see [sdks/swift/README.md](sdks/swift/README.md) and [sdks/kotlin/README.md](sdks/kotlin/README.md).

Browser, recording and load tests have their own commands in [AGENT.md](AGENT.md#commands).

## Open a pull request

1. Fork the repository and create a branch.
2. Keep the pull request to one change.
3. Add a test that fails without your change. If that isn't practical, describe how you checked it.
4. Format Go code with `gofmt`.
5. Write commit messages as [Conventional Commits](https://www.conventionalcommits.org), for example `fix(sfu): ...` or `docs: ...`.
6. In the description, say what changed and why, and link the issue. Add a screenshot for visible UI changes.

Some changes need a little more:

- **Protocol messages** need a Go type, a TypeScript type, a row in Architecture §5 and a fixture in `pkg/protocol/testdata`. Adding fields is fine; renaming or removing them breaks existing clients.
- **API, configuration or architecture** changes update the matching document in the same pull request.
- **Design trade-offs** get a short entry in `docs/Decision.md`.

The full coding rules are in [docs/Rules.md](docs/Rules.md). Maintainers keep `docs/Tasks.md` and `docs/Memory.md` up to date, so you can leave those alone.

AI tools are welcome. You are responsible for what you submit, so read it, test it and be ready to explain it.

## Report a bug

Open an issue with:

- what you did, what you expected and what happened;
- the commit you ran (`git rev-parse --short HEAD`);
- your operating system, browser and network setup (same machine, LAN or internet);
- server logs: `docker logs ruvyra-ruvyra-1`.

Remove tokens, API keys and stream keys from logs before you post them.

## Report a security problem

Please don't open a public issue. Use [private vulnerability reporting](https://github.com/sonambharti/Ruvyra/security/advisories/new) on GitHub.

## License

Contributions are licensed under [Apache 2.0](LICENSE), like the rest of the project.
