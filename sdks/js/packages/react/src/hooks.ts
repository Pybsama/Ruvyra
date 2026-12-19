import {
  DataPacketKind,
  type ChatMessage,
  type ConnectionState,
  type DataPublishOptions,
  type LocalParticipant,
  type Participant,
  type RemoteParticipant,
  type Room,
  type RoomEvents,
  type TrackPublication,
  type TrackSource,
} from '@ruvyra/client';
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import { useRoom } from './context';

/**
 * Re-renders when any of the given room events fires, and returns
 * compute(room). The snapshot is a counter, so compute may build new arrays.
 * List in deps whatever compute reads besides the room (props, state).
 */
export function useRoomValue<T>(events: readonly (keyof RoomEvents)[], compute: (room: Room) => T, deps: readonly unknown[] = []): T {
  const room = useRoom();
  const version = useRef(0);
  const key = events.join(',');
  const subscribe = useCallback(
    (notify: () => void) => {
      const fn = () => {
        version.current++;
        notify();
      };
      for (const e of events) room.on(e, fn as never);
      return () => {
        for (const e of events) room.off(e, fn as never);
      };
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [room, key],
  );
  const v = useSyncExternalStore(subscribe, () => version.current, () => version.current);
  // eslint-disable-next-line react-hooks/exhaustive-deps
  return useMemo(() => compute(room), [room, v, ...deps]);
}

const PARTICIPANT_EVENTS = [
  'connectionStateChanged',
  'participantConnected',
  'participantDisconnected',
  'participantNameChanged',
  'participantMetadataChanged',
  'participantAttributesChanged',
  'participantPermissionsChanged',
] as const;

const TRACK_EVENTS = [
  ...PARTICIPANT_EVENTS,
  'trackPublished',
  'trackUnpublished',
  'trackSubscribed',
  'trackUnsubscribed',
  'trackMuted',
  'trackUnmuted',
  'trackStreamStateChanged',
  'trackSubscriptionPermissionChanged',
  'localTrackPublished',
  'localTrackUnpublished',
] as const;

export function useConnectionState(): ConnectionState {
  return useRoomValue(['connectionStateChanged'], (r) => r.state);
}

/** Local participant first, then remote participants in join order. */
export function useParticipants(): Participant[] {
  return useRoomValue(PARTICIPANT_EVENTS, (r) => [r.localParticipant, ...r.remoteParticipants.values()]);
}

export function useRemoteParticipants(): RemoteParticipant[] {
  return useRoomValue(PARTICIPANT_EVENTS, (r) => [...r.remoteParticipants.values()]);
}

export interface LocalParticipantState {
  localParticipant: LocalParticipant;
  isMicrophoneEnabled: boolean;
  isCameraEnabled: boolean;
  isScreenShareEnabled: boolean;
}

export function useLocalParticipant(): LocalParticipantState {
  return useRoomValue(['localTrackPublished', 'localTrackUnpublished', 'trackMuted', 'trackUnmuted', 'connectionStateChanged', 'participantNameChanged'], (r) => {
    const lp = r.localParticipant;
    return {
      localParticipant: lp,
      isMicrophoneEnabled: lp.isMicrophoneEnabled,
      isCameraEnabled: lp.isCameraEnabled,
      isScreenShareEnabled: lp.isScreenShareEnabled,
    };
  });
}

/** A participant's published track (or the place for one: publication undefined). */
export interface TrackReference {
  participant: Participant;
  publication?: TrackPublication;
  source: TrackSource;
}

export interface UseTracksOptions {
  /**
   * Add a placeholder (publication undefined) for participants that don't
   * publish this source, so every participant gets a tile. Default false.
   */
  withPlaceholders?: boolean;
  /** Only remote tracks that are subscribed (have media). Default true. */
  onlySubscribed?: boolean;
}

/**
 * Track references for the given sources, local participant first. Remote
 * tracks appear once subscribed unless onlySubscribed is false.
 */
export function useTracks(sources: TrackSource[] = ['camera', 'screen_share'], opts: UseTracksOptions = {}): TrackReference[] {
  const key = sources.join(',');
  const { withPlaceholders = false, onlySubscribed = true } = opts;
  return useRoomValue(
    TRACK_EVENTS,
    (r) => {
      const out: TrackReference[] = [];
      for (const p of [r.localParticipant, ...r.remoteParticipants.values()]) {
        if (!p.sid) continue;
        for (const source of key.split(',') as TrackSource[]) {
          const pub = p.getTrackPublication(source);
          const usable = pub && (p === r.localParticipant || !onlySubscribed || pub.track !== undefined);
          if (usable) out.push({ participant: p, publication: pub, source });
          else if (withPlaceholders && source === 'camera') out.push({ participant: p, source });
        }
      }
      return out;
    },
    [key, withPlaceholders, onlySubscribed],
  );
}

/** Speaking participants, loudest first. */
export function useActiveSpeakers(): Participant[] {
  return useRoomValue(['activeSpeakersChanged', 'participantDisconnected'], (r) => [...r.activeSpeakers]);
}

/** Whether the participant is speaking right now. */
export function useIsSpeaking(participant: Participant | undefined): boolean {
  const [speaking, setSpeaking] = useState(participant?.isSpeaking ?? false);
  useEffect(() => {
    if (!participant) return;
    setSpeaking(participant.isSpeaking);
    participant.on('isSpeakingChanged', setSpeaking);
    return () => {
      participant.off('isSpeakingChanged', setSpeaking);
    };
  }, [participant]);
  return speaking;
}

export interface ReceivedData {
  payload: Uint8Array;
  from?: RemoteParticipant;
  topic?: string;
  kind: DataPacketKind;
}

/**
 * Sends and receives data packets. With a topic, only that topic is
 * delivered and sent.
 */
export function useDataChannel(topic?: string, onMessage?: (msg: ReceivedData) => void) {
  const room = useRoom();
  const handler = useRef(onMessage);
  handler.current = onMessage;
  const [last, setLast] = useState<ReceivedData>();
  useEffect(() => {
    const fn: RoomEvents['dataReceived'] = (payload, from, kind, t) => {
      if (topic !== undefined && t !== topic) return;
      const msg: ReceivedData = { payload, kind, ...(from ? { from } : {}), ...(t ? { topic: t } : {}) };
      setLast(msg);
      handler.current?.(msg);
    };
    room.on('dataReceived', fn);
    return () => {
      room.off('dataReceived', fn);
    };
  }, [room, topic]);
  const send = useCallback(
    (data: Uint8Array | string, opts: DataPublishOptions = {}) =>
      room.localParticipant.publishData(data, { ...(topic ? { topic } : {}), ...opts }),
    [room, topic],
  );
  return { send, message: last };
}

export interface ReceivedChatMessage extends ChatMessage {
  from?: Participant;
}

/** Chat history (including our own messages) and send(). */
export function useChat() {
  const room = useRoom();
  const [messages, setMessages] = useState<ReceivedChatMessage[]>([]);
  useEffect(() => {
    const fn: RoomEvents['chatMessage'] = (m, from) => setMessages((prev) => [...prev, { ...m, ...(from ? { from } : {}) }]);
    room.on('chatMessage', fn);
    return () => {
      room.off('chatMessage', fn);
    };
  }, [room]);
  const send = useCallback(
    async (text: string) => {
      await room.localParticipant.sendChatMessage(text);
      setMessages((prev) => [...prev, { timestamp: Date.now(), message: text, from: room.localParticipant }]);
    },
    [room],
  );
  return { chatMessages: messages, send };
}
