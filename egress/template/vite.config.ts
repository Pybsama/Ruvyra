import { fileURLToPath } from 'node:url';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

const sdk = (p: string) => fileURLToPath(new URL(`../../sdks/js/packages/${p}`, import.meta.url));

// Built from the SDK sources, like examples/react-meet. The worker serves
// dist/ on 127.0.0.1 and opens it in Chromium.
export default defineConfig({
  plugins: [react()],
  base: './',
  resolve: {
    alias: [
      { find: /^@ruvyra\/client\/e2ee-worker(?=\?|$)/, replacement: sdk('client/src/e2ee/worker.ts') },
      { find: /^@ruvyra\/client$/, replacement: sdk('client/src/index.ts') },
      { find: /^@ruvyra\/react$/, replacement: sdk('react/src/index.ts') },
    ],
    dedupe: ['react', 'react-dom'],
  },
  worker: { format: 'es' },
  server: { fs: { allow: ['../..'] } },
});
