// Hooks and components against a real Room, driven by the client package's
// fake WebSocket / PeerConnection and the Go wire fixtures.

import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { ConnectionState, DataPacketKind, decodeDataPacket, encodeDataPacket, type RoomOptions } from '@ruvyra/client';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  RuvyraRoom,
  ControlBar,
  GridLayout,
  RoomAudioRenderer,
  gridColumns,
  useActiveSpeakers,
  useChat,
  useConnectionState,
  useParticipants,
  useRoom,
  useTracks,
} from '../src/index';
import { FakePC, FakeWebSocket, fixture, installGlobals, resetFakes, waitFor } from '../../client/test/fakes';

installGlobals();

const BOB = 'PA_bob000000000';
const options: RoomOptions = { WebSocket: FakeWebSocket as never, pcFactory: (c) => new FakePC(c) as never, adaptiveStream: false };

const join = () => structuredClone(fixture('server', 'join.json').payload);
const cam = { sid: 'TR_cam', type: 'video', source: 'camera', name: 'camera', mime_type: 'video/VP8', mid: '1', muted: false, width: 1280, height: 720, simulcast: true, disable_dtx: false, stereo: false, encryption: 'none' };

/** Renders ui inside a connected RuvyraRoom; returns the fake server ends. */
async function mount(ui: React.ReactNode, extra: Partial<React.ComponentProps<typeof RuvyraRoom>> = {}) {
  const r = render(
    <RuvyraRoom serverUrl="http://ruvyra.test" token="tok" options={options} {...extra}>
      {ui}
    </RuvyraRoom>,
  );
  const ws = await waitFor(() => FakeWebSocket.last, 'socket');
  await act(async () => {
    ws.serverSend('join', join());
  });
  const [pub, sub] = await waitFor(() => (FakePC.instances.length >= 2 ? (FakePC.instances.slice(-2) as [FakePC, FakePC]) : undefined), 'PCs');
  return { ...r, ws, pub, sub };
}

function Status() {
  const state = useConnectionState();
  const people = useParticipants();
  return (
    <p data-testid="status">
      {state}:{people.map((p) => p.identity).join(',')}
    </p>
  );
}

beforeEach(() => resetFakes());
afterEach(() => cleanup());

