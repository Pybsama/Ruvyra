import { defineConfig } from 'tsup';

export default defineConfig({
  entry: ['src/index.ts'],
  format: ['esm', 'cjs'],
  dts: true,
  sourcemap: true,
  clean: true,
  target: 'es2022',
  external: ['react', '@ruvyra/client'],
  // Resolve @ruvyra/client through the workspace package (its dist types),
  // not the source alias the tests use, so its types aren't inlined.
  tsconfig: 'tsconfig.build.json',
});
