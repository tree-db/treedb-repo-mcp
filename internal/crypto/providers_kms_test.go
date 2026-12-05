package crypto

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func randDEK(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, KeySize)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return b
}

func TestVaultTransitKeyProvider_RoundTripAndFailClosed(t *testing.T) {
	var failStatus atomic.Int32
	var delayMs atomic.Int64

	// Mock Vault Transit server using AES-GCM under a test key.
	srvKey := randDEK(t)
	srvAEAD, err := newGCMFromKey(srvKey)
	if err != nil {
		t.Fatalf("newGCMFromKey: %v", err)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d := delayMs.Load(); d > 0 {
			time.Sleep(time.Duration(d) * time.Millisecond)
		}
		if code := failStatus.Load(); code != 0 {
			http.Error(w, `{"errors":["vault unavailable"]}`, int(code))
			return
		}
		if r.Header.Get("X-Vault-Token") != "s.test-vault-token" {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Vault-Namespace") != "tenant-ns" {
			http.Error(w, `{"errors":["missing namespace"]}`, http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]string
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/custom-transit/encrypt/kek-vault-1":
			pt, err := base64.StdEncoding.DecodeString(req["plaintext"])
			if err != nil {
				http.Error(w, "bad plaintext", http.StatusBadRequest)
				return
			}
			ct, err := wrapDEKWithAEAD(srvAEAD, "kek-vault-1", pt)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{
					"ciphertext": "vault:v1:" + base64.StdEncoding.EncodeToString(ct),
				},
			})
		case "/v1/custom-transit/decrypt/kek-vault-1":
			rawCT := strings.TrimPrefix(req["ciphertext"], "vault:v1:")
			ctBytes, err := base64.StdEncoding.DecodeString(rawCT)
			if err != nil {
				http.Error(w, "bad ciphertext", http.StatusBadRequest)
				return
			}
			pt, err := unwrapDEKWithAEAD(srvAEAD, "kek-vault-1", ctBytes)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]string{
					"plaintext": base64.StdEncoding.EncodeToString(pt),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	// Missing credentials/address fail closed.
	if _, err := NewVaultTransitKeyProvider(VaultTransitConfig{Address: ts.URL}); err == nil {
		t.Fatalf("expected error for missing Vault token")
	}
	if _, err := NewVaultTransitKeyProvider(VaultTransitConfig{Token: "tok"}); err == nil {
		t.Fatalf("expected error for missing Vault address")
	}

	prov, err := NewVaultTransitKeyProvider(VaultTransitConfig{
		Address:   ts.URL,
		Mount:     "custom-transit",
		Token:     "s.test-vault-token",
		Namespace: "tenant-ns",
		Timeout:   200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewVaultTransitKeyProvider: %v", err)
	}

	ctx := context.Background()
	dek := randDEK(t)
	wrapped, err := prov.WrapDEK(ctx, "kek-vault-1", dek)
	if err != nil {
		t.Fatalf("Vault WrapDEK: %v", err)
	}
	if !bytes.HasPrefix(wrapped, []byte("vault:v1:")) {
		t.Fatalf("unexpected vault wrapped prefix: %q", string(wrapped))
	}
	unwrapped, err := prov.UnwrapDEK(ctx, "kek-vault-1", wrapped)
	if err != nil {
		t.Fatalf("Vault UnwrapDEK: %v", err)
	}
	if !bytes.Equal(dek, unwrapped) {
		t.Fatalf("Vault round-trip DEK mismatch")
	}

	// Integration with KeyStore + EnvelopeCipher.
	ks, err := OpenKeyStore(filepath.Join(t.TempDir(), "ks.json"), prov, "kek-vault-1")
	if err != nil {
		t.Fatalf("OpenKeyStore: %v", err)
	}
	ec, err := NewEnvelopeCipher(ks, EnvelopeCipherOptions{})
	if err != nil {
		t.Fatalf("NewEnvelopeCipher: %v", err)
	}
	ct, err := ec.Encrypt(ctx, []byte("tenant-v:tr1:sp1:input_text"), []byte("vault-protected-secret"))
	if err != nil {
		t.Fatalf("EnvelopeCipher.Encrypt: %v", err)
	}
	pt, err := ec.Decrypt(ctx, []byte("tenant-v:tr1:sp1:input_text"), ct)
	if err != nil || string(pt) != "vault-protected-secret" {
		t.Fatalf("EnvelopeCipher.Decrypt: pt=%q err=%v", string(pt), err)
	}

	// 5xx fail-closed.
	failStatus.Store(http.StatusInternalServerError)
	if _, err := prov.WrapDEK(ctx, "kek-vault-1", dek); err == nil {
		t.Fatalf("expected Vault WrapDEK to fail closed on 500")
	}
	if _, err := prov.UnwrapDEK(ctx, "kek-vault-1", wrapped); err == nil {
		t.Fatalf("expected Vault UnwrapDEK to fail closed on 500")
	}
	failStatus.Store(0)

	// Timeout fail-closed.
	delayMs.Store(400)
	if _, err := prov.WrapDEK(ctx, "kek-vault-1", dek); err == nil {
		t.Fatalf("expected Vault WrapDEK to fail closed on timeout")
	}
	delayMs.Store(0)
}

func TestGCPKMSKeyProvider_RoundTripAndFailClosed(t *testing.T) {
	var failStatus atomic.Int32
	var delayMs atomic.Int64

	srvKey := randDEK(t)
	srvAEAD, err := newGCMFromKey(srvKey)
	if err != nil {
		t.Fatalf("newGCMFromKey: %v", err)
	}

	keyName := "projects/p1/locations/us/keyRings/r1/cryptoKeys/k1"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d := delayMs.Load(); d > 0 {
			time.Sleep(time.Duration(d) * time.Millisecond)
		}
		if code := failStatus.Load(); code != 0 {
			http.Error(w, `{"error":{"code":503,"message":"kms down"}}`, int(code))
			return
		}
		if r.Header.Get("Authorization") != "Bearer gcp-test-token" {
			http.Error(w, `{"error":{"code":401,"message":"unauthenticated"}}`, http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req map[string]string
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/v1/" + keyName + ":encrypt":
			pt, err := base64.StdEncoding.DecodeString(req["plaintext"])
			if err != nil {
				http.Error(w, "bad plaintext", http.StatusBadRequest)
				return
			}
			ct, err := wrapDEKWithAEAD(srvAEAD, keyName, pt)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"ciphertext": base64.StdEncoding.EncodeToString(ct),
			})
		case "/v1/" + keyName + ":decrypt":
			ctBytes, err := base64.StdEncoding.DecodeString(req["ciphertext"])
			if err != nil {
				http.Error(w, "bad ciphertext", http.StatusBadRequest)
				return
			}
			pt, err := unwrapDEKWithAEAD(srvAEAD, keyName, ctBytes)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"plaintext": base64.StdEncoding.EncodeToString(pt),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	// Missing credentials fail closed.
	if _, err := NewGCPKMSKeyProvider(GCPKMSConfig{Endpoint: ts.URL}); err == nil {
		t.Fatalf("expected error for missing GCP token/token source")
	}

	prov, err := NewGCPKMSKeyProvider(GCPKMSConfig{
		Endpoint: ts.URL,
		Token:    "gcp-test-token",
		Timeout:  200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewGCPKMSKeyProvider: %v", err)
	}

	ctx := context.Background()
	dek := randDEK(t)
	wrapped, err := prov.WrapDEK(ctx, keyName, dek)
	if err != nil {
		t.Fatalf("GCP WrapDEK: %v", err)
	}
	unwrapped, err := prov.UnwrapDEK(ctx, keyName, wrapped)
	if err != nil {
		t.Fatalf("GCP UnwrapDEK: %v", err)
	}
	if !bytes.Equal(dek, unwrapped) {
		t.Fatalf("GCP round-trip DEK mismatch")
	}

	// TokenSource failure fails closed.
	provBadTS, err := NewGCPKMSKeyProvider(GCPKMSConfig{
		Endpoint: ts.URL,
		TokenSource: func(ctx context.Context) (string, error) {
			return "", errors.New("metadata server unreachable")
		},
	})
	if err != nil {
		t.Fatalf("NewGCPKMSKeyProvider(TokenSource): %v", err)
	}
	if _, err := provBadTS.WrapDEK(ctx, keyName, dek); err == nil {
		t.Fatalf("expected TokenSource error to fail closed")
	}

	// 5xx fail-closed.
	failStatus.Store(http.StatusServiceUnavailable)
	if _, err := prov.WrapDEK(ctx, keyName, dek); err == nil {
		t.Fatalf("expected GCP WrapDEK to fail closed on 503")
	}
	if _, err := prov.UnwrapDEK(ctx, keyName, wrapped); err == nil {
		t.Fatalf("expected GCP UnwrapDEK to fail closed on 503")
	}
	failStatus.Store(0)

	// Timeout fail-closed.
	delayMs.Store(400)
	if _, err := prov.UnwrapDEK(ctx, keyName, wrapped); err == nil {
		t.Fatalf("expected GCP UnwrapDEK to fail closed on timeout")
	}
	delayMs.Store(0)
}

func TestAWSKMSKeyProvider_RoundTripSigV4AndFailClosed(t *testing.T) {
	var failStatus atomic.Int32
	var delayMs atomic.Int64

	srvKey := randDEK(t)
	srvAEAD, err := newGCMFromKey(srvKey)
	if err != nil {
		t.Fatalf("newGCMFromKey: %v", err)
	}

	keyARN := "arn:aws:kms:us-east-1:123456789012:key/test-key-id"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d := delayMs.Load(); d > 0 {
			time.Sleep(time.Duration(d) * time.Millisecond)
		}
		if code := failStatus.Load(); code != 0 {
			http.Error(w, `{"__type":"InternalFailure"}`, int(code))
			return
		}
		if r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			http.Error(w, "wrong content-type", http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/") ||
			!strings.Contains(auth, "/us-east-1/kms/aws4_request, SignedHeaders=") ||
			!strings.Contains(auth, ", Signature=") {
			http.Error(w, "invalid sigv4 auth header: "+auth, http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Amz-Date") == "" {
			http.Error(w, "missing X-Amz-Date", http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Amz-Security-Token") != "sess-token-xyz" {
			http.Error(w, "missing session token", http.StatusForbidden)
			return
		}

		body, _ := io.ReadAll(r.Body)
		var req map[string]string
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		switch r.Header.Get("X-Amz-Target") {
		case "TrentService.Encrypt":
			pt, err := base64.StdEncoding.DecodeString(req["Plaintext"])
			if err != nil {
				http.Error(w, "bad Plaintext", http.StatusBadRequest)
				return
			}
			ct, err := wrapDEKWithAEAD(srvAEAD, req["KeyId"], pt)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"KeyId":          req["KeyId"],
				"CiphertextBlob": base64.StdEncoding.EncodeToString(ct),
			})
		case "TrentService.Decrypt":
			ctBytes, err := base64.StdEncoding.DecodeString(req["CiphertextBlob"])
			if err != nil {
				http.Error(w, "bad CiphertextBlob", http.StatusBadRequest)
				return
			}
			pt, err := unwrapDEKWithAEAD(srvAEAD, req["KeyId"], ctBytes)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"KeyId":     req["KeyId"],
				"Plaintext": base64.StdEncoding.EncodeToString(pt),
			})
		default:
			http.Error(w, "unknown target", http.StatusBadRequest)
		}
	}))
	defer ts.Close()

	// Missing region/credentials fail closed.
	if _, err := NewAWSKMSKeyProvider(AWSKMSConfig{Endpoint: ts.URL}); err == nil {
		t.Fatalf("expected error for missing AWS region and credentials")
	}

	prov, err := NewAWSKMSKeyProvider(AWSKMSConfig{
		Region:          "us-east-1",
		Endpoint:        ts.URL,
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		SessionToken:    "sess-token-xyz",
		Timeout:         200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewAWSKMSKeyProvider: %v", err)
	}

	ctx := context.Background()
	dek := randDEK(t)
	wrapped, err := prov.WrapDEK(ctx, keyARN, dek)
	if err != nil {
		t.Fatalf("AWS WrapDEK: %v", err)
	}
	unwrapped, err := prov.UnwrapDEK(ctx, keyARN, wrapped)
	if err != nil {
		t.Fatalf("AWS UnwrapDEK: %v", err)
	}
	if !bytes.Equal(dek, unwrapped) {
		t.Fatalf("AWS round-trip DEK mismatch")
	}

	// 5xx fail-closed.
	failStatus.Store(http.StatusInternalServerError)
	if _, err := prov.WrapDEK(ctx, keyARN, dek); err == nil {
		t.Fatalf("expected AWS WrapDEK to fail closed on 500")
	}
	if _, err := prov.UnwrapDEK(ctx, keyARN, wrapped); err == nil {
		t.Fatalf("expected AWS UnwrapDEK to fail closed on 500")
	}
	failStatus.Store(0)

	// Timeout fail-closed.
	delayMs.Store(400)
	if _, err := prov.WrapDEK(ctx, keyARN, dek); err == nil {
		t.Fatalf("expected AWS WrapDEK to fail closed on timeout")
	}
	delayMs.Store(0)
}
