#!/usr/bin/env sh
# Build and verify pre-built public TreeDB zero-server HTTP Range packs:
#   1. treedb-pack-ietf-rfcs     (10 canonical IETF HTTP/QUIC/TLS/WebSocket/X.509 RFCs)
#   2. treedb-pack-arxiv-classics (8 classic ML/IR/systems arXiv PDF papers)
#
# Usage:
#   TREEDB_BIN=/path/to/treedb-repo-mcp OUT_DIR=/tmp/public-packs sh scripts/build_public_packs.sh
#   PACKS="ietf-rfcs" sh scripts/build_public_packs.sh
set -eu

TREEDB_BIN="${TREEDB_BIN:-treedb-repo-mcp}"
OUT_DIR="${OUT_DIR:-./dist/public-packs}"
WORK_DIR="${WORK_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/treedb_public_packs_XXXXXX")}"
PACKS="${PACKS:-ietf-rfcs arxiv-classics}"
PACK_REPO="${PACK_REPO:-tree-db/treedb-repo-mcp}"
ARCHIVE_SUFFIX="${ARCHIVE_SUFFIX:-}"
CURL_UA="${CURL_UA:-treedb-repo-mcp-pack-builder/1.0 (+https://github.com/tree-db/treedb-repo-mcp)}"

if ! command -v "$TREEDB_BIN" >/dev/null 2>&1 && [ ! -x "$TREEDB_BIN" ]; then
  echo "error: treedb-repo-mcp binary not found: $TREEDB_BIN" >&2
  exit 1
fi
if ! command -v curl >/dev/null 2>&1; then
  echo "error: curl is required" >&2
  exit 1
fi

mkdir -p "$OUT_DIR"

fetch_url() {
  url="$1"
  dest="$2"
  if [ -s "$dest" ]; then
    return 0
  fi
  tmp="${dest}.part"
  curl -fsSL --retry 3 --retry-delay 2 --connect-timeout 20 --max-time 120 \
    -A "$CURL_UA" -o "$tmp" "$url"
  if [ ! -s "$tmp" ]; then
    rm -f "$tmp"
    echo "error: empty download from $url" >&2
    return 1
  fi
  mv "$tmp" "$dest"
}

verify_pack_outlines_and_edges() {
  pack_name="$1"
  corpus_dir="$2"
  data_dir="$3"
  pack_dir="$4"

  "$TREEDB_BIN" verify-pack --dir "$pack_dir" >/dev/null

  # Confirm non-empty doc_outlines and doc_edges via treedb-repo-mcp status JSON.
  status_json=$("$TREEDB_BIN" status --dir "$corpus_dir" --data-dir "$data_dir")
  if command -v python3 >/dev/null 2>&1; then
    printf '%s\n' "$status_json" | python3 -c '
import json, sys
pack = sys.argv[1]
st = json.load(sys.stdin)
outlines = int(st.get("doc_outlines_count") or 0)
captions = int(st.get("caption_anchors_count") or 0)
edges = int(st.get("doc_edges_count") or 0)
if outlines <= 0 or edges <= 0:
    raise SystemExit(f"error: {pack} produced empty doc_outlines ({outlines}) or doc_edges ({edges})")
print(f"[{pack}] verified pack integrity: doc_outlines={outlines}, caption_anchors={captions}, doc_edges={edges}")
' "$pack_name"
  else
    if ! printf '%s\n' "$status_json" | grep -q '"doc_outlines_count"' || ! printf '%s\n' "$status_json" | grep -q '"doc_edges_count"'; then
      echo "error: pack $pack_name missing doc_outlines_count or doc_edges_count in status output" >&2
      return 1
    fi
    echo "[$pack_name] verified pack integrity, doc_outlines, and doc_edges"
  fi
}

