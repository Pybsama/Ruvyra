// Participants: the local one (publishes) and remote ones (subscribed to).

import { DataPacketKind, encodeDataPacket, type DataHeader } from './datapacket';
import { TypedEmitter } from './events';
import type {
  AddTrackRequest,
  ConnectionQuality,
  ParticipantInfo,
  ParticipantKind,
  ParticipantPermission,
  SimulcastLayer,
  TrackInfo,
  TrackPermission,
  TrackSource,
  VideoQuality,
} from './protocol';
import { isNewerInfo } from './protocol';
import { LocalTrack, LocalTrackPublication, RemoteTrackPublication, type RemoteTrack, type SignalSender, type TrackPublication } from './track';
import type { PCTransport } from './transport';

export type ParticipantEvents = {
  trackPublished: (pub: TrackPublication) => void;
  trackUnpublished: (pub: TrackPublication) => void;
  trackMuted: (pub: TrackPublication) => void;
  trackUnmuted: (pub: TrackPublication) => void;
  trackUnsubscribed: (track: RemoteTrack, pub: RemoteTrackPublication) => void;
  metadataChanged: (prev: string) => void;
  nameChanged: (name: string) => void;
  attributesChanged: (changed: Record<string, string>) => void;
  permissionsChanged: (prev?: ParticipantPermission) => void;
  isSpeakingChanged: (speaking: boolean) => void;
  connectionQualityChanged: (q: ConnectionQuality) => void;
};

export abstract class Participant extends TypedEmitter<ParticipantEvents> {
  info: ParticipantInfo;
  /** Audio level 0..1 from the last speakers update. */
  audioLevel = 0;
  isSpeaking = false;
  lastSpokeAt?: Date;
  connectionQuality: ConnectionQuality = 'excellent';

  protected constructor(info: ParticipantInfo) {
    super();
    this.info = info;
  }

  get sid(): string {
    return this.info.sid;
  }
  get identity(): string {
    return this.info.identity;
  }
  get name(): string {
    return this.info.name;
  }
  get metadata(): string {
    return this.info.metadata;
  }
  get attributes(): Record<string, string> {
    return this.info.attributes ?? {};
  }
  get kind(): ParticipantKind {
    return this.info.kind;
  }
  get permissions(): ParticipantPermission | undefined {
    return this.info.permission;
  }
  get joinedAt(): Date {
    return new Date(this.info.joined_at * 1000);
  }

  abstract get trackPublications(): Map<string, TrackPublication>;

  getTrackPublication(source: TrackSource): TrackPublication | undefined {
    for (const p of this.trackPublications.values()) if (p.source === source) return p;
    return undefined;
  }

  get isCameraEnabled(): boolean {
    const p = this.getTrackPublication('camera');
    return !!p && !p.isMuted;
  }
  get isMicrophoneEnabled(): boolean {
    const p = this.getTrackPublication('microphone');
    return !!p && !p.isMuted;
  }
  get isScreenShareEnabled(): boolean {
    return !!this.getTrackPublication('screen_share');
  }

  /** Internal: speaker state from speakers_changed. */
  setSpeaking(level: number, active: boolean): void {
    this.audioLevel = level;
    if (active) this.lastSpokeAt = new Date();
    if (active !== this.isSpeaking) {
      this.isSpeaking = active;
      this.emit('isSpeakingChanged', active);
    }
  }

  /** Internal: connection quality from connection_quality. */
  setConnectionQuality(q: ConnectionQuality): void {
    if (q === this.connectionQuality) return;
    this.connectionQuality = q;
    this.emit('connectionQualityChanged', q);
  }

  /**
   * Internal: replaces the info even if its version is lower (a new session
   * after a full reconnect restarts the versions).
   */
  setInfo(info: ParticipantInfo): void {
    this.applyInfoFields(info);
  }

