// E2EE for a Room: keys live in a KeyProvider, frames are transformed in a
// worker. The server only forwards ciphertext (docs/Architecture.md §5.7).
//
//   const keys = new KeyProvider();
//   await keys.setSharedPassphrase('correct horse battery staple');
//   const worker = new Worker(new URL('@ruvyra/client/e2ee-worker', import.meta.url), { type: 'module' });
//   const room = new Room({ e2ee: new E2EEManager(keys, worker) });
//
// Data channel messages are not encrypted by this layer.

import { TypedEmitter } from '../events';
import type { E2EEHooks } from '../room';
import type { TrackKind } from '../track';
import { deriveKey, importRawKey } from './frame';
import type { TransformOptions, WorkerEvent, WorkerRequest } from './worker';

export type KeyProviderEvents = {
  keySet: (identity: string, index: number, key: CryptoKey, current: boolean) => void;
};

/**
 * Holds the encryption keys. A shared passphrase key ('' identity) works for
 * everyone; per-participant keys (raw 16 bytes, distributed by the app) take
 * precedence for that participant. Each ring has up to 256 indexes, so keys
 * can be rotated: set the new key at the next index with current=true.
 */
export class KeyProvider extends TypedEmitter<KeyProviderEvents> {
  private keys: { identity: string; index: number; key: CryptoKey; current: boolean }[] = [];

  async setSharedPassphrase(passphrase: string, index = 0, current = true): Promise<void> {
    this.set('', index, await deriveKey(passphrase), current);
  }

  async setSharedKey(raw: Uint8Array, index = 0, current = true): Promise<void> {
    this.set('', index, await importRawKey(raw), current);
  }

  async setParticipantKey(identity: string, raw: Uint8Array, index = 0, current = true): Promise<void> {
    if (!identity) throw new Error('ruvyra: participant identity required');
    this.set(identity, index, await importRawKey(raw), current);
  }

  /** Every key set so far, in order (replayed into new workers). */
  entries(): readonly { identity: string; index: number; key: CryptoKey; current: boolean }[] {
    return this.keys;
  }

  private set(identity: string, index: number, key: CryptoKey, current: boolean): void {
    if (!Number.isInteger(index) || index < 0 || index > 255) throw new Error('ruvyra: key index must be 0..255');
    this.keys = this.keys.filter((k) => !(k.identity === identity && k.index === index));
    this.keys.push({ identity, index, key, current });
    this.emit('keySet', identity, index, key, current);
  }
}

export type E2EEEvents = {
  /** Frames from identity could not be decrypted (wrong or missing key). Rate-limited. */
  decryptionFailed: (identity: string, reason: string) => void;
  /** We have no key to encrypt with: our media is not being sent. */
  encryptionKeyMissing: () => void;
};

interface ScriptTransformCtor {
  new (worker: Worker, options: TransformOptions): unknown;
}

/** Whether the browser has RTCRtpScriptTransform (Safari, Firefox, recent Chrome). */
export function supportsScriptTransform(): boolean {
  return typeof (globalThis as { RTCRtpScriptTransform?: unknown }).RTCRtpScriptTransform === 'function';
}

/** Whether this browser can do E2EE at all. */
export function isE2EESupported(): boolean {
  return (
    supportsScriptTransform() ||
    (typeof RTCRtpSender !== 'undefined' && 'createEncodedStreams' in RTCRtpSender.prototype)
  );
}

export class E2EEManager extends TypedEmitter<E2EEEvents> implements E2EEHooks {
  private readonly scriptTransform = supportsScriptTransform();

  constructor(
    readonly keyProvider: KeyProvider,
    private readonly worker: Worker,
  ) {
    super();
    if (!isE2EESupported()) throw new Error('ruvyra: this browser does not support end-to-end encryption');
    for (const k of keyProvider.entries()) this.post({ type: 'setKey', ...k });
    keyProvider.on('keySet', (identity, index, key, current) => this.post({ type: 'setKey', identity, index, key, current }));
    worker.addEventListener('message', (e: MessageEvent<WorkerEvent>) => {
      if (e.data?.type !== 'error') return;
      if (e.data.reason === 'no_local_key') this.emit('encryptionKeyMissing');
      else this.emit('decryptionFailed', e.data.identity, e.data.reason);
    });
  }

  /** Chrome without RTCRtpScriptTransform needs insertable streams on every PC. */
  get rtcConfig(): (Partial<RTCConfiguration> & Record<string, unknown>) | undefined {
    return this.scriptTransform ? undefined : { encodedInsertableStreams: true };
  }

  setLocalIdentity(identity: string): void {
    this.post({ type: 'setLocalIdentity', identity });
  }

  setupSender(sender: RTCRtpSender, kind: TrackKind): void {
    this.attach(sender, { operation: 'encode', kind });
  }

  setupReceiver(receiver: RTCRtpReceiver, kind: TrackKind, participantIdentity: string, encrypted: boolean): void {
    // In insertable-streams mode every receiver must be piped, encrypted or not.
    if (!encrypted && this.scriptTransform) return;
    this.attach(receiver, { operation: 'decode', kind, participantIdentity, passthrough: !encrypted });
  }

  private attach(target: RTCRtpSender | RTCRtpReceiver, options: TransformOptions): void {
    if (this.scriptTransform) {
      const Ctor = (globalThis as unknown as { RTCRtpScriptTransform: ScriptTransformCtor }).RTCRtpScriptTransform;
      (target as unknown as { transform: unknown }).transform = new Ctor(this.worker, options);
      return;
    }
    const { readable, writable } = (target as unknown as { createEncodedStreams(): { readable: ReadableStream; writable: WritableStream } }).createEncodedStreams();
    this.worker.postMessage({ type: 'transform', readable, writable, ...options } satisfies WorkerRequest, [readable as unknown as Transferable, writable as unknown as Transferable]);
  }

  private post(m: WorkerRequest): void {
    this.worker.postMessage(m);
  }
}
