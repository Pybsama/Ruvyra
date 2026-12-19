# Ruvyra

**Connect. Converse. Collaborate.**

Open-source, self-hostable real-time video, audio and data platform: a scalable Go SFU (Pion WebRTC) with recording and streaming, AI agents, end-to-end encryption, and SDKs for web/React, iOS, Android and Go.

> Status: early development. See [docs/Tasks.md](docs/Tasks.md) for progress.

## Quick start

You need Docker. Replace `<LAN-IP>` with this machine's LAN address (see [Try it](#try-it-calls-in-the-browser) for how to find it):

```bash
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile demo up -d --build
```

Open http://localhost:8080 in two browser tabs and join the same room. (Other devices need HTTPS for camera access; see [Try it](#try-it-calls-in-the-browser).) This setup uses the development keys (`devkey` / `secret`), so keep it off the internet. To run Ruvyra for real users, follow [docs/Deployment.md](docs/Deployment.md).

## Documentation

- [Deployment guide](docs/Deployment.md): TLS, TURN, several servers, monitoring
- [API reference](docs/API.md): access tokens, Server API, webhooks
- [Product requirements](docs/PRD.md)
- [Architecture & protocol spec](docs/Architecture.md)
- [Decision log](docs/Decision.md)
- [Security](docs/Security.md)
- [Engineering rules](docs/Rules.md)
- [Contributing](CONTRIBUTING.md): setup, tests, pull requests

## Development

```bash
make run-dev          # start a dev server (API key: devkey / secret)
make test             # go test -race ./...
scripts/dgo.sh test ./...   # same, inside the golang:1.26 container
```

## Try it: calls in the browser

The dev server includes a test page at `/dev/` that joins a room with your camera and microphone. It uses the development keys (`devkey` / `secret`). Never expose it to the internet.

### 1. Start the server with Docker

1. Find this machine's LAN IP:
   - Windows: `ipconfig`, then the IPv4 address of your Wi-Fi/Ethernet adapter.
   - macOS/Linux: `ipconfig getifaddr en0` or `hostname -I`.

   It looks like `192.168.1.10`.
2. Start the stack and pass that IP as `RUVYRA_NODE_IP`:
   ```bash
   RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml up -d --build
   ```
   On PowerShell, set it first with `$env:RUVYRA_NODE_IP="<LAN-IP>"`, then run the same command without the prefix.

   Use the LAN IP, not `127.0.0.1`. Browsers send media from the network adapter and cannot reach a loopback address, so the call connects but no audio or video arrives.
3. Check the server is up: `http://localhost:7880/` shows `Ruvyra OK`.

If your LAN IP changes (another Wi-Fi network, router restart), run step 2 again with the new IP.

### 2. Two users on the same computer

The page has two fields: **Room name** (everyone who enters the same name is in the same call) and **Your name** (shown on your tile; must be unique within the room).

1. Open `http://localhost:7880/dev/` in Chrome. Keep **Room name** `demo`, enter **Your name**, click **Join call**, and allow camera and microphone.
2. Open the same URL in a second window, enter the same room and a different name, and click **Join call**.
3. Each window shows its own tile `(you)` and the other user's, and a count such as *"2 in call"*. Chat messages appear in both, and **Mute mic** silences you for the other user. Use headphones to avoid echo.

You can prefill both fields with a link: `http://localhost:7880/dev/?room=standup&name=alice`. Send `http://<LAN-IP>:7880/dev/?room=standup` to others on your network and each person enters their own name.

A webcam can usually be used by only one browser at a time. The second window or browser may join with **mic only** or as a **viewer**, shown as a black tile; the status line says why. For two cameras, use a phone (below) or a second camera device.

### 3. Join from a phone

1. Connect the phone to the **same Wi-Fi** as the computer. Mobile data and guest networks will not work.
2. Open `http://<LAN-IP>:7880/dev/` and tap **Join call**.

The phone now joins as a **viewer**: it sees and hears the computer, and chat works. Browsers allow camera and microphone only on HTTPS or `localhost`, so the status line says *"viewer only: camera/mic need HTTPS or localhost"*.

