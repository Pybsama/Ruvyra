// Room: one connection to a Ruvyra room (docs/Architecture.md §3, §5).
//
// connect() opens the signal WebSocket, then two PeerConnections: the
// publisher (we offer; carries our tracks and the `_reliable`/`_lossy` data
// channels) and the subscriber (the server offers; carries everyone else's
// media and data). A dropped socket is resumed within 15 s with the same
// participant SID; `leave{action:"reconnect"}` (server drain) starts a fresh
// session and republishes our tracks.

import { DataPacketKind, LOSSY_CHANNEL, RELIABLE_CHANNEL, decodeDataPacket } from './datapacket';
import { TypedEmitter } from './events';
import {
  LocalParticipant,
  RemoteParticipant,
  type LocalEngine,
  type Participant,
} from './participant';
import {
  isNewerInfo,
  toWireCandidate,
  type ConnectionQuality,
  type JoinResponse,
  type LeaveRequest,
  type ParticipantInfo,
  type RoomInfo,
  type ServerInfo,
  type ServerMessage,
  type StreamState,
  type TrackInfo,
  type VideoQuality,
} from './protocol';
import { ConnectionError, SignalClient } from './signal';
import {
  RemoteTrack,
  type LocalTrackPublication,
  type RemoteTrackPublication,
  type SignalSender,
  type SubscriptionStatus,
  type TrackKind,
  type TrackPublication,
} from './track';
import { PCTransport, type PCFactory } from './transport';

/** Hooks an end-to-end encryption implementation plugs into (see `@ruvyra/client/e2ee`). */
export interface E2EEHooks {
  /** Extra PeerConnection configuration (e.g. `encodedInsertableStreams`). */
  rtcConfig?: Partial<RTCConfiguration> & Record<string, unknown>;
  /** Called for every new sender on the publisher PC. */
  setupSender(sender: RTCRtpSender, kind: TrackKind): void;
  /**
   * Called for every received track before it is handed to the app.
   * encrypted: the publisher announced `encryption: "gcm"`.
   */
  setupReceiver(receiver: RTCRtpReceiver, kind: TrackKind, participantIdentity: string, encrypted: boolean): void;
  /** Our identity, after each join (per-participant keys). */
  setLocalIdentity?(identity: string): void;
}

export interface RoomOptions {
  /** Subscribe to every track automatically. Default true. */
  autoSubscribe?: boolean;
  /** Receive video at the size it is rendered, and pause hidden video. Default true. */
  adaptiveStream?: boolean;
  /** Turn off simulcast layers nobody receives. Default true. */
  dynacast?: boolean;
  /** Use only TURN relay candidates. */
  forceRelay?: boolean;
  /** Resume / reconnect automatically after network failures. Default true. */
  reconnect?: boolean;
  /** Extra RTCConfiguration (merged; ICE servers from the server are added). */
  rtcConfig?: RTCConfiguration;
  /** End-to-end encryption. */
  e2ee?: E2EEHooks;
  /** Max wait for the join response, ms. Default 15000. */
  connectTimeoutMs?: number;
  /** Test seams: WebSocket and RTCPeerConnection implementations. */
  WebSocket?: typeof WebSocket;
  pcFactory?: PCFactory;
}

export enum ConnectionState {
  Disconnected = 'disconnected',
  Connecting = 'connecting',
  Connected = 'connected',
  Reconnecting = 'reconnecting',
}

export interface ChatMessage {
  id?: string;
  timestamp: number;
  message: string;
}

