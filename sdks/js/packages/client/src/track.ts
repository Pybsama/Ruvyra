// Tracks and track publications.

import { TypedEmitter } from './events';
import type {
  ClientMessageType,
  ClientMessages,
  StreamState,
  TrackInfo,
  TrackSource,
  VideoQuality,
} from './protocol';

export type TrackKind = 'audio' | 'video';

/** Sends a signaling message (provided by the Room). */
export type SignalSender = <K extends ClientMessageType>(type: K, payload: ClientMessages[K]) => boolean;

export type TrackEvents = {
  muted: (track: Track) => void;
  unmuted: (track: Track) => void;
  ended: (track: Track) => void;
};

/** A media track, local or remote. */
export abstract class Track extends TypedEmitter<TrackEvents> {
  /** Server track SID (TR_...), set once published/subscribed. */
  sid?: string;
  readonly attachedElements: HTMLMediaElement[] = [];

  protected constructor(
    readonly mediaStreamTrack: MediaStreamTrack,
    readonly source: TrackSource,
  ) {
    super();
  }

  get kind(): TrackKind {
    return this.mediaStreamTrack.kind as TrackKind;
  }

  /**
   * Plays the track in a media element: the given one, or a new <video> /
   * <audio> element (returned; add it to the page yourself).
   */
  attach(element?: HTMLMediaElement): HTMLMediaElement {
    const el = element ?? (document.createElement(this.kind === 'video' ? 'video' : 'audio') as HTMLMediaElement);
    el.autoplay = true;
    if (el instanceof HTMLVideoElement) el.playsInline = true;
    const stream = new MediaStream([this.mediaStreamTrack]);
    el.srcObject = stream;
    if (!this.attachedElements.includes(el)) this.attachedElements.push(el);
    void el.play?.().catch(() => {
      // Autoplay with sound may need a user gesture; the app can call play().
    });
    this.onAttached(el);
    return el;
  }

  /** Stops playing in element (or in all attached elements). Returns the detached elements. */
  detach(element?: HTMLMediaElement): HTMLMediaElement[] {
    const targets = element ? [element] : [...this.attachedElements];
    for (const el of targets) {
      const i = this.attachedElements.indexOf(el);
      if (i < 0) continue;
      this.attachedElements.splice(i, 1);
      el.srcObject = null;
      this.onDetached(el);
    }
    return targets;
  }

  protected onAttached(_el: HTMLMediaElement): void {}
  protected onDetached(_el: HTMLMediaElement): void {}
}

/** A track captured on this device. */
export class LocalTrack extends Track {
  /** Called by LocalParticipant to tell the server about mute changes. */
  muteHandler?: (muted: boolean) => void;
  private _muted = false;

  constructor(mediaStreamTrack: MediaStreamTrack, source: TrackSource) {
    super(mediaStreamTrack, source);
    mediaStreamTrack.addEventListener?.('ended', () => this.emit('ended', this));
  }

  get isMuted(): boolean {
    return this._muted;
  }

  /** Stops sending media (silence/black) and tells subscribers. */
  mute(): void {
    this.setMuted(true);
  }

  unmute(): void {
    this.setMuted(false);
  }

  /** Applies a mute state; internal callers set notify=false for server-initiated mutes. */
  setMuted(muted: boolean, notify = true): void {
    if (this._muted === muted) return;
    this._muted = muted;
    this.mediaStreamTrack.enabled = !muted;
    if (notify) this.muteHandler?.(muted);
    this.emit(muted ? 'muted' : 'unmuted', this);
  }

  /** Stops capture (camera light off). The track cannot be restarted. */
  stop(): void {
    this.mediaStreamTrack.stop();
  }
}

/** Visibility of a remote video track's elements, for adaptive stream. */
export interface VideoVisibility {
  visible: boolean;
  width: number;
  height: number;
}

/** A track received from another participant. */
export class RemoteTrack extends Track {
  /** Set by the publication when adaptive stream is on. */
  visibilityHandler?: (v: VideoVisibility) => void;
  private resizeObserver?: ResizeObserver;
  private intersectionObserver?: IntersectionObserver;
  private visibleElements = new Set<HTMLMediaElement>();
  private reportTimer?: ReturnType<typeof setTimeout>;

  constructor(
    mediaStreamTrack: MediaStreamTrack,
    source: TrackSource,
    readonly receiver?: RTCRtpReceiver,
  ) {
    super(mediaStreamTrack, source);
  }

  protected override onAttached(el: HTMLMediaElement): void {
    if (this.kind !== 'video' || !this.visibilityHandler) return;
    if (typeof ResizeObserver !== 'undefined') {
      this.resizeObserver ??= new ResizeObserver(() => this.scheduleReport());
      this.resizeObserver.observe(el);
    }
    if (typeof IntersectionObserver !== 'undefined') {
      this.intersectionObserver ??= new IntersectionObserver((entries) => {
        for (const e of entries) {
          const target = e.target as HTMLMediaElement;
          if (e.isIntersecting) this.visibleElements.add(target);
          else this.visibleElements.delete(target);
        }
        this.scheduleReport();
      });
      this.intersectionObserver.observe(el);
    } else {
      this.visibleElements.add(el);
    }
    this.scheduleReport();
  }

  protected override onDetached(el: HTMLMediaElement): void {
    this.resizeObserver?.unobserve(el);
    this.intersectionObserver?.unobserve(el);
    this.visibleElements.delete(el);
    this.scheduleReport();
  }

