package io.ruvyra.signaling

import java.io.File
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertIs
import kotlin.test.assertTrue
import kotlinx.serialization.json.JsonElement

private val fixtures = File(System.getProperty("ruvyra.fixtures") ?: "../../pkg/protocol/testdata")

private fun fixture(path: String) = File(fixtures, path).readText()
private fun json(s: String): JsonElement = RuvyraJson.parseToJsonElement(s)

class ProtocolTest {
    @Test
    fun decodesEveryServerFixture() {
        val files = File(fixtures, "server").listFiles { f -> f.extension == "json" }!!.sortedBy { it.name }
        assertTrue(files.size >= 9)
        for (f in files) {
            val msg = ServerMessage.decode(f.readText())
            assertTrue(msg !is ServerMessage.Unknown, "${f.name} decoded as unknown")
        }
    }

    @Test
    fun joinFixtureFields() {
        val join = assertIs<ServerMessage.Join>(ServerMessage.decode(fixture("server/join.json"))).join
        assertEquals("demo", join.room.name)
        assertEquals("alice", join.participant.identity)
        assertEquals(1L, join.participant.version)
        assertEquals(true, join.participant.permission?.canPublish)
        val bob = join.otherParticipants!!.single()
        assertEquals("agent", bob.kind)
        assertEquals(mapOf("k" to "v"), bob.attributes)
        assertEquals(null, bob.version)
        assertEquals("audio/opus", bob.tracks!!.single().mimeType)
        assertEquals(1, join.serverInfo.protocol)
        assertEquals("1733660000:PA_abc123def456", join.iceServers!!.single().username)
        assertEquals(10, join.pingInterval)
    }

    @Test
    fun otherServerFixtures() {
        val upd = assertIs<ServerMessage.Update>(ServerMessage.decode(fixture("server/update.json"))).update
        assertEquals("disconnected", upd.participants.single().state)
        assertEquals(7L, upd.participants.single().version)
        val pong = assertIs<ServerMessage.PongMsg>(ServerMessage.decode(fixture("server/pong.json"))).pong
        assertEquals(1733650000000, pong.lastPingTimestamp)
        val q = assertIs<ServerMessage.SubscribedQualities>(ServerMessage.decode(fixture("server/subscribed_quality_update.json"))).update
        assertEquals(listOf(true, false, false), q.subscribedQualities.map { it.enabled })
        val leave = assertIs<ServerMessage.Leave>(ServerMessage.decode(fixture("server/leave.json"))).req
        assertEquals("disconnect", leave.action)
    }

    @Test
    fun encodesClientFixturesExactly() {
        val cases = mapOf(
            "add_track" to ClientMessage.AddTrack(
                AddTrackRequest(
                    cid = "c1a2b3", name = "camera", type = "video", source = "camera", width = 1280, height = 720, encryption = "gcm",
                    layers = listOf(
                        SimulcastLayer("low", 320, 180, 150000, "q"),
                        SimulcastLayer("medium", 640, 360, 500000, "h"),
                        SimulcastLayer("high", 1280, 720, 1700000, "f"),
                    ),
                ),
            ),
            "leave" to ClientMessage.Leave(LeaveRequest("client_initiated")),
            "mute" to ClientMessage.Mute(MuteRequest("TR_abc123def456", true)),
            "offer" to ClientMessage.Offer(SessionDescription("offer", "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\n")),
            "ping" to ClientMessage.PingMsg(Ping(1733650000000, 42)),
            "subscription_permission" to ClientMessage.SubscriptionPermission(
                SubscriptionPermissionRequest(false, listOf(TrackPermission("bob", true))),
            ),
            "track_setting" to ClientMessage.TrackSetting(
                TrackSettingRequest(listOf("TR_abc123def456"), quality = "medium", width = 640, height = 360, fps = 30),
            ),
            "trickle" to ClientMessage.Trickle(
                TrickleRequest(
                    IceCandidate("candidate:1 1 udp 2130706431 192.168.1.2 50000 typ host", "0", 0, "abcd"),
                    "publisher",
                ),
            ),
            "update_metadata" to ClientMessage.UpdateMetadata(
                UpdateMetadataRequest("{\"hand\":true}", "Alice", mapOf("role" to "host")),
            ),
        )
        val files = File(fixtures, "client").listFiles { f -> f.extension == "json" }!!.map { it.nameWithoutExtension }.toSet()
        assertEquals(files, cases.keys, "a client fixture has no Kotlin case (or the reverse)")
        for ((name, msg) in cases) {
            assertEquals(json(fixture("client/$name.json")), json(msg.encode()), name)
        }
    }

    @Test
    fun forwardCompatible() {
        val msg = ServerMessage.decode("""{"type":"future_thing","payload":{"x":1}}""")
        assertEquals(ServerMessage.Unknown("future_thing"), msg)
        // Unknown fields and enum values are kept as data, not errors.
        val upd = ServerMessage.decode(
            """{"type":"update","payload":{"participants":[{"sid":"PA_1","identity":"x","state":"hibernating","new_field":[1,2]}]}}""",
        )
        assertEquals("hibernating", assertIs<ServerMessage.Update>(upd).update.participants.single().state)
    }

    @Test
    fun malformedThrows() {
        assertFailsWith<Exception> { ServerMessage.decode("not json") }
        assertFailsWith<Exception> { ServerMessage.decode("""{"payload":{}}""") }
        assertFailsWith<Exception> { ServerMessage.decode("""{"type":"join","payload":{"room":{}}}""") }
    }

    @Test
    fun signalUrlBuilding() {
        val u = signalUrl("https://rtc.example.com/base/", "tok en", SignalOptions(resumeSid = "PA_1"))
        assertTrue(u.startsWith("wss://rtc.example.com/base/rtc?access_token=tok%20en&protocol=1&sdk=kotlin"), u)
        assertTrue(u.endsWith("&reconnect=1&sid=PA_1"), u)
        assertTrue(signalUrl("ws://10.0.0.2:7880", "t").startsWith("ws://10.0.0.2:7880/rtc?"))
        assertFailsWith<IllegalArgumentException> { signalUrl("ftp://x", "t") }
    }
}

class DataPacketTest {
    @Test
    fun roundTrip() {
        val p = DataPacket(DataPacketKind.CHAT, DataHeader(topic = "chat", destinationIdentities = listOf("bob")), "hi".toByteArray())
        val b = p.encode()
        assertEquals(1, b[0].toInt())
        assertEquals(2, b[1].toInt())
        assertEquals(p, DataPacket.decode(b))
    }

    @Test
    fun emptyHeaderAndBinaryPayload() {
        val raw = byteArrayOf(1, 1, 0, 0, -1, 0, 7)
        val p = DataPacket.decode(raw)
        assertEquals(DataPacketKind.USER, p.kind)
        assertEquals(DataHeader(), p.header)
        assertTrue(byteArrayOf(-1, 0, 7).contentEquals(p.payload))
    }

    @Test
    fun rejectsBadFrames() {
        for (b in listOf(byteArrayOf(1, 1, 0), byteArrayOf(2, 1, 0, 0), byteArrayOf(1, 9, 0, 0), byteArrayOf(1, 1, 0, 5, 1), byteArrayOf(1, 1, 0, 2, 'x'.code.toByte(), 'y'.code.toByte()))) {
            assertFailsWith<DataPacketException> { DataPacket.decode(b) }
        }
    }
}
