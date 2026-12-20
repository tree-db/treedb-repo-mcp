#!/bin/sh
# POSIX installer for treedb-repo-mcp static CGO_ENABLED=0 release binaries.
# Usage:
#   curl -fsSL https://treedb.dev/install.sh | sh
#
# Optional environment overrides:
#   TREEDB_MCP_VERSION      Release tag to install (default: latest; e.g. v0.2.0)
#   TREEDB_MCP_INSTALL_DIR  Destination directory (default: $HOME/.local/bin)
#   TREEDB_MCP_REPO         GitHub owner/repo (default: tree-db/treedb-repo-mcp)
#   TREEDB_MCP_BASE_URL     Custom release download base URL (for mirrors/testing)
#   TREEDB_MCP_SKIP_EXEC    Set to 1 to skip running `treedb-repo-mcp version` after install
#   TREEDB_MCP_AUTO_SETUP   Set to 1 to automatically run `treedb-repo-mcp setup` (wires MCP + skills + directives)

set -eu

REPO="${TREEDB_MCP_REPO:-tree-db/treedb-repo-mcp}"
INSTALL_DIR="${TREEDB_MCP_INSTALL_DIR:-${HOME}/.local/bin}"
VERSION="${TREEDB_MCP_VERSION:-latest}"
BASE_URL="${TREEDB_MCP_BASE_URL:-}"
SKIP_EXEC="${TREEDB_MCP_SKIP_EXEC:-0}"
AUTO_SETUP="${TREEDB_MCP_AUTO_SETUP:-0}"

say() {
  printf '%s\n' "$*"
}

err() {
  printf 'treedb-repo-mcp install error: %s\n' "$*" >&2
  exit 1
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || err "required command not found: $1"
}

detect_os() {
  os="$(uname -s)"
  case "$os" in
    Linux)  printf 'linux' ;;
    Darwin) printf 'darwin' ;;
    *)      err "unsupported operating system: $os (supported: Linux, Darwin)" ;;
  esac
}

detect_arch() {
  arch="$(uname -m)"
  case "$arch" in
    x86_64|amd64)  printf 'amd64' ;;
    aarch64|arm64) printf 'arm64' ;;
    *)             err "unsupported CPU architecture: $arch (supported: amd64, arm64)" ;;
  esac
}

http_download() {
  url="$1"
  dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 --retry-delay 1 -o "$dest" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$dest" "$url"
  else
    err "neither curl nor wget is installed"
  fi
}

resolve_latest_tag() {
  if [ -n "$BASE_URL" ]; then
    err "TREEDB_MCP_VERSION must be set explicitly when TREEDB_MCP_BASE_URL is used"
  fi
  latest_url="https://github.com/${REPO}/releases/latest"
  resolved=""
  if command -v curl >/dev/null 2>&1; then
    effective="$(curl -fsSL -o /dev/null -w '%{url_effective}' "$latest_url" 2>/dev/null || true)"
    case "$effective" in
      */releases/tag/*)
        resolved="${effective##*/releases/tag/}"
        resolved="${resolved%%[?#]*}"
        ;;
    esac
  fi
  if [ -z "$resolved" ]; then
    api_url="https://api.github.com/repos/${REPO}/releases/latest"
    tmp_api="$1"
    if http_download "$api_url" "$tmp_api" 2>/dev/null; then
      resolved="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$tmp_api" | head -n 1)"
    fi
  fi
  if [ -z "$resolved" ]; then
    err "no GitHub Release found for ${REPO}; build from source with Go 1.26+ or set TREEDB_MCP_VERSION=<tag>"
  fi
  printf '%s' "$resolved"
}

normalize_tag() {
  raw="$1"
  case "$raw" in
    [0-9]*) printf 'v%s' "$raw" ;;
    *)      printf '%s' "$raw" ;;
  esac
}

sha256_file() {
  target="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$target" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$target" | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    openssl dgst -sha256 "$target" | awk '{print $NF}'
  else
    err "no SHA-256 verification tool found (need sha256sum, shasum, or openssl)"
  fi
}

