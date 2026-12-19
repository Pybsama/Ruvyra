// Shared protocol fixtures (pkg/protocol/testdata) and codec tests.

import Foundation
import XCTest
@testable import RuvyraSignaling

/// pkg/protocol/testdata, relative to this file.
let fixtures = URL(fileURLWithPath: #filePath)
    .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    .appendingPathComponent("../../pkg/protocol/testdata").standardized

func fixtureFiles(_ dir: String) throws -> [URL] {
    try FileManager.default.contentsOfDirectory(at: fixtures.appendingPathComponent(dir), includingPropertiesForKeys: nil)
        .filter { $0.pathExtension == "json" }
        .sorted { $0.lastPathComponent < $1.lastPathComponent }
}

/// Every key/value in `want` must appear in `got` (got may have more, e.g. defaults).
func assertSubset(_ want: Any, _ got: Any, _ path: String, file: StaticString = #filePath, line: UInt = #line) {
    switch (want, got) {
    case let (w as [String: Any], g as [String: Any]):
        for (k, v) in w {
            guard let gv = g[k] else { return XCTFail("\(path).\(k) missing", file: file, line: line) }
            assertSubset(v, gv, "\(path).\(k)", file: file, line: line)
        }
    case let (w as [Any], g as [Any]):
        XCTAssertEqual(w.count, g.count, "\(path) length", file: file, line: line)
        for (i, (a, b)) in zip(w, g).enumerated() { assertSubset(a, b, "\(path)[\(i)]", file: file, line: line) }
    default:
        XCTAssertEqual(want as? NSObject, got as? NSObject, path, file: file, line: line)
    }
}

final class ProtocolTests: XCTestCase {
    func testServerFixturesDecode() throws {
        let files = try fixtureFiles("server")
        XCTAssertGreaterThanOrEqual(files.count, 9)
        for f in files {
            let msg = try ServerMessage.decode(try Data(contentsOf: f))
            if case let .unknown(type) = msg { XCTFail("\(f.lastPathComponent): unknown type \(type)") }
        }
    }

    func testJoinFixture() throws {
        guard case let .join(j) = try ServerMessage.decode(try Data(contentsOf: fixtures.appendingPathComponent("server/join.json"))) else {
            return XCTFail("not a join")
        }
        XCTAssertEqual(j.participant.identity, "alice")
        XCTAssertEqual(j.participant.version, 1)
        XCTAssertEqual(j.participant.permission?.canPublish, true)
        XCTAssertEqual(j.otherParticipants?.first?.attributes, ["k": "v"])
        XCTAssertEqual(j.otherParticipants?.first?.tracks?.first?.mimeType, "audio/opus")
        XCTAssertEqual(j.iceServers?.first?.urls, ["turn:turn.example.com:3478?transport=udp"])
        XCTAssertEqual(j.serverInfo.nodeId, "ND_abc123def456")
        XCTAssertEqual(j.pingInterval, 10)
    }

    /// Re-encoding a decoded client fixture gives the fixture back.
    func testClientFixturesRoundTrip() throws {
        for f in try fixtureFiles("client") {
            let data = try Data(contentsOf: f)
            let raw = try JSONSerialization.jsonObject(with: data) as! [String: Any]
            let msg = try clientMessage(type: raw["type"] as! String, data: data)
            let out = try JSONSerialization.jsonObject(with: try msg.encoded())
            assertSubset(raw, out, f.lastPathComponent)
        }
    }

    func testUnknownTypesAndBadJSON() throws {
        XCTAssertEqual(try ServerMessage.decode(Data(#"{"type":"future","payload":{}}"#.utf8)), .unknown(type: "future"))
        XCTAssertThrowsError(try ServerMessage.decode(Data("nope".utf8)))
        // Unknown fields are ignored.
        let m = try ServerMessage.decode(Data(#"{"type":"mute","payload":{"sid":"TR_1","muted":true,"later":1}}"#.utf8))
        XCTAssertEqual(m, .mute(MuteRequest(sid: "TR_1", muted: true)))
    }

    func testAttributeKeysAreNotRewritten() throws {
        let json = #"{"type":"update","payload":{"participants":[{"sid":"PA_1","identity":"a","name":"","metadata":"","attributes":{"my_key":"v"},"state":"active","kind":"standard","joined_at":1,"is_publisher":false,"tracks":null}]}}"#
        guard case let .update(u) = try ServerMessage.decode(Data(json.utf8)) else { return XCTFail() }
        XCTAssertEqual(u.participants.first?.attributes, ["my_key": "v"])
    }

    func testSignalURL() throws {
        var o = SignalOptions()
        o.resumeSid = "PA_1"
        let u = try signalURL("https://example.com/base/", token: "tok", options: o)
        let c = URLComponents(url: u, resolvingAgainstBaseURL: false)!
        XCTAssertEqual(c.scheme, "wss")
        XCTAssertEqual(c.path, "/base/rtc")
        let q = Dictionary(uniqueKeysWithValues: c.queryItems!.map { ($0.name, $0.value ?? "") })
        XCTAssertEqual(q["access_token"], "tok")
        XCTAssertEqual(q["protocol"], "1")
        XCTAssertEqual(q["sdk"], "swift")
        XCTAssertEqual(q["reconnect"], "1")
        XCTAssertEqual(q["sid"], "PA_1")
        XCTAssertEqual(try signalURL("http://h:7880", token: "t").scheme, "ws")
        XCTAssertThrowsError(try signalURL("ftp://h", token: "t"))
    }

    func testDataPacket() throws {
        let p = DataPacket(kind: .chat, header: DataHeader(topic: "chat"), payload: Data("hi".utf8))
        let b = try p.encoded()
        let header = #"{"topic":"chat"}"#
        XCTAssertEqual([UInt8](b.prefix(4)), [1, 2, 0, UInt8(header.utf8.count)])
        XCTAssertEqual(String(decoding: b.dropFirst(4).prefix(header.utf8.count), as: UTF8.self), header)
        XCTAssertEqual(try DataPacket.decode(b), p)
        XCTAssertEqual(try DataPacket.decode(Data([1, 1, 0, 0, 9])).payload, Data([9]))
        for (bad, err) in [([1, 1, 0], DataPacketError.tooShort), ([2, 1, 0, 0], .unsupportedVersion(2)), ([1, 9, 0, 0], .invalidKind(9)),
                           ([1, 1, 0, 10, 1], .headerOutOfRange), ([1, 1, 0, 1, 0x7B], .headerNotJSON)] as [([UInt8], DataPacketError)] {
            XCTAssertThrowsError(try DataPacket.decode(Data(bad))) { XCTAssertEqual($0 as? DataPacketError, err) }
        }
    }

    func testParticipantVersions() throws {
        func info(_ sid: String, _ v: UInt32?, _ state: String = "active", tracks: [String] = []) -> ParticipantInfo {
            ParticipantInfo(sid: sid, identity: sid, name: "", metadata: "", state: state, kind: "standard", joinedAt: 0, isPublisher: false,
                            tracks: tracks.map { TrackInfo(sid: $0, type: "audio", source: "microphone", name: "", mimeType: "", mid: "", muted: false, width: 0, height: 0, simulcast: false, disableDtx: false, stereo: false) },
                            version: v)
        }
        var s = ParticipantStore()
        XCTAssertEqual(s.apply(info("PA_b", 3, tracks: ["TR_a", "TR_v"])), [.joined(info("PA_b", 3, tracks: ["TR_a", "TR_v"]))])
        XCTAssertEqual(s.apply(info("PA_b", 2, tracks: ["TR_a"])), [], "stale snapshot")
        XCTAssertEqual(s.remotes["PA_b"]?.tracks?.count, 2)
        XCTAssertNotNil(s.resolve(streamId: "PA_b|TR_v"))
        XCTAssertNil(s.resolve(streamId: "PA_b|TR_x"))
        XCTAssertEqual(s.apply(info("PA_b", 4, "disconnected")).count, 1)
        XCTAssertEqual(s.apply(info("PA_b", 3)), [], "late snapshot after leaving")
        XCTAssertNil(s.remotes["PA_b"])
        _ = s.apply(info("PA_c", nil, tracks: ["TR_x"]))
        _ = s.apply(info("PA_c", nil))
        XCTAssertEqual(s.remotes["PA_c"]?.tracks?.count, 0, "unversioned servers always win")
    }
}

/// Decodes a client fixture into the matching ClientMessage case.
func clientMessage(type: String, data: Data) throws -> ClientMessage {
    struct Body<T: Decodable>: Decodable { let payload: T }
    let d = JSONDecoder()
    func p<T: Decodable>(_: T.Type) throws -> T { try d.decode(Body<T>.self, from: data).payload }
    switch type {
    case "offer": return .offer(try p(SessionDescription.self))
    case "answer": return .answer(try p(SessionDescription.self))
    case "trickle": return .trickle(try p(TrickleRequest.self))
    case "add_track": return .addTrack(try p(AddTrackRequest.self))
    case "mute": return .mute(try p(MuteRequest.self))
    case "subscription": return .subscription(try p(SubscriptionRequest.self))
    case "track_setting": return .trackSetting(try p(TrackSettingRequest.self))
    case "update_metadata": return .updateMetadata(try p(UpdateMetadataRequest.self))
    case "update_layers": return .updateLayers(try p(UpdateLayersRequest.self))
    case "subscription_permission": return .subscriptionPermission(try p(SubscriptionPermissionRequest.self))
    case "leave": return .leave(try p(LeaveRequest.self))
    case "ping": return .ping(try p(Ping.self))
    default: throw SignalError.unexpectedMessage(type)
    }
}
