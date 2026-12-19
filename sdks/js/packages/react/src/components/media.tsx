import { LocalParticipant, type Track } from '@ruvyra/client';
import { useEffect, useRef, type CSSProperties } from 'react';
import { useRoomValue, type TrackReference } from '../hooks';

export interface VideoTrackProps {
  /** A track, or a TrackReference from useTracks. */
  track?: Track;
  trackRef?: TrackReference;
  /** Mirror the picture (default: true for the local camera). */
  mirror?: boolean;
  className?: string;
  style?: CSSProperties;
}

/** Renders a video track into a <video> element (attach on mount, detach on unmount). */
export function VideoTrack({ track, trackRef, mirror, className, style }: VideoTrackProps) {
  const t = track ?? trackRef?.publication?.track;
  const ref = useRef<HTMLVideoElement>(null);
  useEffect(() => {
    const el = ref.current;
    if (!el || !t) return;
    t.attach(el);
    return () => {
      t.detach(el);
    };
  }, [t]);
  const isLocalCamera = trackRef?.source === 'camera' && trackRef.participant instanceof LocalParticipant;
  const flip = mirror ?? isLocalCamera;
  return (
    <video
      ref={ref}
      className={className}
      autoPlay
      playsInline
      muted
      data-ruvyra-source={trackRef?.source}
      style={{ objectFit: 'cover', width: '100%', height: '100%', ...(flip ? { transform: 'scaleX(-1)' } : {}), ...style }}
    />
  );
}

export interface AudioTrackProps {
  track?: Track;
  /** 0..1 */
  volume?: number;
}

/** Plays an audio track in a hidden <audio> element. */
export function AudioTrack({ track, volume }: AudioTrackProps) {
  const ref = useRef<HTMLAudioElement>(null);
  useEffect(() => {
    const el = ref.current;
    if (!el || !track) return;
    track.attach(el);
    return () => {
      track.detach(el);
    };
  }, [track]);
  useEffect(() => {
    if (ref.current && volume !== undefined) ref.current.volume = volume;
  }, [volume]);
  return <audio ref={ref} autoPlay style={{ display: 'none' }} />;
}

/** Plays every subscribed remote audio track. Put one in each room UI. */
export function RoomAudioRenderer({ volume }: { volume?: number }) {
  const tracks = useRoomValue(['trackSubscribed', 'trackUnsubscribed', 'participantDisconnected'], (room) =>
    [...room.remoteParticipants.values()].flatMap((p) =>
      [...p.publications.values()].filter((pub) => pub.kind === 'audio' && pub.track).map((pub) => ({ sid: pub.trackSid, track: pub.track! })),
    ),
  );
  return (
    <>
      {tracks.map((t) => (
        <AudioTrack key={t.sid} track={t.track} {...(volume !== undefined ? { volume } : {})} />
      ))}
    </>
  );
}