describe('@ruvyra/react', () => {
  it('connects and lists participants', async () => {
    const onConnected = vi.fn();
    const { ws } = await mount(<Status />, { onConnected });
    await waitFor(() => screen.getByTestId('status').textContent === `${ConnectionState.Connected}:alice,bob`, 'connected status');
    expect(onConnected).toHaveBeenCalledOnce();

    act(() => ws.serverSend('update', { participants: [{ ...join().other_participants[0], sid: 'PA_carol', identity: 'carol', version: 1 }] }));
    expect(screen.getByTestId('status').textContent).toBe('connected:alice,bob,carol');
    act(() => ws.serverSend('update', { participants: [{ ...join().other_participants[0], state: 'disconnected', version: 9 }] }));
    expect(screen.getByTestId('status').textContent).toBe('connected:alice,carol');
  });

  it('renders subscribed video in a grid and plays remote audio', async () => {
    function Room() {
      const tracks = useTracks(['camera'], { withPlaceholders: true });
      return (
        <>
          <GridLayout tracks={tracks} />
          <RoomAudioRenderer />
        </>
      );
    }
    const { ws, sub, container } = await mount(<Room />);
    // alice and bob both get a tile; neither has video yet.
    await waitFor(() => container.querySelectorAll('[data-source="camera"]').length === 2, 'two tiles');
    expect(container.querySelector('video')).toBeNull();

    act(() => {
      ws.serverSend('update', { participants: [{ ...join().other_participants[0], tracks: [...join().other_participants[0].tracks, cam], version: 3 }] });
      sub.deliverTrack('video', BOB, 'TR_cam');
      sub.deliverTrack('audio', BOB, 'TR_abc123def456');
    });
    const video = container.querySelector('video[data-ruvyra-source="camera"]') as HTMLVideoElement;
    expect(video).not.toBeNull();
    expect(video.srcObject).toBeTruthy();
    expect(container.querySelectorAll('audio').length).toBe(1);
    expect(container.textContent).toContain('bob');
    expect(container.textContent).toContain('Alice (you)');
  });

  it('highlights active speakers', async () => {
    function Speakers() {
      return <p data-testid="speakers">{useActiveSpeakers().map((p) => p.identity).join(',')}</p>;
    }
    function Tiles() {
      return <GridLayout tracks={useTracks(['camera'], { withPlaceholders: true })} />;
    }
    const { ws, container } = await mount(
      <>
        <Speakers />
        <Tiles />
      </>,
    );
    act(() => ws.serverSend('speakers_changed', { speakers: [{ sid: BOB, level: 0.7, active: true }] }));
    expect(screen.getByTestId('speakers').textContent).toBe('bob');
    await waitFor(() => container.querySelector('[data-speaking="true"]')?.textContent?.includes('bob'), 'speaking tile');
  });

  it('sends and receives chat', async () => {
    function Chat() {
      const { chatMessages, send } = useChat();
      return (
        <>
          <ul>
            {chatMessages.map((m, i) => (
              <li key={i}>
                {m.from?.identity}: {m.message}
              </li>
            ))}
          </ul>
          <button onClick={() => void send('hi bob')}>send</button>
        </>
      );
    }
    const { sub, pub } = await mount(<Chat />);
    const dc = { binaryType: '', onmessage: null as any };
    act(() => sub.ondatachannel?.({ channel: dc }));
    act(() =>
      dc.onmessage({
        data: encodeDataPacket({ kind: DataPacketKind.Chat, header: { participant_sid: BOB, topic: 'chat' }, payload: new TextEncoder().encode('hello') }).buffer,
      }),
    );
    expect(screen.getByText('bob: hello')).toBeTruthy();

    pub.channels[0]!.open();
    await act(async () => {
      fireEvent.click(screen.getByText('send'));
    });
    await waitFor(() => screen.queryByText('alice: hi bob'), 'own message');
    expect(new TextDecoder().decode(decodeDataPacket(pub.channels[0]!.sent[0]!).payload)).toBe('hi bob');
  });

  it('leaves with the control bar and on unmount', async () => {
    const onLeave = vi.fn();
    const onDisconnected = vi.fn();
    const { ws } = await mount(<ControlBar onLeave={onLeave} />, { onDisconnected });
    expect(screen.getByText('Unmute')).toBeTruthy();
    await act(async () => {
      fireEvent.click(screen.getByText('Leave'));
    });
    expect(onLeave).toHaveBeenCalledOnce();
    expect(onDisconnected).toHaveBeenCalledWith('client_initiated');
    expect(ws.sentOf('leave')).toEqual([{ reason: 'client_initiated' }]);

    resetFakes();
    const second = await mount(<Status />);
    second.unmount();
    expect(second.ws.sentOf('leave').length).toBe(1);
  });

  it('waits for connect=true and a token', async () => {
    const r = render(
      <RuvyraRoom serverUrl="http://ruvyra.test" token="tok" connect={false} options={options}>
        <Status />
      </RuvyraRoom>,
    );
    await new Promise((res) => setTimeout(res, 20));
    expect(FakeWebSocket.instances.length).toBe(0);
    expect(screen.getByTestId('status').textContent).toBe('disconnected:');
    r.unmount();
  });

  it('reports connect errors', async () => {
    const onError = vi.fn();
    render(
      <RuvyraRoom serverUrl="http://ruvyra.test" token="tok" options={options} onError={onError}>
        <Status />
      </RuvyraRoom>,
    );
    const ws = await waitFor(() => FakeWebSocket.last, 'socket');
    await act(async () => ws.serverSend('leave', { reason: 'join_failure', action: 'disconnect' }));
    await waitFor(() => onError.mock.calls.length === 1, 'onError');
    expect(String(onError.mock.calls[0]![0])).toMatch(/join_failure/);
  });

  it('useRoom needs a provider', () => {
    function Bad() {
      useRoom();
      return null;
    }
    vi.spyOn(console, 'error').mockImplementation(() => {});
    expect(() => render(<Bad />)).toThrow(/RuvyraRoom/);
  });

  it('picks grid columns', () => {
    expect([1, 2, 4, 5, 9, 10, 17].map(gridColumns)).toEqual([1, 2, 2, 3, 3, 4, 5]);
  });
});
