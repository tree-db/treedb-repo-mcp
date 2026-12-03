# Repository Agent Notes (`snissn/treedb-repo-mcp`)

## TreeDB-Native Storage Rule (No Sidecar Indexes)

- **All persistent search, symbol, call-graph, GitHub, and memory indexes MUST live natively inside TreeDB** (B+Tree roots, `collections`, `text_v2`, `vector`/`column_store`) and rely on TreeDB's own bounded `LeafPageReadCache` and `GroupedFrameCache`.
- **NEVER** build unbounded full-repo in-memory sidecar indexes (such as duplicate Go-heap inverted indexes or full-repo CSR call graphs) outside TreeDB to work around query latency.
- If a query path is slow on TreeDB, profile and fix it **natively inside TreeDB** (`snissn/gomap/TreeDB/collections`, `TreeDB/db`, or native TreeDB B+Tree key layouts) so bounded laptop memory and disk compression hold at 100k+ file scale and multi-repo workloads.
- Only strictly bounded caches that do **not** duplicate database indexes are permitted:
  - `commitOverlayCache` (`<= 500` changed git files, `<= 32 MiB` aggregate delta, LRU `16` commits) for unindexed `ref=<sha>` git diffs.
  - `syncStateCache` (2 tiny watermark records) and bounded query-embedding LRU.
  - `DiskRangeBlockCache` (`<genDir>/.range-blocks`, default `<= 256 MiB`, oldest-mtime evicted, configurable via `--range-disk-cache-bytes`, `0` disables): strictly bounded HTTP `Range` transport-layer byte-block cache for immutable remote `io.ReaderAt` value-log/leaf-log segments (analogous to the release-pack download cache; zero query-index duplication — TreeDB remains the sole storage and query engine).

## JSON Policy (Mandatory)

- **NEVER** import stdlib `"encoding/json"` in non-test production Go files under `internal/` or `cmd/` (test files `*_test.go` may import it strictly as a test oracle).
- **Exclusive JSON decoding:** Use **`github.com/buger/jsonparser`** (via `internal/jsoncodec` decode helpers) **exclusively for all JSON decoding** in production code. Do NOT use `encoding/json` or `goccy/go-json` decoding (`Unmarshal*`, `NewDecoder`, `Decoder`).
- **Exclusive JSON encoding:** Use **`internal/jsoncodec`** (`Marshal`, `MarshalIndent`, `NewEncoder`, `Indent`, `Compact`, `RawMessage`, backed by `github.com/goccy/go-json`) **exclusively for all JSON encoding**. Only `internal/jsoncodec/encode.go` may import `"github.com/goccy/go-json"` directly.
- **CI enforcement:** Permanently enforced by `TestEnforceJSONPolicyAST` in `internal/jsoncodec/json_policy_test.go`.

## Build & Test Conventions

- Always pass `GOWORK=off` when running `go test`, `go vet`, or `go build` in this repo.
- Use `-trimpath` on library packages (`./internal/...`) so parallel worktrees share `GOCACHE`.
- **Omit `-trimpath` on `go test ./cmd/treedb-repo-mcp`** because `cmd/treedb-repo-mcp/registry_manifest_test.go` locates repo-root `server.json` via `runtime.Caller(0)`.
- `server.json` `description` must remain `1..100` runes (enforced by `TestServerJSON_MatchesOfficialMCPSchemaConstraints`).
- Run `make cli-shim` to build the optional zero-dependency POSIX C99 Unix-socket CLI shim (`bin/treedb-cli`).