build_ietf_rfcs() {
  pack_name="treedb-pack-ietf-rfcs"
  corpus_dir="$WORK_DIR/$pack_name/corpus"
  data_dir="$WORK_DIR/$pack_name/data"
  pack_dir="$OUT_DIR/$pack_name"
  rm -rf "$pack_dir"
  mkdir -p "$corpus_dir/rfcs" "$data_dir" "$pack_dir"

  # 10 foundational HTTP/QUIC/TLS/WebSocket/X.509 RFCs (HTML for structured TOC + RFC citations)
  for rfc in 9110 9111 9112 9113 9114 9000 8446 7540 6455 5280; do
    echo "[$pack_name] fetching RFC $rfc..."
    fetch_url "https://www.rfc-editor.org/rfc/rfc${rfc}.html" "$corpus_dir/rfcs/rfc${rfc}.html"
    sleep 1
  done

  echo "[$pack_name] syncing corpus..."
  "$TREEDB_BIN" sync --dir "$corpus_dir" --data-dir "$data_dir" --pdf-ocr=off
  echo "[$pack_name] packing with --emit-remote-layout=true..."
  if [ -n "$ARCHIVE_SUFFIX" ]; then
    "$TREEDB_BIN" pack --dir "$corpus_dir" --data-dir "$data_dir" --out "$pack_dir" \
      --github-repo "$PACK_REPO" --tag "$pack_name" --archive-suffix "$ARCHIVE_SUFFIX" \
      --emit-remote-layout=true --sync=false
  else
    "$TREEDB_BIN" pack --dir "$corpus_dir" --data-dir "$data_dir" --out "$pack_dir" \
      --github-repo "$PACK_REPO" --tag "$pack_name" \
      --emit-remote-layout=true --sync=false
  fi
  verify_pack_outlines_and_edges "$pack_name" "$corpus_dir" "$data_dir" "$pack_dir"
}

build_arxiv_classics() {
  pack_name="treedb-pack-arxiv-classics"
  corpus_dir="$WORK_DIR/$pack_name/corpus"
  data_dir="$WORK_DIR/$pack_name/data"
  pack_dir="$OUT_DIR/$pack_name"
  rm -rf "$pack_dir"
  mkdir -p "$corpus_dir/papers" "$data_dir" "$pack_dir"

  # 8 classic ML, retrieval, and systems papers (official arXiv PDFs)
  for spec in \
    "1706.03762:arxiv_1706_03762_attention_is_all_you_need.pdf" \
    "1512.03385:arxiv_1512_03385_resnet.pdf" \
    "1810.04805:arxiv_1810_04805_bert.pdf" \
    "2005.11401:arxiv_2005_11401_rag.pdf" \
    "2005.14165:arxiv_2005_14165_gpt3.pdf" \
    "2106.09685:arxiv_2106_09685_lora.pdf" \
    "2205.14135:arxiv_2205_14135_flashattention.pdf" \
    "2307.09288:arxiv_2307_09288_llama2.pdf"
  do
    arxiv_id="${spec%%:*}"
    fname="${spec#*:}"
    echo "[$pack_name] fetching arXiv:$arxiv_id..."
    fetch_url "https://arxiv.org/pdf/${arxiv_id}.pdf" "$corpus_dir/papers/$fname"
    # Verify PDF header (%PDF-) to fail fast on any non-PDF response
    head_bytes=$(dd if="$corpus_dir/papers/$fname" bs=5 count=1 2>/dev/null || true)
    if [ "$head_bytes" != "%PDF-" ]; then
      echo "error: downloaded file $fname is not a valid PDF (header: $head_bytes)" >&2
      rm -f "$corpus_dir/papers/$fname"
      return 1
    fi
    sleep 2
  done

  echo "[$pack_name] syncing corpus..."
  "$TREEDB_BIN" sync --dir "$corpus_dir" --data-dir "$data_dir" --pdf-ocr=off
  echo "[$pack_name] packing with --emit-remote-layout=true..."
  if [ -n "$ARCHIVE_SUFFIX" ]; then
    "$TREEDB_BIN" pack --dir "$corpus_dir" --data-dir "$data_dir" --out "$pack_dir" \
      --github-repo "$PACK_REPO" --tag "$pack_name" --archive-suffix "$ARCHIVE_SUFFIX" \
      --emit-remote-layout=true --sync=false
  else
    "$TREEDB_BIN" pack --dir "$corpus_dir" --data-dir "$data_dir" --out "$pack_dir" \
      --github-repo "$PACK_REPO" --tag "$pack_name" \
      --emit-remote-layout=true --sync=false
  fi
  verify_pack_outlines_and_edges "$pack_name" "$corpus_dir" "$data_dir" "$pack_dir"
}

for p in $PACKS; do
  case "$p" in
    ietf-rfcs) build_ietf_rfcs ;;
    arxiv-classics) build_arxiv_classics ;;
    *)
      echo "error: unknown pack target: $p (expected ietf-rfcs or arxiv-classics)" >&2
      exit 1
      ;;
  esac
done

echo "All requested public packs built and verified under $OUT_DIR"