**To send the phone's camera and mic (Android, Chrome):**

1. Open the **Chrome app** itself, not an in-app browser opened from a link.
2. Go to `chrome://flags/#unsafely-treat-insecure-origin-as-secure`.
3. Under **Insecure origins treated as secure**, enter `http://<LAN-IP>:7880` and set the dropdown to **Enabled**.
4. Tap **Relaunch**.
5. Open `http://<LAN-IP>:7880/dev/` again, tap **Join call**, and allow **Camera** and **Microphone**.

If Chrome doesn't ask for permission, allow Camera and Microphone in two places:
- the site settings (the icon left of the address);
- Android Settings → Apps → Chrome → Permissions.

Other Android browsers (Samsung Internet, Firefox, Brave) and iPhones have no such setting. They need the page served over HTTPS.

### 4. More than two people, and several calls at once

- **Group call:** open more windows or devices with the same **Room name**. Each new person appears as a tile for everyone and the *"N in call"* count goes up. A green outline marks who is speaking.
- **Separate calls at the same time:** use different room names, such as `team-a` and `team-b`. Calls are isolated: people only see and hear others in their own room.
- If someone joins with a name already in the room, they replace the earlier session with that name. Use distinct names.

### 5. The meeting app (React example)

A complete meeting app (`examples/react-meet`) with a lobby, video grid, speaker highlight, chat, screen sharing and an end-to-end encryption switch. Run it next to the dev server with the `demo` profile:

```bash
RUVYRA_NODE_IP=<your LAN IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile demo up -d --build
```

Open **http://localhost:8080**, enter a name and a room, and click **Join**. Open a second tab (or another browser) with the same room to meet yourself; **Copy link** gives the URL to share. Tick **End-to-end encryption** and use the same passphrase on every device to encrypt the call.

When the voice assistant runs too (section 6), the call shows **Invite assistant**. The assistant joins as a participant you can talk to, and what you and it say appears in the chat panel in grey italics. It isn't offered in encrypted calls, because it couldn't hear anyone.

The app gets its join tokens from `examples/token-server`, which hands one to anyone who asks. Put your own login in front of it before using it for real.

### 6. Everything at once: calls, the voice assistant and recording

One command starts the server, Redis, the meeting app, the voice assistant (AI agent) and the recorder (egress worker), with dev keys.

1. Get an OpenAI API key with Realtime access and put it in `deploy/.env` (copy `deploy/.env.example`; never commit `.env`):
   ```
   OPENAI_API_KEY=sk-...
   ```
2. Start everything (use your LAN IP as in step 1):
   ```bash
   RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml \
     --profile demo --profile agents --profile egress up -d --build
   ```
   The first build takes a few minutes (the recorder image includes Chromium and ffmpeg). Pass `RUVYRA_NODE_IP` on **every** `docker compose up`, even for one service: compose recreates the server if its settings change.
3. Check the workers registered:
   ```bash
   docker compose -f deploy/docker-compose.yml logs voice-agent egress | grep registered
   ```

| What | Where |
|---|---|
| Meeting app | http://localhost:8080 |
| Server (API, WebSocket, `/dev/` test page) | http://localhost:7880 |
| Recordings | `deploy/recordings/` |

Then:

1. **Call:** open http://localhost:8080 in two tabs with the same room.
2. **Talk to the assistant:** click **Invite assistant**, wait for the *Assistant* tile, then speak. It answers by voice; you can interrupt it. Transcripts appear in the chat panel. When the person it is talking to leaves, it leaves too.
3. **Record the call:** `ruvyra egress start -room <room> -file '{room_name}-{time}.mp4'`, then `ruvyra egress stop EG_...` (CLI setup under *Command-line tool*). The MP4 appears in `deploy/recordings/`.
4. **Send the assistant from the CLI** instead of the button: `ruvyra dispatch create -room <room> -agent voice-assistant`. A token made with `ruvyra token create -room <room> -identity alice -agent voice-assistant` brings the assistant when alice's join creates the room.