export type RoomEvents = {
  connectionStateChanged: (state: ConnectionState) => void;
  connected: () => void;
  /** reason: the server's leave reason, or 'client_initiated' / 'reconnect_failed'. */
  disconnected: (reason: string) => void;
  reconnecting: () => void;
  reconnected: () => void;
  participantConnected: (p: RemoteParticipant) => void;
  participantDisconnected: (p: RemoteParticipant) => void;
  trackPublished: (pub: RemoteTrackPublication, p: RemoteParticipant) => void;
  trackUnpublished: (pub: RemoteTrackPublication, p: RemoteParticipant) => void;
  trackSubscribed: (track: RemoteTrack, pub: RemoteTrackPublication, p: RemoteParticipant) => void;
  trackUnsubscribed: (track: RemoteTrack, pub: RemoteTrackPublication, p: RemoteParticipant) => void;
  trackSubscriptionFailed: (trackSid: string, error: string) => void;
  trackSubscriptionPermissionChanged: (pub: RemoteTrackPublication, status: SubscriptionStatus, p: RemoteParticipant) => void;
  trackStreamStateChanged: (pub: RemoteTrackPublication, state: StreamState, p: RemoteParticipant) => void;
  trackMuted: (pub: TrackPublication, p: Participant) => void;
  trackUnmuted: (pub: TrackPublication, p: Participant) => void;
  localTrackPublished: (pub: LocalTrackPublication, p: LocalParticipant) => void;
  localTrackUnpublished: (pub: LocalTrackPublication, p: LocalParticipant) => void;
  activeSpeakersChanged: (speakers: Participant[]) => void;
  connectionQualityChanged: (q: ConnectionQuality, p: Participant) => void;
  participantMetadataChanged: (prev: string, p: Participant) => void;
  participantNameChanged: (name: string, p: Participant) => void;
  participantAttributesChanged: (changed: Record<string, string>, p: Participant) => void;
  participantPermissionsChanged: (p: Participant) => void;
  roomMetadataChanged: (metadata: string) => void;
  dataReceived: (payload: Uint8Array, p: RemoteParticipant | undefined, kind: DataPacketKind, topic: string | undefined) => void;
  chatMessage: (msg: ChatMessage, p: RemoteParticipant | undefined) => void;
  tokenRefreshed: (token: string) => void;
};

/** Matches the server's resume window (rtc.ResumeWindow). */
const RESUME_WINDOW_MS = 15_000;
const FULL_RECONNECT_WINDOW_MS = 30_000;
const MAX_DATA_PACKET_SIZE = 15_360;

interface Parked {
  track: MediaStreamTrack;
  receiver: RTCRtpReceiver;
  stream?: MediaStream;
}

export class Room extends TypedEmitter<RoomEvents> {
  readonly options: Required<Pick<RoomOptions, 'autoSubscribe' | 'adaptiveStream' | 'dynacast' | 'reconnect'>> & RoomOptions;
  readonly localParticipant: LocalParticipant;
  readonly remoteParticipants = new Map<string, RemoteParticipant>();
  state = ConnectionState.Disconnected;
  roomInfo?: RoomInfo;
  serverInfo?: ServerInfo;
  activeSpeakers: Participant[] = [];

  private url = '';
  private token = '';
  private signal?: SignalClient;
  private publisher?: PCTransport;
  private subscriber?: PCTransport;
  private reliableDC?: RTCDataChannel;
  private lossyDC?: RTCDataChannel;
  /** Participants that left: sid → version of their disconnected info. */
  private left = new Map<string, number>();
  /** Tracks that arrived before the participant info describing them. */
  private parked = new Map<string, Parked>();
  private acks = new Map<string, { resolve: (t: TrackInfo) => void; reject: (e: Error) => void; timer: ReturnType<typeof setTimeout> }>();
  private reconnecting = false;
  private session = 0;
  private readonly send: SignalSender = (type, payload) => this.signal?.send(type, payload) ?? false;

  constructor(options: RoomOptions = {}) {
    super();
    this.options = {
      ...options,
      autoSubscribe: options.autoSubscribe ?? true,
      adaptiveStream: options.adaptiveStream ?? true,
      dynacast: options.dynacast ?? true,
      reconnect: options.reconnect ?? true,
    };
    this.localParticipant = new LocalParticipant(emptyInfo());
    this.forwardLocalEvents();
  }

  get name(): string {
    return this.roomInfo?.name ?? '';
  }
  get sid(): string {
    return this.roomInfo?.sid ?? '';
  }
  get metadata(): string {
    return this.roomInfo?.metadata ?? '';
  }
  /** The latest token (the server refreshes it before it expires). */
  get currentToken(): string {
    return this.token;
  }

  getParticipantBySid(sid: string): Participant | undefined {
    if (sid === this.localParticipant.sid) return this.localParticipant;
    return this.remoteParticipants.get(sid);
  }

