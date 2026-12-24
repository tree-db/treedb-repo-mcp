# TreeDB Control Plane SPA (`web/dashboard`)

Single-stack React 19 + TypeScript + Vite SPA for the TreeDB dashboard (`src/main.tsx` + `React.lazy` page chunks).

```
npm ci --ignore-scripts
npm run build   # check types and emit internal/dashboard/app/built
npm run watch   # rebuild on change
npm test        # run the unified Vitest suite (shell, a11y, rules, and all 10 pages)
npm run check   # build, test, and verify internal/dashboard/app/built matches git
```

**The build is currently checked in** (tracked in `internal/dashboard/app/built`). Run `npm run build` and commit `internal/dashboard/app/built` with changes here until untracked in #934.

## Architecture

- `index.html` + `src/main.tsx` mounts the single React root (`src/shell/AppShell.tsx`).
- `src/shell/routes.tsx` lazy-loads all 10 pages (`src/pages/<id>.tsx`) and their colocalized CSS (`src/pages/<id>.css`).
- `src/api/client.ts`, `src/shell/state.ts`, and `src/shell/header-model.ts` handle HTTP/batching, URL/history routing, and header/KPI state.
- `src/rules/*` holds typed pure rules/formatters shared across pages and tested in `test/rules.test.ts`.
- `src/shared/*` holds shared React primitives (`definePage`, `parts.tsx`, `act.tsx`, `tabs.tsx`, `chart.tsx`, `format.ts`).
- Palette tokens, fonts, brand SVG, and icon paths come from `internal/dashboard/site/*` (synced via `scripts/sync-agent-site.mjs`).
