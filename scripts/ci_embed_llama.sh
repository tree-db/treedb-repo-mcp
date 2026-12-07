#!/usr/bin/env bash
# Launch a lightweight CPU-only OpenAI-compatible embedding server via llama.cpp (llama-server).
# Designed for GitHub Actions ubuntu-latest (4 vCPU) and local dev without Python or PyTorch.
set -euo pipefail

PRESET="${1:-embeddinggemma-2}"
PORT="${EMBED_PORT:-8089}"
THREADS="${EMBED_THREADS:-$(nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 4)}"
CACHE_DIR="${EMBED_CACHE_DIR:-${HOME}/.cache/treedb-embed-models}"
LLAMA_TAG="${LLAMA_CPP_TAG:-b12857}"
CTX="${EMBED_CTX:-4096}"
PID_FILE="${EMBED_PID_FILE:-/tmp/treedb-ci-embed.pid}"
LOG_FILE="${EMBED_LOG_FILE:-/tmp/treedb-ci-embed.log}"

case "$PRESET" in
  embeddinggemma-2|embeddinggemma-2-256|default)
    HF_REPO="unsloth/embeddinggemma-2-GGUF"
    ARTIFACT="embeddinggemma-2-UD-Q4_K_XL.gguf"
    POOLING="mean"
    ;;
  embeddinggemma-2-q8)
    HF_REPO="unsloth/embeddinggemma-2-GGUF"
    ARTIFACT="embeddinggemma-2-Q8_0.gguf"
    POOLING="mean"
    ;;
  jina-code-v2)
    HF_REPO="gaianet/jina-embeddings-v2-base-code-GGUF"
    ARTIFACT="jina-embeddings-v2-base-code-Q4_K_M.gguf"
    POOLING="mean"
    ;;
  qwen3-embedding-0.6b|qwen3-embedding-0.6b-512)
    HF_REPO="Qwen/Qwen3-Embedding-0.6B-GGUF"
    ARTIFACT="Qwen3-Embedding-0.6B-Q8_0.gguf"
    POOLING="last"
    ;;
  *)
    echo "Unsupported llama.cpp preset: $PRESET" >&2
    exit 1
    ;;
esac

mkdir -p "$CACHE_DIR/llama-$LLAMA_TAG" "$CACHE_DIR/gguf"

OS="$(uname -s)"
ARCH="$(uname -m)"
if [ "$OS" = "Linux" ] && [ "$ARCH" = "x86_64" ]; then
  LLAMA_ASSET="llama-${LLAMA_TAG}-bin-ubuntu-x64.tar.gz"
elif [ "$OS" = "Darwin" ] && [ "$ARCH" = "arm64" ]; then
  LLAMA_ASSET="llama-${LLAMA_TAG}-bin-macos-arm64.tar.gz"
else
  echo "Unsupported OS/ARCH for prebuilt llama.cpp: ${OS}/${ARCH}" >&2
  exit 1
fi

LLAMA_BIN="$CACHE_DIR/llama-$LLAMA_TAG/llama-server"
if [ ! -x "$LLAMA_BIN" ]; then
  echo "Downloading llama.cpp ${LLAMA_TAG} (${LLAMA_ASSET})..."
  curl -fsSL "https://github.com/ggml-org/llama.cpp/releases/download/${LLAMA_TAG}/${LLAMA_ASSET}" -o "$CACHE_DIR/llama.tar.gz"
  tar -xzf "$CACHE_DIR/llama.tar.gz" -C "$CACHE_DIR/llama-$LLAMA_TAG" --strip-components=1
  rm -f "$CACHE_DIR/llama.tar.gz"
fi

MODEL_PATH="$CACHE_DIR/gguf/${ARTIFACT}"
if [ ! -f "$MODEL_PATH" ]; then
  echo "Downloading ${HF_REPO}/${ARTIFACT}..."
  curl -fsSL -L "https://huggingface.co/${HF_REPO}/resolve/main/${ARTIFACT}" -o "${MODEL_PATH}.tmp"
  mv -f "${MODEL_PATH}.tmp" "$MODEL_PATH"
fi

echo "Starting llama-server (${PRESET}, pooling=${POOLING}, threads=${THREADS}, port=${PORT})..."
"$LLAMA_BIN" \
  -m "$MODEL_PATH" \
  --embedding \
  --pooling "$POOLING" \
  -t "$THREADS" \
  -c "$CTX" \
  -ub "$CTX" \
  -b "$CTX" \
  --host 127.0.0.1 \
  --port "$PORT" \
  >"$LOG_FILE" 2>&1 &

SERVER_PID=$!
echo "$SERVER_PID" > "$PID_FILE"

for i in $(seq 1 120); do
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "llama-server exited unexpectedly. Log:" >&2
    tail -n 30 "$LOG_FILE" >&2 || true
    exit 1
  fi
  if curl -fsS "http://127.0.0.1:${PORT}/health" >/dev/null 2>&1; then
    echo "llama-server ready on http://127.0.0.1:${PORT}/v1 (PID=${SERVER_PID})"
    exit 0
  fi
  sleep 0.5
done

echo "Timed out waiting for llama-server health check" >&2
tail -n 30 "$LOG_FILE" >&2 || true
exit 1
