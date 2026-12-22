package traces

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/tree-db/treedb-repo-mcp/internal/crypto"
	"github.com/tree-db/treedb-repo-mcp/internal/memory"
)

// TruncationMarker is appended to oversized payload fields when truncated to MaxPayloadBytes.
const TruncationMarker = "...[truncated]"

// CryptoShreddedPlaceholder replaces encrypted payload fields on read when the
// tenant's DEK has been revoked (crypto-shredded), keeping span metadata and
// OLAP rollups readable without crashing.
const CryptoShreddedPlaceholder = "[crypto-shredded]"

type envelopeCipherMetadata interface {
	Algorithm() string
	ActiveKeyID(ctx context.Context, tenantID string) (string, error)
}

// sanitizeSpanPayloads applies in-place secret redaction and MaxPayloadBytes
// truncation across all payload fields of rec. Returns true if any secret was
// redacted.
func sanitizeSpanPayloads(rec *SpanRecord, maxPayloadBytes int) bool {
	if rec == nil {
		return false
	}
	if maxPayloadBytes <= 0 {
		maxPayloadBytes = DefaultMaxPayloadBytes
	}
	redacted := false
	redactAndCap := func(field *string) {
		if *field == "" {
			return
		}
		if cleaned, changed := memory.RedactSecrets(*field); changed {
			*field = cleaned
			redacted = true
		}
		if len(*field) > maxPayloadBytes {
			*field = truncateUTF8Bytes(*field, maxPayloadBytes)
			rec.PayloadTruncated = true
		}
	}
	redactAndCap(&rec.InputText)
	redactAndCap(&rec.OutputText)
	redactAndCap(&rec.ToolArgsJSON)
	redactAndCap(&rec.ToolResultText)
	redactAndCap(&rec.ErrorMessage)
	redactAndCap(&rec.AttributesJSON)
	return redacted
}

// truncateUTF8Bytes truncates s so len(result) <= maxBytes, appending
// TruncationMarker while preserving valid UTF-8 rune boundaries.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= len(TruncationMarker) {
		return TruncationMarker[:maxBytes]
	}
	cut := maxBytes - len(TruncationMarker)
	// Step back to a valid UTF-8 rune start boundary.
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + TruncationMarker
}

func legacyPayloadAAD(dst []byte, traceID, spanID, field string) []byte {
	dst = strconv.AppendInt(dst[:0], int64(len(traceID)), 10)
	dst = append(dst, ':')
	dst = append(dst, traceID...)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, int64(len(spanID)), 10)
	dst = append(dst, ':')
	dst = append(dst, spanID...)
	dst = append(dst, ':')
	dst = append(dst, field...)
	return dst
}

func payloadAAD(dst []byte, tenantID, traceID, spanID, field string) []byte {
	dst = strconv.AppendInt(dst[:0], int64(len(tenantID)), 10)
	dst = append(dst, ':')
	dst = append(dst, tenantID...)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, int64(len(traceID)), 10)
	dst = append(dst, ':')
	dst = append(dst, traceID...)
	dst = append(dst, ':')
	dst = strconv.AppendInt(dst, int64(len(spanID)), 10)
	dst = append(dst, ':')
	dst = append(dst, spanID...)
	dst = append(dst, ':')
	dst = append(dst, field...)
	return dst
}

func encryptSpanPayloads(ctx context.Context, cipher PayloadCipher, alg, keyID string, rec *SpanRecord) error {
	if cipher == nil || rec == nil {
		return nil
	}
	encCtx := crypto.WithTenantID(ctx, rec.TenantID)
	var aadBuf [160]byte
	aad := aadBuf[:0]
	encrypted := false
	encField := func(name string, field *string) error {
		if *field == "" {
			return nil
		}
		aad = payloadAAD(aad, rec.TenantID, rec.TraceID, rec.SpanID, name)
		ct, err := cipher.Encrypt(encCtx, aad, []byte(*field))
		if err != nil {
			return fmt.Errorf("traces: encrypt %s: %w", name, err)
		}
		*field = base64.StdEncoding.EncodeToString(ct)
		encrypted = true
		return nil
	}
	if err := encField("input_text", &rec.InputText); err != nil {
		return err
	}
	if err := encField("output_text", &rec.OutputText); err != nil {
		return err
	}
	if err := encField("tool_args_json", &rec.ToolArgsJSON); err != nil {
		return err
	}
	if err := encField("tool_result_text", &rec.ToolResultText); err != nil {
		return err
	}
	if err := encField("error_message", &rec.ErrorMessage); err != nil {
		return err
	}
	if err := encField("attributes_json", &rec.AttributesJSON); err != nil {
		return err
	}
	if !encrypted {
		rec.PayloadEncAlg = ""
		rec.PayloadKeyID = ""
		return nil
	}
	if meta, ok := cipher.(envelopeCipherMetadata); ok {
		if alg == "" || alg == "aead" {
			if mAlg := meta.Algorithm(); mAlg != "" {
				alg = mAlg
			}
		}
		if keyID == "" {
			if activeID, err := meta.ActiveKeyID(encCtx, rec.TenantID); err == nil {
				keyID = activeID
			}
		}
	}
	if alg == "" {
		alg = "aead"
	}
	rec.PayloadEncAlg = alg
	rec.PayloadKeyID = keyID
	return nil
}

