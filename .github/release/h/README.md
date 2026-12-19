# MCP release qualification

Dispatch `.github/workflows/qualify-engine.yml` on `main` with the TreeDB
release contract's v1 `request` JSON and the `mode` input set to `candidate`
or `released`. The request's MCP SHA must match the workflow and checkout SHA.
The workflow verifies the engine SHA is on TreeDB's upstream main history before
loading the release contract and checking the policy digest at that SHA.

Candidate mode rewrites the engine dependency in a disposable worktree to the
requested engine checkout. Released mode requires the MCP source to select
the exact public engine version and verifies the tag, Go module origin, and
checksum. The released-mode checkout stays clean and builds with readonly
dependencies.

| Artifact | Verification |
| --- | --- |
| `mcp-input` | Diagnostic copy of `request.json` before qualification, available if a later job fails |
| `mcp-engine` | Vet, bridge unit tests, uncached race tests, named daemon/index recovery, structured JSON, server.json cases, and identical symbol search across a daemon restart |
| `mcp-ui` | Pi extension typecheck and tests, dashboard tests and CI-pinned dashboard design tests |
| `mcp-packaging` | Linux and Darwin archives for amd64 and arm64, SHA256SUMS, target and module verification, native bridge smoke, and qualification receipt |

Only completed qualification jobs can supply their named release receipts. An
engine failure can still upload partial logs for diagnosis. For the packaging
receipt, all four archive digests and the complete native report are recorded
in `evidence.json`. The report binds the tested Darwin arm64 archive to the
source SHA and exact workflow attempt.

The macOS job tests the archived executable on a disposable GitHub runner
with an isolated launchd user session and loopback SSE fixture. It exercises
installation, session routing, reminder delivery, idle-arm semantics, and
removal while checking that unrelated hooks survive. The PR check runs the
same native fixture with the branch's pinned dependency and a fixture version.
Run the portable tests with
`python3 -B -m unittest discover -s .github/release/h -p 'test_*.py'`.

Publication must consume the bytes in the verified mcp-packaging artifact.
Rebuilding or re-tarring on a tag can change the archive hashes. Keep
publication disabled until the #583 publisher verifies this receipt and
uploads those same bytes. Reject a mismatched existing asset on recovery.