  /** Applies name/metadata/attributes/permission changes and emits events. */
  protected applyInfoFields(info: ParticipantInfo): void {
    const prev = this.info;
    this.info = info;
    if (prev.name !== info.name) this.emit('nameChanged', info.name);
    if (prev.metadata !== info.metadata) this.emit('metadataChanged', prev.metadata);
    const changed: Record<string, string> = {};
    const a = prev.attributes ?? {};
    const b = info.attributes ?? {};
    for (const k of new Set([...Object.keys(a), ...Object.keys(b)])) {
      if (a[k] !== b[k]) changed[k] = b[k] ?? '';
    }
    if (Object.keys(changed).length > 0) this.emit('attributesChanged', changed);
    if (JSON.stringify(prev.permission) !== JSON.stringify(info.permission)) this.emit('permissionsChanged', prev.permission);
  }
}

/** Another participant in the room. */
export class RemoteParticipant extends Participant {
  readonly publications = new Map<string, RemoteTrackPublication>();

  constructor(
    info: ParticipantInfo,
    private readonly signal: SignalSender,
    private readonly autoSubscribe: boolean,
    private readonly adaptiveStream: boolean,
  ) {
    super(info);
    this.syncTracks(info.tracks ?? [], false);
  }

  get trackPublications(): Map<string, RemoteTrackPublication> {
    return this.publications;
  }

  override getTrackPublication(source: TrackSource): RemoteTrackPublication | undefined {
    return super.getTrackPublication(source) as RemoteTrackPublication | undefined;
  }

  /** Internal: applies a participant update. */
  update(info: ParticipantInfo, force = false): boolean {
    if (!force && !isNewerInfo(this.info, info)) return false;
    this.applyInfoFields(info);
    this.syncTracks(info.tracks ?? [], true);
    return true;
  }

  /** Internal: drops every received track (the subscriber PC is gone). */
  clearSubscriptions(): void {
    for (const pub of this.publications.values()) {
      const t = pub.track;
      if (!t) continue;
      pub.setTrack(undefined);
      this.emit('trackUnsubscribed', t, pub);
    }
  }

  private syncTracks(tracks: TrackInfo[], emit: boolean): void {
    const seen = new Set<string>();
    for (const t of tracks) {
      seen.add(t.sid);
      let pub = this.publications.get(t.sid);
      if (!pub) {
        pub = new RemoteTrackPublication(t, this.signal, this.autoSubscribe, this.adaptiveStream);
        this.publications.set(t.sid, pub);
        if (emit) this.emit('trackPublished', pub);
        continue;
      }
      const wasMuted = pub.info.muted;
      pub.info = t;
      if (emit && wasMuted !== t.muted) this.emit(t.muted ? 'trackMuted' : 'trackUnmuted', pub);
    }
    for (const [sid, pub] of this.publications) {
      if (seen.has(sid)) continue;
      this.removePublication(sid);
      if (emit) this.emit('trackUnpublished', pub);
    }
  }

  /** Internal: forgets a publication (unpublished or participant left). */
  removePublication(sid: string): RemoteTrackPublication | undefined {
    const pub = this.publications.get(sid);
    if (!pub) return undefined;
    this.publications.delete(sid);
    const t = pub.track;
    pub.setTrack(undefined);
    if (t) this.emit('trackUnsubscribed', t, pub);
    return pub;
  }

  /** Sets the playback volume (0..1) of this participant's audio elements. */
  setVolume(volume: number): void {
    for (const pub of this.publications.values()) {
      if (pub.kind !== 'audio') continue;
      for (const el of pub.track?.attachedElements ?? []) el.volume = volume;
    }
  }
}

/** Video encoding of one simulcast layer or of a single-layer video. */
export interface VideoEncoding {
  maxBitrate: number;
  maxFramerate?: number;
}

