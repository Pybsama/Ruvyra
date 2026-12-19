// SignalClient: the WebSocket to /rtc (docs/Architecture.md §5.1).

import {
  PROTOCOL_VERSION,
  decodeServerMessage,
  encodeClientMessage,
  type ClientMessageType,
  type ClientMessages,
  type JoinResponse,
  type LeaveRequest,
  type ServerMessage,
} from './protocol';
import { SDK_NAME, SDK_VERSION } from './version';

export interface SignalOptions {
  autoSubscribe: boolean;
  adaptiveStream: boolean;
  /** Resume an existing session (keeps the participant SID). */
  resumeSid?: string;
  /** SDK name sent to the server (`sdk` query param). */
  sdk?: string;
  /** Max time to wait for the join response. */
  timeoutMs?: number;
  /** WebSocket implementation (defaults to globalThis.WebSocket). */
  WebSocket?: typeof WebSocket;
}

/** Thrown when connecting fails. `leave` is set when the server refused the join. */
export class ConnectionError extends Error {
  override name = 'ConnectionError';
  constructor(
    message: string,
    readonly leave?: LeaveRequest,
  ) {
    super(message);
  }
}

/** Builds the /rtc URL from a server URL (http(s):// or ws(s)://). */
export function signalURL(serverURL: string, token: string, opts: SignalOptions): string {
  const u = new URL(serverURL);
  if (u.protocol === 'http:') u.protocol = 'ws:';
  else if (u.protocol === 'https:') u.protocol = 'wss:';
  u.pathname = u.pathname.replace(/\/+$/, '') + '/rtc';
  const q = u.searchParams;
  q.set('access_token', token);
  q.set('protocol', String(PROTOCOL_VERSION));
  q.set('sdk', opts.sdk ?? SDK_NAME);
  q.set('version', SDK_VERSION);
  q.set('auto_subscribe', opts.autoSubscribe ? '1' : '0');
  q.set('adaptive_stream', opts.adaptiveStream ? '1' : '0');
  if (opts.resumeSid) {
    q.set('reconnect', '1');
    q.set('sid', opts.resumeSid);
  }
  return u.toString();
}

export interface SignalHandlers {
  /** Every server message after the join response. */
  onMessage(msg: ServerMessage): void;
  /** The socket closed without close() being called (network drop, server gone). */
  onClose(reason: string): void;
}

/**
 * One signaling connection. connect() resolves with the join response; then
 * messages go to handlers.onMessage in order. A ping is sent every
 * ping_interval; if nothing arrives within ping_timeout the socket is closed
 * and handlers.onClose fires.
 */
export class SignalClient {
  private ws?: WebSocket;
  private pingTimer?: ReturnType<typeof setInterval>;
  private lastMessageAt = 0;
  private closedByUs = false;
  /** Round-trip time from the last pong, ms. */
  rtt = 0;

  constructor(private readonly handlers: SignalHandlers) {}

  get isOpen(): boolean {
    return this.ws?.readyState === 1;
  }

  connect(serverURL: string, token: string, opts: SignalOptions): Promise<JoinResponse> {
    const WS = opts.WebSocket ?? globalThis.WebSocket;
    if (!WS) return Promise.reject(new ConnectionError('WebSocket is not available in this environment'));
    const url = signalURL(serverURL, token, opts);
    return new Promise<JoinResponse>((resolve, reject) => {
      let joined = false;
      const ws = new WS(url);
      this.ws = ws;
      const timer = setTimeout(() => {
        if (!joined) {
          ws.close();
          reject(new ConnectionError('timed out waiting for the join response'));
        }
      }, opts.timeoutMs ?? 15_000);

      ws.onmessage = (ev: MessageEvent) => {
        if (typeof ev.data !== 'string') return;
        let msg: ServerMessage | undefined;
        try {
          msg = decodeServerMessage(ev.data);
        } catch {
          return;
        }
        this.lastMessageAt = Date.now();
        if (!msg) return;
        if (!joined) {
          if (msg.type === 'join') {
            joined = true;
            clearTimeout(timer);
            this.startPing(msg.payload.ping_interval, msg.payload.ping_timeout);
            resolve(msg.payload);
          } else if (msg.type === 'leave') {
            clearTimeout(timer);
            this.closedByUs = true;
            ws.close();
            reject(new ConnectionError(`join refused: ${msg.payload.reason}`, msg.payload));
          }
          return;
        }
        if (msg.type === 'pong') {
          this.rtt = Math.max(0, Date.now() - msg.payload.last_ping_timestamp);
        }
        this.handlers.onMessage(msg);
      };
      ws.onerror = () => {
        // onclose follows with details.
      };
      ws.onclose = (ev: CloseEvent) => {
        clearTimeout(timer);
        this.stopPing();
        if (!joined) {
          // Browsers hide the HTTP status of a refused upgrade (401/403/404/503).
          reject(
            new ConnectionError(
              `could not connect to ${new URL(url).origin} (code ${ev.code}): check the server URL, that the token is valid for this server, and that the room exists or auto-create is on`,
            ),
          );
          return;
        }
        if (!this.closedByUs) this.handlers.onClose(ev.reason || `socket closed (code ${ev.code})`);
      };
    });
  }

  send<K extends ClientMessageType>(type: K, payload: ClientMessages[K]): boolean {
    if (!this.isOpen) return false;
    this.ws!.send(encodeClientMessage(type, payload));
    return true;
  }

  /** Closes the socket; sends leave first when sendLeave is true. onClose does not fire. */
  close(sendLeave = true): void {
    this.closedByUs = true;
    this.stopPing();
    if (sendLeave) this.send('leave', { reason: 'client_initiated' });
    try {
      this.ws?.close(1000);
    } catch {
      // already closed
    }
    this.ws = undefined;
  }

  /** Drops the socket without leave, as a network failure would (testing). */
  simulateDrop(): void {
    this.ws?.close(4000, 'simulated drop');
  }

  private startPing(intervalSec: number, timeoutSec: number): void {
    this.stopPing();
    const interval = Math.max(1, intervalSec || 10) * 1000;
    const timeout = Math.max(2, timeoutSec || 20) * 1000;
    this.lastMessageAt = Date.now();
    this.pingTimer = setInterval(() => {
      if (Date.now() - this.lastMessageAt > timeout) {
        // Dead connection: close it; onclose reports it.
        this.ws?.close(4001, 'ping timeout');
        return;
      }
      this.send('ping', { timestamp: Date.now(), rtt: this.rtt });
    }, interval);
  }

  private stopPing(): void {
    if (this.pingTimer) clearInterval(this.pingTimer);
    this.pingTimer = undefined;
  }
}
