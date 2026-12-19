// E2EE frame codec (docs/Architecture.md §5.7). Pure functions over bytes and
// WebCrypto, shared by the transform worker and the tests.
//
//   unencrypted_prefix | ciphertext (+16-byte GCM tag) | IV(12) | key_index(1) | trailer_len(1)
//
// trailer_len is the IV length (12). The prefix stays readable so the SFU can
// still spot keyframes; it is authenticated as AES-GCM additional data.

export const IV_LENGTH = 12;
export const TRAILER_LENGTH = IV_LENGTH + 2;
const TAG_LENGTH = 16;
export const KEY_SALT = 'RuvyraFrameEncryptionKey';
export const PBKDF2_ITERATIONS = 100_000;

export type FrameCodec = 'vp8' | 'vp9' | 'av1' | 'h264' | 'opus' | 'unknown';

export class FrameCryptoError extends Error {
  override name = 'FrameCryptoError';
  constructor(
    readonly reason: 'missing_key' | 'invalid_frame' | 'decrypt_failed',
    message: string,
  ) {
    super(message);
  }
}

export function codecFromMime(mime: string | undefined): FrameCodec {
  const m = (mime ?? '').toLowerCase();
  if (m.endsWith('/vp8')) return 'vp8';
  if (m.endsWith('/vp9')) return 'vp9';
  if (m.endsWith('/av1')) return 'av1';
  if (m.endsWith('/h264')) return 'h264';
  if (m.endsWith('/opus')) return 'opus';
  return 'unknown';
}

/** Bytes at the start of a frame that stay in clear text. */
export function unencryptedBytes(codec: FrameCodec, data: Uint8Array, keyframe: boolean): number {
  switch (codec) {
    case 'vp8':
      return Math.min(data.length, keyframe ? 10 : 3);
    case 'opus':
      return Math.min(data.length, 1);
    case 'h264':
      return h264Prefix(data);
    default:
      return 0; // VP9/AV1: the SFU reads descriptors and header extensions
  }
}

/**
 * H.264 (Annex B): everything up to and including the NAL header of the first
 * slice (types 1 and 5). A frame without slices (parameter sets only) stays
 * entirely in clear text.
 */
export function h264Prefix(data: Uint8Array): number {
  for (let i = 0; i + 3 < data.length; i++) {
    if (data[i] !== 0 || data[i + 1] !== 0) continue;
    let header = -1;
    if (data[i + 2] === 1) header = i + 3;
    else if (data[i + 2] === 0 && data[i + 3] === 1) header = i + 4;
    if (header < 0 || header >= data.length) continue;
    const type = data[header]! & 0x1f;
    if (type === 1 || type === 5) return header + 1;
    i = header - 1;
  }
  return data.length;
}

/** Encrypts one frame. iv is random unless given (tests). */
export async function encryptFrame(
  data: Uint8Array,
  prefixLen: number,
  key: CryptoKey,
  keyIndex: number,
  iv: Uint8Array = crypto.getRandomValues(new Uint8Array(IV_LENGTH)),
): Promise<Uint8Array> {
  if (prefixLen >= data.length) return data; // nothing to protect (see h264Prefix)
  const prefix = data.subarray(0, prefixLen);
  const ct = new Uint8Array(
    await crypto.subtle.encrypt({ name: 'AES-GCM', iv: iv as BufferSource, additionalData: prefix as BufferSource }, key, data.subarray(prefixLen) as BufferSource),
  );
  const out = new Uint8Array(prefixLen + ct.length + TRAILER_LENGTH);
  out.set(prefix, 0);
  out.set(ct, prefixLen);
  out.set(iv, prefixLen + ct.length);
  out[out.length - 2] = keyIndex & 0xff;
  out[out.length - 1] = IV_LENGTH;
  return out;
}

/** Reads the key index from an encrypted frame's trailer. */
export function frameKeyIndex(data: Uint8Array): number | undefined {
  if (data.length < TRAILER_LENGTH + TAG_LENGTH || data[data.length - 1] !== IV_LENGTH) return undefined;
  return data[data.length - 2];
}

/** Decrypts one frame; throws FrameCryptoError. */
export async function decryptFrame(
  data: Uint8Array,
  prefixLen: number,
  keyFor: (index: number) => CryptoKey | undefined,
): Promise<Uint8Array> {
  if (prefixLen >= data.length) return data;
  const index = frameKeyIndex(data);
  if (index === undefined || data.length < prefixLen + TAG_LENGTH + TRAILER_LENGTH) {
    throw new FrameCryptoError('invalid_frame', 'frame has no E2EE trailer');
  }
  const key = keyFor(index);
  if (!key) throw new FrameCryptoError('missing_key', `no key at index ${index}`);
  const end = data.length - TRAILER_LENGTH;
  const iv = data.subarray(end, end + IV_LENGTH);
  let pt: ArrayBuffer;
  try {
    pt = await crypto.subtle.decrypt(
      { name: 'AES-GCM', iv: iv as BufferSource, additionalData: data.subarray(0, prefixLen) as BufferSource },
      key,
      data.subarray(prefixLen, end) as BufferSource,
    );
  } catch {
    throw new FrameCryptoError('decrypt_failed', 'wrong key or corrupted frame');
  }
  const out = new Uint8Array(prefixLen + pt.byteLength);
  out.set(data.subarray(0, prefixLen), 0);
  out.set(new Uint8Array(pt), prefixLen);
  return out;
}

/** AES-GCM-128 key from a shared passphrase (PBKDF2-SHA256, 100k iterations). */
export async function deriveKey(passphrase: string, salt = KEY_SALT): Promise<CryptoKey> {
  const enc = new TextEncoder();
  const base = await crypto.subtle.importKey('raw', enc.encode(passphrase), 'PBKDF2', false, ['deriveKey']);
  return crypto.subtle.deriveKey(
    { name: 'PBKDF2', salt: enc.encode(salt), iterations: PBKDF2_ITERATIONS, hash: 'SHA-256' },
    base,
    { name: 'AES-GCM', length: 128 },
    false,
    ['encrypt', 'decrypt'],
  );
}

/** AES-GCM-128 key from 16 raw bytes (per-participant keys distributed by the app). */
export async function importRawKey(raw: Uint8Array): Promise<CryptoKey> {
  if (raw.length !== 16) throw new Error('ruvyra: E2EE raw keys are 16 bytes (AES-128)');
  return crypto.subtle.importKey('raw', raw as BufferSource, { name: 'AES-GCM' }, false, ['encrypt', 'decrypt']);
}
