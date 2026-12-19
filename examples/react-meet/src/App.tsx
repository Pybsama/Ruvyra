import { ConnectionState, DataPacketKind, E2EEManager, KeyProvider, isE2EESupported, type RoomOptions } from '@ruvyra/client';
import {
  RuvyraRoom,
  ControlBar,
  GridLayout,
  RoomAudioRenderer,
  useChat,
  useConnectionState,
  useDataChannel,
  useParticipants,
  useRoom,
  useTracks,
} from '@ruvyra/react';
import E2EEWorker from '@ruvyra/client/e2ee-worker?worker';
import { useEffect, useRef, useState, type FormEvent } from 'react';

interface Session {
  serverUrl: string;
  token: string;
  room: string;
  options: RoomOptions;
  e2ee?: E2EEManager;
  /** Agents the token server can invite (needs RUVYRA_API_URL there). */
  agents: string[];
}

/** Payload of a transcription data packet (Architecture §5.6). */
interface Transcript {
  participant_identity: string;
  segment_id: string;
  text: string;
  final: boolean;
}

interface Line {
  at: number;
  who: string;
  text: string;
  mine: boolean;
  transcript: boolean;
}

/** Server URL from the token server, or the Ruvyra port on this page's host. */
function defaultServerUrl(): string {
  return `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.hostname}:7880`;
}

/** Short random suffix. crypto.randomUUID only exists in secure contexts (not on plain-HTTP LAN pages). */
function randomSuffix(): string {
  const b = crypto.getRandomValues(new Uint8Array(4));
  return [...b].map((x) => x.toString(36).padStart(2, '0')).join('').slice(0, 6);
}

async function startSession(room: string, name: string, passphrase: string): Promise<Session> {
  // A unique identity per tab: the same name can join twice.
  const identity = `${name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '') || 'guest'}-${randomSuffix()}`;
  const res = await fetch(`/token?${new URLSearchParams({ room, identity, name })}`);
  const body = (await res.json()) as { token?: string; url?: string; error?: string; agents?: string[] };
  if (!res.ok || !body.token) throw new Error(body.error ?? `token server answered ${res.status}`);
  const options: RoomOptions = {};
  let e2ee: E2EEManager | undefined;
  if (passphrase) {
    const keys = new KeyProvider();
    await keys.setSharedPassphrase(passphrase);
    e2ee = new E2EEManager(keys, new E2EEWorker());
    options.e2ee = e2ee;
  }
  return { serverUrl: body.url || defaultServerUrl(), token: body.token, room, options, agents: body.agents ?? [], ...(e2ee ? { e2ee } : {}) };
}

export function App() {
  const [session, setSession] = useState<Session>();
  const [error, setError] = useState('');
  if (!session) return <Lobby error={error} onJoin={(s) => (setError(''), setSession(s))} />;
  const media = window.isSecureContext;
  return (
    <RuvyraRoom
      serverUrl={session.serverUrl}
      token={session.token}
      options={session.options}
      audio={media}
      video={media}
      onError={(e) => setError(e.message)}
      onDisconnected={(reason) => {
        if (reason !== 'client_initiated') setError(`Disconnected: ${reason}`);
        setSession(undefined);
      }}
    >
      <Call session={session} error={error} onLeave={() => setSession(undefined)} />
    </RuvyraRoom>
  );
}

function Lobby({ error, onJoin }: { error: string; onJoin: (s: Session) => void }) {
  const params = new URLSearchParams(location.search);
  const [room, setRoom] = useState(params.get('room') ?? 'demo');
  const [name, setName] = useState(localStorage.getItem('ruvyra-name') ?? '');
  const [encrypt, setEncrypt] = useState(false);
  const [passphrase, setPassphrase] = useState('');
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState('');

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setFailure('');
    try {
      localStorage.setItem('ruvyra-name', name);
      history.replaceState(null, '', `?room=${encodeURIComponent(room)}`);
      onJoin(await startSession(room, name, encrypt ? passphrase : ''));
    } catch (err) {
      setFailure((err as Error).message);
    } finally {
      setBusy(false);
    }
  };

  return (
    <main className="lobby">
      <form onSubmit={submit}>
        <h1>Ruvyra Meet</h1>
        <label>
          Your name
          <input value={name} onChange={(e) => setName(e.target.value)} required maxLength={64} autoFocus />
        </label>
        <label>
          Room
          <input value={room} onChange={(e) => setRoom(e.target.value)} required pattern="[A-Za-z0-9_.@\-]{1,64}" title="letters, digits, - _ . @" />
        </label>
        <label className="check">
          <input type="checkbox" checked={encrypt} disabled={!isE2EESupported()} onChange={(e) => setEncrypt(e.target.checked)} />
          End-to-end encryption{isE2EESupported() ? '' : ' (not supported by this browser)'}
        </label>
        {encrypt && (
          <label>
            Passphrase (everyone in the room needs the same one)
            <input type="password" value={passphrase} onChange={(e) => setPassphrase(e.target.value)} required minLength={6} />
          </label>
        )}
        <button disabled={busy}>{busy ? 'Joining…' : 'Join'}</button>
        {!window.isSecureContext && <p className="warn">Camera and microphone need HTTPS or localhost. You will join without them.</p>}
        {(failure || error) && <p className="error">{failure || error}</p>}
      </form>
    </main>
  );
}

