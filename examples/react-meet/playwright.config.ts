import { defineConfig } from '@playwright/test';

// UI test of the running example (compose profile "demo").
// MEET_URL: where the app is served, e.g. http://<LAN IP>:8080.
const MEET_URL = process.env.MEET_URL ?? 'http://localhost:8080';

export default defineConfig({
  testDir: 'e2e',
  timeout: 90_000,
  reporter: 'list',
  use: {
    baseURL: MEET_URL,
    browserName: 'chromium',
    // Full Chromium (not the headless shell), which honours the secure-origin flag below.
    channel: 'chromium',
    permissions: ['camera', 'microphone'],
    launchOptions: {
      args: [
        '--use-fake-ui-for-media-stream',
        '--use-fake-device-for-media-stream',
        '--autoplay-policy=no-user-gesture-required',
        // getUserMedia needs a secure context; the app is served over plain HTTP here.
        `--unsafely-treat-insecure-origin-as-secure=${MEET_URL}`,
      ],
    },
  },
});
