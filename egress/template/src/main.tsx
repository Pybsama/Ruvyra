// Room composite template (Architecture §9). The egress worker serves this
// page on 127.0.0.1 and opens it in Chromium on Xvfb; ffmpeg captures the
// screen and the PulseAudio sink.
//
// URL: /?job=<egress id>&nonce=<one-time value>. The page fetches its join
// details from the worker (/config) so the token never appears in a URL or
// a process list, and reports progress to /status:
//   started: connected (the worker starts capturing)
//   ended:   the room closed or we were disconnected (the worker stops)
import { createRoot } from 'react-dom/client';
import { useEffect, useMemo, useState, type CSSProperties } from 'react';
import {
  RuvyraRoom,
  ParticipantTile,
  RoomAudioRenderer,
  gridColumns,
  useActiveSpeakers,
  useRoom,
  useTracks,
  type TrackReference,
} from '@ruvyra/react';

interface TemplateConfig {
  url: string;
  token: string;
  layout: 'grid' | 'speaker';
  audio_only?: boolean;
  video_only?: boolean;
}

const params = new URLSearchParams(location.search);
const job = params.get('job') ?? '';
const nonce = params.get('nonce') ?? '';

function status(state: 'started' | 'ended', error?: string) {
  void fetch('/status', {
    method: 'POST',
    keepalive: true,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ job, nonce, state, error }),
  });
}

/** Remote tiles: every participant gets one (placeholder without camera); screen shares too. */
function useTiles(): TrackReference[] {
  const room = useRoom();
  const refs = useTracks(['camera', 'screen_share'], { withPlaceholders: true });
  return refs.filter((r) => r.participant !== room.localParticipant);
}

const page: CSSProperties = {
  position: 'fixed',
  inset: 0,
  background: '#0d1117',
  padding: 16,
  boxSizing: 'border-box',
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'center',
  overflow: 'hidden',
  fontFamily: 'system-ui, sans-serif',
};

function Empty() {
  return <div style={{ color: '#8b949e', fontSize: 28 }}>Waiting for participants…</div>;
}

function Grid() {
  const tiles = useTiles();
  if (tiles.length === 0) return <Empty />;
  const cols = gridColumns(tiles.length);
  const rows = Math.ceil(tiles.length / cols);
  // Fit 16:9 tiles into the viewport.
  const width = `min(100%, calc((100vh - 32px - ${(rows - 1) * 8}px) / ${rows} * 16 / 9 * ${cols} + ${(cols - 1) * 8}px))`;
  return (
    <div style={{ display: 'grid', gap: 8, width, gridTemplateColumns: `repeat(${cols}, minmax(0, 1fr))` }}>
      {tiles.map((t) => (
        <ParticipantTile key={`${t.participant.sid}:${t.source}`} trackRef={t} />
      ))}
    </div>
  );
}

function Speaker() {
  const tiles = useTiles();
  const speakers = useActiveSpeakers();
  const [focusSid, setFocusSid] = useState<string>();
  // Focus: a screen share, else the loudest remote speaker (sticky until someone else speaks).
  const loudest = speakers.find((p) => tiles.some((t) => t.participant === p));
  useEffect(() => {
    if (loudest) setFocusSid(loudest.sid);
  }, [loudest]);
  const main = useMemo(
    () =>
      tiles.find((t) => t.source === 'screen_share') ??
      tiles.find((t) => t.participant.sid === focusSid && t.source === 'camera') ??
      tiles[0],
    [tiles, focusSid],
  );
  if (!main) return <Empty />;
  const others = tiles.filter((t) => t !== main);
  return (
    <div style={{ display: 'flex', gap: 8, width: '100%', height: '100%' }}>
      <div style={{ flex: 1, display: 'flex', alignItems: 'center', justifyContent: 'center', minWidth: 0 }}>
        <ParticipantTile trackRef={main} style={{ width: '100%', maxHeight: '100%' }} />
      </div>
      {others.length > 0 && (
        <div style={{ width: 240, display: 'flex', flexDirection: 'column', gap: 8, justifyContent: 'center', overflow: 'hidden' }}>
          {others.slice(0, 6).map((t) => (
            <ParticipantTile key={`${t.participant.sid}:${t.source}`} trackRef={t} />
          ))}
        </div>
      )}
    </div>
  );
}

function App() {
  const [cfg, setCfg] = useState<TemplateConfig>();
  const [error, setError] = useState<string>();
  useEffect(() => {
    fetch(`/config?job=${encodeURIComponent(job)}&nonce=${encodeURIComponent(nonce)}`)
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(`config: ${r.status}`))))
      .then((c: TemplateConfig) => setCfg(c))
      .catch((e: Error) => {
        setError(e.message);
        status('ended', e.message);
      });
  }, []);
  if (error) return <div style={{ ...page, color: '#f85149' }}>{error}</div>;
  if (!cfg) return <div style={page} />;
  return (
    <RuvyraRoom
      serverUrl={cfg.url}
      token={cfg.token}
      options={{ adaptiveStream: false, dynacast: false }}
      onConnected={() => setTimeout(() => status('started'), 500)}
      onDisconnected={(reason) => status('ended', reason === 'client_initiated' ? undefined : reason)}
      onError={(e) => status('ended', e.message)}
    >
      <div style={page}>{cfg.audio_only ? <Empty /> : cfg.layout === 'speaker' ? <Speaker /> : <Grid />}</div>
      {!cfg.video_only && <RoomAudioRenderer />}
    </RuvyraRoom>
  );
}

document.body.style.margin = '0';
document.body.style.cursor = 'none';
createRoot(document.getElementById('root')!).render(<App />);
