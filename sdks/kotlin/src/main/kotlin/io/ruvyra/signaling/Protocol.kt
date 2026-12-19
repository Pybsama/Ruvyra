// Wire types of the client protocol (docs/Architecture.md §5): JSON text
// frames {"type": "...", "payload": {...}} on the /rtc WebSocket.
//
// Enum-like fields are plain strings so a newer server's values don't break
// decoding; unknown fields are ignored and unknown message types decode to
// ServerMessage.Unknown.

package io.ruvyra.signaling

import kotlinx.serialization.KSerializer
import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.JsonElement
import kotlinx.serialization.json.JsonObject
import kotlinx.serialization.json.buildJsonObject
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import kotlinx.serialization.json.put

const val PROTOCOL_VERSION = 1

/** JSON settings for the wire format. */
val RuvyraJson = Json {
    ignoreUnknownKeys = true
    explicitNulls = false
    encodeDefaults = true
}

// ---- shared objects (§5.2) ----

@Serializable
data class RoomInfo(
    val sid: String,
    val name: String,
    val metadata: String = "",
    @SerialName("creation_time") val creationTime: Long = 0,
    @SerialName("empty_timeout") val emptyTimeout: Int = 0,
    @SerialName("departure_timeout") val departureTimeout: Int = 0,
    @SerialName("max_participants") val maxParticipants: Int = 0,
    @SerialName("num_participants") val numParticipants: Int = 0,
    @SerialName("num_publishers") val numPublishers: Int = 0,
    @SerialName("active_recording") val activeRecording: Boolean = false,
)

@Serializable
data class ParticipantPermission(
    @SerialName("can_subscribe") val canSubscribe: Boolean = false,
    @SerialName("can_publish") val canPublish: Boolean = false,
    @SerialName("can_publish_data") val canPublishData: Boolean = false,
    @SerialName("can_publish_sources") val canPublishSources: List<String>? = null,
    @SerialName("can_update_metadata") val canUpdateMetadata: Boolean = false,
    val hidden: Boolean = false,
    val recorder: Boolean = false,
    val agent: Boolean = false,
)

@Serializable
data class SimulcastLayer(
    val quality: String,
    val width: Int,
    val height: Int,
    val bitrate: Int,
    val rid: String? = null,
)

@Serializable
data class TrackInfo(
    val sid: String,
    val type: String,
    val source: String = "unknown",
    val name: String = "",
    @SerialName("mime_type") val mimeType: String = "",
    val mid: String = "",
    val muted: Boolean = false,
    val width: Int = 0,
    val height: Int = 0,
    val simulcast: Boolean = false,
    @SerialName("disable_dtx") val disableDtx: Boolean = false,
    val stereo: Boolean = false,
    val encryption: String? = null,
    val layers: List<SimulcastLayer>? = null,
)

@Serializable
data class ParticipantInfo(
    val sid: String,
    val identity: String,
    val name: String = "",
    val metadata: String = "",
    val attributes: Map<String, String>? = null,
    val state: String = "active",
    val kind: String = "standard",
    @SerialName("joined_at") val joinedAt: Long = 0,
    @SerialName("is_publisher") val isPublisher: Boolean = false,
    val permission: ParticipantPermission? = null,
    val tracks: List<TrackInfo>? = null,
    /** Grows with every snapshot; see [ParticipantStore]. 0/absent: unversioned server. */
    val version: Long? = null,
)

@Serializable
data class SessionDescription(val type: String, val sdp: String)

@Serializable
data class IceCandidate(
    val candidate: String,
    @SerialName("sdp_mid") val sdpMid: String? = null,
    @SerialName("sdp_mline_index") val sdpMLineIndex: Int? = null,
    @SerialName("username_fragment") val usernameFragment: String? = null,
)

@Serializable
data class IceServer(val urls: List<String>, val username: String? = null, val credential: String? = null)

@Serializable
data class ServerInfo(
    val version: String = "",
    val protocol: Int = 0,
    @SerialName("node_id") val nodeId: String = "",
    val region: String? = null,
)

@Serializable
data class ClientConfiguration(
    @SerialName("force_relay") val forceRelay: Boolean? = null,
    @SerialName("disable_dynacast") val disableDynacast: Boolean? = null,
)

// ---- client → server (§5.3) ----

@Serializable
data class TrickleRequest(val candidate: IceCandidate, val target: String, val final: Boolean? = null)

@Serializable
data class AddTrackRequest(
    val cid: String,
    val name: String,
    val type: String,
    val source: String,
    val width: Int? = null,
    val height: Int? = null,
    val muted: Boolean? = null,
    @SerialName("disable_dtx") val disableDtx: Boolean? = null,
    val stereo: Boolean? = null,
    val encryption: String? = null,
    val layers: List<SimulcastLayer>? = null,
    val sid: String? = null,
)

@Serializable
data class MuteRequest(val sid: String, val muted: Boolean)

@Serializable
data class SubscriptionRequest(@SerialName("track_sids") val trackSids: List<String>, val subscribe: Boolean)