export interface TrackPublishOptions {
  name?: string;
  source?: TrackSource;
  /** Send three simulcast layers (video). Default true for camera, false for screen share. */
  simulcast?: boolean;
  /** Top-layer (or single-layer) encoding. */
  videoEncoding?: VideoEncoding;
  /** Disable Opus DTX (audio). */
  dtx?: boolean;
  stereo?: boolean;
  /** Start muted. */
  muted?: boolean;
  /** Stop the MediaStreamTrack when it is unpublished. Default true for tracks the SDK created. */
  stopOnUnpublish?: boolean;
}

export interface DataPublishOptions {
  /** Reliable (ordered, retransmitted; default) or lossy. */
  reliable?: boolean;
  /** Only these identities receive it (default: everyone else). */
  destinationIdentities?: string[];
  topic?: string;
  kind?: DataPacketKind;
}

/** What LocalParticipant needs from the Room. */
export interface LocalEngine {
  signal: SignalSender;
  publisher(): PCTransport | undefined;
  /** Waits for track_published for cid. */
  waitTrackPublished(cid: string, timeoutMs: number): Promise<TrackInfo>;
  dataChannel(reliable: boolean): RTCDataChannel | undefined;
  /** E2EE: encryption mode to announce, and a hook to transform a new sender. */
  encryption(): 'none' | 'gcm';
  setupSenderEncryption?(sender: RTCRtpSender, kind: 'audio' | 'video'): void;
  maxDataPacketSize: number;
}

const DEFAULT_VIDEO: Record<'camera' | 'screen', VideoEncoding> = {
  camera: { maxBitrate: 1_700_000, maxFramerate: 30 },
  screen: { maxBitrate: 2_500_000, maxFramerate: 15 },
};

/** Simulcast layers for a camera track of the given size. */
export function simulcastLayers(width: number, height: number, top: VideoEncoding): {
  layers: SimulcastLayer[];
  encodings: RTCRtpEncodingParameters[];
} {
  const specs: { rid: string; quality: VideoQuality; scale: number; bitrate: number }[] = [
    { rid: 'q', quality: 'low', scale: 4, bitrate: Math.round(top.maxBitrate * 0.1) },
    { rid: 'h', quality: 'medium', scale: 2, bitrate: Math.round(top.maxBitrate * 0.3) },
    { rid: 'f', quality: 'high', scale: 1, bitrate: top.maxBitrate },
  ];
  return {
    layers: specs.map((s) => ({
      quality: s.quality,
      width: Math.round(width / s.scale),
      height: Math.round(height / s.scale),
      bitrate: s.bitrate,
      rid: s.rid,
    })),
    encodings: specs.map((s) => {
      const e: RTCRtpEncodingParameters = { rid: s.rid, scaleResolutionDownBy: s.scale, maxBitrate: s.bitrate, active: true };
      if (top.maxFramerate) e.maxFramerate = top.maxFramerate;
      return e;
    }),
  };
}

/** This device's participant. */
export class LocalParticipant extends Participant {
  readonly publications = new Map<string, LocalTrackPublication>();
  private stopOnUnpublish = new WeakSet<LocalTrack>();
  private publishOpts = new WeakMap<LocalTrackPublication, TrackPublishOptions>();
  private engine?: LocalEngine;

  constructor(info: ParticipantInfo) {
    super(info);
  }

  get trackPublications(): Map<string, LocalTrackPublication> {
    return this.publications;
  }

  override getTrackPublication(source: TrackSource): LocalTrackPublication | undefined {
    return super.getTrackPublication(source) as LocalTrackPublication | undefined;
  }

  /** Internal. */
  setEngine(engine: LocalEngine | undefined): void {
    this.engine = engine;
  }

  /** Internal: applies an update about ourselves. */
  update(info: ParticipantInfo): boolean {
    if (!isNewerInfo(this.info, info)) return false;
    this.applyInfoFields(info);
    for (const t of info.tracks ?? []) {
      const pub = this.publications.get(t.sid);
      if (pub) pub.info = t;
    }
    return true;
  }

