// Data packet frame (docs/Architecture.md §5.6), sent on the `_reliable` and
// `_lossy` RTCDataChannels:
//
//   ver=1 (u8) | kind (u8) | header_len (u16 BE) | header (JSON) | payload

import Foundation

public let reliableDataChannel = "_reliable"
public let lossyDataChannel = "_lossy"

public enum DataPacketKind: UInt8, Sendable {
    case user = 1, chat = 2, transcription = 3, rpcRequest = 4, rpcResponse = 5
}

public struct DataHeader: Codable, Equatable, Sendable {
    public var topic: String?
    public var destinationIdentities: [String]?
    public var id: String?
    /// Set by the server to the real sender (never trust a client's value).
    public var participantSid: String?
    public var participantIdentity: String?
    public var timestamp: Int64?

    public init(topic: String? = nil, destinationIdentities: [String]? = nil, id: String? = nil, timestamp: Int64? = nil) {
        self.topic = topic; self.destinationIdentities = destinationIdentities; self.id = id; self.timestamp = timestamp
    }

    enum CodingKeys: String, CodingKey {
        case topic, id, timestamp
        case destinationIdentities = "destination_identities"
        case participantSid = "participant_sid", participantIdentity = "participant_identity"
    }
}

public struct DataPacket: Equatable, Sendable {
    public var kind: DataPacketKind
    public var header: DataHeader
    public var payload: Data

    public init(kind: DataPacketKind, header: DataHeader = DataHeader(), payload: Data) {
        self.kind = kind; self.header = header; self.payload = payload
    }
}

public enum DataPacketError: Error, Equatable {
    case tooShort, unsupportedVersion(UInt8), invalidKind(UInt8), headerOutOfRange, headerNotJSON, headerTooLarge
}

extension DataPacket {
    public static let version: UInt8 = 1

    public func encoded() throws -> Data {
        let enc = JSONEncoder()
        enc.outputFormatting = [.sortedKeys]
        let header = try enc.encode(header)
        guard header.count <= 0xFFFF else { throw DataPacketError.headerTooLarge }
        var out = Data([DataPacket.version, kind.rawValue, UInt8(header.count >> 8), UInt8(header.count & 0xFF)])
        out.append(header)
        out.append(payload)
        return out
    }

    public static func decode(_ data: Data) throws -> DataPacket {
        let b = [UInt8](data)
        guard b.count >= 4 else { throw DataPacketError.tooShort }
        guard b[0] == version else { throw DataPacketError.unsupportedVersion(b[0]) }
        guard let kind = DataPacketKind(rawValue: b[1]) else { throw DataPacketError.invalidKind(b[1]) }
        let hlen = Int(b[2]) << 8 | Int(b[3])
        guard 4 + hlen <= b.count else { throw DataPacketError.headerOutOfRange }
        var header = DataHeader()
        if hlen > 0 {
            do {
                header = try JSONDecoder().decode(DataHeader.self, from: Data(b[4..<(4 + hlen)]))
            } catch {
                throw DataPacketError.headerNotJSON
            }
        }
        return DataPacket(kind: kind, header: header, payload: Data(b[(4 + hlen)...]))
    }
}
