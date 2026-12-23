import { readdirSync } from 'node:fs';
import { basename, resolve } from 'node:path';
import { defineConfig } from 'vitest/config';

const app = resolve(import.meta.dirname, '../../internal/dashboard/app');
const pages = resolve(import.meta.dirname, 'src/pages');

// Every file in src/pages becomes one file in internal/dashboard/app/built, which is
// checked in, so building or installing the program needs no Node.
export default defineConfig(({ mode }) => ({
  // Files of the older pages (@app/...) are loaded by the browser as they are, not copied
  // in. Only the tests need to find them on disk.
  resolve: { alias: mode === 'test' ? [{ find: '@app', replacement: app }] : [] },
    build: {
    outDir: resolve(app, 'built'),
    emptyOutDir: true,
    target: 'es2023',
    modulePreload: false,
    license: { fileName: 'licenses.md' }, // of the libraries in react.js
    rolldownOptions: {
      input: Object.fromEntries(readdirSync(pages).filter((f) => f.endsWith('.tsx')).map((f) => [basename(f, '.tsx'), resolve(pages, f)])),
      preserveEntrySignatures: 'strict',
      external: (id) => id.startsWith('@app/'),
      output: {
        format: 'es',
        entryFileNames: '[name].js',
        chunkFileNames: '[name].js',
        paths: (id) => id.replace('@app/', '/dashboard/app/'),
        codeSplitting: { groups: [{ name: 'react', test: /node_modules/ }, { name: 'shared', test: /src\/shared/ }] },
      },
    },
  },
  test: { environment: 'jsdom', include: ['test/**/*.test.tsx'] },
}));