  private requireEngine(): LocalEngine {
    if (!this.engine) throw new Error('ruvyra: not connected');
    return this.engine;
  }

  /**
   * Publishes a track. Resolves once the server acknowledged it and the
   * track is on the publisher PeerConnection.
   */
  async publishTrack(track: MediaStreamTrack | LocalTrack, opts: TrackPublishOptions = {}): Promise<LocalTrackPublication> {
    const engine = this.requireEngine();
    const pc = engine.publisher();
    if (!pc) throw new Error('ruvyra: not connected');
    const mst = track instanceof LocalTrack ? track.mediaStreamTrack : track;
    for (const p of this.publications.values()) {
      if (p.track.mediaStreamTrack === mst) return p;
    }
    const kind = mst.kind as 'audio' | 'video';
    const source: TrackSource = opts.source ?? (track instanceof LocalTrack ? track.source : kind === 'audio' ? 'microphone' : 'camera');
    const local = track instanceof LocalTrack ? track : new LocalTrack(mst, source);
    const settings = mst.getSettings?.() ?? {};
    const width = settings.width ?? 0;
    const height = settings.height ?? 0;

    const add: AddTrackRequest = {
      cid: mst.id,
      name: opts.name ?? source,
      type: kind,
      source,
      muted: opts.muted ?? false,
      encryption: engine.encryption(),
    };
    let encodings: RTCRtpEncodingParameters[] | undefined;
    if (kind === 'video') {
      add.width = width;
      add.height = height;
      const isScreen = source === 'screen_share';
      const top = opts.videoEncoding ?? DEFAULT_VIDEO[isScreen ? 'screen' : 'camera'];
      const simulcast = opts.simulcast ?? !isScreen;
      if (simulcast && width >= 320) {
        const s = simulcastLayers(width, height, top);
        add.layers = s.layers;
        encodings = s.encodings;
      } else {
        const e: RTCRtpEncodingParameters = { maxBitrate: top.maxBitrate };
        if (top.maxFramerate) e.maxFramerate = top.maxFramerate;
        encodings = [e];
        if (width) add.layers = [{ quality: 'high', width, height, bitrate: top.maxBitrate }];
      }
    } else {
      if (opts.dtx === false) add.disable_dtx = true;
      if (opts.stereo) add.stereo = true;
    }

    const ack = engine.waitTrackPublished(mst.id, 10_000);
    engine.signal('add_track', add);
    const info = await ack;

    const transceiver = pc.pc.addTransceiver(mst, {
      direction: 'sendonly',
      streams: [new MediaStream([mst])],
      ...(encodings ? { sendEncodings: encodings } : {}),
    });
    engine.setupSenderEncryption?.(transceiver.sender, kind);
    pc.negotiate();

    local.sid = info.sid;
    if (opts.muted) local.setMuted(true, false);
    local.muteHandler = (muted) => {
      const p = this.publications.get(info.sid);
      if (p) p.info = { ...p.info, muted };
      engine.signal('mute', { sid: info.sid, muted });
      if (p) this.emit(muted ? 'trackMuted' : 'trackUnmuted', p);
    };
    if (opts.stopOnUnpublish) this.stopOnUnpublish.add(local);
    const pub = new LocalTrackPublication(info, local, transceiver.sender);
    this.publications.set(info.sid, pub);
    this.publishOpts.set(pub, opts);
    this.emit('trackPublished', pub);
    return pub;
  }

  /** Stops publishing a track (the server announces track_unpublished). */
  async unpublishTrack(track: MediaStreamTrack | LocalTrack | LocalTrackPublication): Promise<void> {
    const pub = this.findPublication(track);
    if (!pub) return;
    this.publications.delete(pub.trackSid);
    const pc = this.engine?.publisher();
    if (pc && !pc.isClosed) {
      try {
        pc.pc.removeTrack(pub.sender);
      } catch {
        // PC already closing
      }
      pc.negotiate();
    }
    pub.track.muteHandler = undefined;
    if (this.stopOnUnpublish.has(pub.track)) pub.track.stop();
    this.emit('trackUnpublished', pub);
  }

