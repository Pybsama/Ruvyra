// Wire types of the client protocol (docs/Architecture.md §5): JSON text
// frames {"type": "...", "payload": {...}} on the /rtc WebSocket.
//
// Enum-like fields are plain strings so a newer server's values don't break
// decoding. Unknown message types decode to `.unknown`.

import Foundation

public let protocolVersion = 1

// MARK: - Shared objects (§5.2)

public struct RoomInfo: Codable, Equatable, Sendable {
    public var sid: String
    public var name: String
    public var metadata: String
    public var creationTime: Int64
    public var emptyTimeout: Int
    public var departureTimeout: Int
    public var maxParticipants: Int
    public var numParticipants: Int
    public var numPublishers: Int
    public var activeRecording: Bool

    enum CodingKeys: String, CodingKey {
        case sid, name, metadata
        case creationTime = "creation_time", emptyTimeout = "empty_timeout", departureTimeout = "departure_timeout"
        case maxParticipants = "max_participants", numParticipants = "num_participants", numPublishers = "num_publishers"
        case activeRecording = "active_recording"
    }
}

public struct ParticipantPermission: Codable, Equatable, Sendable {
    public var canSubscribe: Bool
    public var canPublish: Bool
    public var canPublishData: Bool
    public var canPublishSources: [String]?
    public var canUpdateMetadata: Bool
    public var hidden: Bool
    public var recorder: Bool
    public var agent: Bool

    enum CodingKeys: String, CodingKey {
        case canSubscribe = "can_subscribe", canPublish = "can_publish", canPublishData = "can_publish_data"
        case canPublishSources = "can_publish_sources", canUpdateMetadata = "can_update_metadata"
        case hidden, recorder, agent
    }
}

public struct SimulcastLayer: Codable, Equatable, Sendable {
    public var quality: String // low | medium | high
    public var width: Int
    public var height: Int
    public var bitrate: Int
    public var rid: String?

    public init(quality: String, width: Int, height: Int, bitrate: Int, rid: String? = nil) {
        self.quality = quality; self.width = width; self.height = height; self.bitrate = bitrate; self.rid = rid
    }
}

public struct TrackInfo: Codable, Equatable, Sendable {
    public var sid: String
    public var type: String // audio | video | data
    public var source: String // camera | microphone | screen_share | screen_share_audio | unknown
    public var name: String
    public var mimeType: String
    public var mid: String
    public var muted: Bool
    public var width: Int
    public var height: Int
    public var simulcast: Bool
    public var disableDtx: Bool
    public var stereo: Bool
    public var encryption: String? // none | gcm | custom
    public var layers: [SimulcastLayer]?

    enum CodingKeys: String, CodingKey {
        case sid, type, source, name, mid, muted, width, height, simulcast, stereo, encryption, layers
        case mimeType = "mime_type", disableDtx = "disable_dtx"
    }
}

public struct ParticipantInfo: Codable, Equatable, Sendable {
    public var sid: String
    public var identity: String
    public var name: String
    public var metadata: String
    public var attributes: [String: String]?
    public var state: String // joining | joined | active | disconnected
    public var kind: String // standard | agent | egress | ingress
    public var joinedAt: Int64
    public var isPublisher: Bool
    public var permission: ParticipantPermission?
    public var tracks: [TrackInfo]?
    /// Grows with every snapshot; see `ParticipantStore`. 0/absent: unversioned server.
    public var version: UInt32?

    enum CodingKeys: String, CodingKey {
        case sid, identity, name, metadata, attributes, state, kind, permission, tracks, version
        case joinedAt = "joined_at", isPublisher = "is_publisher"
    }
}

public struct SessionDescription: Codable, Equatable, Sendable {
    public var type: String // offer | answer
    public var sdp: String
    public init(type: String, sdp: String) { self.type = type; self.sdp = sdp }
}

public struct ICECandidate: Codable, Equatable, Sendable {
    public var candidate: String
    public var sdpMid: String?
    public var sdpMLineIndex: Int?
    public var usernameFragment: String?

    public init(candidate: String, sdpMid: String? = nil, sdpMLineIndex: Int? = nil, usernameFragment: String? = nil) {
        self.candidate = candidate; self.sdpMid = sdpMid; self.sdpMLineIndex = sdpMLineIndex; self.usernameFragment = usernameFragment
    }

    enum CodingKeys: String, CodingKey {
        case candidate
        case sdpMid = "sdp_mid", sdpMLineIndex = "sdp_mline_index", usernameFragment = "username_fragment"
    }
}

