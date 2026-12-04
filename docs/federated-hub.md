# Zero-Hosting Federated Pack Catalog

`treedb-repo-mcp` ships a zero-hosting federated pack catalog built from static JSON entries in `hub/registry/v1/repos/` and published to GitHub Pages (`v1/registry.json`, `v1/packages.json`, `llms.txt`, and `index.html`). No backend server or database is required.

## 2-Step Repository Onboarding

1. **Add a v1 entry file** at `hub/registry/v1/repos/<owner>--<repo>.json`:

```json
{
  "registry_format_version": 1,
  "repo": "acme/widget",
  "title": "Acme Widget",
  "description": "Zero-clone searchable TreeDB release packs for Acme Widget.",
  "homepage": "https://github.com/acme/widget",
  "license_spdx": "Apache-2.0",
  "topics": ["go", "widget"],
  "packages": [
    {
      "ecosystem": "go",
      "name": "github.com/acme/widget",
      "tag_template": "v{version}"
    }
  ],
  "provenance": {
    "mode": "upstream_release",
    "source_repo": "acme/widget",
    "attestation_required": false
  }
}
```

2. **Validate locally and open a PR**:

```sh
treedb-repo-mcp hub validate --dir hub/registry/v1/repos
```

GitHub Actions (`.github/workflows/hub-pages.yml`) automatically validates PRs touching `hub/**` and rebuilds + deploys GitHub Pages on merge to `main`.

### Validation & Provenance Rules

- `registry_format_version` must be `1`.
- `repo` must be a valid `<owner>/<repo>` GitHub slug.
- `license_spdx` must be non-empty.
- `homepage` (if provided) must use `https://`.
- `packages[].ecosystem` must be one of `go`, `npm`, `cargo`, or `pypi`.
- `provenance.mode`:
  - `upstream_release`: `provenance.source_repo` must equal `repo`, unless `source_kind` is `"corpus"` and `pack_tag` is non-empty (for curated corpus packs hosted on a release tag).
  - `community_mirror`: `provenance.source_repo` must be `"snissn/treedb-index-mirror"` (never `"snissn/treedb-repo-mcp"`). Mirror release tags are mapped to `<owner>--<repo>--<tag>`.

## Building the Static Site Locally

```sh
treedb-repo-mcp hub build --dir hub/registry/v1/repos --out _hub_site
```

This deterministically emits:

- `_hub_site/v1/registry.json` — canonical aggregated catalog
- `_hub_site/v1/packages.json` — `<ecosystem>:<name>` lookup map
- `_hub_site/llms.txt` — machine-readable summary for AI agents
- `_hub_site/index.html` — XSS-safe HTML catalog rendered with `html/template`

## Using the Catalog with `resolve`

`treedb-repo-mcp resolve` automatically queries the federated catalog (default `https://snissn.github.io/treedb-repo-mcp/v1/registry.json`, with HTTP `ETag` / `304 Not Modified` caching) for lockfile dependencies not explicitly overridden with `--map`:

```sh
# Use the default federated catalog (falls back to direct resolution if unreachable)
treedb-repo-mcp resolve --dir . --json

# Point to a custom or local catalog (env TREEDB_MCP_REGISTRY_URL also supported)
treedb-repo-mcp resolve --dir . --registry https://hub.internal.example/v1/registry.json

# Reject community_mirror entries and accept upstream releases only
treedb-repo-mcp resolve --dir . --upstream-only

# Strictly offline: make zero registry network requests
treedb-repo-mcp resolve --dir . --no-registry
```

## Attestation Verification

When a registry entry sets `"attestation_required": true`, `internal/hub.GHAttestationVerifier` verifies pack artifacts via:

```sh
gh attestation verify <artifact-path> --repo <source-repo>
```

Verification is **fail-closed**: if `gh` is missing from `PATH` (`ErrAttestationToolMissing`) or verification fails (`ErrAttestationFailed`), the call returns an error unless `AllowUnattested` is explicitly enabled.

## Enterprise & Offline Private Registries

Organizations can host an internal static catalog by running `treedb-repo-mcp hub build` in CI and publishing `_hub_site/` to any internal HTTPS static host, or by pointing `--registry` / `TREEDB_MCP_REGISTRY_URL` directly at a local file path or `file://` URL:

```sh
export TREEDB_MCP_REGISTRY_URL="file:///opt/treedb-hub/v1/registry.json"
treedb-repo-mcp resolve --dir .
```