Check the agent path without a browser (a Go client joins a fresh room and dispatches the agent; add `-expect-voice` to also wait for its audio):
```bash
scripts/dgo.sh test -tags live -run TestLiveAgentDispatch ./test/ -args -url=http://<LAN-IP>:7880
```

Stop everything with the same profiles: `docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile demo --profile agents --profile egress down`.

### Troubleshooting

| Symptom | Fix |
|---|---|
| Phone can't open the page | Same Wi-Fi as the computer? Correct LAN IP? Allow Docker through the OS firewall for your network. |
| Joined, but the other user's tile stays black | That user isn't sending video: check their status line (camera held by another app, or viewer only). |
| No media at all, "peer connection failed" in the server logs | The server was started without `RUVYRA_NODE_IP` or with an old IP. Repeat step 1. |
| Status says "mic only" or "device in use" | Close other tabs or apps using the camera, then **Leave** and **Join call** again. |
| **Invite assistant** missing | The app only offers it with the `demo` profile (it needs `RUVYRA_API_URL`) and never in encrypted calls. |
| The assistant joins and leaves at once | `docker compose logs voice-agent`: usually a missing or invalid `OPENAI_API_KEY` ("job failed ... client secret: HTTP 401"). |

Server logs: `docker logs -f ruvyra-ruvyra-1`.

To check media end to end without a browser (two Go clients exchange audio and a data message):
```bash
scripts/dgo.sh test -tags live -run TestLive ./test/ -args -url=http://<LAN-IP>:7880
```

## Command-line tool

`ruvyra` manages a running server. Set the connection once, or pass `-url`, `-api-key` and `-api-secret` to each command (the defaults match `--dev` mode on localhost):

```bash
export RUVYRA_URL=http://<LAN-IP>:7880 RUVYRA_API_KEY=devkey RUVYRA_API_SECRET=secret
alias ruvyra='scripts/dgo.sh run ./cmd/cli'   # this machine runs Go binaries in Docker
```

| Task | Command |
|---|---|
| Token for a user to join | `ruvyra token create -room standup -identity alice -name Alice` |
| Viewer-only token | `ruvyra token create -room standup -identity bob -can-publish=false` |
| List calls | `ruvyra room list` (add `-json` for JSON) |
| Create / close a call | `ruvyra room create standup -max-participants 10` / `ruvyra room delete standup` |
| Who is in a call | `ruvyra participant list -room standup` (shows track IDs) |
| Remove someone | `ruvyra participant remove -room standup -identity bob` |
| Mute someone's track | `ruvyra participant mute -room standup -identity bob -track TR_xxx` (`-unmute` asks their app to unmute) |
| Recording / streaming | `ruvyra egress start -room standup -file 'rec/{room_name}-{time}.mp4'` (needs an egress worker, see below) |
| Send an AI agent into a call | `ruvyra dispatch create -room standup -agent voice-assistant` (`dispatch list` / `dispatch delete`) |
| Token that brings an agent along | `ruvyra token create -room standup -identity alice -agent voice-assistant` |

Run `ruvyra help` for everything, and `ruvyra <command> -h` for a command's flags. With `scripts/dgo.sh`, use `-url http://<LAN-IP>:7880`, not `localhost` (the CLI runs inside a container).

## Recording and live streaming (egress)

Recordings and RTMP streams are made by a separate **egress worker** (`cmd/egress`). It connects to the server, takes jobs, and needs ffmpeg, Chromium, Xvfb and PulseAudio, so run it with Docker:

```bash
# Server + egress worker (dev keys). Recordings land in deploy/recordings/.
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml --profile egress up -d --build
```

With production keys, drop the dev override; the worker reads `RUVYRA_API_KEY` / `RUVYRA_API_SECRET` from `deploy/.env` like the server. Add workers with `--scale egress=3`. Each worker takes jobs up to its CPU count in cost units (whole room 3, one person 2, one track 1).

