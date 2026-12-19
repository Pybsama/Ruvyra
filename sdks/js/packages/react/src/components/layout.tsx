import { useState, type CSSProperties, type ReactNode } from 'react';
import { useRoom } from '../context';
import { useIsSpeaking, useLocalParticipant, useRoomValue, type TrackReference } from '../hooks';
import { VideoTrack } from './media';

export interface ParticipantTileProps {
  trackRef: TrackReference;
  className?: string;
  style?: CSSProperties;
  /** Extra content over the video (badges, buttons). */
  children?: ReactNode;
}

/**
 * Video (or the participant's name when there is none), with the name, a
 * muted-microphone badge and a highlight while speaking. Styling hooks:
 * `data-speaking`, `data-source`, `data-local`.
 */
export function ParticipantTile({ trackRef, className, style, children }: ParticipantTileProps) {
  const { participant, publication, source } = trackRef;
  const speaking = useIsSpeaking(participant);
  const state = useRoomValue(['trackMuted', 'trackUnmuted', 'participantNameChanged', 'trackSubscribed', 'trackUnsubscribed', 'localTrackPublished'], () => ({
    micMuted: !participant.isMicrophoneEnabled,
    videoOn: !!publication?.track && !publication.isMuted,
    name: participant.name || participant.identity,
  }), [participant, publication]);
  const isLocal = participant === useRoom().localParticipant;
  return (
    <div
      className={className}
      data-speaking={speaking}
      data-source={source}
      data-local={isLocal}
      style={{
        position: 'relative',
        overflow: 'hidden',
        borderRadius: 8,
        background: '#1f2328',
        aspectRatio: '16 / 9',
        outline: speaking ? '3px solid #3fb950' : 'none',
        ...style,
      }}
    >
      {state.videoOn ? (
        <VideoTrack trackRef={trackRef} />
      ) : (
        <div style={{ position: 'absolute', inset: 0, display: 'grid', placeItems: 'center', color: '#e6edf3', fontSize: 28 }}>
          {state.name.slice(0, 1).toUpperCase()}
        </div>
      )}
      <div
        style={{ position: 'absolute', left: 8, bottom: 8, padding: '2px 8px', borderRadius: 4, background: 'rgba(0,0,0,.55)', color: '#fff', fontSize: 13 }}
      >
        {state.name}
        {isLocal ? ' (you)' : ''}
        {source === 'screen_share' ? ' · screen' : ''}
        {state.micMuted && source === 'camera' ? ' · muted' : ''}
      </div>
      {children}
    </div>
  );
}

/** Columns for n tiles: 1, 2, 2, 2, 3, 3, 3, 3, 3, 4, ... */
export function gridColumns(n: number): number {
  if (n <= 1) return 1;
  if (n <= 4) return 2;
  if (n <= 9) return 3;
  return Math.ceil(Math.sqrt(n));
}

export interface GridLayoutProps {
  tracks: TrackReference[];
  /** Renders one tile; default ParticipantTile. */
  renderTile?: (ref: TrackReference) => ReactNode;
  className?: string;
  style?: CSSProperties;
}

/** Equal-size tiles in a square-ish grid. */
export function GridLayout({ tracks, renderTile, className, style }: GridLayoutProps) {
  const cols = gridColumns(tracks.length);
  return (
    <div className={className} style={{ display: 'grid', gap: 8, gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))`, ...style }}>
      {tracks.map((t) => (
        <div key={`${t.participant.sid}:${t.source}`}>{renderTile ? renderTile(t) : <ParticipantTile trackRef={t} />}</div>
      ))}
    </div>
  );
}

export interface ControlBarProps {
  controls?: { microphone?: boolean; camera?: boolean; screenShare?: boolean; leave?: boolean };
  onLeave?: () => void;
  onError?: (err: Error) => void;
  className?: string;
  style?: CSSProperties;
}

/** Microphone, camera, screen share and leave buttons for the local participant. */
export function ControlBar({ controls = {}, onLeave, onError, className, style }: ControlBarProps) {
  const room = useRoom();
  const { localParticipant, isMicrophoneEnabled, isCameraEnabled, isScreenShareEnabled } = useLocalParticipant();
  const [busy, setBusy] = useState(false);
  const { microphone = true, camera = true, screenShare = true, leave = true } = controls;
  const run = (fn: () => Promise<unknown>) => async () => {
    setBusy(true);
    try {
      await fn();
    } catch (err) {
      onError?.(err as Error);
    } finally {
      setBusy(false);
    }
  };
  const button: CSSProperties = { padding: '8px 14px', borderRadius: 6, border: '1px solid #30363d', background: '#21262d', color: '#e6edf3', cursor: 'pointer' };
  return (
    <div className={className} style={{ display: 'flex', gap: 8, justifyContent: 'center', ...style }}>
      {microphone && (
        <button type="button" style={button} disabled={busy} aria-pressed={isMicrophoneEnabled} onClick={run(() => localParticipant.setMicrophoneEnabled(!isMicrophoneEnabled))}>
          {isMicrophoneEnabled ? 'Mute' : 'Unmute'}
        </button>
      )}
      {camera && (
        <button type="button" style={button} disabled={busy} aria-pressed={isCameraEnabled} onClick={run(() => localParticipant.setCameraEnabled(!isCameraEnabled))}>
          {isCameraEnabled ? 'Stop video' : 'Start video'}
        </button>
      )}
      {screenShare && (
        <button type="button" style={button} disabled={busy} aria-pressed={isScreenShareEnabled} onClick={run(() => localParticipant.setScreenShareEnabled(!isScreenShareEnabled))}>
          {isScreenShareEnabled ? 'Stop sharing' : 'Share screen'}
        </button>
      )}
      {leave && (
        <button
          type="button"
          style={{ ...button, background: '#da3633', borderColor: '#da3633' }}
          onClick={run(async () => {
            await room.disconnect();
            onLeave?.();
          })}
        >
          Leave
        </button>
      )}
    </div>
  );
}
