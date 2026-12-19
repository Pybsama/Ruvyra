// Shared protocol fixtures (Task 5.8): the same JSON files the Go protocol
// tests use, so the JS SDK and the server can't drift apart.

import { describe, expect, it } from 'vitest';
import {
  DataPacketError,
  DataPacketKind,
  decodeDataPacket,
  decodeServerMessage,
  encodeClientMessage,
  encodeDataPacket,
  fromWireCandidate,
  isNewerInfo,
  signalURL,
  toWireCandidate,
  type ParticipantInfo,
} from '../src/index';
import { fixture, fixtureNames } from './fakes';

describe('server fixtures', () => {
  for (const name of fixtureNames('server')) {
    it(`decodes ${name}`, () => {
      const raw = fixture('server', name);
      const msg = decodeServerMessage(JSON.stringify(raw));
      expect(msg, 'message type known to the SDK').toBeDefined();
      expect(msg!.type).toBe(raw.type);
      expect(msg!.payload).toEqual(raw.payload);
    });
  }

  it('join carries what Room relies on', () => {
    const { payload } = fixture('server', 'join.json');
    expect(typeof payload.participant.sid).toBe('string');
    expect(typeof payload.participant.version).toBe('number');
    expect(typeof payload.ping_interval).toBe('number');
    expect(Array.isArray(payload.ice_servers[0].urls)).toBe(true);
    expect(payload.other_participants[0].tracks[0].sid).toMatch(/^TR_/);
  });

  it('ignores unknown types and throws on bad JSON', () => {
    expect(decodeServerMessage('{"type":"future_thing","payload":{}}')).toBeUndefined();
    expect(() => decodeServerMessage('not json')).toThrow();
  });
});

describe('client fixtures', () => {
  for (const name of fixtureNames('client')) {
    it(`encodes ${name} identically`, () => {
      const raw = fixture('client', name);
      const out = JSON.parse(encodeClientMessage(raw.type as never, raw.payload as never));
      expect(out).toEqual(raw);
    });
  }

  it('trickle candidate converts both ways', () => {
    const { payload } = fixture('client', 'trickle.json');
    const init = fromWireCandidate(payload.candidate);
    expect(toWireCandidate(init)).toEqual(payload.candidate);
  });
});

describe('participant versions', () => {
  const p = (version?: number) => ({ sid: 'PA_x', version }) as ParticipantInfo;
  it('drops older snapshots only', () => {
    expect(isNewerInfo(undefined, p(1))).toBe(true);
    expect(isNewerInfo(p(3), p(2))).toBe(false);
    expect(isNewerInfo(p(3), p(3))).toBe(true);
    expect(isNewerInfo(p(3), p(4))).toBe(true);
    expect(isNewerInfo(p(3), p(undefined)), 'unversioned server').toBe(true);
  });
});

describe('data packets (Architecture §5.6)', () => {
  it('matches the wire layout', () => {
    const b = encodeDataPacket({ kind: DataPacketKind.Chat, header: { topic: 'chat' }, payload: new TextEncoder().encode('hi') });
    const header = '{"topic":"chat"}';
    expect([...b.subarray(0, 4)]).toEqual([1, 2, 0, header.length]);
    expect(new TextDecoder().decode(b.subarray(4, 4 + header.length))).toBe(header);
    expect(new TextDecoder().decode(b.subarray(4 + header.length))).toBe('hi');
  });

  it('round-trips', () => {
    const payload = new Uint8Array([0, 1, 2, 255]);
    const p = decodeDataPacket(
      encodeDataPacket({ kind: DataPacketKind.User, header: { destination_identities: ['bob'], timestamp: 5 }, payload }),
    );
    expect(p.kind).toBe(DataPacketKind.User);
    expect(p.header).toEqual({ destination_identities: ['bob'], timestamp: 5 });
    expect(p.payload).toEqual(payload);
  });

  it('accepts an empty header', () => {
    const p = decodeDataPacket(new Uint8Array([1, 1, 0, 0, 9]));
    expect(p.header).toEqual({});
    expect([...p.payload]).toEqual([9]);
  });

  it('rejects malformed frames', () => {
    for (const bad of [[1, 1, 0], [2, 1, 0, 0], [1, 9, 0, 0], [1, 1, 0, 10, 1], [1, 1, 0, 1, 0x7b]]) {
      expect(() => decodeDataPacket(new Uint8Array(bad)), JSON.stringify(bad)).toThrow(DataPacketError);
    }
    expect(() => encodeDataPacket({ kind: 0 as DataPacketKind, header: {}, payload: new Uint8Array() })).toThrow(DataPacketError);
  });
});

describe('signalURL', () => {
  it('builds the /rtc URL', () => {
    const u = new URL(signalURL('https://example.com/base/', 'tok', { autoSubscribe: false, adaptiveStream: true, resumeSid: 'PA_1' }));
    expect(u.protocol).toBe('wss:');
    expect(u.pathname).toBe('/base/rtc');
    expect(u.searchParams.get('access_token')).toBe('tok');
    expect(u.searchParams.get('protocol')).toBe('1');
    expect(u.searchParams.get('sdk')).toBe('js');
    expect(u.searchParams.get('auto_subscribe')).toBe('0');
    expect(u.searchParams.get('adaptive_stream')).toBe('1');
    expect(u.searchParams.get('reconnect')).toBe('1');
    expect(u.searchParams.get('sid')).toBe('PA_1');
    expect(new URL(signalURL('http://h:7880', 't', { autoSubscribe: true, adaptiveStream: false })).protocol).toBe('ws:');
  });
});
