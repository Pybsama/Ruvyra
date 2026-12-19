// E2EE transform worker. Built as dist/e2ee-worker.js; create it with
//   new Worker(new URL('@ruvyra/client/e2ee-worker', import.meta.url), { type: 'module' })
// and hand it to E2EEManager.
//
// Frames reach it either through RTCRtpScriptTransform (`rtctransform` event)
// or, on browsers without it, as streams from createEncodedStreams()
// posted in an `encode` / `decode` message.

import { codecFromMime, decryptFrame, encryptFrame, FrameCryptoError, unencryptedBytes, type FrameCodec } from './frame';

export interface TransformOptions {
  operation: 'encode' | 'decode';
  kind: 'audio' | 'video';
  /** Sender identity (decode), used to pick per-participant keys. */
  participantIdentity?: string;
  /** Decode only: the track is not encrypted, pass frames through. */
  passthrough?: boolean;
}

export type WorkerRequest =
  | { type: 'setKey'; identity: string; index: number; key: CryptoKey; current: boolean }
  | { type: 'setLocalIdentity'; identity: string }
  | ({ type: 'transform'; readable: ReadableStream; writable: WritableStream } & TransformOptions);

export type WorkerEvent = { type: 'error'; identity: string; reason: FrameCryptoError['reason'] | 'no_local_key' };

interface KeyRing {
  keys: (CryptoKey | undefined)[];
  current: number;
}

interface EncodedFrame {
  data: ArrayBuffer;
  type?: 'key' | 'delta' | 'empty';
  getMetadata?(): { mimeType?: string };
}

/** '' is the shared (passphrase) key ring. */
const rings = new Map<string, KeyRing>();
let localIdentity = '';
const lastError = new Map<string, number>();

const scope = self as unknown as {
  onmessage: ((e: MessageEvent<WorkerRequest>) => void) | null;
  onrtctransform: ((e: { transformer: { readable: ReadableStream; writable: WritableStream; options: TransformOptions } }) => void) | null;
  postMessage(m: WorkerEvent): void;
};

scope.onmessage = (e) => {
  const m = e.data;
  switch (m.type) {
    case 'setKey': {
      const ring = rings.get(m.identity) ?? { keys: [], current: m.index };
      ring.keys[m.index] = m.key;
      if (m.current) ring.current = m.index;
      rings.set(m.identity, ring);
      break;
    }
    case 'setLocalIdentity':
      localIdentity = m.identity;
      break;
    case 'transform':
      pipe(m.readable, m.writable, m);
      break;
  }
};

scope.onrtctransform = (e) => {
  const t = e.transformer;
  pipe(t.readable, t.writable, t.options);
};

function pipe(readable: ReadableStream, writable: WritableStream, o: TransformOptions): void {
  const transform = new TransformStream<EncodedFrame, EncodedFrame>({
    transform: (frame, ctrl) => (o.operation === 'encode' ? encode(frame, ctrl, o) : decode(frame, ctrl, o)),
  });
  void readable.pipeThrough(transform).pipeTo(writable).catch(() => {});
}

function codecOf(frame: EncodedFrame, o: TransformOptions): FrameCodec {
  if (o.kind === 'audio') return 'opus';
  // Without metadata (older browsers) assume VP8, the server's default video codec.
  const c = codecFromMime(frame.getMetadata?.().mimeType);
  return c === 'unknown' ? 'vp8' : c;
}

function ringFor(identity: string): KeyRing | undefined {
  return rings.get(identity) ?? rings.get('');
}

async function encode(frame: EncodedFrame, ctrl: TransformStreamDefaultController<EncodedFrame>, o: TransformOptions): Promise<void> {
  const ring = ringFor(localIdentity);
  const key = ring?.keys[ring.current];
  if (!ring || !key) {
    report(localIdentity, 'no_local_key');
    return; // never send media in clear text
  }
  const data = new Uint8Array(frame.data);
  const prefix = unencryptedBytes(codecOf(frame, o), data, frame.type === 'key');
  const out = await encryptFrame(data, prefix, key, ring.current);
  frame.data = out.buffer as ArrayBuffer;
  ctrl.enqueue(frame);
}

async function decode(frame: EncodedFrame, ctrl: TransformStreamDefaultController<EncodedFrame>, o: TransformOptions): Promise<void> {
  if (o.passthrough || frame.data.byteLength === 0) {
    ctrl.enqueue(frame);
    return;
  }
  const identity = o.participantIdentity ?? '';
  const ring = ringFor(identity);
  const data = new Uint8Array(frame.data);
  const prefix = unencryptedBytes(codecOf(frame, o), data, frame.type === 'key');
  try {
    const out = await decryptFrame(data, prefix, (i) => ring?.keys[i]);
    frame.data = out.buffer as ArrayBuffer;
    ctrl.enqueue(frame);
  } catch (err) {
    report(identity, err instanceof FrameCryptoError ? err.reason : 'decrypt_failed');
  }
}

/** At most one error per participant per second. */
function report(identity: string, reason: WorkerEvent['reason']): void {
  const now = Date.now();
  if (now - (lastError.get(identity) ?? 0) < 1000) return;
  lastError.set(identity, now);
  scope.postMessage({ type: 'error', identity, reason });
}
