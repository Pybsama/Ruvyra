package io.ruvyra.signaling

import kotlin.test.Test
import kotlin.test.assertEquals
import kotlin.test.assertIs
import kotlin.test.assertNull
import kotlin.test.assertTrue

private fun p(sid: String, v: Long?, state: String = "active", name: String = "", tracks: List<TrackInfo>? = null) =
    ParticipantInfo(sid = sid, identity = sid.lowercase(), name = name, state = state, version = v, tracks = tracks)

private fun join(local: ParticipantInfo, vararg others: ParticipantInfo) =
    JoinResponse(room = RoomInfo("RM_1", "demo"), participant = local, otherParticipants = others.toList())

class ParticipantStoreTest {
    @Test
    fun keepsHighestVersion() {
        val s = ParticipantStore()
        s.applyJoin(join(p("PA_me", 1)), newSession = true)
        assertIs<ParticipantStore.Change.Joined>(s.apply(p("PA_b", 3, name = "three")).single())
        assertTrue(s.apply(p("PA_b", 2, name = "two")).isEmpty(), "older snapshot applied")
        assertEquals("three", s.remotes["PA_b"]!!.name)
        assertIs<ParticipantStore.Change.Updated>(s.apply(p("PA_b", 4, name = "four")).single())
        assertEquals("four", s.remotes["PA_b"]!!.name)
    }

    @Test
    fun departureIsATombstone() {
        val s = ParticipantStore()
        s.applyJoin(join(p("PA_me", 1), p("PA_b", 2)), newSession = true)
        assertIs<ParticipantStore.Change.Left>(s.apply(p("PA_b", 5, state = "disconnected")).single())
        // A late "active" snapshot from before the departure must not resurrect them.
        assertTrue(s.apply(p("PA_b", 4)).isEmpty())
        assertTrue(s.apply(p("PA_b", null)).isEmpty())
        assertNull(s.remotes["PA_b"])
    }

    @Test
    fun unversionedServerAlwaysApplies() {
        val s = ParticipantStore()
        s.applyJoin(join(p("PA_me", null)), newSession = true)
        s.apply(p("PA_b", null, name = "a"))
        s.apply(p("PA_b", null, name = "b"))
        assertEquals("b", s.remotes["PA_b"]!!.name)
    }

    @Test
    fun localUpdatesAndResume() {
        val s = ParticipantStore()
        s.applyJoin(join(p("PA_me", 3, name = "x"), p("PA_b", 2), p("PA_c", 2)), newSession = true)
        assertTrue(s.apply(p("PA_me", 2, name = "old")).isEmpty())
        assertIs<ParticipantStore.Change.Local>(s.apply(p("PA_me", 4, name = "new")).single())
        assertEquals("new", s.local!!.name)
        // Resume: same session; PA_c left while we were away.
        val changes = s.applyJoin(join(p("PA_me", 5), p("PA_b", 6)), newSession = false)
        assertTrue(changes.any { it is ParticipantStore.Change.Left && it.p.sid == "PA_c" })
        assertEquals(setOf("PA_b"), s.remotes.keys)
    }

    @Test
    fun resolvesMsid() {
        val s = ParticipantStore()
        val t = TrackInfo(sid = "TR_1", type = "video")
        s.applyJoin(join(p("PA_me", 1), p("PA_b", 1, tracks = listOf(t))), newSession = true)
        assertEquals("TR_1", s.resolve("PA_b|TR_1")!!.second.sid)
        assertNull(s.resolve("PA_b|TR_2"))
        assertNull(s.resolve("garbage"))
    }
}
