package io.ruvyra.signaling

import java.io.File
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.TimeUnit
import kotlin.test.AfterTest
import kotlin.test.BeforeTest
import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertIs
import kotlin.test.assertNotNull
import kotlin.test.assertTrue
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.flow.toList
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okhttp3.mockwebserver.MockResponse
import okhttp3.mockwebserver.MockWebServer
import org.junit.jupiter.api.Assumptions.assumeTrue

private val joinJson = File(System.getProperty("ruvyra.fixtures") ?: "../../pkg/protocol/testdata", "server/join.json").readText()

/** A fake server end: records what the client sends, lets the test push frames. */
private class FakeServer(val onOpen: (WebSocket) -> Unit = { it.send(joinJson) }) : WebSocketListener() {
    val received = LinkedBlockingQueue<String>()
    val closed = LinkedBlockingQueue<Int>()
    @Volatile var socket: WebSocket? = null

    override fun onOpen(webSocket: WebSocket, response: Response) {
        socket = webSocket
        onOpen(webSocket)
    }

    override fun onMessage(webSocket: WebSocket, text: String) { received.add(text) }
    override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
        closed.add(code)
        webSocket.close(1000, null)
    }
}

class SignalClientTest {
    private lateinit var server: MockWebServer

    @BeforeTest fun start() { server = MockWebServer().apply { start() } }
    @AfterTest fun stop() { server.shutdown() }

    private fun url() = "http://${server.hostName}:${server.port}"

    @Test
    fun joinsAndExchangesMessages() = runBlocking {
        val fake = FakeServer()
        server.enqueue(MockResponse().withWebSocketUpgrade(fake))
        val signal = SignalClient()
        val join = signal.connect(url(), "tok", SignalOptions(autoSubscribe = false))
        assertEquals("alice", join.participant.identity)

        val req = server.takeRequest(5, TimeUnit.SECONDS)!!
        assertEquals("/rtc", req.requestUrl!!.encodedPath)
        assertEquals("tok", req.requestUrl!!.queryParameter("access_token"))
        assertEquals("0", req.requestUrl!!.queryParameter("auto_subscribe"))
        assertEquals("1", req.requestUrl!!.queryParameter("protocol"))

        assertTrue(signal.send(ClientMessage.Mute(MuteRequest("TR_1", true))))
        assertEquals("""{"type":"mute","payload":{"sid":"TR_1","muted":true}}""", fake.received.poll(5, TimeUnit.SECONDS))

        fake.socket!!.send("""{"type":"track_unpublished","payload":{"track_sid":"TR_9"}}""")
        val msg = withTimeout(5000) { signal.messages.first() }
        assertEquals("TR_9", assertIs<ServerMessage.TrackUnpublished>(msg).res.trackSid)

        signal.close()
        assertEquals("""{"type":"leave","payload":{"reason":"client_initiated"}}""", fake.received.poll(5, TimeUnit.SECONDS))
        assertEquals(1000, fake.closed.poll(5, TimeUnit.SECONDS))
        assertTrue(!signal.send(ClientMessage.Mute(MuteRequest("TR_1", false))))
    }

    @Test
    fun messagesCompleteWhenServerCloses() = runBlocking {
        val fake = FakeServer()
        server.enqueue(MockResponse().withWebSocketUpgrade(fake))
        val signal = SignalClient()
        signal.connect(url(), "tok")
        fake.socket!!.send("""{"type":"speakers_changed","payload":{"speakers":[]}}""")
        fake.socket!!.close(1000, "bye")
        val all = withTimeout(5000) { signal.messages.toList() }
        assertEquals(1, all.size)
    }

    @Test
    fun refusedJoinCarriesLeave() = runBlocking {
        server.enqueue(MockResponse().withWebSocketUpgrade(FakeServer { it.send("""{"type":"leave","payload":{"reason":"room_full"}}""") }))
        val e = assertFailsWith<SignalException> { SignalClient().connect(url(), "tok") }
        assertEquals("room_full", e.leave?.reason)
    }

    @Test
    fun rejectedUpgradeHasStatus() = runBlocking {
        server.enqueue(MockResponse().setResponseCode(401).setBody("invalid token"))
        val e = assertFailsWith<SignalException> { SignalClient().connect(url(), "bad") }
        assertEquals(401, e.httpStatus)
    }

    @Test
    fun joinTimeoutClosesSocket() = runBlocking {
        val fake = FakeServer { /* never sends join */ }
        server.enqueue(MockResponse().withWebSocketUpgrade(fake))
        val started = System.currentTimeMillis()
        assertFailsWith<SignalException> { SignalClient().connect(url(), "tok", SignalOptions(joinTimeoutMs = 300)) }
        assertTrue(System.currentTimeMillis() - started < 5000)
    }

    @Test
    fun pingsWithTimestamp() = runBlocking {
        val fake = FakeServer {
            it.send(joinJson.replace("\"ping_interval\":10", "\"ping_interval\":1"))
        }
        server.enqueue(MockResponse().withWebSocketUpgrade(fake))
        val signal = SignalClient()
        signal.connect(url(), "tok")
        val ping = fake.received.poll(5, TimeUnit.SECONDS)
        assertNotNull(ping)
        assertTrue(ping.startsWith("""{"type":"ping","payload":{"timestamp":"""), ping)
        signal.close(sendLeave = false)
    }
}

/** Joins a running server; skipped unless RUVYRA_URL and RUVYRA_TOKEN are set. */
class LiveTest {
    @Test
    fun joinRunningServer() = runBlocking {
        val url = System.getenv("RUVYRA_URL").orEmpty()
        val token = System.getenv("RUVYRA_TOKEN").orEmpty()
        assumeTrue(url.isNotEmpty() && token.isNotEmpty(), "set RUVYRA_URL and RUVYRA_TOKEN")
        val signal = SignalClient()
        val join = signal.connect(url, token)
        assertTrue(join.participant.sid.startsWith("PA_"))
        assertTrue((join.participant.version ?: 0) > 0)
        assertEquals(PROTOCOL_VERSION, join.serverInfo.protocol)

        val store = ParticipantStore()
        store.applyJoin(join, newSession = true)
        signal.send(ClientMessage.UpdateMetadata(UpdateMetadataRequest(name = "Kotlin test")))
        // Our own update comes back with a higher version (other snapshots, e.g. joined → active,
        // may arrive first), or request_response if not allowed.
        val reply = withTimeout(10_000) {
            signal.messages.first {
                if (it is ServerMessage.Update) it.update.participants.forEach { info -> store.apply(info) }
                it is ServerMessage.Request || store.local?.name == "Kotlin test"
            }
        }
        if (reply is ServerMessage.Update) assertTrue(store.local!!.version!! > join.participant.version!!)
        signal.close()
    }

    @Test
    fun refusedTokenRunningServer() = runBlocking {
        val url = System.getenv("RUVYRA_URL").orEmpty()
        assumeTrue(url.isNotEmpty(), "set RUVYRA_URL")
        val e = assertFailsWith<SignalException> { SignalClient().connect(url, "not-a-token") }
        assertEquals(401, e.httpStatus)
    }
}