public struct ICEServer: Codable, Equatable, Sendable {
    public var urls: [String]
    public var username: String?
    public var credential: String?
}

public struct ServerInfo: Codable, Equatable, Sendable {
    public var version: String
    public var `protocol`: Int
    public var nodeId: String
    public var region: String?

    enum CodingKeys: String, CodingKey {
        case version, `protocol`, region
        case nodeId = "node_id"
    }
}

public struct ClientConfiguration: Codable, Equatable, Sendable {
    public var forceRelay: Bool?
    public var disableDynacast: Bool?
    enum CodingKeys: String, CodingKey {
        case forceRelay = "force_relay", disableDynacast = "disable_dynacast"
    }
}

// MARK: - Client → server (§5.3)

public struct TrickleRequest: Codable, Equatable, Sendable {
    public var candidate: ICECandidate
    public var target: String // publisher | subscriber
    public var final: Bool?
    public init(candidate: ICECandidate, target: String) { self.candidate = candidate; self.target = target }
}

public struct AddTrackRequest: Codable, Equatable, Sendable {
    public var cid: String
    public var name: String
    public var type: String
    public var source: String
    public var width: Int?
    public var height: Int?
    public var muted: Bool?
    public var disableDtx: Bool?
    public var stereo: Bool?
    public var encryption: String?
    public var layers: [SimulcastLayer]?
    public var sid: String?

    public init(cid: String, name: String, type: String, source: String) {
        self.cid = cid; self.name = name; self.type = type; self.source = source
    }

    enum CodingKeys: String, CodingKey {
        case cid, name, type, source, width, height, muted, stereo, encryption, layers, sid
        case disableDtx = "disable_dtx"
    }
}

public struct MuteRequest: Codable, Equatable, Sendable {
    public var sid: String
    public var muted: Bool
    public init(sid: String, muted: Bool) { self.sid = sid; self.muted = muted }
}

public struct SubscriptionRequest: Codable, Equatable, Sendable {
    public var trackSids: [String]
    public var subscribe: Bool
    public init(trackSids: [String], subscribe: Bool) { self.trackSids = trackSids; self.subscribe = subscribe }
    enum CodingKeys: String, CodingKey { case trackSids = "track_sids", subscribe }
}

public struct TrackSettingRequest: Codable, Equatable, Sendable {
    public var trackSids: [String]
    public var disabled: Bool?
    public var quality: String?
    public var width: Int?
    public var height: Int?
    public var fps: Int?
    public init(trackSids: [String]) { self.trackSids = trackSids }
    enum CodingKeys: String, CodingKey { case trackSids = "track_sids", disabled, quality, width, height, fps }
}

public struct UpdateMetadataRequest: Codable, Equatable, Sendable {
    public var metadata: String?
    public var name: String?
    public var attributes: [String: String]?
    public init(metadata: String? = nil, name: String? = nil, attributes: [String: String]? = nil) {
        self.metadata = metadata; self.name = name; self.attributes = attributes
    }
}

public struct UpdateLayersRequest: Codable, Equatable, Sendable {
    public var trackSid: String
    public var layers: [SimulcastLayer]
    public init(trackSid: String, layers: [SimulcastLayer]) { self.trackSid = trackSid; self.layers = layers }
    enum CodingKeys: String, CodingKey { case trackSid = "track_sid", layers }
}

public struct TrackPermission: Codable, Equatable, Sendable {
    public var participantIdentity: String
    public var allTracks: Bool
    public var trackSids: [String]?
    public init(participantIdentity: String, allTracks: Bool, trackSids: [String]? = nil) {
        self.participantIdentity = participantIdentity; self.allTracks = allTracks; self.trackSids = trackSids
    }
    enum CodingKeys: String, CodingKey {
        case participantIdentity = "participant_identity", allTracks = "all_tracks", trackSids = "track_sids"
    }
}

public struct SubscriptionPermissionRequest: Codable, Equatable, Sendable {
    public var allParticipants: Bool
    public var trackPermissions: [TrackPermission]?
    public init(allParticipants: Bool, trackPermissions: [TrackPermission]? = nil) {
        self.allParticipants = allParticipants; self.trackPermissions = trackPermissions
    }
    enum CodingKeys: String, CodingKey { case allParticipants = "all_participants", trackPermissions = "track_permissions" }
}

