// Room against a scripted server: fake WebSocket and RTCPeerConnection, real
// wire fixtures from pkg/protocol/testdata.

import { beforeEach, describe, expect, it } from 'vitest';
import {
  ConnectionState,
  DataPacketKind,
  LocalTrack,
  Room,
  decodeDataPacket,
  encodeDataPacket,
  type ParticipantInfo,
  type RoomOptions,
} from '../src/index';
import { FakeMediaStreamTrack, FakePC, FakeWebSocket, fixture, installGlobals, resetFakes, sleep, waitFor } from './fakes';

installGlobals();

const ALICE = 'PA_abc123def456';
const BOB = 'PA_bob000000000';
const BOB_MIC = 'TR_abc123def456';

function joinPayload(): any {
  return structuredClone(fixture('server', 'join.json').payload);
}

function bob(version: number, tracks: any[] = [], state = 'active'): ParticipantInfo {
  const info = structuredClone(joinPayload().other_participants[0]);
  return { ...info, version, tracks, state };
}

const camTrack = (sid: string) => ({ sid, type: 'video', source: 'camera', name: 'camera', mime_type: 'video/VP8', mid: '1', muted: false, width: 1280, height: 720, simulcast: true, disable_dtx: false, stereo: false, encryption: 'none' });

async function connected(opts: RoomOptions = {}, join = joinPayload()) {
  const room = new Room({ WebSocket: FakeWebSocket as never, pcFactory: (c) => new FakePC(c) as never, ...opts });
  const events: string[] = [];
  for (const e of ['participantConnected', 'participantDisconnected', 'trackPublished', 'trackUnpublished', 'trackSubscribed', 'trackUnsubscribed', 'reconnecting', 'reconnected', 'disconnected', 'localTrackPublished'] as const) {
    room.on(e, (...args: any[]) => events.push(`${e}:${args.map((a) => a?.sid ?? a?.trackSid ?? a).join(',')}`));
  }
  const done = room.connect('http://ruvyra.test', 'tok');
  const ws = await waitFor(() => FakeWebSocket.last, 'socket');
  ws.serverSend('join', join);
  await done;
  const [pub, sub] = FakePC.instances.slice(-2) as [FakePC, FakePC];
  return { room, ws, pub, sub, events };
}

beforeEach(() => resetFakes());