function Call({ session, error, onLeave }: { session: Session; error: string; onLeave: () => void }) {
  const state = useConnectionState();
  const participants = useParticipants();
  const tracks = useTracks(['camera', 'screen_share'], { withPlaceholders: true });
  const [notice, setNotice] = useState('');
  const [chatOpen, setChatOpen] = useState(true);

  useEffect(() => {
    const e2ee = session.e2ee;
    if (!e2ee) return;
    const fn = (identity: string) => setNotice(`Can't decrypt ${identity}'s media: check that you use the same passphrase.`);
    e2ee.on('decryptionFailed', fn);
    return () => {
      e2ee.off('decryptionFailed', fn);
    };
  }, [session.e2ee]);

  const copyLink = () => void navigator.clipboard?.writeText(`${location.origin}${location.pathname}?room=${encodeURIComponent(session.room)}`);
  const agent = session.agents[0];
  const invite = async () => {
    const res = await fetch(`/dispatch?${new URLSearchParams({ room: session.room, agent: agent ?? '' })}`, { method: 'POST' });
    if (!res.ok) {
      const body = (await res.json().catch(() => ({}))) as { error?: string };
      setNotice(body.error ?? `could not invite the assistant (${res.status})`);
    }
  };

  return (
    <div className="call">
      <header>
        <strong>{session.room}</strong>
        <span className={`state state-${state}`}>{state === ConnectionState.Connected ? `${participants.length} in call` : state}</span>
        {session.e2ee && <span className="badge">end-to-end encrypted</span>}
        <span className="spacer" />
        {agent && !session.e2ee && <button onClick={() => void invite()}>Invite assistant</button>}
        <button onClick={copyLink}>Copy link</button>
        <button aria-expanded={chatOpen} onClick={() => setChatOpen((o) => !o)}>{chatOpen ? 'Hide chat' : 'Chat'}</button>
      </header>
      {(error || notice) && <p className="error banner">{error || notice}</p>}
      <div className="body">
        <section className="stage">
          <GridLayout tracks={tracks} />
        </section>
        <Chat open={chatOpen} />
      </div>
      <footer>
        <ControlBar onLeave={onLeave} onError={(e) => setNotice(e.message)} />
      </footer>
      <RoomAudioRenderer />
    </div>
  );
}

function Chat({ open }: { open: boolean }) {
  const { chatMessages, send } = useChat();
  const room = useRoom();
  const [text, setText] = useState('');
  const [transcripts, setTranscripts] = useState<Line[]>([]);
  const end = useRef<HTMLDivElement>(null);
  // Transcripts from agents, shown in the conversation as they finish.
  useDataChannel(undefined, (msg) => {
    if (msg.kind !== DataPacketKind.Transcription) return;
    try {
      const t = JSON.parse(new TextDecoder().decode(msg.payload)) as Transcript;
      if (!t.final || !t.text) return;
      const speaker = room.getParticipantByIdentity(t.participant_identity);
      const line = { at: Date.now(), who: speaker?.name || t.participant_identity, text: t.text, mine: speaker === room.localParticipant, transcript: true };
      setTranscripts((l) => [...l, line]);
    } catch {
      /* not a transcript we understand */
    }
  });
  const lines: Line[] = [
    ...chatMessages.map((m) => ({
      at: m.timestamp,
      who: m.from?.name || m.from?.identity || 'someone',
      text: m.message,
      mine: m.from === room.localParticipant,
      transcript: false,
    })),
    ...transcripts,
  ].sort((a, b) => a.at - b.at);
  // Block body on purpose: newer Chrome returns a Promise from scrollIntoView,
  // and React would call whatever an effect returns as its cleanup.
  useEffect(() => {
    if (open) end.current?.scrollIntoView({ block: 'end' });
  }, [open, lines.length]);
  return (
    <aside className="chat" hidden={!open}>
      <div className="messages">
        {lines.map((m, i) => (
          <p key={i} className={[m.mine ? 'mine' : '', m.transcript ? 'transcript' : ''].join(' ').trim()}>
            <b>{m.who}</b> {m.text}
          </p>
        ))}
        <div ref={end} />
      </div>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (!text.trim()) return;
          void send(text.trim());
          setText('');
        }}
      >
        <input value={text} onChange={(e) => setText(e.target.value)} placeholder="Message everyone" aria-label="chat message" />
      </form>
    </aside>
  );
}