func decryptSpanPayloads(ctx context.Context, cipher PayloadCipher, rec *SpanRecord) error {
	if rec == nil || rec.PayloadEncAlg == "" {
		return nil
	}
	if cipher == nil {
		return fmt.Errorf("traces: span %s/%s has encrypted payload (%s) but no PayloadCipher configured",
			rec.TraceID, rec.SpanID, rec.PayloadEncAlg)
	}
	var aadBuf [160]byte
	aad := aadBuf[:0]
	decField := func(name string, field *string) error {
		if *field == "" {
			return nil
		}
		ct, err := base64.StdEncoding.DecodeString(*field)
		if err != nil {
			return fmt.Errorf("traces: decode ciphertext %s: %w", name, err)
		}
		aad = payloadAAD(aad, rec.TenantID, rec.TraceID, rec.SpanID, name)
		pt, err := cipher.Decrypt(ctx, aad, ct)
		if err != nil {
			if errors.Is(err, crypto.ErrKeyRevoked) {
				*field = CryptoShreddedPlaceholder
				return nil
			}
			// Backward-compatible fallback for spans encrypted before tenant_id was
			// prepended to AAD (legacy format: <len(traceID)>:<traceID>:<len(spanID)>:<spanID>:<field>).
			if rec.TenantID == "" {
				aad = legacyPayloadAAD(aad, rec.TraceID, rec.SpanID, name)
				if pt2, err2 := cipher.Decrypt(ctx, aad, ct); err2 == nil {
					*field = string(pt2)
					return nil
				} else if errors.Is(err2, crypto.ErrKeyRevoked) {
					*field = CryptoShreddedPlaceholder
					return nil
				}
			}
			return fmt.Errorf("traces: decrypt %s: %w", name, err)
		}
		*field = string(pt)
		return nil
	}
	if err := decField("input_text", &rec.InputText); err != nil {
		return err
	}
	if err := decField("output_text", &rec.OutputText); err != nil {
		return err
	}
	if err := decField("tool_args_json", &rec.ToolArgsJSON); err != nil {
		return err
	}
	if err := decField("tool_result_text", &rec.ToolResultText); err != nil {
		return err
	}
	if err := decField("error_message", &rec.ErrorMessage); err != nil {
		return err
	}
	if err := decField("attributes_json", &rec.AttributesJSON); err != nil {
		return err
	}
	renameOldPrompt(rec) // the decoder could not read it before
	return nil
}

func decryptSpanField(ctx context.Context, cipher PayloadCipher, tenantID, traceID, spanID, fieldName, encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	if cipher == nil {
		return "", fmt.Errorf("traces: span %s/%s has encrypted %s but no PayloadCipher configured", traceID, spanID, fieldName)
	}
	ct, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("traces: decode ciphertext %s: %w", fieldName, err)
	}
	var aadBuf [160]byte
	aad := payloadAAD(aadBuf[:0], tenantID, traceID, spanID, fieldName)
	pt, err := cipher.Decrypt(ctx, aad, ct)
	if err != nil {
		if errors.Is(err, crypto.ErrKeyRevoked) {
			return CryptoShreddedPlaceholder, nil
		}
		if tenantID == "" {
			aad = legacyPayloadAAD(aadBuf[:0], traceID, spanID, fieldName)
			if pt2, err2 := cipher.Decrypt(ctx, aad, ct); err2 == nil {
				return string(pt2), nil
			} else if errors.Is(err2, crypto.ErrKeyRevoked) {
				return CryptoShreddedPlaceholder, nil
			}
		}
		return "", fmt.Errorf("traces: decrypt %s: %w", fieldName, err)
	}
	return string(pt), nil
}
