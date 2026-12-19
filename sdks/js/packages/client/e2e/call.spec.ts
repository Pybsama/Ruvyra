// Two Chromium pages join one room on a real Ruvyra server and exchange
// camera, microphone and data through @ruvyra/client (built dist/).
//
//   RUVYRA_URL=http://<LAN IP>:7880 (dev server: devkey / secret)

import { createHmac, randomUUID } from 'node:crypto';
import { readFileSync } from 'node:fs';
import { dirname, join as joinPath } from 'node:path';
import { fileURLToPath } from 'node:url';
import { expect, test, type Page } from '@playwright/test';

const URL_ = process.env.RUVYRA_URL ?? 'http://localhost:7880';
const KEY = process.env.RUVYRA_API_KEY ?? 'devkey';
const SECRET = process.env.RUVYRA_API_SECRET ?? 'secret';
const DIST = joinPath(dirname(fileURLToPath(import.meta.url)), '../dist');

// Served from a routed localhost origin: a secure context, so getUserMedia works.
const ORIGIN = 'http://localhost:9555';

function token(identity: string, room: string): string {
  const b64 = (o: unknown) => Buffer.from(JSON.stringify(o)).toString('base64url');
  const now = Math.floor(Date.now() / 1000);
  const body = `${b64({ alg: 'HS256', typ: 'JWT' })}.${b64({ iss: KEY, sub: identity, nbf: now - 5, exp: now + 600, name: identity, grants: { room_join: true, room } })}`;
  return `${body}.${createHmac('sha256', SECRET).update(body).digest('base64url')}`;
}

async function open(page: Page): Promise<void> {
  page.on('console', (m) => {
    if (m.type() === 'error' || m.type() === 'warning') console.log(`[page] ${m.text()}`);
  });
  await page.route(`${ORIGIN}/**`, (route) => {
    const file = new URL(route.request().url()).pathname.slice(1);
    if (file === 'index.js' || file === 'e2ee-worker.js') {
      return route.fulfill({ contentType: 'text/javascript', body: readFileSync(joinPath(DIST, file), 'utf8') });
    }
    return route.fulfill({
      contentType: 'text/html',
      body: `<!doctype html><body><script type="module">import * as A from '/index.js'; window.Ruvyra = A; window.ready = true;</script></body>`,
    });
  });
  await page.goto(`${ORIGIN}/`);
  await page.waitForFunction(() => (window as any).ready === true);
}

/** Joins and publishes camera + mic; keeps the room and received events on window. */
async function join(page: Page, url: string, tok: string, passphrase = '', publish = true): Promise<void> {
  await page.evaluate(
    async ([url, tok, passphrase, publish]) => {
      const w = window as any;
      let e2ee;
      w.decryptErrors = [];
      if (passphrase) {
        const keys = new w.Ruvyra.KeyProvider();
        await keys.setSharedPassphrase(passphrase);
        const worker = new Worker('/e2ee-worker.js', { type: 'module' });
        e2ee = new w.Ruvyra.E2EEManager(keys, worker);
        e2ee.on('decryptionFailed', (id: string, reason: string) => w.decryptErrors.push(`${id}:${reason}`));
      }
      const room = new w.Ruvyra.Room({ e2ee });
      w.room = room;
      w.events = [];
      w.data = [];
      room.on('trackSubscribed', (t: any, pub: any, p: any) => {
        w.events.push(`subscribed:${p.identity}:${pub.source}`);
        const el = t.attach();
        el.dataset.source = pub.source;
        document.body.appendChild(el);
      });
      room.on('trackMuted', (pub: any, p: any) => w.events.push(`muted:${p.identity}:${pub.source}`));
      room.on('participantDisconnected', (p: any) => w.events.push(`left:${p.identity}`));
      room.on('reconnected', () => w.events.push('reconnected'));
      room.on('dataReceived', (payload: Uint8Array, p: any, _k: number, topic: string) =>
        w.data.push(`${p?.identity}:${topic}:${new TextDecoder().decode(payload)}`),
      );
      await room.connect(url, tok);
      if (!publish) return;
      await room.localParticipant.setMicrophoneEnabled(true);
      await room.localParticipant.setCameraEnabled(true);
    },
    [url, tok, passphrase, publish] as const,
  );
}

const events = (page: Page) => page.evaluate(() => (window as any).events as string[]);

/** Inbound RTP bytes per kind on the subscriber PC. */
async function inboundBytes(page: Page): Promise<{ audio: number; video: number; videoWidth: number; framesDecoded: number }> {
  return page.evaluate(async () => {
    const w = window as any;
    const out = { audio: 0, video: 0, videoWidth: 0, framesDecoded: 0 };
    for (const p of w.room.remoteParticipants.values()) {
      for (const pub of p.publications.values()) {
        const r: RTCRtpReceiver | undefined = pub.track?.receiver;
        if (!r) continue;
        const stats = await r.getStats();
        stats.forEach((s: any) => {
          if (s.type !== 'inbound-rtp') return;
          out[s.kind as 'audio' | 'video'] += s.bytesReceived ?? 0;
          if (s.kind === 'video') out.framesDecoded += s.framesDecoded ?? 0;
        });
      }
    }
    const v = document.querySelector('video') as HTMLVideoElement | null;
    out.videoWidth = v?.videoWidth ?? 0;
    return out;
  });
}