  getParticipantByIdentity(identity: string): Participant | undefined {
    if (identity === this.localParticipant.identity) return this.localParticipant;
    for (const p of this.remoteParticipants.values()) if (p.identity === identity) return p;
    return undefined;
  }

  /** Joins the room. Rejects with ConnectionError when the join fails. */
  async connect(url: string, token: string): Promise<void> {
    if (this.state !== ConnectionState.Disconnected) throw new Error('ruvyra: already connected');
    this.url = url;
    this.token = token;
    this.setState(ConnectionState.Connecting);
    // disconnect() during the join bumps the session: this attempt is then
    // abandoned without touching a newer connect() (React StrictMode does
    // connect → disconnect → connect on mount).
    const session = ++this.session;
    try {
      const joining = this.openSignal();
      const signal = this.signal;
      const join = await joining;
      if (session !== this.session) {
        signal?.close(true);
        throw new ConnectionError('connect cancelled by disconnect()');
      }
      this.applyJoin(join, true);
      this.setupPeerConnections(join);
    } catch (err) {
      if (session === this.session) {
        this.teardown();
        this.setState(ConnectionState.Disconnected);
      }
      throw err;
    }
    this.setState(ConnectionState.Connected);
    this.emit('connected');
  }

  /** Leaves the room and stops the tracks the SDK captured. */
  async disconnect(): Promise<void> {
    this.close('client_initiated', true);
  }

  /** Testing: drops the signal socket as a network failure would. */
  simulateSignalDrop(): void {
    this.signal?.simulateDrop();
  }

  // ---- connection ----

  private openSignal(resumeSid?: string): Promise<JoinResponse> {
    const session = this.session;
    this.signal = new SignalClient({
      onMessage: (m) => {
        if (session === this.session) this.handleMessage(m);
      },
      onClose: (reason) => {
        if (session === this.session) this.onSignalClosed(reason);
      },
    });
    return this.signal.connect(this.url, this.token, {
      autoSubscribe: this.options.autoSubscribe,
      adaptiveStream: this.options.adaptiveStream,
      ...(resumeSid ? { resumeSid } : {}),
      ...(this.options.WebSocket ? { WebSocket: this.options.WebSocket } : {}),
      timeoutMs: this.options.connectTimeoutMs ?? 15_000,
    });
  }

  private setupPeerConnections(join: JoinResponse): void {
    const config: RTCConfiguration = { ...(this.options.rtcConfig ?? {}), ...(this.options.e2ee?.rtcConfig ?? {}) };
    config.iceServers = [
      ...(config.iceServers ?? []),
      ...(join.ice_servers ?? []).map((s) => {
        const out: RTCIceServer = { urls: s.urls };
        if (s.username) out.username = s.username;
        if (s.credential) out.credential = s.credential;
        return out;
      }),
    ];
    if (this.options.forceRelay || join.client_configuration?.force_relay) config.iceTransportPolicy = 'relay';

    const factory = this.options.pcFactory;
    this.publisher = new PCTransport(
      config,
      {
        onOffer: (sd) => this.send('offer', sd),
        onIceCandidate: (c) => this.send('trickle', { candidate: toWireCandidate(c), target: 'publisher' }),
      },
      factory,
    );
    this.subscriber = new PCTransport(
      config,
      { onIceCandidate: (c) => this.send('trickle', { candidate: toWireCandidate(c), target: 'subscriber' }) },
      factory,
    );
    const sub = this.subscriber;
    sub.pc.ontrack = (ev) => this.onTrack(ev);
    sub.pc.ondatachannel = (ev) => this.wireDataChannel(ev.channel);
    for (const t of [this.publisher, this.subscriber]) {
      t.pc.addEventListener('connectionstatechange', () => {
        if (t.pc.connectionState === 'failed' && this.state === ConnectionState.Connected) {
          void this.startReconnect(false, 'peer connection failed');
        }
      });
    }

    this.reliableDC = this.publisher.pc.createDataChannel(RELIABLE_CHANNEL, { ordered: true });
    this.lossyDC = this.publisher.pc.createDataChannel(LOSSY_CHANNEL, { ordered: false, maxRetransmits: 0 });
    this.publisher.negotiate();

    const e2ee = this.options.e2ee;
    const engine: LocalEngine = {
      signal: this.send,
      publisher: () => this.publisher,
      waitTrackPublished: (cid, timeoutMs) => this.waitTrackPublished(cid, timeoutMs),
      dataChannel: (reliable) => (reliable ? this.reliableDC : this.lossyDC),
      encryption: () => (e2ee ? 'gcm' : 'none'),
      maxDataPacketSize: MAX_DATA_PACKET_SIZE,
      ...(e2ee ? { setupSenderEncryption: (s: RTCRtpSender, k: TrackKind) => e2ee.setupSender(s, k) } : {}),
    };
    this.localParticipant.setEngine(engine);
  }

