// Data packet frame (docs/Architecture.md §5.6), sent on the `_reliable` and
// `_lossy` DataChannels:
//
//   ver=1 (u8) | kind (u8) | header_len (u16 BE) | header (JSON) | payload

package io.ruvyra.signaling

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

const val RELIABLE_DATA_CHANNEL = "_reliable"
const val LOSSY_DATA_CHANNEL = "_lossy"

enum class DataPacketKind(val code: Int) {
    USER(1), CHAT(2), TRANSCRIPTION(3), RPC_REQUEST(4), RPC_RESPONSE(5);

    companion object {
        fun of(code: Int): DataPacketKind? = entries.firstOrNull { it.code == code }
    }
}

@Serializable
data class DataHeader(
    val topic: String? = null,
    @SerialName("destination_identities") val destinationIdentities: List<String>? = null,
    val id: String? = null,
    /** Set by the server to the real sender (never trust a client's value). */
    @SerialName("participant_sid") val participantSid: String? = null,
    @SerialName("participant_identity") val participantIdentity: String? = null,
    val timestamp: Long? = null,
)

class DataPacketException(message: String) : IllegalArgumentException(message)

data class DataPacket(val kind: DataPacketKind, val header: DataHeader = DataHeader(), val payload: ByteArray) {
    fun encode(): ByteArray {
        val h = RuvyraJson.encodeToString(DataHeader.serializer(), header).toByteArray(Charsets.UTF_8)
        if (h.size > 0xFFFF) throw DataPacketException("data packet header too large")
        return byteArrayOf(VERSION.toByte(), kind.code.toByte(), (h.size shr 8).toByte(), (h.size and 0xFF).toByte()) + h + payload
    }

    override fun equals(other: Any?): Boolean =
        other is DataPacket && kind == other.kind && header == other.header && payload.contentEquals(other.payload)

    override fun hashCode(): Int = 31 * (31 * kind.hashCode() + header.hashCode()) + payload.contentHashCode()

    companion object {
        const val VERSION = 1

        fun decode(b: ByteArray): DataPacket {
            if (b.size < 4) throw DataPacketException("data packet too short")
            if (b[0].toInt() != VERSION) throw DataPacketException("unsupported data packet version ${b[0]}")
            val kind = DataPacketKind.of(b[1].toInt() and 0xFF) ?: throw DataPacketException("invalid data packet kind ${b[1]}")
            val hlen = (b[2].toInt() and 0xFF shl 8) or (b[3].toInt() and 0xFF)
            if (4 + hlen > b.size) throw DataPacketException("data packet header length out of range")
            val header = if (hlen == 0) DataHeader() else try {
                RuvyraJson.decodeFromString(DataHeader.serializer(), String(b, 4, hlen, Charsets.UTF_8))
            } catch (e: Exception) {
                throw DataPacketException("data packet header is not JSON")
            }
            return DataPacket(kind, header, b.copyOfRange(4 + hlen, b.size))
        }
    }
}
