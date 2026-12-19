// The /rtc signaling WebSocket (docs/Architecture.md §5.1), on OkHttp.
//
//   val signal = SignalClient()
//   val join = signal.connect(serverUrl, token)          // suspend
//   scope.launch { signal.messages.collect { msg -> ... } }
//   signal.send(ClientMessage.Offer(SessionDescription("offer", sdp)))

package io.ruvyra.signaling

import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.channels.Channel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.receiveAsFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeout
import okhttp3.HttpUrl.Companion.toHttpUrl
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener

data class SignalOptions(
    val autoSubscribe: Boolean = true,
    val adaptiveStream: Boolean = false,
    /** Resume this participant's session (keeps the SID) after a dropped socket. */
    val resumeSid: String? = null,
    val sdk: String = "kotlin",
    val sdkVersion: String = "0.1.0",
    val joinTimeoutMs: Long = 15_000,
)

/** Connecting failed. [leave] is set when the server refused the join; [httpStatus] for a refused upgrade. */
class SignalException(message: String, val leave: LeaveRequest? = null, val httpStatus: Int? = null, cause: Throwable? = null) :
    Exception(message, cause)

/** Builds the /rtc URL from a server URL (http(s):// or ws(s)://). */
fun signalUrl(server: String, token: String, options: SignalOptions = SignalOptions()): String {
    // OkHttp's HttpUrl only parses http(s); map ws(s) to it and back.
    val (scheme, rest) = server.split("://", limit = 2).let { if (it.size == 2) it[0] to it[1] else throw IllegalArgumentException("no scheme in $server") }
    val wsScheme = when (scheme) {
        "http", "ws" -> "ws"
        "https", "wss" -> "wss"
        else -> throw IllegalArgumentException("unsupported scheme $scheme")
    }
    val base = "${if (wsScheme == "wss") "https" else "http"}://$rest".toHttpUrl()
    val b = base.newBuilder().encodedPath(base.encodedPath.trimEnd('/') + "/rtc")
        .addQueryParameter("access_token", token)
        .addQueryParameter("protocol", PROTOCOL_VERSION.toString())
        .addQueryParameter("sdk", options.sdk)
        .addQueryParameter("version", options.sdkVersion)
        .addQueryParameter("auto_subscribe", if (options.autoSubscribe) "1" else "0")
        .addQueryParameter("adaptive_stream", if (options.adaptiveStream) "1" else "0")
    options.resumeSid?.let { b.addQueryParameter("reconnect", "1").addQueryParameter("sid", it) }
    return wsScheme + b.build().toString().removePrefix(if (wsScheme == "wss") "https" else "http")
}

/**
 * One signaling connection. Messages after the join response arrive on
 * [messages] in order; the flow completes when the socket closes.
 */
class SignalClient(private val http: OkHttpClient = OkHttpClient()) {
    private val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)
    private val channel = Channel<ServerMessage>(Channel.UNLIMITED)
    @Volatile private var ws: WebSocket? = null
    @Volatile private var lastMessageAt = System.currentTimeMillis()
    private var pingJob: Job? = null

    /** Server messages after the join response. */
    val messages: Flow<ServerMessage> = channel.receiveAsFlow()

    /** Round-trip time from the last pong, ms. */
    @Volatile var rtt: Long = 0
        private set

    /** Opens the socket and waits for the join response. */
    suspend fun connect(server: String, token: String, options: SignalOptions = SignalOptions()): JoinResponse {
        val joined = CompletableDeferred<JoinResponse>()
        val request = Request.Builder().url(signalUrl(server, token, options).replaceFirst("ws", "http")).build()
        val socket = http.newWebSocket(request, object : WebSocketListener() {
            override fun onMessage(webSocket: WebSocket, text: String) {
                lastMessageAt = System.currentTimeMillis()
                val msg = try { ServerMessage.decode(text) } catch (e: Exception) { return }
                if (!joined.isCompleted) {
                    when (msg) {
                        is ServerMessage.Join -> joined.complete(msg.join)
                        is ServerMessage.Leave -> {
                            joined.completeExceptionally(SignalException("join refused: ${msg.req.reason}", leave = msg.req))
                            webSocket.close(1000, null)
                        }
                        else -> {}
                    }
                    return
                }
                if (msg is ServerMessage.PongMsg) rtt = maxOf(0, System.currentTimeMillis() - msg.pong.lastPingTimestamp)
                channel.trySend(msg)
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                joined.completeExceptionally(
                    SignalException("could not connect: ${response?.code ?: t.message}", httpStatus = response?.code, cause = t),
                )
                finish()
            }

            override fun onClosing(webSocket: WebSocket, code: Int, reason: String) {
                webSocket.close(1000, null)
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                joined.completeExceptionally(SignalException("socket closed before join ($code)"))
                finish()
            }
        })
        ws = socket
        val join = try {
            withTimeout(options.joinTimeoutMs) { joined.await() }
        } catch (e: Exception) {
            socket.cancel()
            finish()
            throw if (e is SignalException) e else SignalException("timed out waiting for the join response", cause = e)
        }
        startPing(join.pingInterval, join.pingTimeout)
        return join
    }

    private fun startPing(intervalSec: Int, timeoutSec: Int) {
        val every = maxOf(1, if (intervalSec == 0) 10 else intervalSec) * 1000L
        val deadline = maxOf(2, if (timeoutSec == 0) 20 else timeoutSec) * 1000L
        pingJob = scope.launch {
            while (isActive) {
                delay(every)
                if (System.currentTimeMillis() - lastMessageAt > deadline) {
                    ws?.cancel() // dead connection; onFailure finishes
                    return@launch
                }
                send(ClientMessage.PingMsg(Ping(System.currentTimeMillis(), rtt)))
            }
        }
    }

    /** Queues a message; false when the socket is closed. */
    fun send(message: ClientMessage): Boolean = ws?.send(message.encode()) ?: false

    /** Closes the socket; sends leave first when [sendLeave] (OkHttp sends queued frames before closing). */
    fun close(sendLeave: Boolean = true) {
        val socket = ws ?: return
        if (sendLeave) socket.send(ClientMessage.Leave(LeaveRequest("client_initiated")).encode())
        socket.close(1000, null)
        finish()
    }

    private fun finish() {
        ws = null
        pingJob?.cancel()
        channel.close()
        scope.cancel()
    }
}