  private waitTrackPublished(cid: string, timeoutMs: number): Promise<TrackInfo> {
    return new Promise((resolve, reject) => {
      this.acks.get(cid)?.reject(new Error('ruvyra: superseded'));
      const timer = setTimeout(() => {
        this.acks.delete(cid);
        reject(new Error('ruvyra: the server did not acknowledge the track (check can_publish and track limits)'));
      }, timeoutMs);
      this.acks.set(cid, { resolve, reject, timer });
    });
  }

  private wireDataChannel(dc: RTCDataChannel): void {
    dc.binaryType = 'arraybuffer';
    dc.onmessage = (ev: MessageEvent) => {
      if (typeof ev.data === 'string') return;
      let pkt;
      try {
        pkt = decodeDataPacket(ev.data as ArrayBuffer);
      } catch {
        return;
      }
      const sid = pkt.header.participant_sid;
      const from = sid ? this.remoteParticipants.get(sid) : undefined;
      this.emit('dataReceived', pkt.payload, from, pkt.kind, pkt.header.topic);
      if (pkt.kind === DataPacketKind.Chat) {
        const msg: ChatMessage = { timestamp: pkt.header.timestamp ?? Date.now(), message: new TextDecoder().decode(pkt.payload) };
        if (pkt.header.id) msg.id = pkt.header.id;
        this.emit('chatMessage', msg, from);
      }
    };
  }

  private onSignalClosed(reason: string): void {
    if (this.state === ConnectionState.Connected) void this.startReconnect(false, reason);
  }

  /**
   * Resume (same session, within 15 s) or full reconnect (new session,
   * tracks republished). A resume that the server answers with a new
   * session turns into a full reconnect.
   */
  private async startReconnect(full: boolean, why: string): Promise<void> {
    if (this.reconnecting || this.isClosed()) return;
    if (!this.options.reconnect) {
      this.close(why, false);
      return;
    }
    this.reconnecting = true;
    this.setState(ConnectionState.Reconnecting);
    this.emit('reconnecting');
    try {
      if (!full) {
        const r = await this.tryResume();
        if (r === 'resumed') return this.reconnected();
        if (r === 'stopped') return;
      }
      if (await this.tryFullReconnect()) return this.reconnected();
      if (!this.isClosed()) this.close('reconnect_failed', false);
    } finally {
      this.reconnecting = false;
    }
  }

  private reconnected(): void {
    this.setState(ConnectionState.Connected);
    this.emit('reconnected');
  }

  private async tryResume(): Promise<'resumed' | 'new_session' | 'stopped'> {
    const sid = this.localParticipant.sid;
    const deadline = Date.now() + RESUME_WINDOW_MS;
    let backoff = 200;
    while (Date.now() < deadline) {
      if (this.isClosed()) return 'stopped';
      this.signal?.close(false);
      this.session++;
      try {
        const join = await this.openSignal(sid);
        if (join.participant.sid !== sid) {
          // The session expired: the server joined us afresh.
          this.signal?.close(true);
          return 'new_session';
        }
        this.applyJoin(join, false);
        const pub = this.publisher;
        pub?.restartNegotiation(!pub.iceHealthy);
        return 'resumed';
      } catch (err) {
        if (err instanceof ConnectionError && err.leave) return 'new_session';
      }
      await sleep(backoff);
      backoff = Math.min(backoff * 2, 2000);
    }
    return 'new_session';
  }

