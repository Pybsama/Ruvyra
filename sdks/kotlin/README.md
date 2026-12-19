# Ruvyra signaling for Kotlin (Android and JVM)

A reference client for the Ruvyra signaling protocol (`docs/Architecture.md` §5). It covers:

- the wire types (`Protocol.kt`);
- the `/rtc` WebSocket client on OkHttp with coroutines (`SignalClient.kt`);
- the data packet codec for the `_reliable` and `_lossy` channels (`DataPacket.kt`);
- participant state with the version rule (`ParticipantStore.kt`).

It does **not** include a media stack. You wire it to Google's WebRTC library (`org.webrtc`, the libwebrtc Android build) as described below. The JS SDK (`sdks/js/packages/client/src/room.ts`) is the full implementation to compare against.

## Build and test

```sh
# from the repo root; Gradle and JDK 21 run in Docker
MSYS_NO_PATHCONV=1 docker run --rm -v "$(pwd -W):/src" -v ruvyra-gradle-cache:/home/gradle/.gradle \
  -v ruvyra-kotlin-build:/src/sdks/kotlin/build -w /src/sdks/kotlin gradle:9-jdk21 \
  gradle test --no-daemon --project-cache-dir /tmp/gradle-project
```

(`$(pwd -W)` is for Git Bash on Windows; use `$(pwd)` elsewhere.)

The tests use the shared fixtures in `pkg/protocol/testdata`. Every server fixture must decode, and every client fixture must be reproduced exactly. Live tests run when `RUVYRA_URL` and `RUVYRA_TOKEN` are set (pass them with `-e`):

```sh
scripts/dgo.sh run ./cmd/cli token create -room demo -identity kt -can-update-metadata
```

## Signaling

```kotlin
val signal = SignalClient()
val join = signal.connect("https://rtc.example.com", token)   // suspends until the join response
val store = ParticipantStore()
store.applyJoin(join, newSession = true)

scope.launch {
    signal.messages.collect { msg ->            // completes when the socket closes
        when (msg) {
            is ServerMessage.Answer -> publisher.setRemoteDescription(msg.sd)
            is ServerMessage.Offer -> answerSubscriber(msg.sd)
            is ServerMessage.Trickle -> addCandidate(msg.req)
            is ServerMessage.Update -> msg.update.participants.forEach { store.apply(it).forEach(::render) }
            is ServerMessage.Leave -> if (msg.req.action == "reconnect") reconnect() else hangUp()
            else -> {}
        }
    }
}
```

When connecting fails, `connect` throws `SignalException`:

- `httpStatus` is set when the upgrade was refused (for example 401 for a bad token);
- `leave` is set when the server refused the join (for example `room_full`).

The client sends `ping` every `ping_interval` seconds. If nothing arrives for `ping_timeout` seconds, it closes the socket. `close()` sends `leave` before closing.

## Media with org.webrtc

Use two PeerConnections, both built with `join.iceServers` (and `iceTransportsType = RELAY` when `clientConfiguration.forceRelay` is set):

1. **Publisher PC (client offers).**
   - Create the data channels `_reliable` (ordered) and `_lossy` (`ordered = false`, `maxRetransmits = 0`) on it. This triggers the first offer.
   - For each track you publish, send `ClientMessage.AddTrack(AddTrackRequest(cid = track.id(), ...))` *before* the offer that carries it. The server matches the track by `cid` == the msid track id.
   - Wait for `track_published` to learn the track SID.
   - For camera simulcast, add encodings with rids `q`, `h` and `f` (1/4, 1/2 and full size) and send the matching `layers`.
   - On `subscribed_quality_update`, set `encoding.active` per quality (dynacast).
2. **Subscriber PC (server offers).**
   - Answer each server `offer` with `ClientMessage.Answer`.
   - In `onAddTrack`, split the stream id on `|` to get `participant_sid|track_sid`, then call `store.resolve(streamId)`. If the participant isn't known yet, park the track until an `update` arrives.
   - The server creates `_reliable` and `_lossy` on this PC, so incoming data arrives in `onDataChannel`. Decode it with `DataPacket.decode` and trust only the header's `participantIdentity`, which the server sets.
3. **ICE candidates.** Send each local candidate as `ClientMessage.Trickle(TrickleRequest(candidate, target = "publisher" | "subscriber"))`, and add remote ones to the PC named by `target`.

### Participant versions

Snapshots can arrive out of order, so `ParticipantStore` keeps the highest `version` and remembers who left. Pass every `update` through it rather than replacing state directly. A server that sends no `version` (0) is treated as unversioned, and every snapshot applies.

### Reconnecting

- **Socket dropped.** Reconnect within 15 s with `SignalOptions(resumeSid = join.participant.sid)`. You get a `join` with the same SID. Call `store.applyJoin(join, newSession = false)` and re-offer on the publisher PC. Use an ICE restart only if that PC isn't connected.
- **Session expired.** The server answers `leave{action:"reconnect"}`, or the resume is refused. Start a new session, call `applyJoin(..., newSession = true)`, and republish your tracks.

### E2EE

Tracks with `encryption = "gcm"` carry AES-GCM-128 frames. The format is in Architecture §5 and ADR-027: the trailer is IV(12) | key_index | 12, and the unencrypted prefix is the GCM additional data. To decrypt, use a `FrameDecryptor` and `FrameEncryptor` with the same key derivation as the JS SDK (`src/e2ee/frame.ts`). This SDK doesn't include them.
