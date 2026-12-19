import { Room, type RoomOptions } from '@ruvyra/client';
import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from 'react';

const RoomContext = createContext<Room | undefined>(undefined);

export interface RuvyraRoomProps {
  /** Server URL (http(s):// or ws(s)://). */
  serverUrl?: string;
  /** Join token. The room connects once both serverUrl and token are set. */
  token?: string;
  /** Set to false to stay disconnected (e.g. until the user clicks "Join"). Default true. */
  connect?: boolean;
  /** Publish the microphone after joining. */
  audio?: boolean;
  /** Publish the camera after joining. */
  video?: boolean;
  /** Options for the Room created by this component (ignored when room is given). */
  options?: RoomOptions;
  /** Use an existing Room instead of creating one. */
  room?: Room;
  onConnected?: () => void;
  onDisconnected?: (reason: string) => void;
  /** Connect or device errors (e.g. camera permission denied). */
  onError?: (err: Error) => void;
  children?: ReactNode;
}

/**
 * Provides a Room to the hooks and components below it, and connects it while
 * mounted. Unmounting (or clearing the token) leaves the room.
 */
export function RuvyraRoom(props: RuvyraRoomProps) {
  const [room] = useState(() => props.room ?? new Room(props.options));
  const cb = useRef(props);
  cb.current = props;

  useEffect(() => {
    const onDisconnected = (reason: string) => cb.current.onDisconnected?.(reason);
    room.on('disconnected', onDisconnected);
    return () => {
      room.off('disconnected', onDisconnected);
    };
  }, [room]);

  const { serverUrl, token, connect = true } = props;
  useEffect(() => {
    if (!serverUrl || !token || !connect) return;
    let cancelled = false;
    room
      .connect(serverUrl, token)
      .then(async () => {
        if (cancelled) return;
        cb.current.onConnected?.();
        const lp = room.localParticipant;
        try {
          if (cb.current.audio) await lp.setMicrophoneEnabled(true);
          if (cb.current.video) await lp.setCameraEnabled(true);
        } catch (err) {
          cb.current.onError?.(err as Error);
        }
      })
      .catch((err: Error) => {
        if (!cancelled) cb.current.onError?.(err);
      });
    return () => {
      cancelled = true;
      void room.disconnect();
    };
  }, [room, serverUrl, token, connect]);

  return <RoomContext.Provider value={room}>{props.children}</RoomContext.Provider>;
}

/** Provides an existing Room without managing its connection. */
export function RoomProvider({ room, children }: { room: Room; children?: ReactNode }) {
  return <RoomContext.Provider value={room}>{children}</RoomContext.Provider>;
}

/** The Room from the nearest RuvyraRoom / RoomProvider. */
export function useRoom(): Room {
  const room = useContext(RoomContext);
  if (!room) throw new Error('useRoom: wrap this component in <RuvyraRoom> or <RoomProvider>');
  return room;
}

/** Like useRoom, but returns undefined outside a room. */
export function useMaybeRoom(): Room | undefined {
  return useContext(RoomContext);
}
