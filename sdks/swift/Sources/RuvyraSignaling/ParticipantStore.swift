// Participant state with the version rule (docs/Architecture.md §5.2):
// snapshots can arrive out of order, so keep the highest version, drop lower
// ones, and remember departures so a late snapshot can't bring someone back.

import Foundation

public struct ParticipantStore: Sendable {
    public private(set) var local: ParticipantInfo?
    /// Remote participants by SID.
    public private(set) var remotes: [String: ParticipantInfo] = [:]
    private var left: [String: UInt32] = [:]

    public init() {}

    /// Whether `next` may replace `current`.
    public static func isNewer(_ current: ParticipantInfo?, _ next: ParticipantInfo) -> Bool {
        guard let current, let v = next.version, v != 0 else { return true }
        return v >= (current.version ?? 0)
    }

    public enum Change: Equatable, Sendable {
        case joined(ParticipantInfo)
        case updated(ParticipantInfo)
        case left(ParticipantInfo)
        case local(ParticipantInfo)
    }

    /// Applies a join response. newSession: a fresh session (versions restart).
    public mutating func applyJoin(_ join: JoinResponse, newSession: Bool) -> [Change] {
        var changes: [Change] = []
        if newSession || ParticipantStore.isNewer(local, join.participant) {
            local = join.participant
            changes.append(.local(join.participant))
        }
        if newSession { left.removeAll() }
        let others = join.otherParticipants ?? []
        let present = Set(others.map(\.sid))
        for (sid, p) in remotes where !present.contains(sid) {
            remotes[sid] = nil
            changes.append(.left(p))
        }
        for p in others {
            if newSession, remotes[p.sid] != nil {
                remotes[p.sid] = p
                changes.append(.updated(p))
            } else {
                changes += apply(p)
            }
        }
        return changes
    }

    /// Applies one participant snapshot from an `update` message.
    public mutating func apply(_ p: ParticipantInfo) -> [Change] {
        if let l = local, p.sid == l.sid {
            guard ParticipantStore.isNewer(l, p) else { return [] }
            local = p
            return [.local(p)]
        }
        if let gone = left[p.sid], (p.version ?? 0) == 0 || (p.version ?? 0) <= gone { return [] }
        let existing = remotes[p.sid]
        guard ParticipantStore.isNewer(existing, p) else { return [] }
        if p.state == "disconnected" {
            left[p.sid] = p.version ?? 0
            remotes[p.sid] = nil
            return existing == nil ? [] : [.left(p)]
        }
        remotes[p.sid] = p
        return [existing == nil ? .joined(p) : .updated(p)]
    }

    /// The participant and track for a subscriber track's msid "<participant_sid>|<track_sid>".
    public func resolve(streamId: String) -> (ParticipantInfo, TrackInfo)? {
        let parts = streamId.split(separator: "|", maxSplits: 1).map(String.init)
        guard parts.count == 2, let p = remotes[parts[0]], let t = p.tracks?.first(where: { $0.sid == parts[1] }) else { return nil }
        return (p, t)
    }
}
