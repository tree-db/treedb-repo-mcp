# Repository Agent Notes (`snissn/treedb-repo-mcp`)

## TreeDB-Native Storage Rule (No Sidecar Indexes)

- **All persistent search, symbol, call-graph, GitHub, and memory indexes MUST live natively inside TreeDB** (B+Tree roots, `collections`, `text_v2`, `vector`/`column_store`) and rely on TreeDB's own bounded `LeafPageReadCache` and `GroupedFrameCache`.
- **NEVER** build unbounded full-repo in-memory sidecar indexes (such as duplicate Go-heap inverted indexes or full-repo CSR call graphs) outside TreeDB to work around query latency.
- If a query path is slow on TreeDB, profile and fix it **natively inside TreeDB** (`snissn/gomap/TreeDB/collections`, `TreeDB/db`, or native TreeDB B+Tree key layouts) so bounded laptop memory and disk compression hold at 100k+ file scale and multi-repo workloads.
- Only strictly bounded, ephemeral caches that do **not** duplicate database indexes are permitted:
  - `commitOverlayCache` (`<= 500` changed git files, `<= 32 MiB` aggregate delta, LRU `16` commits) for unindexed `ref=<sha>` git diffs.
  - `syncStateCache` (2 tiny watermark records) and bounded query-embedding LRU.

## Build & Test Conventions

- Always pass `GOWORK=off` when running `go test`, `go vet`, or `go build` in this repo.
- Use `-trimpath` on library packages (`./internal/...`) so parallel worktrees share `GOCACHE`.
- **Omit `-trimpath` on `go test ./cmd/treedb-repo-mcp`** because `cmd/treedb-repo-mcp/registry_manifest_test.go` locates repo-root `server.json` via `runtime.Caller(0)`.
- `server.json` `description` must remain `1..100` runes (enforced by `TestServerJSON_MatchesOfficialMCPSchemaConstraints`).
- Run `make cli-shim` to build the optional zero-dependency POSIX C99 Unix-socket CLI shim (`bin/treedb-cli`).