main() {
  need_cmd tar
  need_cmd mktemp
  need_cmd awk

  os="$(detect_os)"
  arch="$(detect_arch)"

  tmpdir="$(mktemp -d 2>/dev/null || mktemp -d -t treedb-repo-mcp-install)"
  trap 'rm -rf "$tmpdir"' EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM

  if [ "$VERSION" = "latest" ]; then
    tag="$(resolve_latest_tag "${tmpdir}/latest.json")"
  else
    tag="$(normalize_tag "$VERSION")"
  fi

  case "$tag" in
    *[!A-Za-z0-9._+-]*|"")
      err "invalid release version tag: $tag"
      ;;
  esac

  archive="treedb-repo-mcp_${tag}_${os}_${arch}.tar.gz"
  if [ -n "$BASE_URL" ]; then
    base="${BASE_URL%/}"
  else
    base="https://github.com/${REPO}/releases/download/${tag}"
  fi

  archive_url="${base}/${archive}"
  sums_url="${base}/SHA256SUMS"

  say "Downloading treedb-repo-mcp ${tag} (${os}/${arch})..."
  http_download "$archive_url" "${tmpdir}/${archive}" || err "failed to download ${archive_url}"
  http_download "$sums_url" "${tmpdir}/SHA256SUMS" || err "failed to download ${sums_url}"

  expected_sum="$(awk -v name="$archive" '
    {
      file = $2
      sub(/^\*/, "", file)
      if (file == name) {
        print tolower($1)
        exit
      }
    }
  ' "${tmpdir}/SHA256SUMS")"

  if [ -z "$expected_sum" ]; then
    err "checksum entry for ${archive} not found in SHA256SUMS"
  fi

  raw_sum="$(sha256_file "${tmpdir}/${archive}")"
  actual_sum="$(printf '%s' "$raw_sum" | tr '[:upper:]' '[:lower:]')"
  if [ "$actual_sum" != "$expected_sum" ]; then
    err "SHA-256 mismatch for ${archive}: expected ${expected_sum}, got ${actual_sum}"
  fi

  say "Verified SHA-256 (${actual_sum})"

  extract_dir="${tmpdir}/extract"
  mkdir -p "$extract_dir"
  tar -xzf "${tmpdir}/${archive}" -C "$extract_dir" treedb-repo-mcp || err "failed to extract treedb-repo-mcp from ${archive}"

  mkdir -p "$INSTALL_DIR"
  target_bin="${INSTALL_DIR}/treedb-repo-mcp"
  stage_bin="${INSTALL_DIR}/.treedb-repo-mcp.tmp.$$"
  cp "${extract_dir}/treedb-repo-mcp" "$stage_bin"
  chmod 0755 "$stage_bin"
  mv -f "$stage_bin" "$target_bin"

  say "Installed ${target_bin}"
  if [ "$SKIP_EXEC" != "1" ]; then
    "$target_bin" version || true
  fi

  if [ "$AUTO_SETUP" = "1" ] && [ "$SKIP_EXEC" != "1" ]; then
    say ""
    say "Running treedb-repo-mcp setup (wiring MCP + bundled search & scoped-memory skills + directives)..."
    "$target_bin" setup --non-interactive || true
  else
    say ""
    say "Next — configure MCP + bundled search & scoped-memory skills (recommended):"
    say "  ${target_bin} setup"
    say "  ${target_bin} repo add \"\$(pwd)\" && ${target_bin} sync"
  fi

  if [ "$os" = "darwin" ]; then
    say "Optional Codex inbox notifications for a shared server (review /hooks after setup)"
    say "  ${target_bin} setup --client codex --url http://127.0.0.1:7337/mcp --codex-bridge --dry-run"
  fi

  say ""
  say "Optional PR auto-review (recommended production config: GitHub App + HMAC webhooks):"
  say "  Configure [github_auth] + [auto_review].webhook_secret_env in ~/.config/treedb-mcp/repos.toml"
  say "  Guide: https://github.com/${REPO}/blob/main/docs/github-app-and-webhooks.md"

  case ":${PATH:-}:" in
    *":${INSTALL_DIR}:"*) ;;
    *)
      say ""
      say "Note: ${INSTALL_DIR} is not on your PATH. Add it to your shell profile:"
      say "  export PATH=\"${INSTALL_DIR}:\$PATH\""
      ;;
  esac
}

main "$@"