  private async tryFullReconnect(): Promise<boolean> {
    const deadline = Date.now() + FULL_RECONNECT_WINDOW_MS;
    let backoff = 300;
    while (Date.now() < deadline) {
      if (this.isClosed()) return false;
      this.teardownTransport();
      this.session++;
      try {
        const join = await this.openSignal();
        this.applyJoin(join, true);
        this.setupPeerConnections(join);
        await this.localParticipant.republishAll();
        return true;
      } catch (err) {
        if (err instanceof ConnectionError && err.leave) {
          this.close(err.leave.reason, false);
          return false;
        }
      }
      await sleep(backoff);
      backoff = Math.min(backoff * 2, 3000);
    }
    return false;
  }

  private close(reason: string, sendLeave: boolean): void {
    if (this.isClosed()) return;
    this.session++;
    this.signal?.close(sendLeave);
    this.teardown();
    this.localParticipant.stopOwnedTracks();
    this.setState(ConnectionState.Disconnected);
    this.emit('disconnected', reason);
  }

  private teardownTransport(): void {
    this.signal?.close(false);
    this.signal = undefined;
    this.publisher?.close();
    this.subscriber?.close();
    this.publisher = undefined;
    this.subscriber = undefined;
    this.reliableDC = undefined;
    this.lossyDC = undefined;
    this.parked.clear();
    for (const a of this.acks.values()) {
      clearTimeout(a.timer);
      a.reject(new Error('ruvyra: connection closed'));
    }
    this.acks.clear();
  }

  private teardown(): void {
    this.teardownTransport();
    this.localParticipant.setEngine(undefined);
    for (const p of [...this.remoteParticipants.values()]) this.removeParticipant(p);
    this.left.clear();
    this.activeSpeakers = [];
  }

  /** A method, not an inline comparison: TS would narrow state across awaits. */
  private isClosed(): boolean {
    return this.state === ConnectionState.Disconnected;
  }

  private setState(s: ConnectionState): void {
    if (s === this.state) return;
    this.state = s;
    this.emit('connectionStateChanged', s);
  }

  // ---- participants ----

  /**
   * Applies a join response. full: a new session (versions restart, the
   * subscriber PC is new). Otherwise a resume of the same session.
   */
  private applyJoin(join: JoinResponse, full: boolean): void {
    const prevMeta = this.roomInfo?.metadata;
    this.roomInfo = join.room;
    this.serverInfo = join.server_info;
    if (prevMeta !== undefined && prevMeta !== join.room.metadata) this.emit('roomMetadataChanged', join.room.metadata);

    if (full) this.localParticipant.setInfo(join.participant);
    else this.localParticipant.update(join.participant);
    this.options.e2ee?.setLocalIdentity?.(join.participant.identity);

    const others = join.other_participants ?? [];
    const present = new Set(others.map((p) => p.sid));
    for (const p of [...this.remoteParticipants.values()]) {
      if (!present.has(p.sid)) this.removeParticipant(p);
    }
    if (full) {
      this.left.clear();
      for (const p of this.remoteParticipants.values()) p.clearSubscriptions();
    }
    for (const info of others) this.applyParticipantInfo(info, full);
  }

  private applyParticipantInfo(info: ParticipantInfo, force = false): void {
    if (info.sid === this.localParticipant.sid) {
      this.localParticipant.update(info);
      return;
    }
    const tomb = this.left.get(info.sid);
    if (tomb !== undefined && (!info.version || info.version <= tomb)) return;
    const existing = this.remoteParticipants.get(info.sid);
    if (info.state === 'disconnected') {
      if (existing && !isNewerInfo(existing.info, info)) return;
      this.left.set(info.sid, info.version ?? 0);
      if (existing) this.removeParticipant(existing);
      return;
    }
    if (existing) {
      if (existing.update(info, force)) this.deliverParked(existing);
      return;
    }
    const p = new RemoteParticipant(info, this.send, this.options.autoSubscribe, this.options.adaptiveStream);
    this.forwardRemoteEvents(p);
    this.remoteParticipants.set(p.sid, p);
    this.emit('participantConnected', p);
    for (const pub of p.publications.values()) this.emit('trackPublished', pub, p);
    this.deliverParked(p);
  }

