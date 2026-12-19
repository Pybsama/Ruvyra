// E2EE frame codec (Architecture §5.7).

import { describe, expect, it } from 'vitest';
import {
  FrameCryptoError,
  decryptFrame,
  deriveKey,
  encryptFrame,
  importRawKey,
  unencryptedBytes,
} from '../src/index';
import { IV_LENGTH, TRAILER_LENGTH, codecFromMime, frameKeyIndex, h264Prefix } from '../src/e2ee/frame';
import { KeyProvider } from '../src/e2ee/manager';

const bytes = (n: number, seed = 1) => Uint8Array.from({ length: n }, (_, i) => (i * 31 + seed) & 0xff);

describe('frame layout', () => {
  it('keeps the prefix, appends IV, key index and trailer length', async () => {
    const key = await importRawKey(bytes(16));
    const frame = bytes(100);
    const iv = bytes(IV_LENGTH, 7);
    const out = await encryptFrame(frame, 10, key, 3, iv);
    expect(out.length).toBe(100 + 16 + TRAILER_LENGTH); // + GCM tag + trailer
    expect([...out.subarray(0, 10)]).toEqual([...frame.subarray(0, 10)]);
    expect([...out.subarray(out.length - TRAILER_LENGTH, out.length - 2)]).toEqual([...iv]);
    expect(out[out.length - 2]).toBe(3);
    expect(out[out.length - 1]).toBe(IV_LENGTH);
    expect(frameKeyIndex(out)).toBe(3);
    expect([...out.subarray(10, 100)]).not.toEqual([...frame.subarray(10)]);
  });

  it('round-trips with the matching key index', async () => {
    const k0 = await importRawKey(bytes(16, 1));
    const k1 = await importRawKey(bytes(16, 2));
    const frame = bytes(500);
    const out = await encryptFrame(frame, 3, k1, 1);
    const back = await decryptFrame(out, 3, (i) => [k0, k1][i]);
    expect(back).toEqual(frame);
  });

  it('uses a fresh IV per frame', async () => {
    const key = await importRawKey(bytes(16));
    const a = await encryptFrame(bytes(50), 1, key, 0);
    const b = await encryptFrame(bytes(50), 1, key, 0);
    expect(a).not.toEqual(b);
  });

  it('fails on a wrong key, a tampered prefix or ciphertext, and a missing key', async () => {
    const key = await importRawKey(bytes(16, 1));
    const other = await importRawKey(bytes(16, 2));
    const out = await encryptFrame(bytes(80), 10, key, 0);
    const reason = (p: Promise<unknown>) => p.then(() => 'ok', (e) => (e instanceof FrameCryptoError ? e.reason : String(e)));

    expect(await reason(decryptFrame(out, 10, () => other))).toBe('decrypt_failed');
    const prefix = out.slice();
    prefix[0]! ^= 1; // the prefix is authenticated
    expect(await reason(decryptFrame(prefix, 10, () => key))).toBe('decrypt_failed');
    const body = out.slice();
    body[20]! ^= 1;
    expect(await reason(decryptFrame(body, 10, () => key))).toBe('decrypt_failed');
    expect(await reason(decryptFrame(out, 10, () => undefined))).toBe('missing_key');
    expect(await reason(decryptFrame(bytes(80), 10, () => key))).toBe('invalid_frame');
  });

  it('derives the same key from the same passphrase', async () => {
    const a = await deriveKey('correct horse');
    const b = await deriveKey('correct horse');
    const c = await deriveKey('wrong horse');
    const out = await encryptFrame(bytes(60), 1, a, 0);
    expect(await decryptFrame(out, 1, () => b)).toEqual(bytes(60));
    await expect(decryptFrame(out, 1, () => c)).rejects.toThrow(FrameCryptoError);
  });

  it('rejects raw keys that are not 16 bytes', async () => {
    await expect(importRawKey(bytes(32))).rejects.toThrow(/16 bytes/);
  });
});

describe('unencrypted prefix per codec', () => {
  it('VP8: 10 bytes on keyframes, 3 on delta frames', () => {
    expect(unencryptedBytes('vp8', bytes(100), true)).toBe(10);
    expect(unencryptedBytes('vp8', bytes(100), false)).toBe(3);
    expect(unencryptedBytes('vp8', bytes(2), true)).toBe(2);
  });
  it('Opus: 1 byte; VP9/AV1: none', () => {
    expect(unencryptedBytes('opus', bytes(40), false)).toBe(1);
    expect(unencryptedBytes('vp9', bytes(40), true)).toBe(0);
    expect(unencryptedBytes('av1', bytes(40), true)).toBe(0);
  });
  it('H.264: up to and including the first slice NAL header', () => {
    // SPS (7), PPS (8), IDR slice (5)
    const f = new Uint8Array([0, 0, 0, 1, 0x67, 1, 2, 0, 0, 1, 0x68, 3, 0, 0, 1, 0x65, 9, 9, 9]);
    expect(h264Prefix(f)).toBe(16);
    expect(unencryptedBytes('h264', f, true)).toBe(16);
    // Non-IDR slice (1) after a 3-byte start code
    expect(h264Prefix(new Uint8Array([0, 0, 1, 0x41, 5, 5]))).toBe(4);
    // Parameter sets only: nothing to encrypt
    const ps = new Uint8Array([0, 0, 0, 1, 0x67, 1, 2]);
    expect(h264Prefix(ps)).toBe(ps.length);
  });
  it('maps MIME types', () => {
    expect(codecFromMime('video/VP8')).toBe('vp8');
    expect(codecFromMime('video/H264')).toBe('h264');
    expect(codecFromMime('audio/opus')).toBe('opus');
    expect(codecFromMime(undefined)).toBe('unknown');
  });
  it('leaves a frame with nothing to protect unchanged', async () => {
    const key = await importRawKey(bytes(16));
    const ps = new Uint8Array([0, 0, 0, 1, 0x67, 1, 2]);
    const out = await encryptFrame(ps, ps.length, key, 0);
    expect(out).toBe(ps);
    expect(await decryptFrame(out, ps.length, () => key)).toBe(ps);
  });
});

describe('KeyProvider', () => {
  it('emits and keeps keys, replacing the same identity and index', async () => {
    const kp = new KeyProvider();
    const seen: string[] = [];
    kp.on('keySet', (id, index, _k, current) => seen.push(`${id}/${index}/${current}`));
    await kp.setSharedPassphrase('p');
    await kp.setParticipantKey('bob', bytes(16), 1, false);
    await kp.setSharedPassphrase('p2', 0);
    expect(seen).toEqual(['/0/true', 'bob/1/false', '/0/true']);
    expect(kp.entries().map((e) => `${e.identity}/${e.index}`)).toEqual(['bob/1', '/0']);
    await expect(kp.setSharedKey(bytes(16), 256)).rejects.toThrow(/0\.\.255/);
  });
});
