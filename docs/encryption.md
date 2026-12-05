# Tier-2 Envelope Field-Level Encryption & Crypto-Shredding (`traces-db`)

`treedb-repo-mcp` supports **Tier-2 Envelope Field-Level Encryption** for sensitive `traces-db` span payloads (`input_text`, `output_text`, `tool_args_json`, `tool_result_text`, `error_message`, `attributes_json`) without modifying TreeDB's `mmap` B+Tree engine internals.

When disabled (`TraceStoreOptions.PayloadCipher == nil`), `TraceStore` uses a zero-overhead plaintext fast path. When enabled with `crypto.EnvelopeCipher`, every sensitive payload field is compressed and authenticated-encrypted before persistence while span metadata and columnar `typed_column_part` OLAP rollups remain queryable with **zero decrypt calls** on redacted and metadata-only rollups (unredacted error samples are decrypted lazily when `RedactPayloads` is false).

---

## Architecture

### 1. Envelope Hierarchy (KEK → Per-Tenant DEK → Field Ciphertext)

- **KEK (Key Encryption Key):** A 32-byte AES-256 root key managed by a `crypto.KeyProvider` (`WrapDEK` / `UnwrapDEK`).
  - `EnvKeyProvider`: Loads a 32-byte hex or base64 KEK from an environment variable; fails closed if unset or malformed.
  - `FileKeyProvider`: Loads a 32-byte KEK (raw 32 bytes, hex, or base64) from a local keyfile; **fails closed if any group or world permission bits are set (`mode & 0o077 != 0`, requiring `0600`)**.
  - `MultiKeyProvider` / `StaticKeyProvider`: Route by `kek_id` to support zero-downtime KEK rotation across multiple providers.
- **DEK (Data Encryption Key):** Each `tenant_id` receives its own CSPRNG 32-byte AES-256 DEK (`key_id = dek_<24-hex>`). Only the KEK-wrapped `DEKRecord` (`key_id`, `tenant_id`, `kek_id`, `wrapped_dek`, `alg`, `created_at`, `revoked_at`) is persisted in `keystore.json` via atomic `0600` temp-file + `fsync` + rename writes. Plaintext DEKs are never written to disk.
- **Bounded In-Memory DEK Cache:** `EnvelopeCipher` retains unwrapped `cipher.AEAD` instances in a strictly bounded LRU + TTL cache (`maxCachedDEKs = 512`, `TTL = 5m`). Entries are explicitly evicted and dropped on `RevokeTenantDEK`.

### 2. Compress-Then-Encrypt & Wire Format (v1)

Encrypting raw JSON/text directly destroys storage compression because ciphertext is indistinguishable from random noise. To preserve TreeDB's compact value-log footprint:

1. If `len(plaintext) >= 512` bytes, `EnvelopeCipher.Encrypt` compresses the plaintext using ZSTD (`github.com/snissn/compress/zstd`).
2. If compressed output is smaller than the plaintext, the `wireFlagZSTD` (`0x01`) bit is set and the compressed bytes are encrypted; incompressible payloads automatically fall back to uncompressed (`flags = 0x00`) to avoid inflation.
3. The payload is encrypted with **AES-256-GCM** using a fresh 12-byte CSPRNG nonce per field encryption.
4. **Authenticated Wire Header + AAD:**
   - Wire framing: `[version:1B=0x01][flags:1B][key_id_len:2B BE][key_id][nonce:12B][ciphertext+16B GCM tag]`
   - GCM AAD binds **both the wire header and caller AAD** (`length-prefixed tenant_id : trace_id : span_id : field_name`). Tampering with the version, compression flag, `key_id`, ciphertext, or swapping ciphertexts across tenants, traces, spans, or fields fails AEAD authentication.

### 3. Zero-Downtime KEK Rotation (`RewrapAllDEKs`)

```go
rewrapped, err := ks.RewrapAllDEKs(ctx, "kek-v1", "kek-v2")
```

`RewrapAllDEKs` unwraps every non-revoked DEK under `oldKEK`, re-wraps it under `newKEK`, zeros the plaintext DEK slice in memory, and atomically persists `keystore.json`. Because each span's underlying DEK bytes and `key_id` are unchanged, **pre-rotation spans decrypt seamlessly with zero rewrite of `traces-db`**.

### 4. Instant Per-Tenant Crypto-Shredding (`RevokeTenantDEK`)

```go
revoked, err := ks.RevokeTenantDEK(ctx, "tenant-alpha")
```

`RevokeTenantDEK` permanently zeroes and removes `wrapped_dek` for every DEK belonging to `tenant-alpha`, persists `revoked_at` atomically, and fires revocation hooks that immediately evict all cached DEKs for `tenant-alpha` from `EnvelopeCipher`.