  private removeParticipant(p: RemoteParticipant): void {
    for (const sid of [...p.publications.keys()]) {
      const pub = p.removePublication(sid);
      if (pub) this.emit('trackUnpublished', pub, p);
    }
    this.remoteParticipants.delete(p.sid);
    const before = this.activeSpeakers.length;
    this.activeSpeakers = this.activeSpeakers.filter((s) => s !== p);
    if (this.activeSpeakers.length !== before) this.emit('activeSpeakersChanged', this.activeSpeakers);
    this.emit('participantDisconnected', p);
  }

  private forwardRemoteEvents(p: RemoteParticipant): void {
    p.on('trackPublished', (pub) => this.emit('trackPublished', pub as RemoteTrackPublication, p));
    p.on('trackUnpublished', (pub) => this.emit('trackUnpublished', pub as RemoteTrackPublication, p));
    p.on('trackUnsubscribed', (t, pub) => this.emit('trackUnsubscribed', t, pub, p));
    this.forwardCommonEvents(p);
  }

  private forwardLocalEvents(): void {
    const p = this.localParticipant;
    p.on('trackPublished', (pub) => this.emit('localTrackPublished', pub as LocalTrackPublication, p));
    p.on('trackUnpublished', (pub) => this.emit('localTrackUnpublished', pub as LocalTrackPublication, p));
    this.forwardCommonEvents(p);
  }

  private forwardCommonEvents(p: Participant): void {
    p.on('trackMuted', (pub) => this.emit('trackMuted', pub, p));
    p.on('trackUnmuted', (pub) => this.emit('trackUnmuted', pub, p));
    p.on('metadataChanged', (prev) => this.emit('participantMetadataChanged', prev, p));
    p.on('nameChanged', (name) => this.emit('participantNameChanged', name, p));
    p.on('attributesChanged', (c) => this.emit('participantAttributesChanged', c, p));
    p.on('permissionsChanged', () => this.emit('participantPermissionsChanged', p));
    p.on('connectionQualityChanged', (q) => this.emit('connectionQualityChanged', q, p));
  }

  // ---- media ----

  private onTrack(ev: RTCTrackEvent): void {
    const stream = ev.streams[0];
    const [pSid, tSid] = parseMsid(stream?.id, ev.track.id);
    const parked: Parked = { track: ev.track, receiver: ev.receiver, ...(stream ? { stream } : {}) };
    const p = pSid ? this.remoteParticipants.get(pSid) : this.findTrackOwner(tSid);
    const pub = p?.publications.get(tSid);
    if (!p || !pub) {
      this.parked.set(tSid, parked);
      return;
    }
    this.deliver(p, pub, parked);
  }

  private findTrackOwner(tSid: string): RemoteParticipant | undefined {
    for (const p of this.remoteParticipants.values()) if (p.publications.has(tSid)) return p;
    return undefined;
  }

  private deliverParked(p: RemoteParticipant): void {
    for (const [sid, pub] of p.publications) {
      const parked = this.parked.get(sid);
      if (!parked) continue;
      this.parked.delete(sid);
      this.deliver(p, pub, parked);
    }
  }

  private deliver(p: RemoteParticipant, pub: RemoteTrackPublication, parked: Parked): void {
    const kind = parked.track.kind as TrackKind;
    this.options.e2ee?.setupReceiver(parked.receiver, kind, p.identity, pub.isEncrypted);
    const track = new RemoteTrack(parked.track, pub.source, parked.receiver);
    pub.setTrack(track);
    // The server removes the transceiver when the subscription ends.
    parked.stream?.addEventListener('removetrack', (e) => {
      if ((e as MediaStreamTrackEvent).track !== parked.track || pub.track !== track) return;
      pub.setTrack(undefined);
      this.emit('trackUnsubscribed', track, pub, p);
    });
    this.emit('trackSubscribed', track, pub, p);
  }

  // ---- signaling ----