  private findPublication(t: MediaStreamTrack | LocalTrack | LocalTrackPublication): LocalTrackPublication | undefined {
    if (t instanceof LocalTrackPublication) return this.publications.get(t.trackSid) ? t : undefined;
    const mst = t instanceof LocalTrack ? t.mediaStreamTrack : t;
    for (const p of this.publications.values()) if (p.track.mediaStreamTrack === mst) return p;
    return undefined;
  }

  /** Turns the microphone on (publishing it the first time) or mutes it. */
  async setMicrophoneEnabled(enabled: boolean, constraints: MediaTrackConstraints | boolean = true): Promise<LocalTrackPublication | undefined> {
    return this.setSourceEnabled('microphone', enabled, async () => {
      const s = await navigator.mediaDevices.getUserMedia({ audio: constraints });
      return s.getAudioTracks()[0]!;
    });
  }

  /** Turns the camera on (publishing it the first time) or off. */
  async setCameraEnabled(enabled: boolean, constraints: MediaTrackConstraints | boolean = { width: 1280, height: 720 }): Promise<LocalTrackPublication | undefined> {
    return this.setSourceEnabled('camera', enabled, async () => {
      const s = await navigator.mediaDevices.getUserMedia({ video: constraints });
      return s.getVideoTracks()[0]!;
    });
  }

