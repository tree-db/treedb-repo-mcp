package githubauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAppTokenProvider_SignCacheRefreshAndPKCS8(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal pkcs8: %v", err)
	}
	pemPath := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(pemPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8Bytes}), 0o600); err != nil {
		t.Fatalf("write pem: %v", err)
	}

	now := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	var exchanges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/98765/access_tokens" {
			http.NotFound(w, r)
			return
		}
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		parts := strings.Split(auth, ".")
		if len(parts) != 3 {
			http.Error(w, "bad jwt", http.StatusUnauthorized)
			return
		}
		sig, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			http.Error(w, "bad sig b64", http.StatusUnauthorized)
			return
		}
		digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
		if err := rsa.VerifyPKCS1v15(&priv.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
			http.Error(w, "invalid jwt signature", http.StatusUnauthorized)
			return
		}
		n := exchanges.Add(1)
		resp, _ := json.Marshal(map[string]string{
			"token":      "ghs_test_token_" + string(rune('0'+n)),
			"expires_at": now.Add(60 * time.Minute).Format(time.RFC3339),
		})
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(resp)
	}))
	defer srv.Close()

	prov, err := NewAppTokenProvider(AppTokenConfig{
		AppID:          12345,
		InstallationID: 98765,
		PrivateKeyFile: pemPath,
		APIBase:        srv.URL,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAppTokenProvider: %v", err)
	}
	prov.nowFn = func() time.Time { return now }

	// Concurrent callers should trigger exactly 1 exchange.
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := range tokens {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, err := prov.Token(context.Background())
			if err != nil {
				t.Errorf("Token(%d): %v", idx, err)
				return
			}
			tokens[idx] = tok
		}(i)
	}
	wg.Wait()
	if exchanges.Load() != 1 {
		t.Fatalf("expected 1 exchange under concurrency, got %d", exchanges.Load())
	}
	for i, tok := range tokens {
		if tok != "ghs_test_token_1" {
			t.Fatalf("tokens[%d] = %q, want ghs_test_token_1", i, tok)
		}
	}

	// Advance 51m (inside 10m refreshSkew) -> triggers proactive refresh.
	now = now.Add(51 * time.Minute)
	tok2, err := prov.Token(context.Background())
	if err != nil || tok2 != "ghs_test_token_2" || exchanges.Load() != 2 {
		t.Fatalf("expected proactive refresh to ghs_test_token_2 (exchanges=2), got tok=%q exchanges=%d err=%v", tok2, exchanges.Load(), err)
	}
}
