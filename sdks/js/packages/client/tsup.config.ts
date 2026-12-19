import { defineConfig } from 'tsup';

export default defineConfig([
  {
    entry: ['src/index.ts'],
    format: ['esm', 'cjs'],
    dts: true,
    sourcemap: true,
    clean: true,
    target: 'es2022',
  },
  {
    // The E2EE transform worker: one self-contained module file.
    entry: { 'e2ee-worker': 'src/e2ee/worker.ts' },
    format: ['esm'],
    sourcemap: true,
    target: 'es2022',
    noExternal: [/.*/],
  },
]);
