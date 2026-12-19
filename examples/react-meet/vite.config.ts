import { fileURLToPath } from 'node:url';
import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

const sdk = (p: string) => fileURLToPath(new URL(`../../sdks/js/packages/${p}`, import.meta.url));

// The SDKs are used from source, so changes show up without building them.
export default defineConfig({
  plugins: [react()],
  resolve: {
    alias: [
      // Prefix match: the `?worker` query must survive the rewrite.
      { find: /^@ruvyra\/client\/e2ee-worker(?=\?|$)/, replacement: sdk('client/src/e2ee/worker.ts') },
      { find: /^@ruvyra\/client$/, replacement: sdk('client/src/index.ts') },
      { find: /^@ruvyra\/react$/, replacement: sdk('react/src/index.ts') },
    ],
    // One React for the app and the SDK sources.
    dedupe: ['react', 'react-dom'],
  },
  worker: { format: 'es' },
  server: {
    port: 5173,
    // The token server (examples/token-server) during development.
    proxy: { '/token': process.env.TOKEN_SERVER ?? 'http://localhost:8080' },
    fs: { allow: ['../..'] },
  },
});