| What | Command |
|---|---|
| Record the whole call (grid of everyone) | `ruvyra egress start -room standup -file '{room_name}-{time}.mp4'` |
| Speaker layout instead of grid | add `-layout speaker` |
| Stream live to YouTube / Twitch (RTMP) | `ruvyra egress start -room standup -stream rtmp://a.rtmp.youtube.com/live2/<stream key>` |
| Record and stream at once | give both `-file` and `-stream` (`-stream` can be repeated) |
| Record one person | `ruvyra egress start -room standup -identity alice -file 'alice-{time}.mp4'` |
| Record one track as-is (no re-encode) | `ruvyra egress start -room standup -track TR_xxx -file '{track_id}.ogg'` (audio `.ogg`, VP8/VP9 `.webm`, H.264 `.mp4`) |
| See running and finished recordings | `ruvyra egress list` (`-active` for running only) |
| Stop | `ruvyra egress stop EG_xxx` |

Notes:
- A recording ends by itself when the call ends. The call shows `active_recording` to everyone while one runs, and webhooks report `egress_started`, `egress_updated` and `egress_ended`.
- File names can use `{room_name}`, `{room_id}`, `{time}`, `{publisher_identity}`, `{track_id}` and `{track_type}`.
- To upload to S3 or any S3-compatible store (MinIO, R2, ...), put an `s3` block in the request (Go SDK / API), or set `RUVYRA_S3_ENDPOINT`, `_REGION`, `_BUCKET`, `_ACCESS_KEY`, `_SECRET` for the worker. HLS output (`segment_outputs`) uploads segments as they are written.
- Live-stream targets can be added or removed while running (`UpdateStream` in the Go SDK / API) without interrupting the recording.
- Stream keys are never shown: lists, webhooks and logs show `rtmp://host/app/{redacted}`.
- End-to-end encrypted calls can't be recorded as a whole room, and a person publishing encrypted tracks can't be recorded alone: the worker would only see ciphertext.

## AI agents

An agent is a program that joins calls as a participant: a voice assistant, a note taker, a moderator bot. Agents run as **workers** that connect to the server (`/worker`) and get **jobs**: "join room X". `examples/voice-assistant` is a complete one that talks through OpenAI Realtime; write your own with the Go agents SDK:

```go
import "github.com/sonambharti/Ruvyra/sdks/go/agents"

w := agents.NewWorker(agents.WorkerOptions{
	URL: "ws://localhost:7880", APIKey: key, APISecret: secret,
	AgentName: "greeter",
	Entrypoint: func(ctx context.Context, job *agents.JobContext) error {
		room, err := job.Connect(ctx, agents.AutoSubscribeAudioOnly)
		if err != nil {
			return err
		}
		p, err := job.WaitForParticipant(ctx, "") // the first person
		if err != nil {
			return err
		}
		_ = room.WaitDataReady(ctx)
		return room.PublishData([]byte("hello "+p.Name), client.DataOptions{Reliable: true})
		// returning nil keeps the job until the room ends or job.Shutdown is called
	},
})
log.Fatal(w.Run(ctx))
```

A room gets an agent in one of these ways:
- the token of the person whose join creates the room lists it (`room_config.agents`, CLI `token create -agent`), or `CreateRoom` lists it;
- `AgentDispatchService/CreateDispatch` for an open room (Go SDK `NewAgentDispatchClient`, CLI `dispatch create`);
- a worker registered without an agent name joins every new room that has no agents configured.

If no worker is free, the request waits until one connects. If a worker crashes, its jobs move to another worker. Agents don't keep a call open: when only agents are left, the room closes and their jobs end. Run the same worker several times to scale; each takes up to `MaxJobs` rooms.

## Go server SDK

Backends use `github.com/sonambharti/Ruvyra/sdks/go/ruvyra` to create tokens, manage rooms and receive webhooks:

```go
rooms := ruvyra.NewRoomServiceClient("https://ruvyra.example.com", apiKey, apiSecret)
room, err := rooms.CreateRoom(ctx, &ruvyra.CreateRoomRequest{Name: "standup"})
tok, err := ruvyra.JoinToken(apiKey, apiSecret, "standup", "alice", time.Hour) // give this to the browser

hooks := ruvyra.NewWebhookReceiver(map[string]string{apiKey: apiSecret})
http.Handle("/ruvyra/webhook", hooks.Handler(func(ev *ruvyra.WebhookEvent) {
	log.Println(ev.Event, ev.Room.Name)
}))
```

