// Participant state with the version rule (docs/Architecture.md §5.2):
// snapshots can arrive out of order, so keep the highest version, drop lower
// ones, and remember departures so a late snapshot can't bring someone back.

package io.ruvyra.signaling

class ParticipantStore {
    var local: ParticipantInfo? = null
        private set
    private val remoteMap = LinkedHashMap<String, ParticipantInfo>()
    private val left = HashMap<String, Long>()

    /** Remote participants by SID, in join order. */
    val remotes: Map<String, ParticipantInfo> get() = remoteMap

    sealed class Change {
        data class Joined(val p: ParticipantInfo) : Change()
        data class Updated(val p: ParticipantInfo) : Change()
        data class Left(val p: ParticipantInfo) : Change()
        data class Local(val p: ParticipantInfo) : Change()
    }

    /** Applies a join response. newSession: a fresh session (versions restart). */
    @Synchronized
    fun applyJoin(join: JoinResponse, newSession: Boolean): List<Change> {
        val changes = mutableListOf<Change>()
        if (newSession || isNewer(local, join.participant)) {
            local = join.participant
            changes += Change.Local(join.participant)
        }
        if (newSession) left.clear()
        val others = join.otherParticipants.orEmpty()
        val present = others.map { it.sid }.toSet()
        remoteMap.values.filter { it.sid !in present }.forEach {
            remoteMap.remove(it.sid)
            changes += Change.Left(it)
        }
        for (p in others) {
            if (newSession && remoteMap.containsKey(p.sid)) {
                remoteMap[p.sid] = p
                changes += Change.Updated(p)
            } else {
                changes += apply(p)
            }
        }
        return changes
    }

    /** Applies one participant snapshot from an `update` message. */
    @Synchronized
    fun apply(p: ParticipantInfo): List<Change> {
        local?.let { l ->
            if (p.sid == l.sid) {
                if (!isNewer(l, p)) return emptyList()
                local = p
                return listOf(Change.Local(p))
            }
        }
        val v = p.version ?: 0
        left[p.sid]?.let { gone -> if (v == 0L || v <= gone) return emptyList() }
        val existing = remoteMap[p.sid]
        if (!isNewer(existing, p)) return emptyList()
        if (p.state == "disconnected") {
            left[p.sid] = v
            remoteMap.remove(p.sid)
            return if (existing == null) emptyList() else listOf(Change.Left(p))
        }
        remoteMap[p.sid] = p
        return listOf(if (existing == null) Change.Joined(p) else Change.Updated(p))
    }

    /** The participant and track for a subscriber track's msid "<participant_sid>|<track_sid>". */
    @Synchronized
    fun resolve(streamId: String): Pair<ParticipantInfo, TrackInfo>? {
        val parts = streamId.split("|", limit = 2)
        if (parts.size != 2) return null
        val p = remoteMap[parts[0]] ?: return null
        val t = p.tracks?.firstOrNull { it.sid == parts[1] } ?: return null
        return p to t
    }

    companion object {
        /** Whether [next] may replace [current]. */
        fun isNewer(current: ParticipantInfo?, next: ParticipantInfo): Boolean {
            val v = next.version ?: 0
            if (current == null || v == 0L) return true
            return v >= (current.version ?: 0)
        }
    }
}