@Serializable
data class TrackSettingRequest(
    @SerialName("track_sids") val trackSids: List<String>,
    val disabled: Boolean? = null,
    val quality: String? = null,
    val width: Int? = null,
    val height: Int? = null,
    val fps: Int? = null,
)

@Serializable
data class UpdateMetadataRequest(val metadata: String? = null, val name: String? = null, val attributes: Map<String, String>? = null)

@Serializable
data class UpdateLayersRequest(@SerialName("track_sid") val trackSid: String, val layers: List<SimulcastLayer>)

@Serializable
data class TrackPermission(
    @SerialName("participant_identity") val participantIdentity: String,
    @SerialName("all_tracks") val allTracks: Boolean,
    @SerialName("track_sids") val trackSids: List<String>? = null,
)

@Serializable
data class SubscriptionPermissionRequest(
    @SerialName("all_participants") val allParticipants: Boolean,
    @SerialName("track_permissions") val trackPermissions: List<TrackPermission>? = null,
)

@Serializable
data class LeaveRequest(val reason: String, val action: String? = null, @SerialName("can_reconnect") val canReconnect: Boolean? = null)

@Serializable
data class Ping(val timestamp: Long, val rtt: Long? = null)

// ---- server → client (§5.4) ----

@Serializable
data class JoinResponse(
    val room: RoomInfo,
    val participant: ParticipantInfo,
    @SerialName("other_participants") val otherParticipants: List<ParticipantInfo>? = null,
    @SerialName("server_info") val serverInfo: ServerInfo = ServerInfo(),
    @SerialName("ice_servers") val iceServers: List<IceServer>? = null,
    @SerialName("subscriber_primary") val subscriberPrimary: Boolean = true,
    @SerialName("ping_interval") val pingInterval: Int = 10,
    @SerialName("ping_timeout") val pingTimeout: Int = 20,
    @SerialName("client_configuration") val clientConfiguration: ClientConfiguration? = null,
)

@Serializable data class ParticipantUpdate(val participants: List<ParticipantInfo> = emptyList())
@Serializable data class TrackPublishedResponse(val cid: String, val track: TrackInfo)
@Serializable data class TrackUnpublishedResponse(@SerialName("track_sid") val trackSid: String)
@Serializable data class SpeakerInfo(val sid: String, val level: Double, val active: Boolean)
@Serializable data class SpeakersChanged(val speakers: List<SpeakerInfo> = emptyList())
@Serializable data class ConnectionQualityInfo(@SerialName("participant_sid") val participantSid: String, val quality: String, val score: Double = 0.0)
@Serializable data class ConnectionQualityUpdate(val updates: List<ConnectionQualityInfo> = emptyList())
@Serializable data class StreamStateInfo(@SerialName("participant_sid") val participantSid: String, @SerialName("track_sid") val trackSid: String, val state: String)
@Serializable data class StreamStateUpdate(@SerialName("stream_states") val streamStates: List<StreamStateInfo> = emptyList())
@Serializable data class SubscribedQuality(val quality: String, val enabled: Boolean)
@Serializable data class SubscribedQualityUpdate(@SerialName("track_sid") val trackSid: String, @SerialName("subscribed_qualities") val subscribedQualities: List<SubscribedQuality> = emptyList())
@Serializable data class RoomUpdate(val room: RoomInfo)
@Serializable data class SubscriptionResponse(@SerialName("track_sid") val trackSid: String, val error: String = "")
@Serializable data class SubscriptionPermissionUpdate(@SerialName("participant_sid") val participantSid: String, @SerialName("track_sid") val trackSid: String, val allowed: Boolean)
@Serializable data class RefreshToken(val token: String)
@Serializable data class RequestResponse(@SerialName("request_id") val requestId: String? = null, val reason: String, val message: String? = null)
@Serializable data class Pong(val timestamp: Long, @SerialName("last_ping_timestamp") val lastPingTimestamp: Long)

// ---- envelopes ----

/** A message to the server. [encode] gives the JSON text frame. */
sealed class ClientMessage(val type: String) {
    data class Offer(val sd: SessionDescription) : ClientMessage("offer")
    data class Answer(val sd: SessionDescription) : ClientMessage("answer")
    data class Trickle(val req: TrickleRequest) : ClientMessage("trickle")
    data class AddTrack(val req: AddTrackRequest) : ClientMessage("add_track")
    data class Mute(val req: MuteRequest) : ClientMessage("mute")
    data class Subscription(val req: SubscriptionRequest) : ClientMessage("subscription")
    data class TrackSetting(val req: TrackSettingRequest) : ClientMessage("track_setting")
    data class UpdateMetadata(val req: UpdateMetadataRequest) : ClientMessage("update_metadata")
    data class UpdateLayers(val req: UpdateLayersRequest) : ClientMessage("update_layers")
    data class SubscriptionPermission(val req: SubscriptionPermissionRequest) : ClientMessage("subscription_permission")
    data class Leave(val req: LeaveRequest) : ClientMessage("leave")
    data class PingMsg(val req: Ping) : ClientMessage("ping")