Also `NewEgressClient` (recordings, streams) and `NewAgentDispatchClient` (AI agents). To join a call from Go (send and receive media), use `sdks/go/client`.

## Browser SDK (`@ruvyra/client`)

Web apps join calls with `@ruvyra/client` (in `sdks/js/packages/client`). Get a join token from your backend (Go SDK above, or `ruvyra token create`), then:

```ts
import { Room } from '@ruvyra/client';

const room = new Room();
room.on('trackSubscribed', (track, pub, participant) => {
  document.body.appendChild(track.attach()); // <video> or <audio>
});
room.on('dataReceived', (payload, participant) => console.log(participant?.identity, new TextDecoder().decode(payload)));

await room.connect('https://ruvyra.example.com', token);
await room.localParticipant.setMicrophoneEnabled(true);
await room.localParticipant.setCameraEnabled(true);
await room.localParticipant.publishData('hello');
```

End-to-end encryption (the server only forwards ciphertext):

```ts
import { E2EEManager, KeyProvider, Room } from '@ruvyra/client';

const keys = new KeyProvider();
await keys.setSharedPassphrase('a passphrase shared out of band');
const worker = new Worker(new URL('@ruvyra/client/e2ee-worker', import.meta.url), { type: 'module' });
const room = new Room({ e2ee: new E2EEManager(keys, worker) });
```

Everyone in the room needs the same passphrase; anyone without it sees no video. Chat and data messages are not encrypted.

The SDK reconnects by itself after network drops and when a server is drained. Camera and microphone only work on HTTPS or `localhost`.

React apps can use `@ruvyra/react` (in `sdks/js/packages/react`):

```tsx
import { RuvyraRoom, ControlBar, GridLayout, RoomAudioRenderer, useTracks } from '@ruvyra/react';

function Call() {
  const tracks = useTracks(['camera', 'screen_share'], { withPlaceholders: true });
  return (
    <>
      <GridLayout tracks={tracks} />
      <RoomAudioRenderer />
      <ControlBar />
    </>
  );
}

<RuvyraRoom serverUrl="https://ruvyra.example.com" token={token} audio video>
  <Call />
</RuvyraRoom>;
```

Other hooks: `useParticipants`, `useLocalParticipant`, `useActiveSpeakers`, `useConnectionState`, `useChat`, `useDataChannel`.

To build and test it without a local Node install (everything runs in Docker):

```bash
scripts/dnode.sh install
scripts/dnode.sh test
scripts/dnode.sh -C packages/client build
# Two headless Chrome users against your running server:
NODE_IMAGE=mcr.microsoft.com/playwright:v1.65.2-noble RUVYRA_URL=http://<LAN-IP>:7880 scripts/dnode.sh -C packages/client e2e
```

## Mobile: Swift and Kotlin reference clients

`sdks/swift` (iOS/macOS) and `sdks/kotlin` (Android/JVM) implement the signaling protocol: message types, the join flow, the data packet format and participant state. Media goes through Google's WebRTC library, which you wire up in your app. Each SDK's README walks through it (two PeerConnections, track ids, data channels, reconnecting): [Swift](sdks/swift/README.md), [Kotlin](sdks/kotlin/README.md).

## Load testing: how many calls can a server handle?

`ruvyra load-test` simulates many concurrent calls with synthetic participants, no browsers needed:
- **Publishers** send audio (~48 kbps) and video (default 500 kbps) and receive everyone else in their call.
- **Subscribers** (optional) only receive.

```bash
# 10 calls of 4 people for 1 minute (40 participants)
scripts/dgo.sh run ./cmd/cli load-test -url http://<LAN-IP>:7880 -rooms 10 -publishers 4 -duration 1m

# audio-only calls; webinar-style calls with viewers
scripts/dgo.sh run ./cmd/cli load-test -url http://<LAN-IP>:7880 -rooms 50 -publishers 4 -video=false
scripts/dgo.sh run ./cmd/cli load-test -url http://<LAN-IP>:7880 -rooms 5 -publishers 2 -subscribers 20
```

