// PCTransport wraps one RTCPeerConnection (docs/Architecture.md §3.3):
// the publisher PC (we offer) or the subscriber PC (the server offers).

import { fromWireCandidate, type ICECandidate, type SessionDescription } from './protocol';

export type PCFactory = (config: RTCConfiguration) => RTCPeerConnection;

export interface TransportHandlers {
  /** A local offer to send (publisher). */
  onOffer?(sd: SessionDescription): void;
  onIceCandidate(c: RTCIceCandidateInit): void;
}

export class PCTransport {
  readonly pc: RTCPeerConnection;
  private pendingCandidates: RTCIceCandidateInit[] = [];
  private negotiating = false;
  private renegotiate = false;
  private restartICE = false;
  private debounce?: ReturnType<typeof setTimeout>;
  private closed = false;

  constructor(
    config: RTCConfiguration,
    private readonly handlers: TransportHandlers,
    factory: PCFactory = (c) => new RTCPeerConnection(c),
  ) {
    this.pc = factory(config);
    this.pc.onicecandidate = (ev) => {
      if (ev.candidate) handlers.onIceCandidate(ev.candidate.toJSON());
    };
  }

  get isClosed(): boolean {
    return this.closed;
  }

  /** Adds a remote candidate, queueing it until the remote description is set. */
  async addIceCandidate(c: ICECandidate): Promise<void> {
    const init = fromWireCandidate(c);
    if (!this.pc.remoteDescription) {
      this.pendingCandidates.push(init);
      return;
    }
    await this.pc.addIceCandidate(init);
  }

  private async flushCandidates(): Promise<void> {
    for (const c of this.pendingCandidates.splice(0)) {
      try {
        await this.pc.addIceCandidate(c);
      } catch {
        // a stale candidate (e.g. after an ICE restart) is harmless
      }
    }
  }

  /**
   * Publisher: schedules an offer. Calls are coalesced; only one offer is in
   * flight, and a request made meanwhile re-offers when the answer arrives.
   */
  negotiate(iceRestart = false): void {
    if (this.closed) return;
    if (iceRestart) this.restartICE = true;
    if (this.debounce) return;
    this.debounce = setTimeout(() => {
      this.debounce = undefined;
      void this.createOffer();
    }, 20);
  }

  private async createOffer(): Promise<void> {
    if (this.closed) return;
    if (this.negotiating) {
      this.renegotiate = true;
      return;
    }
    this.negotiating = true;
    const iceRestart = this.restartICE;
    this.restartICE = false;
    try {
      const offer = await this.pc.createOffer({ iceRestart });
      await this.pc.setLocalDescription(offer);
      this.handlers.onOffer?.({ type: 'offer', sdp: offer.sdp ?? '' });
    } catch (err) {
      this.negotiating = false;
      console.warn('[ruvyra] create offer failed', err);
    }
  }

  /** Publisher: applies the server's answer, then re-offers if needed. */
  async handleAnswer(sd: SessionDescription): Promise<void> {
    if (this.closed) return;
    try {
      await this.pc.setRemoteDescription({ type: 'answer', sdp: sd.sdp });
      await this.flushCandidates();
    } finally {
      this.negotiating = false;
    }
    if (this.renegotiate) {
      this.renegotiate = false;
      this.negotiate();
    }
  }

  /** Subscriber: applies the server's offer and returns our answer. */
  async handleOffer(sd: SessionDescription): Promise<SessionDescription> {
    await this.pc.setRemoteDescription({ type: 'offer', sdp: sd.sdp });
    await this.flushCandidates();
    const answer = await this.pc.createAnswer();
    await this.pc.setLocalDescription(answer);
    return { type: 'answer', sdp: answer.sdp ?? '' };
  }

  /** After a signal resume: an offer whose answer may have been lost is re-sent. */
  resendPendingOffer(): void {
    const local = this.pc.localDescription;
    if (this.negotiating && local?.type === 'offer') {
      this.handlers.onOffer?.({ type: 'offer', sdp: local.sdp });
    }
  }

  /**
   * After a signal resume: forgets the offer in flight (its answer may have
   * been lost with the socket) and offers again, restarting ICE if asked.
   */
  restartNegotiation(iceRestart: boolean): void {
    this.negotiating = false;
    this.renegotiate = false;
    this.negotiate(iceRestart);
  }

  get iceHealthy(): boolean {
    const s = this.pc.iceConnectionState;
    return s === 'connected' || s === 'completed';
  }

  close(): void {
    if (this.closed) return;
    this.closed = true;
    if (this.debounce) clearTimeout(this.debounce);
    this.pc.onicecandidate = null;
    try {
      this.pc.close();
    } catch {
      // ignore
    }
  }
}
