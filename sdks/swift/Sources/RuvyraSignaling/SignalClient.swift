// The /rtc signaling WebSocket (docs/Architecture.md §5.1).
//
//   let signal = SignalClient()
//   let join = try await signal.connect(url: serverURL, token: token)
//   Task { for await msg in signal.messages { ... } }
//   try await signal.send(.offer(SessionDescription(type: "offer", sdp: sdp)))

import Foundation
#if canImport(FoundationNetworking)
import FoundationNetworking
#endif

public struct SignalOptions: Sendable {
    public var autoSubscribe = true
    public var adaptiveStream = false
    /// Resume this participant's session (keeps the SID) after a dropped socket.
    public var resumeSid: String?
    public var sdk = "swift"
    public var sdkVersion = "0.1.0"
    public var joinTimeout: TimeInterval = 15

    public init() {}
}

public enum SignalError: Error, Equatable {
    case invalidURL
    /// The server refused the join (reason from its leave message).
    case refused(reason: String)
    case timeout
    case closed
    case unexpectedMessage(String)
}

final class TimeoutFlag: @unchecked Sendable {
    private let lock = NSLock()
    private var value = false
    func set() { lock.withLock { value = true } }
    var isSet: Bool { lock.withLock { value } }
}

/// Builds the /rtc URL from a server URL (http(s):// or ws(s)://).
public func signalURL(_ server: String, token: String, options: SignalOptions = SignalOptions()) throws -> URL {
    guard var c = URLComponents(string: server) else { throw SignalError.invalidURL }
    switch c.scheme {
    case "http": c.scheme = "ws"
    case "https": c.scheme = "wss"
    case "ws", "wss": break
    default: throw SignalError.invalidURL
    }
    var path = c.path
    while path.hasSuffix("/") { path.removeLast() }
    c.path = path + "/rtc"
    var q = [
        URLQueryItem(name: "access_token", value: token),
        URLQueryItem(name: "protocol", value: String(protocolVersion)),
        URLQueryItem(name: "sdk", value: options.sdk),
        URLQueryItem(name: "version", value: options.sdkVersion),
        URLQueryItem(name: "auto_subscribe", value: options.autoSubscribe ? "1" : "0"),
        URLQueryItem(name: "adaptive_stream", value: options.adaptiveStream ? "1" : "0"),
    ]
    if let sid = options.resumeSid {
        q.append(URLQueryItem(name: "reconnect", value: "1"))
        q.append(URLQueryItem(name: "sid", value: sid))
    }
    c.queryItems = q
    guard let url = c.url else { throw SignalError.invalidURL }
    return url
}

/// A WebSocket as SignalClient needs it. The default uses URLSession; tests
/// (and apps with their own networking stack) can plug in another.
public protocol WebSocketConnection: AnyObject, Sendable {
    func resume()
    func send(text: String) async throws
    /// The next text frame (nil for a binary frame). Throws when the socket closes.
    func receive() async throws -> String?
    /// Sends `last` (if any) and then closes.
    func close(after last: String?)
}

public typealias WebSocketFactory = @Sendable (URL) -> WebSocketConnection

/// URLSessionWebSocketTask. On Linux it needs a libcurl built with WebSocket support.
public final class URLSessionWebSocketConnection: WebSocketConnection, @unchecked Sendable {
    private let task: URLSessionWebSocketTask

    public init(url: URL, session: URLSession = .shared) {
        task = session.webSocketTask(with: url)
        task.maximumMessageSize = 1 << 20
    }

    public func resume() { task.resume() }
    public func send(text: String) async throws { try await task.send(.string(text)) }
    public func receive() async throws -> String? {
        if case let .string(text) = try await task.receive() { return text }
        return nil
    }
    public func close(after last: String?) {
        guard let last else { return task.cancel(with: .normalClosure, reason: nil) }
        task.send(.string(last)) { [task] _ in task.cancel(with: .normalClosure, reason: nil) }
    }
}

/// One signaling connection. Messages after the join response arrive on
/// `messages` in order; the stream finishes when the socket closes.
public final class SignalClient: @unchecked Sendable {
    private let factory: WebSocketFactory
    private var task: WebSocketConnection?
    private var pingTask: Task<Void, Never>?
    private let lock = NSLock()
    private var continuation: AsyncStream<ServerMessage>.Continuation?
    private var lastMessageAt = Date()