  private scheduleReport(): void {
    if (!this.visibilityHandler || this.reportTimer) return;
    this.reportTimer = setTimeout(() => {
      this.reportTimer = undefined;
      this.visibilityHandler?.(this.visibility());
    }, 100);
  }

  /** Largest rendered size among visible attached elements. */
  visibility(): VideoVisibility {
    let width = 0;
    let height = 0;
    const pageHidden = typeof document !== 'undefined' && document.visibilityState === 'hidden';
    for (const el of this.attachedElements) {
      if (!this.visibleElements.has(el)) continue;
      const ratio = typeof devicePixelRatio === 'number' ? devicePixelRatio : 1;
      width = Math.max(width, Math.round(el.clientWidth * ratio));
      height = Math.max(height, Math.round(el.clientHeight * ratio));
    }
    const visible = !pageHidden && width > 0 && height > 0;
    return { visible, width, height };
  }

  dispose(): void {
    this.resizeObserver?.disconnect();
    this.intersectionObserver?.disconnect();
    if (this.reportTimer) clearTimeout(this.reportTimer);
    this.detach();
  }
}

/** A published track: its server info and, when available, the media. */
export abstract class TrackPublication {
  info: TrackInfo;

  protected constructor(info: TrackInfo) {
    this.info = info;
  }

  get trackSid(): string {
    return this.info.sid;
  }
  get trackName(): string {
    return this.info.name;
  }
  get kind(): TrackKind | 'data' {
    return this.info.type === 'data' ? 'data' : this.info.type;
  }
  get source(): TrackSource {
    return this.info.source;
  }
  get isMuted(): boolean {
    return this.info.muted;
  }
  get isEncrypted(): boolean {
    return !!this.info.encryption && this.info.encryption !== 'none';
  }
  get simulcasted(): boolean {
    return this.info.simulcast;
  }
  get dimensions(): { width: number; height: number } | undefined {
    return this.info.width ? { width: this.info.width, height: this.info.height } : undefined;
  }

  abstract get track(): Track | undefined;
}

/** One of our own published tracks. */
export class LocalTrackPublication extends TrackPublication {
  constructor(
    info: TrackInfo,
    readonly localTrack: LocalTrack,
    /** The RTCRtpSender carrying it on the publisher PC. */
    readonly sender: RTCRtpSender,
  ) {
    super(info);
  }

  get track(): LocalTrack {
    return this.localTrack;
  }

  mute(): void {
    this.localTrack.mute();
  }

  unmute(): void {
    this.localTrack.unmute();
  }
}

/** Subscription state of a remote publication. */
export type SubscriptionStatus = 'desired' | 'subscribed' | 'unsubscribed' | 'not_allowed';

/** A track published by another participant. */
export class RemoteTrackPublication extends TrackPublication {
  remoteTrack?: RemoteTrack;
  /** Whether we want it (auto-subscribe, or setSubscribed). */
  wanted: boolean;
  /** False when the publisher's subscription permissions deny us. */
  allowed = true;
  /** active, or paused by the server (congestion control). */
  streamState: StreamState = 'active';
  private enabled = true;
  private visible = true;
  private quality?: VideoQuality;
  private width = 0;
  private height = 0;
  private lastSetting = '';

  constructor(
    info: TrackInfo,
    private readonly signal: SignalSender,
    autoSubscribe: boolean,
    private readonly adaptiveStream: boolean,
  ) {
    super(info);
    this.wanted = autoSubscribe;
  }

  get track(): RemoteTrack | undefined {
    return this.remoteTrack;
  }

  get isSubscribed(): boolean {
    return this.remoteTrack !== undefined;
  }

  get subscriptionStatus(): SubscriptionStatus {
    if (!this.allowed) return 'not_allowed';
    if (this.remoteTrack) return 'subscribed';
    return this.wanted ? 'desired' : 'unsubscribed';
  }

  /** Subscribes or unsubscribes (manual subscription). */
  setSubscribed(subscribed: boolean): void {
    this.wanted = subscribed;
    this.signal('subscription', { track_sids: [this.trackSid], subscribe: subscribed });
  }

  /** Pauses (false) or resumes the stream without unsubscribing. */
  setEnabled(enabled: boolean): void {
    this.enabled = enabled;
    this.sendSetting();
  }

  /** Caps the received simulcast quality (video). */
  setVideoQuality(quality: VideoQuality): void {
    this.quality = quality;
    this.sendSetting();
  }

  /** Tells the server the rendered size so it can pick a layer (video). */
  setVideoDimensions(width: number, height: number): void {
    this.width = width;
    this.height = height;
    this.sendSetting();
  }

  /** Internal: wires a received track. */
  setTrack(track: RemoteTrack | undefined): void {
    this.remoteTrack?.dispose();
    this.remoteTrack = track;
    if (!track) return;
    track.sid = this.trackSid;
    if (this.adaptiveStream && track.kind === 'video') {
      track.visibilityHandler = (v) => {
        this.visible = v.visible;
        if (v.visible) {
          this.width = v.width;
          this.height = v.height;
        }
        this.sendSetting();
      };
    }
  }

  private sendSetting(): void {
    const msg: ClientMessages['track_setting'] = { track_sids: [this.trackSid] };
    if (!this.enabled || !this.visible) msg.disabled = true;
    if (this.quality) msg.quality = this.quality;
    if (this.width) msg.width = this.width;
    if (this.height) msg.height = this.height;
    const key = JSON.stringify(msg);
    if (key === this.lastSetting) return;
    this.lastSetting = key;
    this.signal('track_setting', msg);
  }
}
