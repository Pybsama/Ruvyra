// Two people use the react-meet UI: lobby → call → video, chat, leave.

import { randomUUID } from 'node:crypto';
import { expect, test, type Browser, type Page } from '@playwright/test';

async function joinAs(browser: Browser, name: string, room: string, passphrase = ''): Promise<Page> {
  const page = await (await browser.newContext()).newPage();
  page.on('pageerror', (e) => console.log(`[${name}] ${e.stack}`));
  await page.goto(`/?room=${room}`);
  await page.getByLabel('Your name').fill(name);
  if (passphrase) {
    await page.getByLabel('End-to-end encryption').check();
    await page.getByLabel(/Passphrase/).fill(passphrase);
  }
  await page.getByRole('button', { name: 'Join' }).click();
  await expect(page.getByText(/in call/)).toBeVisible({ timeout: 20_000 });
  return page;
}

/** Number of <video> elements that are actually showing frames. */
const playingVideos = (page: Page) =>
  page.evaluate(() => [...document.querySelectorAll('video')].filter((v) => v.videoWidth > 0 && !v.paused).length);

test('two people meet, see each other and chat', async ({ browser }) => {
  const room = `meet-${randomUUID().slice(0, 8)}`;
  const ann = await joinAs(browser, 'Ann', room);
  const ben = await joinAs(browser, 'Ben', room);

  for (const page of [ann, ben]) {
    await expect(page.getByText('2 in call')).toBeVisible({ timeout: 20_000 });
    // Own camera and the other person's.
    await expect.poll(() => playingVideos(page), { timeout: 30_000 }).toBe(2);
  }
  await expect(ann.getByText('Ben', { exact: true })).toBeVisible();

  await ann.getByLabel('chat message').fill('hello from Ann');
  await ann.getByLabel('chat message').press('Enter');
  // Shown to the sender once publishData resolved (the data channel is open).
  await expect(ann.locator('.chat').getByText('hello from Ann')).toBeVisible({ timeout: 10_000 });
  await expect(ben.locator('.chat').getByText('hello from Ann')).toBeVisible({ timeout: 10_000 });

  await ann.getByRole('button', { name: 'Hide chat' }).click();
  const chat = ann.locator('.chat');
  await expect(chat).toBeHidden();
  await ben.getByLabel('chat message').fill('hello while hidden');
  await ben.getByLabel('chat message').press('Enter');
  // Wait for delivery on Ann's side before reopening the panel.
  await expect(chat.getByText('hello while hidden')).toBeAttached({ timeout: 10_000 });
  await ann.getByRole('button', { name: 'Chat', exact: true }).click();
  await expect(chat.getByText('hello from Ann')).toBeVisible();
  await expect(chat.getByText('hello while hidden')).toBeVisible();

  await ben.getByRole('button', { name: 'Mute' }).click();
  await expect(ann.getByText('Ben · muted')).toBeVisible({ timeout: 10_000 });

  await ben.getByRole('button', { name: 'Leave' }).click();
  await expect(ben.getByRole('button', { name: 'Join' })).toBeVisible();
  await expect(ann.getByText('1 in call')).toBeVisible({ timeout: 10_000 });
});

test('end-to-end encrypted meeting', async ({ browser }) => {
  const room = `meet-e2ee-${randomUUID().slice(0, 8)}`;
  const ann = await joinAs(browser, 'Ann', room, 'open sesame');
  const ben = await joinAs(browser, 'Ben', room, 'open sesame');
  for (const page of [ann, ben]) {
    await expect(page.getByText('end-to-end encrypted')).toBeVisible();
    await expect.poll(() => playingVideos(page), { timeout: 30_000 }).toBe(2);
  }
});

test('invite the voice assistant', async ({ browser }) => {
  // Needs the demo profile with RUVYRA_API_URL (offered agents) and an agent
  // worker; whether the assistant can reach OpenAI doesn't matter here.
  const room = `agent-${randomUUID().slice(0, 8)}`;
  const ann = await joinAs(browser, 'Ann', room);
  const invite = ann.getByRole('button', { name: 'Invite assistant' });
  await expect(invite).toBeVisible();
  const [res] = await Promise.all([ann.waitForResponse((r) => r.url().includes('/dispatch')), invite.click()]);
  expect(res.status()).toBe(200);
  expect(((await res.json()) as { id: string }).id).toMatch(/^AD_/);
  await expect(ann.locator('.error')).toHaveCount(0);

  // Not offered in encrypted meetings: the assistant couldn't hear anyone.
  const bea = await joinAs(browser, 'Bea', `${room}-e2ee`, 'correct horse');
  await expect(bea.getByRole('button', { name: 'Invite assistant' })).toHaveCount(0);
});