test('two participants exchange media and data', async ({ browser }) => {
  const room = `e2e-${randomUUID().slice(0, 8)}`;
  const a = await (await browser.newContext()).newPage();
  const b = await (await browser.newContext()).newPage();
  await open(a);
  await open(b);

  await join(a, URL_, token('alice', room));
  await join(b, URL_, token('bob', room));

  for (const [page, other] of [
    [a, 'bob'],
    [b, 'alice'],
  ] as const) {
    await expect.poll(() => events(page), { timeout: 20_000 }).toEqual(
      expect.arrayContaining([`subscribed:${other}:microphone`, `subscribed:${other}:camera`]),
    );
    await expect.poll(async () => (await inboundBytes(page)).audio, { timeout: 20_000 }).toBeGreaterThan(1000);
    await expect.poll(async () => (await inboundBytes(page)).video, { timeout: 20_000 }).toBeGreaterThan(10_000);
    await expect.poll(async () => (await inboundBytes(page)).videoWidth, { timeout: 20_000 }).toBeGreaterThan(0);
  }

  // Version numbers from the server reach the SDK.
  const version = await a.evaluate(() => (window as any).room.localParticipant.info.version);
  expect(version).toBeGreaterThan(0);

  // Data, both channels.
  await b.evaluate(async () => {
    const lp = (window as any).room.localParticipant;
    await lp.publishData('hello', { topic: 'greet' });
    await lp.publishData('fast', { topic: 'lossy', reliable: false });
  });
  await expect.poll(() => a.evaluate(() => (window as any).data), { timeout: 10_000 }).toEqual(
    expect.arrayContaining(['bob:greet:hello', 'bob:lossy:fast']),
  );

  // Mute reaches the other side.
  await b.evaluate(() => (window as any).room.localParticipant.setMicrophoneEnabled(false));
  await expect.poll(() => events(a), { timeout: 10_000 }).toContain('muted:bob:microphone');

  // Signal drop: the session resumes and media keeps flowing.
  await a.evaluate(() => (window as any).room.simulateSignalDrop());
  await expect.poll(() => events(a), { timeout: 20_000 }).toContain('reconnected');
  const before = (await inboundBytes(a)).video;
  await expect.poll(async () => (await inboundBytes(a)).video, { timeout: 10_000 }).toBeGreaterThan(before + 10_000);

  // Leaving is seen by the other side.
  await b.evaluate(() => (window as any).room.disconnect());
  await expect.poll(() => events(a), { timeout: 10_000 }).toContain('left:bob');
  await a.evaluate(() => (window as any).room.disconnect());
});

test('end-to-end encryption: only participants with the key see the video', async ({ browser }) => {
  const room = `e2ee-${randomUUID().slice(0, 8)}`;
  const pages = await Promise.all([0, 1, 2].map(async () => (await browser.newContext()).newPage()));
  const [a, b, c] = pages as [Page, Page, Page];
  for (const p of pages) await open(p);
  await join(a, URL_, token('alice', room), 'shared secret');
  await join(b, URL_, token('bob', room), 'shared secret');
  // Carol only listens (three encoding browsers starve a small container's CPU).
  await join(c, URL_, token('carol', room), 'wrong secret', false);

  // Publications are announced as encrypted.
  await expect
    .poll(() => a.evaluate(() => [...(window as any).room.remoteParticipants.values()].flatMap((p: any) => [...p.publications.values()].map((x: any) => `${p.identity}:${x.isEncrypted}`)).sort()), { timeout: 20_000 })
    .toEqual(['bob:true', 'bob:true']);

  // Alice and Bob decode each other.
  for (const page of [a, b]) {
    await expect.poll(async () => (await inboundBytes(page)).framesDecoded, { timeout: 30_000 }).toBeGreaterThan(10);
    await expect.poll(async () => (await inboundBytes(page)).videoWidth, { timeout: 20_000 }).toBeGreaterThan(0);
  }

  // Carol receives the packets but cannot decrypt a single frame.
  await expect.poll(async () => (await inboundBytes(c)).video, { timeout: 20_000 }).toBeGreaterThan(10_000);
  await expect.poll(() => c.evaluate(() => (window as any).decryptErrors as string[]), { timeout: 10_000 }).toEqual(
    expect.arrayContaining(['alice:decrypt_failed', 'bob:decrypt_failed']),
  );
  expect((await inboundBytes(c)).framesDecoded).toBe(0);

  for (const p of pages) await p.evaluate(() => (window as any).room.disconnect());
});
