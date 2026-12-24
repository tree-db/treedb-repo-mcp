import { mkdirSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { defineConfig } from 'vitest/config';

const distDir = resolve(import.meta.dirname, '../../internal/dashboard/dist');

function preserveDistGitkeep() {
  return {
    name: 'preserve-dist-gitkeep',
    closeBundle() {
      mkdirSync(distDir, { recursive: true });
      writeFileSync(resolve(distDir, '.gitkeep'), '');
    },
  };
}

// Single-entry React 19 + TypeScript SPA with React.lazy route chunks emitted into
// gitignored internal/dashboard/dist (preserving .gitkeep so git status stays clean).
export default defineConfig({
  base: '/dashboard/dist/',
  plugins: [preserveDistGitkeep()],
  build: {
    outDir: distDir,
    emptyOutDir: true,
    target: 'es2023',
    // Keep CSS color tokens verbatim (prevents lightningcss from rewriting `transparent` to `#0000`).
    cssMinify: false,
    modulePreload: false,
    license: { fileName: 'licenses.md' }, // of the libraries in react.js
    rolldownOptions: {
      input: resolve(import.meta.dirname, 'index.html'),
      output: {
        format: 'es',
        entryFileNames: '[name].js',
        chunkFileNames: '[name].js',
        assetFileNames: '[name][extname]',
        codeSplitting: {
          groups: [
            { name: 'react', test: /node_modules/ },
            { name: 'shared', test: /src\/(shared|api|shell|rules)\// },
          ],
        },
      },
    },
  },
  test: { environment: 'jsdom', include: ['test/**/*.test.{ts,tsx}'] },
});