    /// Server messages after the join response.
    public let messages: AsyncStream<ServerMessage>
    /// Round-trip time from the last pong, in milliseconds.
    public private(set) var rtt: Int64 = 0

    public init(factory: @escaping WebSocketFactory = { URLSessionWebSocketConnection(url: $0) }) {
        self.factory = factory
        var c: AsyncStream<ServerMessage>.Continuation?
        messages = AsyncStream { c = $0 }
        continuation = c
    }

    /// Opens the socket and waits for the join response.
    public func connect(url server: String, token: String, options: SignalOptions = SignalOptions()) async throws -> JoinResponse {
        let task = factory(try signalURL(server, token: token, options: options))
        lock.withLock { self.task = task }
        task.resume()

        // On timeout, close the socket: a pending receive() fails right away
        // (it doesn't react to task cancellation).
        let timedOut = TimeoutFlag()
        let timer = Task {
            try await Task.sleep(nanoseconds: UInt64(options.joinTimeout * 1_000_000_000))
            timedOut.set()
            task.close(after: nil)
        }
        defer { timer.cancel() }
        let join: JoinResponse
        do {
            join = try await readJoin(task)
        } catch {
            finish()
            throw timedOut.isSet ? SignalError.timeout : error
        }
        startReading(task)
        startPing(interval: join.pingInterval, timeout: join.pingTimeout)
        return join
    }

    private func readJoin(_ task: WebSocketConnection) async throws -> JoinResponse {
        while true {
            guard let msg = try await receive(task) else { continue }
            switch msg {
            case let .join(j): return j
            case let .leave(l):
                task.close(after: nil)
                throw SignalError.refused(reason: l.reason)
            default: continue // nothing else may come first; ignore defensively
            }
        }
    }

    private func receive(_ task: WebSocketConnection) async throws -> ServerMessage? {
        let frame = try await task.receive()
        lock.withLock { lastMessageAt = Date() }
        guard let text = frame else { return nil }
        return try? ServerMessage.decode(Data(text.utf8))
    }

    private func startReading(_ task: WebSocketConnection) {
        Task { [weak self] in
            while let self {
                do {
                    guard let msg = try await self.receive(task) else { continue }
                    if case let .pong(p) = msg {
                        self.rtt = max(0, Int64(Date().timeIntervalSince1970 * 1000) - p.lastPingTimestamp)
                    }
                    self.continuation?.yield(msg)
                } catch {
                    self.finish()
                    return
                }
            }
        }
    }

    private func startPing(interval: Int, timeout: Int) {
        let every = UInt64(max(1, interval == 0 ? 10 : interval)) * 1_000_000_000
        let deadline = TimeInterval(max(2, timeout == 0 ? 20 : timeout))
        pingTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: every)
                guard let self else { return }
                if Date().timeIntervalSince(self.lock.withLock { self.lastMessageAt }) > deadline {
                    self.close(sendLeave: false) // dead connection
                    return
                }
                try? await self.send(.ping(Ping(timestamp: Int64(Date().timeIntervalSince1970 * 1000), rtt: self.rtt)))
            }
        }
    }

    public func send(_ message: ClientMessage) async throws {
        guard let task = lock.withLock({ self.task }) else { throw SignalError.closed }
        try await task.send(text: String(decoding: try message.encoded(), as: UTF8.self))
    }

    /// Closes the socket, sending leave first when sendLeave is true.
    public func close(sendLeave: Bool = true) {
        let leave = sendLeave ? (try? ClientMessage.leave(LeaveRequest(reason: "client_initiated")).encoded()).map { String(decoding: $0, as: UTF8.self) } : nil
        // The leave goes out before the socket closes, so the server sees it.
        lock.withLock { task }?.close(after: leave)
        finish()
    }

    private func finish() {
        pingTask?.cancel()
        let c = lock.withLock { () -> AsyncStream<ServerMessage>.Continuation? in
            let c = continuation
            continuation = nil
            task = nil
            return c
        }
        c?.finish()
    }
}