  private handleMessage(m: ServerMessage): void {
    switch (m.type) {
      case 'answer':
        void this.publisher?.handleAnswer(m.payload).catch((err) => console.warn('[ruvyra] answer failed', err));
        break;
      case 'offer': {
        const sub = this.subscriber;
        if (!sub) break;
        sub
          .handleOffer(m.payload)
          .then((answer) => this.send('answer', answer))
          .catch((err) => console.warn('[ruvyra] subscriber offer failed', err));
        break;
      }
      case 'trickle': {
        const t = m.payload.target === 'publisher' ? this.publisher : this.subscriber;
        void t?.addIceCandidate(m.payload.candidate).catch(() => {});
        break;
      }
      case 'update':
        for (const info of m.payload.participants ?? []) this.applyParticipantInfo(info);
        break;
      case 'track_published': {
        const a = this.acks.get(m.payload.cid);
        if (a) {
          this.acks.delete(m.payload.cid);
          clearTimeout(a.timer);
          a.resolve(m.payload.track);
        }
        break;
      }
      case 'track_unpublished':
        this.localParticipant.handleServerUnpublish(m.payload.track_sid);
        break;
      case 'mute':
        this.localParticipant.handleServerMute(m.payload.sid, m.payload.muted);
        break;
      case 'speakers_changed':
        this.handleSpeakers(m.payload.speakers ?? []);
        break;
      case 'connection_quality':
        for (const u of m.payload.updates ?? []) this.getParticipantBySid(u.participant_sid)?.setConnectionQuality(u.quality);
        break;
      case 'stream_state_update':
        for (const s of m.payload.stream_states ?? []) {
          const p = this.remoteParticipants.get(s.participant_sid);
          const pub = p?.publications.get(s.track_sid);
          if (!p || !pub || pub.streamState === s.state) continue;
          pub.streamState = s.state;
          this.emit('trackStreamStateChanged', pub, s.state, p);
        }
        break;
      case 'subscribed_quality_update':
        if (this.options.dynacast) {
          const on = new Set<VideoQuality>();
          for (const q of m.payload.subscribed_qualities ?? []) if (q.enabled) on.add(q.quality);
          void this.localParticipant.setEnabledQualities(m.payload.track_sid, on);
        }
        break;
      case 'room_update': {
        const prev = this.roomInfo?.metadata;
        this.roomInfo = m.payload.room;
        if (prev !== m.payload.room.metadata) this.emit('roomMetadataChanged', m.payload.room.metadata);
        break;
      }
      case 'subscription_response':
        if (m.payload.error) this.emit('trackSubscriptionFailed', m.payload.track_sid, m.payload.error);
        break;
      case 'subscription_permission_update': {
        const p = this.remoteParticipants.get(m.payload.participant_sid);
        const pub = p?.publications.get(m.payload.track_sid);
        if (!p || !pub || pub.allowed === m.payload.allowed) break;
        pub.allowed = m.payload.allowed;
        this.emit('trackSubscriptionPermissionChanged', pub, pub.subscriptionStatus, p);
        break;
      }
      case 'refresh_token':
        this.token = m.payload.token;
        this.emit('tokenRefreshed', m.payload.token);
        break;
      case 'leave':
        this.handleLeave(m.payload);
        break;
      default:
        break;
    }
  }

  private handleLeave(l: LeaveRequest): void {
    if (l.action === 'resume') void this.startReconnect(false, l.reason);
    else if (l.action === 'reconnect') void this.startReconnect(true, l.reason);
    else this.close(l.reason, false);
  }

  private handleSpeakers(speakers: { sid: string; level: number; active: boolean }[]): void {
    for (const s of speakers) this.getParticipantBySid(s.sid)?.setSpeaking(s.level, s.active);
    const all: Participant[] = [this.localParticipant, ...this.remoteParticipants.values()];
    this.activeSpeakers = all.filter((p) => p.isSpeaking).sort((a, b) => b.audioLevel - a.audioLevel);
    this.emit('activeSpeakersChanged', this.activeSpeakers);
  }
}

/** Splits the subscriber msid "<participant_sid>|<track_sid>". */
export function parseMsid(streamId: string | undefined, trackId: string): [string | undefined, string] {
  if (streamId) {
    const i = streamId.indexOf('|');
    if (i > 0 && i < streamId.length - 1) return [streamId.slice(0, i), streamId.slice(i + 1)];
  }
  return [undefined, trackId];
}

function emptyInfo(): ParticipantInfo {
  return { sid: '', identity: '', name: '', metadata: '', state: 'joining', kind: 'standard', joined_at: 0, is_publisher: false, tracks: [] };
}

function sleep(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}