public struct LeaveRequest: Codable, Equatable, Sendable {
    public var reason: String
    public var action: String? // disconnect | resume | reconnect
    public var canReconnect: Bool?
    public init(reason: String, action: String? = nil) { self.reason = reason; self.action = action }
    enum CodingKeys: String, CodingKey { case reason, action, canReconnect = "can_reconnect" }
}

public struct Ping: Codable, Equatable, Sendable {
    public var timestamp: Int64
    public var rtt: Int64?
    public init(timestamp: Int64, rtt: Int64? = nil) { self.timestamp = timestamp; self.rtt = rtt }
}

// MARK: - Server → client (§5.4)

public struct JoinResponse: Codable, Equatable, Sendable {
    public var room: RoomInfo
    public var participant: ParticipantInfo
    public var otherParticipants: [ParticipantInfo]?
    public var serverInfo: ServerInfo
    public var iceServers: [ICEServer]?
    public var subscriberPrimary: Bool
    public var pingInterval: Int
    public var pingTimeout: Int
    public var clientConfiguration: ClientConfiguration?

    enum CodingKeys: String, CodingKey {
        case room, participant
        case otherParticipants = "other_participants", serverInfo = "server_info", iceServers = "ice_servers"
        case subscriberPrimary = "subscriber_primary", pingInterval = "ping_interval", pingTimeout = "ping_timeout"
        case clientConfiguration = "client_configuration"
    }
}

public struct ParticipantUpdate: Codable, Equatable, Sendable { public var participants: [ParticipantInfo] }
public struct TrackPublishedResponse: Codable, Equatable, Sendable { public var cid: String; public var track: TrackInfo }
public struct TrackUnpublishedResponse: Codable, Equatable, Sendable {
    public var trackSid: String
    enum CodingKeys: String, CodingKey { case trackSid = "track_sid" }
}
public struct SpeakerInfo: Codable, Equatable, Sendable { public var sid: String; public var level: Double; public var active: Bool }
public struct SpeakersChanged: Codable, Equatable, Sendable { public var speakers: [SpeakerInfo] }
public struct ConnectionQualityInfo: Codable, Equatable, Sendable {
    public var participantSid: String
    public var quality: String
    public var score: Double
    enum CodingKeys: String, CodingKey { case participantSid = "participant_sid", quality, score }
}
public struct ConnectionQualityUpdate: Codable, Equatable, Sendable { public var updates: [ConnectionQualityInfo] }
public struct StreamStateInfo: Codable, Equatable, Sendable {
    public var participantSid: String
    public var trackSid: String
    public var state: String // active | paused
    enum CodingKeys: String, CodingKey { case participantSid = "participant_sid", trackSid = "track_sid", state }
}
public struct StreamStateUpdate: Codable, Equatable, Sendable {
    public var streamStates: [StreamStateInfo]
    enum CodingKeys: String, CodingKey { case streamStates = "stream_states" }
}
public struct SubscribedQuality: Codable, Equatable, Sendable { public var quality: String; public var enabled: Bool }
public struct SubscribedQualityUpdate: Codable, Equatable, Sendable {
    public var trackSid: String
    public var subscribedQualities: [SubscribedQuality]
    enum CodingKeys: String, CodingKey { case trackSid = "track_sid", subscribedQualities = "subscribed_qualities" }
}
public struct RoomUpdate: Codable, Equatable, Sendable { public var room: RoomInfo }
public struct SubscriptionResponse: Codable, Equatable, Sendable {
    public var trackSid: String
    public var error: String
    enum CodingKeys: String, CodingKey { case trackSid = "track_sid", error }
}
public struct SubscriptionPermissionUpdate: Codable, Equatable, Sendable {
    public var participantSid: String
    public var trackSid: String
    public var allowed: Bool
    enum CodingKeys: String, CodingKey { case participantSid = "participant_sid", trackSid = "track_sid", allowed }
}
public struct RefreshToken: Codable, Equatable, Sendable { public var token: String }
public struct RequestResponse: Codable, Equatable, Sendable {
    public var requestId: String?
    public var reason: String
    public var message: String?
    enum CodingKeys: String, CodingKey { case requestId = "request_id", reason, message }
}
public struct Pong: Codable, Equatable, Sendable {
    public var timestamp: Int64
    public var lastPingTimestamp: Int64
    enum CodingKeys: String, CodingKey { case timestamp, lastPingTimestamp = "last_ping_timestamp" }
}

// MARK: - Envelopes

