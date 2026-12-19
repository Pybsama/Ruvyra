// Joins a running Ruvyra server. Skipped unless RUVYRA_URL and
// RUVYRA_TOKEN (a join token, e.g. from `ruvyra token create`) are set,
// and on Linux, where URLSession's WebSocket needs a libcurl built with
// WebSocket support (the official swift images don't have one). Run on macOS.

import Foundation
import XCTest
@testable import RuvyraSignaling

final class LiveTests: XCTestCase {
    override func setUp() async throws {
        #if os(Linux)
        throw XCTSkip("URLSession WebSockets are unavailable with this libcurl; run the live tests on macOS")
        #endif
    }

    func testJoinRunningServer() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let url = env["RUVYRA_URL"], let token = env["RUVYRA_TOKEN"], !url.isEmpty, !token.isEmpty else {
            throw XCTSkip("set RUVYRA_URL and RUVYRA_TOKEN to run against a server")
        }
        let signal = SignalClient()
        let join = try await signal.connect(url: url, token: token)
        XCTAssertFalse(join.participant.sid.isEmpty)
        XCTAssertGreaterThan(join.participant.version ?? 0, 0)
        XCTAssertEqual(join.serverInfo.protocol, protocolVersion)

        // A request the server answers: metadata update comes back as our own participant update
        // when allowed, or as request_response when not. Either way the socket works both ways.
        try await signal.send(.updateMetadata(UpdateMetadataRequest(name: "Swift test")))
        let reply = try await withThrowingTaskGroup(of: ServerMessage?.self) { group in
            group.addTask {
                for await m in signal.messages {
                    switch m {
                    case .update, .requestResponse: return m
                    default: continue
                    }
                }
                return nil
            }
            group.addTask {
                try await Task.sleep(nanoseconds: 10_000_000_000)
                return nil
            }
            defer { group.cancelAll() }
            return try await group.next() ?? nil
        }
        XCTAssertNotNil(reply, "no answer to update_metadata")
        signal.close()
    }

    func testRefusedJoin() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let url = env["RUVYRA_URL"], !url.isEmpty else { throw XCTSkip("set RUVYRA_URL") }
        do {
            _ = try await SignalClient().connect(url: url, token: "not-a-token")
            XCTFail("joined with a bad token")
        } catch let e as URLError where e.code == .badServerResponse || e.code == .userAuthenticationRequired {
            // 401 on the upgrade
        } catch {
            // Other transports report the refused upgrade differently; it must just not hang or join.
        }
    }
}