Run `ruvyra load-test -h` for all flags (`-video-bitrate`, `-ramp`, `-room-prefix`, `-log-level`, ...).

**Reading the report:**

| Line | Meaning |
|---|---|
| `participants` | joined vs total; any join errors are listed. |
| `join latency` | time to connect and receive the join response (p50/p95/max). |
| `tracks` | track subscriptions delivered vs expected. `missing:` lists participants that got fewer tracks. |
| `paused video` | video the server paused because the subscriber's estimated bandwidth was too low (congestion control). Calls continue with degraded video. |
| `first media` | time from join to the first packet of each track. Up to ~2 s is normal: video waits for a keyframe. |
| `media latency` | time from a publisher sending a packet to a subscriber receiving it, through the server (sampled; the generator stamps its send time into the payload). A few ms on a LAN. |
| `received`, `packet loss` | total traffic received by all simulated clients, and loss from RTP sequence gaps. |
| `result` | **PASS**: every participant joined, every track was delivered (or paused by congestion control), loss < 5%, media latency p95 < 1 s. |

Media that queues somewhere shows no loss (sequence numbers have no gaps) but seconds of latency, which is why latency is part of the verdict. To find where it queues, compare `ruvyra_packets_total{direction="in"}` on `/metrics` with what the publishers send (about 50 packets/s per audio track, ~30–60 per video track): if the server receives less, packets are waiting before the server (or in the load generator); if it receives everything, they wait after it.

While it runs, watch the server:
- CPU and memory: `docker stats ruvyra-ruvyra-1`.
- Metrics: `http://localhost:7880/metrics` (rooms, participants, tracks, packets, NACK/PLI counts, bandwidth estimates).

**Profiling the server:** set `RUVYRA_PPROF_PORT=6060` when starting the stack. The port is not published; fetch profiles from a container on the compose network:

```bash
RUVYRA_NODE_IP=<LAN-IP> RUVYRA_PPROF_PORT=6060 docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml up -d ruvyra
docker run --rm --network ruvyra_default -v "$PWD:/out" golang:1.26 \
  curl -s -o /out/cpu.pb.gz "http://ruvyra:6060/debug/pprof/profile?seconds=30"   # during a load test
docker run --rm -v "$PWD:/out" golang:1.26 go tool pprof -top /out/cpu.pb.gz
```

To measure the server without any network in between, run server and load generator in one process over loopback (one room; `-scale-udp-mux` uses the single media port as in production):

```bash
scripts/dgo.sh test -run TestLoadScale -v -timeout 10m -cpuprofile /src/cpu.pb.gz ./test/ \
  -args -scale-publishers=50 -scale-udp-mux        # add -scale-video -scale-subscribers=40 for video
```

**Finding the limit:** increase `-rooms` step by step (10, 20, 40, ...) until the result fails or the server's CPU saturates.

The simulated clients are expensive: each runs a full WebRTC stack, and a simulated video participant costs more CPU than the server spends forwarding its media. If the load generator runs on the same machine as the server, it becomes the bottleneck first. For real capacity numbers, run `load-test` from one or more other machines, splitting the load with a different `-room-prefix` each.

**Reference: everything on one laptop** (8 cores shared by Docker, server and load generator in the same Docker VM):

| Load | Result | Server CPU | Load generator CPU |
|---|---|---|---|
| 10 video calls × 4 (40 participants, 500 kbps) | PASS, 0% loss, some video paused by congestion control | ~1.5 cores | ~2–3 cores |
| 20 video calls × 4 (80 participants) | FAIL: load generator overloaded | ~0.7–1.9 cores | ~4 cores |
| 50 audio calls × 4 (200 participants) | PASS, 0.2% loss | ~2.2 cores | ~2 cores |
| 100 audio calls × 4 (400 participants) | FAIL: load generator overloaded | ~2 cores | ~3 cores |

