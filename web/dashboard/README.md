# React pages of the dashboard

The dashboard is moving to React one page at a time. The pages that have moved are here. The
others, and the frame around all of them, are still in `internal/dashboard/app`.

```
npm ci --ignore-scripts
npm run build   # check the types and write internal/dashboard/app/built
npm run watch   # build again after each change
npm test
npm run check   # what CI runs: build, test, and compare the build with what is checked in
```

**The build is checked in.** `go build` and `go install` need no Node, so run `npm run build` and
commit `internal/dashboard/app/built` with every change here. CI fails when it does not match.
After a merge conflict in it, build again instead of merging.

## How a page works

- `src/pages/<id>.tsx` becomes `built/<id>.js`. The frame (`internal/dashboard/app/shell.js`) loads
  it instead of `views/<id>.js` when the ID is in `BUILT_VIEWS`. While the older file is
  still there, taking the ID out brings that page back.
- A page is made with `definePage` in `src/shared/page.tsx`. It says how to load its data and how
  to show it. When to refresh, what to do with late answers, and what to show when a refresh fails
  is the same for every page.
- `src/shared` has the parts that pages are made of. Use those before making new ones.
- `@app/...` means a file in `internal/dashboard/app`. The browser loads it as it is, so changing it
  needs no new build.
- Styles are still in `internal/dashboard/app`. Colors, fonts and icons come from TreeDB.ai
  through `scripts/sync-agent-site.mjs`.
