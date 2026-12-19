import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';

export default defineConfig({
  resolve: {
    // Test against the client sources (no build step needed).
    alias: { '@ruvyra/client': fileURLToPath(new URL('../client/src/index.ts', import.meta.url)) },
  },
  test: { environment: 'happy-dom', include: ['test/**/*.test.{ts,tsx}'], testTimeout: 10_000, teardownTimeout: 5_000 },
});