- Direct `EnvelopeCipher.Decrypt` calls fail immediately with `crypto.ErrKeyRevoked`.
- `TraceStore` read paths (`GetSpan`, `ListByTraceID`, `GetTraceTree`) degrade revoked fields to `"[crypto-shredded]"` (`traces.CryptoShreddedPlaceholder`) while preserving all span metadata (`trace_id`, `span_id`, `model`, tokens, cost, latency, status).
- OLAP rollups (`ComputeRollups`) remain fully functional across revoked tenants; error sample messages for revoked tenants degrade to `"[crypto-shredded]"` instead of failing the query.
- Other tenants' DEKs and payloads are completely unaffected.

### 5. Zero-Decrypt OLAP Rollups & BM25 Safety

- When `TraceStoreOptions.PayloadCipher != nil`, `TraceStore` automatically disables `text_v2` BM25 indexing (`BM25Enabled() == false`) so plaintext prompt tokens are never leaked into an unencrypted inverted index.
- `ComputeRollups` with `Scope.RedactPayloads = true` (and metadata-only rollups without error spans) invokes **`0` `Decrypt` calls** on both the row-scan and `typed_column_part` columnar paths.

---

## Usage Example

```go
// 1. Load a 0600-checked local keyfile KEK (or NewEnvKeyProvider("TREEDB_TRACES_KEK")).
prov, err := crypto.NewFileKeyProvider("/etc/treedb/traces.kek")
if err != nil {
    return err
}

// 2. Open persisted wrapped-DEK keystore and attach EnvelopeCipher.
ks, err := crypto.OpenKeyStore("/var/lib/treedb/keystore.json", prov, "kek-2026-v1")
if err != nil {
    return err
}
cipher, err := crypto.NewEnvelopeCipher(ks, crypto.EnvelopeCipherOptions{})
if err != nil {
    return err
}

// 3. Wire into TraceStore (PayloadEncAlg and per-tenant PayloadKeyID auto-populate).
ts, err := traces.OpenTraceStore("/var/lib/treedb/traces", traces.TraceStoreOptions{
    PayloadCipher: cipher,
})
```

---

## Validation & 4-Axis Overhead Benchmarks

Run unit tests (`-race`), microbenchmarks, and the 4-axis encryption overhead benchmark:

```bash
GOWORK=off go test -race -v -trimpath ./internal/crypto/... ./internal/traces/...
GOWORK=off go test -bench=BenchmarkEnvelopeCipher -benchmem -count=3 -trimpath ./internal/crypto/...
GOWORK=off go test -bench=BenchmarkTracesEncryptionOverhead -benchmem -count=3 -trimpath ./internal/traces/...
```

### Measured 4-Axis Scorecard (Apple M3, `-count=3` medians)

#### Microbenchmark (`BenchmarkEnvelopeCipherEncryptDecrypt`)

| Operation | Payload | Latency (ns/op) | Throughput | Ciphertext Ratio | Allocs/op | Bytes/op |
|---|---:|---:|---:|---:|---:|---:|
| `Encrypt` | 4 KiB | `3,512 ns` | `1,166 MB/s` | `0.0427` (23.4× smaller) | `2` | `592 B` |
| `Decrypt` | 4 KiB | `3,144 ns` | `1,303 MB/s` | — | `2` | `5,137 B` |
| `Encrypt` | 64 KiB | `9,259 ns` | `7,078 MB/s` | `0.0027` (372× smaller) | `2` | `635 B` |
| `Decrypt` | 64 KiB | `25,857 ns` | `2,535 MB/s` | — | `2` | `74,312 B` |

#### End-to-End `TraceStore` 4-Axis Overhead (`BenchmarkTracesEncryptionOverhead`, 10,000 spans × ~2.5 KiB payloads ≈ 25 MiB raw)

| Operation | Mode | Speed | Allocations (`B/op`, `allocs/op`) | Heap Inuse (`MiB`) | WAL-Excl Disk |
|---|---|---:|---:|---:|---:|
| **Ingest (10k spans)** | Plaintext | `17,996 spans/s` (`616.2 ms`) | `302.9 MB`, `428,705` | `102.6 MiB` | `7.21 MiB` (`756.4 B/span`) |
| **Ingest (10k spans)** | `EnvelopeCipher` (ZSTD+GCM) | `13,450 spans/s` (`783.3 ms`, `0.75×`) | `530.5 MB`, `616,247` | `169.3 MiB` | `11.77 MiB` (`1,234 B/span`) |
| **`GetTraceTree`** (3 spans) | Plaintext | `34.39 µs/op` | `51.1 KiB`, `170` | `177.6 MiB` | — |
| **`GetTraceTree`** (3 spans) | `EnvelopeCipher` (ZSTD+GCM) | `62.71 µs/op` (`+28.3 µs`) | `55.3 KiB`, `222` | `162.4 MiB` | — |
| **`ComputeRollups` (30d)** | Plaintext | `3.927 ms/op` (`0` doc fetches) | `13.12 MB`, `15,356` | `218.8 MiB` | — |
| **`ComputeRollups` (30d)** | `EnvelopeCipher` (ZSTD+GCM) | `3.926 ms/op` (`0` doc fetches, **0% overhead**) | `13.12 MB`, `15,356` | `192.9 MiB` | — |

