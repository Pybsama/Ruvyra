# Ruvyra signaling for Swift (iOS and macOS)

A reference client for the Ruvyra signaling protocol (`docs/Architecture.md` §5). The package `RuvyraSignaling` covers:

- the wire types (`Protocol.swift`);
- the `/rtc` WebSocket client with async/await (`SignalClient.swift`);
- the data packet codec for the `_reliable` and `_lossy` channels (`DataPacket.swift`);
- participant state with the version rule (`ParticipantStore.swift`).

It does **not** include a media stack. You wire it to Google's WebRTC framework (`WebRTC.framework`, `RTCPeerConnection`) as described below. The JS SDK (`sdks/js/packages/client/src/room.ts`) is the full implementation to compare against.

## Build and test

```sh
# from the repo root; Swift 6.2 on Linux in Docker
MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd -W):/src" -v ruvyra-swift-build:/src/sdks/swift/.build \
  -w /src/sdks/swift swift:6.2 swift test
```

(`$(pwd -W)` is for Git Bash on Windows; use `$(pwd)` elsewhere. On a Mac, run `swift test` directly.)

The tests use the shared fixtures in `pkg/protocol/testdata`. Live tests need `RUVYRA_URL` and `RUVYRA_TOKEN`, and they **skip on Linux**: `URLSessionWebSocketTask` there needs a libcurl built with WebSocket support, which the official Swift images don't have. Run them on macOS.

The transport is pluggable: `SignalClient(factory:)` takes any `WebSocketConnection`, so you can supply another WebSocket library.

## Signaling

```swift
let signal = SignalClient()
let join = try await signal.connect(url: "https://rtc.example.com", token: token)
var store = ParticipantStore()
_ = store.applyJoin(join, newSession: true)

Task {
    for await msg in signal.messages {          // finishes when the socket closes
        switch msg {
        case .answer(let sd): publisher.setRemoteDescription(sd)
        case .offer(let sd): answerSubscriber(sd)
        case .trickle(let t): addCandidate(t)
        case .update(let u): u.participants.forEach { store.apply($0).forEach(render) }
        case .leave(let l): l.action == "reconnect" ? reconnect() : hangUp()
        default: break
        }
    }
}
```

When connecting fails, `connect` throws `SignalError`: `.refused(reason:)` when the server refused the join, `.timeout`, or `.closed`. A refused upgrade (for example 401 for a bad token) surfaces as the transport's error, `URLError` with `URLSessionWebSocketConnection`. The client pings every `ping_interval` seconds. `close()` sends `leave` before closing.

## Media with WebRTC.framework

Use two `RTCPeerConnection`s, both built with `join.iceServers` (and `iceTransportPolicy = .relay` when `clientConfiguration.forceRelay` is set):

1. **Publisher PC (client offers).**
   - Create the data channels `_reliable` (ordered) and `_lossy` (`isOrdered = false`, `maxRetransmits = 0`). This triggers the first offer.
   - For each track, send `.addTrack(AddTrackRequest(cid: track.trackId, ...))` *before* the offer that carries it, then wait for `track_published` to learn the track SID.
   - For camera simulcast, use rids `q`, `h` and `f` (1/4, 1/2 and full size) and send the matching `layers`.
   - On `subscribedQualityUpdate`, toggle `encoding.isActive` (dynacast).
2. **Subscriber PC (server offers).**
   - Answer each server offer with `.answer`.
   - In `didAdd rtpReceiver:streams:`, the stream id is `participant_sid|track_sid`; call `store.resolve(streamId:)`. If the participant isn't known yet, park the track until an `update` arrives.
   - Incoming data arrives on the server-created `_reliable` and `_lossy` channels. Decode it with `DataPacket.decode` and trust only the header's `participantIdentity`, which the server sets.
3. **ICE candidates.** Send each local candidate as `.trickle(TrickleRequest(candidate:target:))` with `"publisher"` or `"subscriber"`, and add remote ones to the PC named by `target`.

### Participant versions

Snapshots can arrive out of order, so `ParticipantStore` keeps the highest `version` and remembers who left. Pass every `update` through it. A server without versions (0 or absent) is always applied.

### Reconnecting

- **Socket dropped.** Reconnect within 15 s with `SignalOptions(resumeSid: join.participant.sid)`. You get a `join` with the same SID. Call `applyJoin(_, newSession: false)` and re-offer on the publisher PC. Use an ICE restart only if that PC isn't connected.
- **Session expired.** The server answers `leave{action:"reconnect"}` or refuses the resume. Start a new session and republish your tracks.

### E2EE

Tracks with `encryption == "gcm"` carry AES-GCM-128 frames (Architecture §5, ADR-027): the trailer is IV(12) | key_index | 12, and the unencrypted prefix is the additional data. Use `RTCFrameCryptor` (or a custom frame transformer) with the JS SDK's key derivation (`src/e2ee/frame.ts`). This package doesn't include it.