  /** Starts or stops sharing the screen (unpublished when stopped). */
  async setScreenShareEnabled(enabled: boolean): Promise<LocalTrackPublication | undefined> {
    const existing = this.getTrackPublication('screen_share');
    if (!enabled) {
      if (existing) await this.unpublishTrack(existing);
      return undefined;
    }
    if (existing) return existing;
    const s = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false });
    const mst = s.getVideoTracks()[0]!;
    const local = new LocalTrack(mst, 'screen_share');
    this.stopOnUnpublish.add(local);
    // The browser's "Stop sharing" button ends the track.
    local.once('ended', () => void this.unpublishTrack(local));
    return this.publishTrack(local, { source: 'screen_share', name: 'screen' });
  }

  private async setSourceEnabled(
    source: TrackSource,
    enabled: boolean,
    capture: () => Promise<MediaStreamTrack>,
  ): Promise<LocalTrackPublication | undefined> {
    const existing = this.getTrackPublication(source);
    if (existing) {
      if (enabled) existing.unmute();
      else existing.mute();
      return existing;
    }
    if (!enabled) return undefined;
    if (!navigator.mediaDevices?.getUserMedia) {
      throw new Error('ruvyra: camera and microphone need a secure context (HTTPS or localhost)');
    }
    const mst = await capture();
    const local = new LocalTrack(mst, source);
    this.stopOnUnpublish.add(local);
    return this.publishTrack(local, { source });
  }

  /** Sends data to the room (or to destinationIdentities). */
  async publishData(data: Uint8Array | string, opts: DataPublishOptions = {}): Promise<void> {
    const engine = this.requireEngine();
    const payload = typeof data === 'string' ? new TextEncoder().encode(data) : data;
    const header: DataHeader = { timestamp: Date.now() };
    if (opts.topic) header.topic = opts.topic;
    if (opts.destinationIdentities?.length) header.destination_identities = opts.destinationIdentities;
    const frame = encodeDataPacket({ kind: opts.kind ?? DataPacketKind.User, header, payload });
    if (frame.length > engine.maxDataPacketSize) {
      throw new Error(`ruvyra: data packet of ${frame.length} bytes exceeds ${engine.maxDataPacketSize}`);
    }
    const dc = engine.dataChannel(opts.reliable ?? true);
    if (!dc) throw new Error('ruvyra: not connected');
    if (dc.readyState !== 'open') await waitOpen(dc);
    dc.send(frame as Uint8Array<ArrayBuffer>);
  }

  /** Sends a chat message (data kind chat, topic "chat"). */
  async sendChatMessage(text: string, destinationIdentities?: string[]): Promise<void> {
    await this.publishData(text, { kind: DataPacketKind.Chat, topic: 'chat', reliable: true, ...(destinationIdentities ? { destinationIdentities } : {}) });
  }

  /** Updates our metadata (needs can_update_metadata). */
  setMetadata(metadata: string): void {
    this.requireEngine().signal('update_metadata', { metadata });
  }

  setName(name: string): void {
    this.requireEngine().signal('update_metadata', { name });
  }

  setAttributes(attributes: Record<string, string>): void {
    this.requireEngine().signal('update_metadata', { attributes });
  }

  /**
   * Who may subscribe to our tracks. allParticipants=true allows everyone;
   * otherwise only the listed permissions apply.
   */
  setTrackSubscriptionPermissions(allParticipants: boolean, permissions: TrackPermission[] = []): void {
    this.requireEngine().signal('subscription_permission', { all_participants: allParticipants, track_permissions: permissions });
  }

  /** Internal: the server muted (or asks to unmute) one of our tracks. */
  handleServerMute(sid: string, muted: boolean): void {
    const pub = this.publications.get(sid);
    if (!pub) return;
    pub.info = { ...pub.info, muted };
    pub.track.setMuted(muted, false);
    this.emit(muted ? 'trackMuted' : 'trackUnmuted', pub);
  }

  /**
   * Internal: after a full reconnect (new session, new PeerConnections),
   * publishes every track again with its original options.
   */
  async republishAll(): Promise<void> {
    const old = [...this.publications.values()];
    this.publications.clear();
    for (const p of old) {
      const opts = { ...(this.publishOpts.get(p) ?? {}), muted: p.track.isMuted };
      p.track.muteHandler = undefined;
      try {
        await this.publishTrack(p.track, opts);
      } catch (err) {
        console.warn('[ruvyra] republish failed', p.trackSid, err);
        this.emit('trackUnpublished', p);
      }
    }
  }

  /** Internal: the server removed one of our tracks. */
  handleServerUnpublish(sid: string): void {
    const pub = this.publications.get(sid);
    if (pub) void this.unpublishTrack(pub);
  }

  /** Internal: dynacast: turn simulcast encodings on or off. */
  async setEnabledQualities(sid: string, enabled: Set<VideoQuality>): Promise<void> {
    const pub = this.publications.get(sid);
    if (!pub) return;
    const ridQuality: Record<string, VideoQuality> = { q: 'low', h: 'medium', f: 'high' };
    const params = pub.sender.getParameters();
    if (!params.encodings?.length) return;
    let changed = false;
    for (const e of params.encodings) {
      // A single-layer track stays on while anyone wants any quality.
      const on = e.rid ? enabled.has(ridQuality[e.rid] ?? 'high') : enabled.size > 0;
      if (e.active !== on) {
        e.active = on;
        changed = true;
      }
    }
    if (!changed) return;
    try {
      await pub.sender.setParameters(params);
    } catch (err) {
      console.warn('[ruvyra] dynacast setParameters failed', err);
    }
  }

  /** Internal: stops local tracks the SDK created (on disconnect). */
  stopOwnedTracks(): void {
    for (const p of this.publications.values()) {
      if (this.stopOnUnpublish.has(p.track)) p.track.stop();
    }
  }
}

function waitOpen(dc: RTCDataChannel, timeoutMs = 10_000): Promise<void> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error('ruvyra: data channel did not open')), timeoutMs);
    dc.addEventListener('open', () => {
      clearTimeout(t);
      resolve();
    }, { once: true });
  });
}