public enum ClientMessage: Equatable, Sendable {
    case offer(SessionDescription)
    case answer(SessionDescription)
    case trickle(TrickleRequest)
    case addTrack(AddTrackRequest)
    case mute(MuteRequest)
    case subscription(SubscriptionRequest)
    case trackSetting(TrackSettingRequest)
    case updateMetadata(UpdateMetadataRequest)
    case updateLayers(UpdateLayersRequest)
    case subscriptionPermission(SubscriptionPermissionRequest)
    case leave(LeaveRequest)
    case ping(Ping)

    /// The JSON text frame for this message.
    public func encoded() throws -> Data {
        let enc = JSONEncoder()
        enc.outputFormatting = [.sortedKeys]
        func frame<T: Encodable>(_ type: String, _ payload: T) throws -> Data {
            try enc.encode(Envelope(type: type, payload: payload))
        }
        switch self {
        case let .offer(p): return try frame("offer", p)
        case let .answer(p): return try frame("answer", p)
        case let .trickle(p): return try frame("trickle", p)
        case let .addTrack(p): return try frame("add_track", p)
        case let .mute(p): return try frame("mute", p)
        case let .subscription(p): return try frame("subscription", p)
        case let .trackSetting(p): return try frame("track_setting", p)
        case let .updateMetadata(p): return try frame("update_metadata", p)
        case let .updateLayers(p): return try frame("update_layers", p)
        case let .subscriptionPermission(p): return try frame("subscription_permission", p)
        case let .leave(p): return try frame("leave", p)
        case let .ping(p): return try frame("ping", p)
        }
    }
}

struct Envelope<T: Encodable>: Encodable {
    let type: String
    let payload: T
}

public enum ServerMessage: Equatable, Sendable {
    case join(JoinResponse)
    case answer(SessionDescription)
    case offer(SessionDescription)
    case trickle(TrickleRequest)
    case update(ParticipantUpdate)
    case trackPublished(TrackPublishedResponse)
    case trackUnpublished(TrackUnpublishedResponse)
    case mute(MuteRequest)
    case speakersChanged(SpeakersChanged)
    case connectionQuality(ConnectionQualityUpdate)
    case streamStateUpdate(StreamStateUpdate)
    case subscribedQualityUpdate(SubscribedQualityUpdate)
    case roomUpdate(RoomUpdate)
    case subscriptionResponse(SubscriptionResponse)
    case subscriptionPermissionUpdate(SubscriptionPermissionUpdate)
    case refreshToken(RefreshToken)
    case requestResponse(RequestResponse)
    case leave(LeaveRequest)
    case pong(Pong)
    /// A message type this SDK doesn't know (forward compatibility).
    case unknown(type: String)

    private struct Header: Decodable { let type: String }
    private struct Body<T: Decodable>: Decodable { let payload: T }

    /// Decodes a server text frame. Throws on malformed JSON or payloads.
    public static func decode(_ data: Data) throws -> ServerMessage {
        let dec = JSONDecoder()
        let type = try dec.decode(Header.self, from: data).type
        func p<T: Decodable>(_: T.Type) throws -> T { try dec.decode(Body<T>.self, from: data).payload }
        switch type {
        case "join": return .join(try p(JoinResponse.self))
        case "answer": return .answer(try p(SessionDescription.self))
        case "offer": return .offer(try p(SessionDescription.self))
        case "trickle": return .trickle(try p(TrickleRequest.self))
        case "update": return .update(try p(ParticipantUpdate.self))
        case "track_published": return .trackPublished(try p(TrackPublishedResponse.self))
        case "track_unpublished": return .trackUnpublished(try p(TrackUnpublishedResponse.self))
        case "mute": return .mute(try p(MuteRequest.self))
        case "speakers_changed": return .speakersChanged(try p(SpeakersChanged.self))
        case "connection_quality": return .connectionQuality(try p(ConnectionQualityUpdate.self))
        case "stream_state_update": return .streamStateUpdate(try p(StreamStateUpdate.self))
        case "subscribed_quality_update": return .subscribedQualityUpdate(try p(SubscribedQualityUpdate.self))
        case "room_update": return .roomUpdate(try p(RoomUpdate.self))
        case "subscription_response": return .subscriptionResponse(try p(SubscriptionResponse.self))
        case "subscription_permission_update": return .subscriptionPermissionUpdate(try p(SubscriptionPermissionUpdate.self))
        case "refresh_token": return .refreshToken(try p(RefreshToken.self))
        case "request_response": return .requestResponse(try p(RequestResponse.self))
        case "leave": return .leave(try p(LeaveRequest.self))
        case "pong": return .pong(try p(Pong.self))
        default: return .unknown(type: type)
        }
    }
}