describe('Room', () => {
  it('joins and sets up both PeerConnections', async () => {
    const { room, ws, pub, sub } = await connected();
    expect(room.state).toBe(ConnectionState.Connected);
    expect(room.name).toBe('demo');
    expect(room.localParticipant.identity).toBe('alice');
    expect(ws.params.get('access_token')).toBe('tok');
    expect(ws.params.get('auto_subscribe')).toBe('1');

    const remote = room.remoteParticipants.get(BOB)!;
    expect(remote.attributes).toEqual({ k: 'v' });
    expect(remote.publications.get(BOB_MIC)?.source).toBe('microphone');

    expect(pub.config.iceServers?.[0]?.urls).toEqual(['turn:turn.example.com:3478?transport=udp']);
    expect(pub.channels.map((c) => c.label)).toEqual(['_reliable', '_lossy']);
    expect(pub.channels[1]!.init).toEqual({ ordered: false, maxRetransmits: 0 });
    expect(sub.channels).toEqual([]);

    // The data channels trigger the first publisher offer.
    const offer = await waitFor(() => ws.sentOf('offer')[0], 'offer');
    expect(offer.sdp).toBe('offer-1');
    ws.serverSend('answer', { type: 'answer', sdp: 'srv-answer' });
    await waitFor(() => pub.remoteDescription?.sdp === 'srv-answer', 'answer applied');
  });

  it('uses relay only when asked', async () => {
    const j = joinPayload();
    j.client_configuration = { force_relay: true };
    const { pub } = await connected({}, j);
    expect(pub.config.iceTransportPolicy).toBe('relay');
  });

  it('answers subscriber offers and routes candidates', async () => {
    const { ws, pub, sub } = await connected();
    ws.serverSend('offer', { type: 'offer', sdp: 'srv-offer' });
    const ans = await waitFor(() => ws.sentOf('answer')[0], 'answer');
    expect(ans).toEqual({ type: 'answer', sdp: 'answer-sdp' });
    ws.serverSend('trickle', { candidate: { candidate: 'candidate:sub', sdp_mid: '0', sdp_mline_index: 0 }, target: 'subscriber' });
    await waitFor(() => sub.candidates.length === 1, 'subscriber candidate');
    expect(sub.candidates[0]).toMatchObject({ candidate: 'candidate:sub', sdpMid: '0', sdpMLineIndex: 0 });

    // Publisher candidates wait for the remote description.
    ws.serverSend('trickle', { candidate: { candidate: 'candidate:pub' }, target: 'publisher' });
    await sleep(10);
    expect(pub.candidates).toEqual([]);
    await waitFor(() => ws.sentOf('offer')[0], 'offer');
    ws.serverSend('answer', { type: 'answer', sdp: 'a' });
    await waitFor(() => pub.candidates.length === 1, 'flushed publisher candidate');

    pub.onicecandidate?.({ candidate: { toJSON: () => ({ candidate: 'candidate:local', sdpMid: '0' }) } });
    expect(ws.sentOf('trickle')[0]).toEqual({ candidate: { candidate: 'candidate:local', sdp_mid: '0' }, target: 'publisher' });
  });

  it('delivers tracks, parking those that arrive before their participant info', async () => {
    const { room, ws, sub, events } = await connected();
    sub.deliverTrack('audio', BOB, BOB_MIC);
    const mic = room.remoteParticipants.get(BOB)!.publications.get(BOB_MIC)!;
    expect(mic.isSubscribed).toBe(true);
    expect(mic.track?.sid).toBe(BOB_MIC);

    // Video arrives before the update that announces it.
    sub.deliverTrack('video', BOB, 'TR_cam');
    expect(events.filter((e) => e.startsWith('trackSubscribed'))).toEqual([`trackSubscribed:${BOB_MIC},${BOB_MIC},${BOB}`]);
    ws.serverSend('update', { participants: [bob(5, [joinPayload().other_participants[0].tracks[0], camTrack('TR_cam')])] });
    expect(events).toContain(`trackPublished:TR_cam,${BOB}`);
    expect(room.remoteParticipants.get(BOB)!.publications.get('TR_cam')!.isSubscribed).toBe(true);
  });

  it('ignores stale participant snapshots and keeps departed participants gone', async () => {
    const { room, ws, events } = await connected();
    const mic = joinPayload().other_participants[0].tracks[0];
    ws.serverSend('update', { participants: [bob(5, [mic, camTrack('TR_cam')])] });
    ws.serverSend('update', { participants: [bob(4, [mic])] }); // overtaken
    expect([...room.remoteParticipants.get(BOB)!.publications.keys()].sort()).toEqual([BOB_MIC, 'TR_cam'].sort());
    expect(events.filter((e) => e.startsWith('trackUnpublished'))).toEqual([]);

    ws.serverSend('update', { participants: [bob(6, [], 'disconnected')] });
    expect(room.remoteParticipants.has(BOB)).toBe(false);
    expect(events).toContain(`participantDisconnected:${BOB}`);
    expect(events.filter((e) => e.startsWith('trackUnpublished')).length).toBe(2);

    ws.serverSend('update', { participants: [bob(5, [mic])] }); // late
    expect(room.remoteParticipants.has(BOB)).toBe(false);

    const carol = { ...bob(1), sid: 'PA_carol', identity: 'carol' };
    ws.serverSend('update', { participants: [carol] });
    expect(room.getParticipantByIdentity('carol')?.sid).toBe('PA_carol');
    expect(events).toContain('participantConnected:PA_carol');
  });

  it('publishes a simulcast camera track and applies dynacast', async () => {
    const { room, ws, pub, events } = await connected({ dynacast: true });
    const mst = new FakeMediaStreamTrack('video', { width: 1280, height: 720 });
    const publishing = room.localParticipant.publishTrack(mst as never, { source: 'camera' });
    const add = await waitFor(() => ws.sentOf('add_track')[0], 'add_track');
    expect(add).toMatchObject({ cid: mst.id, type: 'video', source: 'camera', width: 1280, height: 720, encryption: 'none' });
    expect(add.layers.map((l: any) => [l.rid, l.quality, l.width])).toEqual([
      ['q', 'low', 320],
      ['h', 'medium', 640],
      ['f', 'high', 1280],
    ]);
    ws.serverSend('track_published', { cid: mst.id, track: camTrack('TR_mine') });
    const p = await publishing;
    expect(p.trackSid).toBe('TR_mine');
    expect(events).toContain(`localTrackPublished:TR_mine,${ALICE}`);
    const t = pub.transceivers[0]!;
    expect(t.init.direction).toBe('sendonly');
    expect(t.sender.params.encodings.map((e) => e.rid)).toEqual(['q', 'h', 'f']);

    ws.serverSend('subscribed_quality_update', {
      track_sid: 'TR_mine',
      subscribed_qualities: [
        { quality: 'low', enabled: true },
        { quality: 'medium', enabled: false },
        { quality: 'high', enabled: false },
      ],
    });
    await waitFor(() => t.sender.params.encodings[2]!.active === false, 'dynacast');
    expect(t.sender.params.encodings.map((e) => e.active)).toEqual([true, false, false]);

    p.mute();
    expect(ws.sentOf('mute')).toEqual([{ sid: 'TR_mine', muted: true }]);
    expect(mst.enabled).toBe(false);

    ws.serverSend('mute', { sid: 'TR_mine', muted: false }); // server asks to unmute
    expect(p.isMuted).toBe(false);
    expect(ws.sentOf('mute').length).toBe(1);

    await room.localParticipant.unpublishTrack(p);
    expect(pub.removed).toEqual([t.sender]);
    expect(room.localParticipant.publications.size).toBe(0);
  });

  it('fails publishing when the server never acknowledges', async () => {
    const { room } = await connected();
    const mst = new FakeMediaStreamTrack('audio');
    const lp = room.localParticipant as any;
    const engine = lp.engine;
    lp.engine = { ...engine, waitTrackPublished: (cid: string) => engine.waitTrackPublished(cid, 30) };
    await expect(room.localParticipant.publishTrack(mst as never)).rejects.toThrow(/did not acknowledge/);
  });

  it('sends and receives data', async () => {
    const { room, sub, pub } = await connected();
    const sending = room.localParticipant.publishData('hello', { topic: 't', destinationIdentities: ['bob'] });
    pub.channels[0]!.open();
    await sending;
    const sent = decodeDataPacket(pub.channels[0]!.sent[0]!);
    expect(sent.kind).toBe(DataPacketKind.User);
    expect(sent.header).toMatchObject({ topic: 't', destination_identities: ['bob'] });
    expect(new TextDecoder().decode(sent.payload)).toBe('hello');

    pub.channels[1]!.open();
    await room.localParticipant.publishData(new Uint8Array(10), { reliable: false });
    expect(pub.channels[1]!.sent.length).toBe(1);
    await expect(room.localParticipant.publishData(new Uint8Array(20_000))).rejects.toThrow(/exceeds/);

    const got: any[] = [];
    room.on('dataReceived', (payload, p, kind, topic) => got.push([new TextDecoder().decode(payload), p?.identity, kind, topic]));
    room.on('chatMessage', (m, p) => got.push([m.message, p?.identity]));
    const dc = { binaryType: '', onmessage: null as any };
    sub.ondatachannel?.({ channel: dc });
    expect(dc.binaryType).toBe('arraybuffer');
    const frame = encodeDataPacket({ kind: DataPacketKind.Chat, header: { participant_sid: BOB, participant_identity: 'bob', topic: 'chat' }, payload: new TextEncoder().encode('hi') });
    dc.onmessage({ data: frame.buffer });
    expect(got).toEqual([
      ['hi', 'bob', DataPacketKind.Chat, 'chat'],
      ['hi', 'bob'],
    ]);
  });

  it('tracks speakers, quality, stream state and room metadata', async () => {
    const { room, ws } = await connected();
    const speakers: string[][] = [];
    room.on('activeSpeakersChanged', (s) => speakers.push(s.map((p) => p.identity)));
    ws.serverSend('speakers_changed', fixture('server', 'speakers_changed.json').payload);
    expect(speakers).toEqual([['alice']]);
    expect(room.localParticipant.isSpeaking).toBe(true);

    ws.serverSend('connection_quality', fixture('server', 'connection_quality.json').payload);
    const q = fixture('server', 'connection_quality.json').payload.updates[0];
    expect(room.getParticipantBySid(q.participant_sid)?.connectionQuality).toBe(q.quality);

    const states: string[] = [];
    room.on('trackStreamStateChanged', (pub, s) => states.push(`${pub.trackSid}:${s}`));
    ws.serverSend('stream_state_update', { stream_states: [{ participant_sid: BOB, track_sid: BOB_MIC, state: 'paused' }] });
    expect(states).toEqual([`${BOB_MIC}:paused`]);

    const meta: string[] = [];
    room.on('roomMetadataChanged', (m) => meta.push(m));
    ws.serverSend('room_update', { room: { ...joinPayload().room, metadata: 'm2' } });
    expect(meta).toEqual(['m2']);

    ws.serverSend('refresh_token', { token: 'tok2' });
    expect(room.currentToken).toBe('tok2');
  });

  it('resumes the session after the socket drops', async () => {
    const { room, ws, pub, events } = await connected();
    await waitFor(() => ws.sentOf('offer')[0], 'offer'); // left unanswered: lost with the socket
    ws.serverClose(1006);
    const ws2 = await waitFor(() => FakeWebSocket.instances[1], 'resume socket');
    expect(room.state).toBe(ConnectionState.Reconnecting);
    expect(ws2.params.get('reconnect')).toBe('1');
    expect(ws2.params.get('sid')).toBe(ALICE);
    expect(ws2.params.get('access_token')).toBe('tok');

    const j = joinPayload();
    j.participant.version = 2;
    ws2.serverSend('join', j);
    await waitFor(() => room.state === ConnectionState.Connected, 'reconnected');
    expect(events).toContain('reconnecting:');
    expect(events).toContain('reconnected:');
    expect(events).not.toContain(`participantDisconnected:${BOB}`);
    // The publisher offers again, restarting ICE because it never connected.
    const offer = await waitFor(() => ws2.sentOf('offer')[0], 'offer after resume');
    expect(offer).toBeDefined();
    expect(pub.offers.at(-1)).toEqual({ iceRestart: true });
    expect(FakePC.instances.length).toBe(2);
  });

  it('reconnects with a new session and republishes on leave{reconnect}', async () => {
    const { room, ws, events } = await connected();
    const mst = new FakeMediaStreamTrack('audio');
    const local = new LocalTrack(mst as never, 'microphone');
    const publishing = room.localParticipant.publishTrack(local, { stopOnUnpublish: true });
    await waitFor(() => ws.sentOf('add_track')[0], 'add_track');
    ws.serverSend('track_published', { cid: mst.id, track: { ...camTrack('TR_a1'), type: 'audio', source: 'microphone' } });
    await publishing;
    room.remoteParticipants.get(BOB)!; // present before

    ws.serverSend('leave', { reason: 'server_shutdown', action: 'reconnect' });
    const ws2 = await waitFor(() => FakeWebSocket.instances[1], 'new socket');
    expect(ws2.params.get('reconnect')).toBeNull();
    const j = joinPayload();
    j.participant.sid = 'PA_new';
    j.participant.version = 1;
    j.other_participants[0].version = 1; // lower than before: a new session restarts versions
    j.other_participants[0].name = 'Bob 2';
    ws2.serverSend('join', j);

    const add = await waitFor(() => ws2.sentOf('add_track')[0], 'republish');
    expect(add.cid).toBe(mst.id);
    ws2.serverSend('track_published', { cid: mst.id, track: { ...camTrack('TR_a2'), type: 'audio', source: 'microphone' } });
    await waitFor(() => room.state === ConnectionState.Connected, 'reconnected');
    expect(room.localParticipant.sid).toBe('PA_new');
    expect([...room.localParticipant.publications.keys()]).toEqual(['TR_a2']);
    expect(room.remoteParticipants.get(BOB)?.name).toBe('Bob 2');
    expect(FakePC.instances.length).toBe(4);
    expect(FakePC.instances[0]!.closed).toBe(true);
    expect(mst.readyState).toBe('live');
    expect(events).toContain('reconnected:');
  });

  it('disconnects on leave{disconnect} and stops captured tracks', async () => {
    const { room, ws, pub, events } = await connected();
    const mst = new FakeMediaStreamTrack('audio');
    const publishing = room.localParticipant.publishTrack(mst as never, { stopOnUnpublish: true });
    await waitFor(() => ws.sentOf('add_track')[0], 'add_track');
    ws.serverSend('track_published', { cid: mst.id, track: { ...camTrack('TR_a1'), type: 'audio', source: 'microphone' } });
    await publishing;

    ws.serverSend('leave', { reason: 'removed', action: 'disconnect' });
    expect(room.state).toBe(ConnectionState.Disconnected);
    expect(events).toContain('disconnected:removed');
    expect(events).toContain(`participantDisconnected:${BOB}`);
    expect(pub.closed).toBe(true);
    expect(mst.readyState).toBe('ended');
    await sleep(30);
    expect(FakeWebSocket.instances.length).toBe(1);
  });

  it('sends leave on disconnect()', async () => {
    const { room, ws } = await connected();
    await room.disconnect();
    expect(ws.sentOf('leave')).toEqual([{ reason: 'client_initiated' }]);
    expect(room.state).toBe(ConnectionState.Disconnected);
  });

  it('survives connect → disconnect → connect (React StrictMode)', async () => {
    const room = new Room({ WebSocket: FakeWebSocket as never, pcFactory: (c) => new FakePC(c) as never });
    const first = room.connect('http://ruvyra.test', 'tok').catch((e) => e);
    await waitFor(() => FakeWebSocket.instances[0], 'first socket');
    await room.disconnect();
    const second = room.connect('http://ruvyra.test', 'tok');
    const ws2 = await waitFor(() => FakeWebSocket.instances[1], 'second socket');
    expect(String(await first)).toMatch(/ConnectionError/);
    ws2.serverSend('join', joinPayload());
    await second;
    expect(room.state).toBe(ConnectionState.Connected);
    expect(FakePC.instances.length).toBe(2);
    expect(FakePC.instances.every((pc) => !pc.closed)).toBe(true);
  });

  it('rejects connect when the join is refused', async () => {
    const room = new Room({ WebSocket: FakeWebSocket as never, pcFactory: (c) => new FakePC(c) as never });
    const done = room.connect('http://ruvyra.test', 'tok');
    const ws = await waitFor(() => FakeWebSocket.last, 'socket');
    ws.serverSend('leave', { reason: 'join_failure', action: 'disconnect' });
    await expect(done).rejects.toThrow(/join_failure/);
    expect(room.state).toBe(ConnectionState.Disconnected);
    expect(FakePC.instances.length).toBe(0);
  });
});
