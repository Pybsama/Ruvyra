// Data packet frame (docs/Architecture.md §5.6), sent on the `_reliable` and
// `_lossy` DataChannels:
//
//   ver=1 (u8) | kind (u8) | header_len (u16 BE) | header (JSON) | payload
//
// The server overwrites participant_sid / participant_identity with the
// sender's real values.

export const DATA_PACKET_VERSION = 1;
export const RELIABLE_CHANNEL = '_reliable';
export const LOSSY_CHANNEL = '_lossy';

export enum DataPacketKind {
  User = 1,
  Chat = 2,
  Transcription = 3,
  RpcRequest = 4,
  RpcResponse = 5,
}

export interface DataHeader {
  topic?: string;
  destination_identities?: string[];
  id?: string;
  participant_sid?: string;
  participant_identity?: string;
  timestamp?: number;
}

export interface DataPacket {
  kind: DataPacketKind;
  header: DataHeader;
  payload: Uint8Array;
}

export class DataPacketError extends Error {
  override name = 'DataPacketError';
}

const enc = new TextEncoder();
const dec = new TextDecoder();

/** Encodes a data packet frame. */
export function encodeDataPacket(p: DataPacket): Uint8Array {
  if (!(p.kind >= DataPacketKind.User && p.kind <= DataPacketKind.RpcResponse)) {
    throw new DataPacketError(`invalid data packet kind ${p.kind}`);
  }
  const header = enc.encode(JSON.stringify(p.header ?? {}));
  if (header.length > 0xffff) throw new DataPacketError('data packet header too large');
  const out = new Uint8Array(4 + header.length + p.payload.length);
  out[0] = DATA_PACKET_VERSION;
  out[1] = p.kind;
  out[2] = header.length >> 8;
  out[3] = header.length & 0xff;
  out.set(header, 4);
  out.set(p.payload, 4 + header.length);
  return out;
}

/** Decodes a data packet frame; throws DataPacketError when malformed. */
export function decodeDataPacket(data: ArrayBuffer | Uint8Array): DataPacket {
  const b = data instanceof Uint8Array ? data : new Uint8Array(data);
  if (b.length < 4) throw new DataPacketError('data packet too short');
  if (b[0] !== DATA_PACKET_VERSION) throw new DataPacketError(`unsupported data packet version ${b[0]}`);
  const kind = b[1]!;
  if (!(kind >= DataPacketKind.User && kind <= DataPacketKind.RpcResponse)) {
    throw new DataPacketError(`invalid data packet kind ${kind}`);
  }
  const hlen = (b[2]! << 8) | b[3]!;
  if (4 + hlen > b.length) throw new DataPacketError('data packet header length out of range');
  let header: DataHeader = {};
  if (hlen > 0) {
    try {
      header = JSON.parse(dec.decode(b.subarray(4, 4 + hlen))) as DataHeader;
    } catch {
      throw new DataPacketError('data packet header is not JSON');
    }
  }
  return { kind, header, payload: b.slice(4 + hlen) };
}
