// SignalClient against a real WebSocket server (ws) using Node's WebSocket.

import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { WebSocketServer, type WebSocket as WSConn } from 'ws';
import { ConnectionError, SignalClient, type ServerMessage } from '../src/index';
import { fixture, sleep, waitFor } from './fakes';

let wss: WebSocketServer;
let url: string;
let conns: WSConn[];
let onConn: (ws: WSConn, path: string) => void;

beforeEach(async () => {
  conns = [];
  onConn = () => {};
  wss = new WebSocketServer({ port: 0 });
  wss.on('connection', (ws, req) => {
    conns.push(ws);
    onConn(ws, req.url ?? '');
  });
  await new Promise<void>((r) => wss.once('listening', () => r()));
  const addr = wss.address() as { port: number };
  url = `http://127.0.0.1:${addr.port}`;
});

afterEach(async () => {
  for (const c of conns) c.terminate();
  await new Promise<void>((r) => wss.close(() => r()));
});

const join = (pingInterval = 10, pingTimeout = 20) => {
  const j = fixture('server', 'join.json');
  j.payload.ping_interval = pingInterval;
  j.payload.ping_timeout = pingTimeout;
  return JSON.stringify(j);
};

function client() {
  const messages: ServerMessage[] = [];
  const closes: string[] = [];
  const c = new SignalClient({ onMessage: (m) => messages.push(m), onClose: (r) => closes.push(r) });
  return { c, messages, closes };
}

const opts = { autoSubscribe: true, adaptiveStream: true };

describe('SignalClient', () => {
  it('resolves with the join response and passes later messages on', async () => {
    let path = '';
    onConn = (ws, p) => {
      path = p;
      ws.send(join());
      ws.send(JSON.stringify(fixture('server', 'update.json')));
    };
    const { c, messages } = client();
    const j = await c.connect(url, 'secret-token', opts);
    expect(j.participant.identity).toBe('alice');
    expect(path).toContain('/rtc?');
    expect(path).toContain('access_token=secret-token');
    await waitFor(() => messages.length === 1, 'update');
    expect(messages[0]!.type).toBe('update');
    c.close(false);
  });

  it('rejects with the leave reason when the join is refused', async () => {
    onConn = (ws) => ws.send(JSON.stringify({ type: 'leave', payload: { reason: 'duplicate_identity', action: 'disconnect' } }));
    const { c } = client();
    const err = await c.connect(url, 't', opts).catch((e) => e);
    expect(err).toBeInstanceOf(ConnectionError);
    expect((err as ConnectionError).leave?.reason).toBe('duplicate_identity');
  });

  it('rejects when the socket closes before the join', async () => {
    onConn = (ws) => ws.close(1008, 'nope');
    const { c } = client();
    await expect(c.connect(url, 't', opts)).rejects.toBeInstanceOf(ConnectionError);
  });

  it('times out without a join response', async () => {
    const { c } = client();
    await expect(c.connect(url, 't', { ...opts, timeoutMs: 100 })).rejects.toThrow(/timed out/);
  });

  it('sends client messages and pings, and reports the RTT', async () => {
    const got: any[] = [];
    onConn = (ws) => {
      ws.on('message', (d) => {
        const m = JSON.parse(String(d));
        got.push(m);
        if (m.type === 'ping') ws.send(JSON.stringify({ type: 'pong', payload: { timestamp: Date.now(), last_ping_timestamp: m.payload.timestamp } }));
      });
      ws.send(join(1, 5));
    };
    const { c, messages } = client();
    await c.connect(url, 't', opts);
    expect(c.send('mute', { sid: 'TR_1', muted: true })).toBe(true);
    await waitFor(() => got.some((m) => m.type === 'ping'), 'ping', 2500);
    await waitFor(() => messages.some((m) => m.type === 'pong'), 'pong');
    expect(got[0]).toEqual({ type: 'mute', payload: { sid: 'TR_1', muted: true } });
    expect(c.rtt).toBeGreaterThanOrEqual(0);
    c.close(false);
  });

  it('reports an unexpected close but not its own', async () => {
    onConn = (ws) => ws.send(join());
    const a = client();
    await a.c.connect(url, 't', opts);
    conns[0]!.close(1001, 'going away');
    await waitFor(() => a.closes.length === 1, 'onClose');

    const leaves: any[] = [];
    onConn = (ws) => {
      ws.on('message', (d) => leaves.push(JSON.parse(String(d))));
      ws.send(join());
    };
    const b = client();
    await b.c.connect(url, 't', opts);
    b.c.close(true);
    await waitFor(() => leaves.some((m) => m.type === 'leave'), 'leave');
    await sleep(50);
    expect(b.closes).toEqual([]);
    expect(b.c.send('ping', { timestamp: 1 })).toBe(false);
  });
});
