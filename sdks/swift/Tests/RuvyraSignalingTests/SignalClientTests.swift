// SignalClient over a scripted in-memory WebSocket.

import Foundation
import XCTest
@testable import RuvyraSignaling

/// Plays the server: frames pushed with `serverSend` are received by the client.
final class FakeConnection: WebSocketConnection, @unchecked Sendable {
    let url: URL
    private let lock = NSLock()
    private var inbox: [String] = []
    private var waiters: [CheckedContinuation<String?, Error>] = []
    private var closed = false
    private(set) var sent: [String] = []
    private(set) var resumed = false
    private(set) var closeFrame: String??

    init(url: URL) { self.url = url }

    func resume() { lock.withLock { resumed = true } }
    func send(text: String) async throws {
        try lock.withLock {
            if closed { throw SignalError.closed }
            sent.append(text)
        }
    }
    func receive() async throws -> String? {
        try await withCheckedThrowingContinuation { c in
            lock.lock()
            if !inbox.isEmpty {
                let f = inbox.removeFirst()
                lock.unlock()
                c.resume(returning: f)
            } else if closed {
                lock.unlock()
                c.resume(throwing: SignalError.closed)
            } else {
                waiters.append(c)
                lock.unlock()
            }
        }
    }
    func close(after last: String?) {
        let w: [CheckedContinuation<String?, Error>] = lock.withLock {
            if let last { sent.append(last) }
            closeFrame = .some(last)
            closed = true
            defer { waiters.removeAll() }
            return waiters
        }
        w.forEach { $0.resume(throwing: SignalError.closed) }
    }

    // server side
    func serverSend(_ json: String) {
        let w: CheckedContinuation<String?, Error>? = lock.withLock {
            if waiters.isEmpty { inbox.append(json); return nil }
            return waiters.removeFirst()
        }
        w?.resume(returning: json)
    }
    func serverSend(fixture: String) throws {
        serverSend(try String(contentsOf: fixtures.appendingPathComponent(fixture), encoding: .utf8))
    }
    func serverDrop() { close(after: nil) }

    func sentTypes() -> [String] {
        lock.withLock { sent }.compactMap {
            (try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any])?["type"] as? String
        }
    }
}

final class SignalClientTests: XCTestCase {
    private var conn: FakeConnection?

    private func client() -> SignalClient {
        SignalClient(factory: { [unowned self] url in
            let c = FakeConnection(url: url)
            self.conn = c
            return c
        })
    }

    private func waitConn() async throws -> FakeConnection {
        for _ in 0..<200 {
            if let c = conn, c.resumed { return c }
            try await Task.sleep(nanoseconds: 5_000_000)
        }
        throw SignalError.timeout
    }

    func testJoinThenMessagesInOrder() async throws {
        let signal = client()
        async let join = signal.connect(url: "https://ruvyra.test", token: "tok")
        let c = try await waitConn()
        XCTAssertTrue(c.url.absoluteString.hasPrefix("wss://ruvyra.test/rtc?access_token=tok"))
        try c.serverSend(fixture: "server/join.json")
        let j = try await join
        XCTAssertEqual(j.participant.identity, "alice")

        try c.serverSend(fixture: "server/update.json")
        try c.serverSend(fixture: "server/speakers_changed.json")
        c.serverSend(#"{"type":"from_the_future","payload":{}}"#)
        var it = signal.messages.makeAsyncIterator()
        guard case .update = await it.next() else { return XCTFail("update first") }
        guard case .speakersChanged = await it.next() else { return XCTFail("speakers second") }
        guard case .unknown("from_the_future") = await it.next() else { return XCTFail("unknown type passed on") }

        try await signal.send(.mute(MuteRequest(sid: "TR_1", muted: true)))
        XCTAssertEqual(c.sentTypes(), ["mute"])

        signal.close()
        XCTAssertEqual(c.sentTypes(), ["mute", "leave"], "leave sent before closing")
        let end = await it.next()
        XCTAssertNil(end, "stream finishes after close")
    }

    func testRefusedJoin() async throws {
        let signal = client()
        async let join = signal.connect(url: "http://ruvyra.test", token: "tok")
        let c = try await waitConn()
        try c.serverSend(fixture: "server/leave.json")
        do {
            _ = try await join
            XCTFail("joined")
        } catch {
            XCTAssertEqual(error as? SignalError, .refused(reason: "removed"))
        }
    }

    func testJoinTimeout() async throws {
        var o = SignalOptions()
        o.joinTimeout = 0.1
        let signal = client()
        do {
            _ = try await signal.connect(url: "http://ruvyra.test", token: "tok", options: o)
            XCTFail("joined")
        } catch {
            XCTAssertEqual(error as? SignalError, .timeout)
        }
    }

    func testServerDropFinishesStream() async throws {
        let signal = client()
        async let join = signal.connect(url: "http://ruvyra.test", token: "tok")
        let c = try await waitConn()
        try c.serverSend(fixture: "server/join.json")
        _ = try await join
        c.serverDrop()
        var it = signal.messages.makeAsyncIterator()
        let end = await it.next()
        XCTAssertNil(end)
        do {
            try await signal.send(.ping(Ping(timestamp: 1)))
            XCTFail("sent on a closed socket")
        } catch {}
    }

    func testPingAndRTT() async throws {
        let signal = client()
        async let join = signal.connect(url: "http://ruvyra.test", token: "tok")
        let c = try await waitConn()
        // ping_interval 1 s
        c.serverSend(try String(contentsOf: fixtures.appendingPathComponent("server/join.json"), encoding: .utf8).replacingOccurrences(of: #""ping_interval":10"#, with: #""ping_interval":1"#))
        _ = try await join
        for _ in 0..<300 where !c.sentTypes().contains("ping") { try await Task.sleep(nanoseconds: 10_000_000) }
        XCTAssertTrue(c.sentTypes().contains("ping"))
        let now = Int64(Date().timeIntervalSince1970 * 1000)
        c.serverSend(#"{"type":"pong","payload":{"timestamp":\#(now),"last_ping_timestamp":\#(now - 40)}}"#)
        var it = signal.messages.makeAsyncIterator()
        guard case .pong = await it.next() else { return XCTFail("pong") }
        XCTAssertGreaterThanOrEqual(signal.rtt, 40)
        signal.close(sendLeave: false)
    }
}
