// Minimal fakes of the browser APIs the SDK uses, for tests under Node.

import { readFileSync, readdirSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

/** pkg/protocol/testdata: the Go server's wire fixtures (shared with the Go tests). */
export const FIXTURES = join(dirname(fileURLToPath(import.meta.url)), '../../../../../pkg/protocol/testdata');

export function fixture(dir: string, name: string): { type: string; payload: any } {
  return JSON.parse(readFileSync(join(FIXTURES, dir, name), 'utf8'));
}

export function fixtureNames(dir: string): string[] {
  return readdirSync(join(FIXTURES, dir)).filter((f) => f.endsWith('.json'));
}

export async function waitFor<T>(fn: () => T | undefined | false, what = 'condition', timeoutMs = 3000): Promise<T> {
  const end = Date.now() + timeoutMs;
  for (;;) {
    const v = fn();
    if (v) return v;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 5));
  }
}

export const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

class Listeners {
  private l = new Map<string, Set<(e: any) => void>>();
  addEventListener(type: string, fn: (e: any) => void, opts?: { once?: boolean }): void {
    const wrapped = opts?.once
      ? (e: any) => {
          this.removeEventListener(type, wrapped);
          fn(e);
        }
      : fn;
    if (!this.l.has(type)) this.l.set(type, new Set());
    this.l.get(type)!.add(wrapped);
  }
  removeEventListener(type: string, fn: (e: any) => void): void {
    this.l.get(type)?.delete(fn);
  }
  dispatch(type: string, e: any = {}): void {
    for (const fn of [...(this.l.get(type) ?? [])]) fn(e);
  }
}

// ---- WebSocket ----

export class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  static get last(): FakeWebSocket | undefined {
    return FakeWebSocket.instances[FakeWebSocket.instances.length - 1];
  }
  readyState = 0;
  sent: { type: string; payload: any }[] = [];
  onopen: ((e: any) => void) | null = null;
  onmessage: ((e: any) => void) | null = null;
  onclose: ((e: any) => void) | null = null;
  onerror: ((e: any) => void) | null = null;
  readonly params: URLSearchParams;

  constructor(readonly url: string) {
    this.params = new URL(url).searchParams;
    FakeWebSocket.instances.push(this);
    queueMicrotask(() => {
      if (this.readyState !== 0) return;
      this.readyState = 1;
      this.onopen?.({});
    });
  }

  send(data: string): void {
    this.sent.push(JSON.parse(data));
  }

  close(code = 1000, reason = ''): void {
    if (this.readyState >= 2) return;
    this.readyState = 3;
    queueMicrotask(() => this.onclose?.({ code, reason }));
  }

  // server side
  serverSend(type: string, payload: unknown): void {
    this.onmessage?.({ data: JSON.stringify({ type, payload }) });
  }
  serverClose(code = 1006, reason = ''): void {
    this.close(code, reason);
  }
  sentOf(type: string): any[] {
    return this.sent.filter((m) => m.type === type).map((m) => m.payload);
  }
}

// ---- media ----

let nextId = 1;

export class FakeMediaStreamTrack extends Listeners {
  readonly id = `mst-${nextId++}`;
  enabled = true;
  readyState = 'live';
  constructor(
    readonly kind: 'audio' | 'video',
    private settings: { width?: number; height?: number } = {},
  ) {
    super();
  }
  getSettings() {
    return this.settings;
  }
  stop(): void {
    this.readyState = 'ended';
  }
}

export class FakeMediaStream extends Listeners {
  constructor(
    private tracks: unknown[] = [],
    readonly id = `ms-${nextId++}`,
  ) {
    super();
  }
  getTracks() {
    return this.tracks;
  }
}

// ---- PeerConnection ----

export class FakeDataChannel extends Listeners {
  readyState: string = 'connecting';
  binaryType = 'blob';
  sent: Uint8Array[] = [];
  onmessage: ((e: any) => void) | null = null;
  constructor(
    readonly label: string,
    readonly init?: RTCDataChannelInit,
  ) {
    super();
  }
  send(d: Uint8Array): void {
    this.sent.push(d);
  }
  open(): void {
    this.readyState = 'open';
    this.dispatch('open');
  }
}

export class FakeSender {
  constructor(
    readonly track: FakeMediaStreamTrack,
    public params: { encodings: RTCRtpEncodingParameters[] },
  ) {}
  getParameters() {
    return structuredClone(this.params);
  }
  async setParameters(p: { encodings: RTCRtpEncodingParameters[] }) {
    this.params = p;
  }
}

export class FakePC extends Listeners {
  static instances: FakePC[] = [];
  localDescription: RTCSessionDescriptionInit | null = null;
  remoteDescription: RTCSessionDescriptionInit | null = null;
  connectionState = 'new';
  iceConnectionState = 'new';
  channels: FakeDataChannel[] = [];
  transceivers: { track: FakeMediaStreamTrack; init: RTCRtpTransceiverInit; sender: FakeSender }[] = [];
  removed: FakeSender[] = [];
  candidates: RTCIceCandidateInit[] = [];
  offers: { iceRestart: boolean }[] = [];
  closed = false;
  onicecandidate: ((e: any) => void) | null = null;
  ontrack: ((e: any) => void) | null = null;
  ondatachannel: ((e: any) => void) | null = null;

  constructor(readonly config: RTCConfiguration) {
    super();
    FakePC.instances.push(this);
  }

  createDataChannel(label: string, init?: RTCDataChannelInit) {
    const dc = new FakeDataChannel(label, init);
    this.channels.push(dc);
    return dc;
  }
  addTransceiver(track: FakeMediaStreamTrack, init: RTCRtpTransceiverInit) {
    const sender = new FakeSender(track, { encodings: structuredClone(init.sendEncodings ?? []) });
    this.transceivers.push({ track, init, sender });
    return { sender };
  }
  removeTrack(sender: FakeSender) {
    this.removed.push(sender);
  }
  async createOffer(opts: { iceRestart?: boolean } = {}) {
    this.offers.push({ iceRestart: !!opts.iceRestart });
    return { type: 'offer', sdp: `offer-${this.offers.length}` };
  }
  async createAnswer() {
    return { type: 'answer', sdp: 'answer-sdp' };
  }
  async setLocalDescription(d: RTCSessionDescriptionInit) {
    this.localDescription = d;
  }
  async setRemoteDescription(d: RTCSessionDescriptionInit) {
    this.remoteDescription = d;
  }
  async addIceCandidate(c: RTCIceCandidateInit) {
    this.candidates.push(c);
  }
  close() {
    this.closed = true;
  }
  setIceState(s: string) {
    this.iceConnectionState = s;
    this.connectionState = s === 'completed' ? 'connected' : s;
    this.dispatch('connectionstatechange');
  }
  /** Server-side: deliver a track as the subscriber's ontrack would. */
  deliverTrack(kind: 'audio' | 'video', participantSid: string, trackSid: string) {
    const track = new FakeMediaStreamTrack(kind);
    const stream = new FakeMediaStream([track], `${participantSid}|${trackSid}`);
    this.ontrack?.({ track, streams: [stream], receiver: { track } });
    return { track, stream };
  }
}

/** Installs MediaStream for code that constructs one. */
export function installGlobals(): void {
  (globalThis as any).MediaStream ??= FakeMediaStream;
}

export function resetFakes(): void {
  FakeWebSocket.instances = [];
  FakePC.instances = [];
}