    fun encode(): String {
        val payload: JsonElement = when (this) {
            is Offer -> enc(SessionDescription.serializer(), sd)
            is Answer -> enc(SessionDescription.serializer(), sd)
            is Trickle -> enc(TrickleRequest.serializer(), req)
            is AddTrack -> enc(AddTrackRequest.serializer(), req)
            is Mute -> enc(MuteRequest.serializer(), req)
            is Subscription -> enc(SubscriptionRequest.serializer(), req)
            is TrackSetting -> enc(TrackSettingRequest.serializer(), req)
            is UpdateMetadata -> enc(UpdateMetadataRequest.serializer(), req)
            is UpdateLayers -> enc(UpdateLayersRequest.serializer(), req)
            is SubscriptionPermission -> enc(SubscriptionPermissionRequest.serializer(), req)
            is Leave -> enc(LeaveRequest.serializer(), req)
            is PingMsg -> enc(Ping.serializer(), req)
        }
        return buildJsonObject {
            put("type", type)
            put("payload", payload)
        }.toString()
    }

    private fun <T> enc(s: KSerializer<T>, v: T): JsonElement = RuvyraJson.encodeToJsonElement(s, v)
}

/** A message from the server. */
sealed class ServerMessage {
    data class Join(val join: JoinResponse) : ServerMessage()
    data class Answer(val sd: SessionDescription) : ServerMessage()
    data class Offer(val sd: SessionDescription) : ServerMessage()
    data class Trickle(val req: TrickleRequest) : ServerMessage()
    data class Update(val update: ParticipantUpdate) : ServerMessage()
    data class TrackPublished(val res: TrackPublishedResponse) : ServerMessage()
    data class TrackUnpublished(val res: TrackUnpublishedResponse) : ServerMessage()
    data class Mute(val req: MuteRequest) : ServerMessage()
    data class Speakers(val speakers: SpeakersChanged) : ServerMessage()
    data class Quality(val update: ConnectionQualityUpdate) : ServerMessage()
    data class StreamState(val update: StreamStateUpdate) : ServerMessage()
    data class SubscribedQualities(val update: SubscribedQualityUpdate) : ServerMessage()
    data class Room(val update: RoomUpdate) : ServerMessage()
    data class SubscriptionResult(val res: SubscriptionResponse) : ServerMessage()
    data class PermissionUpdate(val update: SubscriptionPermissionUpdate) : ServerMessage()
    data class Refresh(val token: RefreshToken) : ServerMessage()
    data class Request(val res: RequestResponse) : ServerMessage()
    data class Leave(val req: LeaveRequest) : ServerMessage()
    data class PongMsg(val pong: Pong) : ServerMessage()
    /** A message type this SDK doesn't know (forward compatibility). */
    data class Unknown(val type: String) : ServerMessage()

    companion object {
        /** Decodes a server text frame; throws on malformed JSON or payloads. */
        fun decode(text: String): ServerMessage {
            val env = RuvyraJson.parseToJsonElement(text).jsonObject
            val type = env["type"]?.jsonPrimitive?.content ?: throw IllegalArgumentException("message without type")
            val payload = env["payload"] ?: JsonObject(emptyMap())
            fun <T> p(s: KSerializer<T>): T = RuvyraJson.decodeFromJsonElement(s, payload)
            return when (type) {
                "join" -> Join(p(JoinResponse.serializer()))
                "answer" -> Answer(p(SessionDescription.serializer()))
                "offer" -> Offer(p(SessionDescription.serializer()))
                "trickle" -> Trickle(p(TrickleRequest.serializer()))
                "update" -> Update(p(ParticipantUpdate.serializer()))
                "track_published" -> TrackPublished(p(TrackPublishedResponse.serializer()))
                "track_unpublished" -> TrackUnpublished(p(TrackUnpublishedResponse.serializer()))
                "mute" -> Mute(p(MuteRequest.serializer()))
                "speakers_changed" -> Speakers(p(SpeakersChanged.serializer()))
                "connection_quality" -> Quality(p(ConnectionQualityUpdate.serializer()))
                "stream_state_update" -> StreamState(p(StreamStateUpdate.serializer()))
                "subscribed_quality_update" -> SubscribedQualities(p(SubscribedQualityUpdate.serializer()))
                "room_update" -> Room(p(RoomUpdate.serializer()))
                "subscription_response" -> SubscriptionResult(p(SubscriptionResponse.serializer()))
                "subscription_permission_update" -> PermissionUpdate(p(SubscriptionPermissionUpdate.serializer()))
                "refresh_token" -> Refresh(p(RefreshToken.serializer()))
                "request_response" -> Request(p(RequestResponse.serializer()))
                "leave" -> Leave(p(LeaveRequest.serializer()))
                "pong" -> PongMsg(p(Pong.serializer()))
                else -> Unknown(type)
            }
        }
    }
}
