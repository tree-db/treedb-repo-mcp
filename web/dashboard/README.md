# React pages of the dashboard

All pages of the dashboard are here. The frame around them, their styles and the rules they follow
are plain files in `internal/dashboard/app`.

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
  it, together with `views/<id>.css`, when somebody opens the page.
- A page is made with `definePage` in `src/shared/page.tsx`. It says how to load its data and how
  to show it. When to refresh, what to do with late answers, and what to show when a refresh fails
  is the same for every page.
- `src/shared` has the parts that pages are made of. Use those before making new ones.
- `@app/...` means a file in `internal/dashboard/app`. The browser loads it as it is, so changing it
  needs no new build. `views/*-rules.js` and the files next to them say what a page asks for and what
  its numbers mean. They draw no pages. Their tests
  (`*.test.mjs` next to them) run with `node --test`; what a page does with them is tested here.
- Styles are in `internal/dashboard/app`. Colors, fonts and icons come from TreeDB.ai
  through `scripts/sync-agent-site.mjs`.