The server was not the limiting factor in these runs. In the failing runs it dropped no UDP packets, and the losses occurred in the overloaded load generator. (These runs predate the `media latency` check.)

**Reference: a 50-person room** (Task 8.1; the media latency check is what exposed the queuing):

| Setup | Result |
|---|---|
| 50 audio publishers, one process over loopback, one media port | before ADR-030: 1.85M packets in 30 s, latency 8–16 s (all media sent through one socket). After: 3.66M packets (full rate), latency p50 ~2 ms |
| same, one socket per connection (port range) | 3.65M packets, latency p50 1.6 ms |
| 10 video publishers (300 kbps) + 40 viewers, loopback | joins p95 33 ms, latency p50 ~1 ms; congestion control keeps 50–150 of 980 video subscriptions paused, starting late (up to ~30 s) |
| 100 audio participants (25 calls) joining with `-ramp 0` | 100/100 joined, join p95 ~570 ms (~160 ms with `-ramp 10ms`) |

The server costs about 18 µs of CPU per forwarded packet (a 50-person audio room is ~120k packets/s, about 2 cores), mostly Pion's send path and the `sendto` syscall. Through Docker Desktop's LAN path each send costs about 5× more and the path carries only ~15–25k packets/s on the test laptop, so capacity measurements belong on Linux hosts (`network_mode: host`).

## Running more than one server (cluster)

Several Ruvyra servers can share one Redis and act as one service. Each call (room) runs on one server, chosen by load. A user or an API call can reach **any** server: if the call is hosted on another one, the request is passed on to it automatically. Audio and video go directly to the hosting server.

Try a two-server cluster on one machine (stop the single-server stack first, since both use port 7880):

```bash
docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.dev.yml down
RUVYRA_NODE_IP=<LAN-IP> docker compose -f deploy/docker-compose.cluster.yml up -d --build
```

- Server 1: `http://<LAN-IP>:7880/dev/`, server 2: `http://<LAN-IP>:7890/dev/`.
- Open the same room on both, e.g. `http://<LAN-IP>:7880/dev/?room=team&name=alice` and `http://<LAN-IP>:7890/dev/?room=team&name=bob`. Both people are in one call.
- See which server hosts each call: `docker exec ruvyra-cluster-redis-1 redis-cli hgetall ruvyra:room_node`.
- Automated check (one client on each server, audio and data): 
  ```bash
  scripts/dgo.sh test -tags live -run TestLiveCluster ./test/ -args -url=http://<LAN-IP>:7880 -url2=http://<LAN-IP>:7890
  ```
- Load test through either server: `scripts/dgo.sh run ./cmd/cli load-test -url http://<LAN-IP>:7890 -rooms 10 -publishers 3`.
- Stop it: `docker compose -f deploy/docker-compose.cluster.yml down`.

In production, run each server on its own machine with `redis.address` set. Servers need to reach each other on their private network (port 7880). Keep `/internal/*` off the public internet: requests between servers are signed with a secret derived from the API secret (or `internal_secret`).

### Stopping a server without cutting calls (drain)

When a server gets SIGTERM (`docker compose stop`, Kubernetes, `systemctl stop`), it **drains** before exiting:

1. It stops taking new calls: `/readyz` returns 503, so a load balancer stops sending new users, and new rooms are placed on other servers.
2. Calls already running on it continue, and people can still join them.
3. It exits once its last call has ended, or after `shutdown_timeout` (default 30 s), whichever comes first. Any calls still running are then closed, and their apps are told to reconnect; a reconnect is placed on another server.

Send the signal a second time to skip the wait, and a third time to exit immediately. Give the process more time than `shutdown_timeout` before it is killed: the compose files set `stop_grace_period: 45s` (Docker's default is 10 s).

Watch it on the cluster: start a load test, then `docker compose -f deploy/docker-compose.cluster.yml stop node1` and `docker compose -f deploy/docker-compose.cluster.yml logs node1` (look for `draining` and `drain timeout`).

## License

Apache-2.0
