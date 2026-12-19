import { defineConfig } from '@playwright/test';

// Browser e2e against a running Ruvyra server (RUVYRA_URL, dev credentials
// by default). Run it in Docker: see the header of scripts/dnode.sh.
export default defineConfig({
  testDir: 'e2e',
  timeout: 60_000,
  retries: 0,
  reporter: 'list',
  use: {
    browserName: 'chromium',
    launchOptions: {
      args: ['--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream', '--autoplay-policy=no-user-gesture-required',
        // The page (localhost) talks to a LAN IP; Chrome would ask for permission.
        '--disable-features=LocalNetworkAccessChecks',
      ],
    },
    permissions: ['camera', 'microphone'],
  },
});
