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
	"errors"
	"fmt"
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

func TestAppTokenProvider_BotLogin(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet || r.URL.Path != "/app" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"slug":"TreeDB-Reviewer"}`))
	}))
	defer srv.Close()

	t.Setenv("TEST_GH_APP_KEY_BOT", string(pemBytes))
	prov, err := NewAppTokenProvider(AppTokenConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKeyEnv:  "TEST_GH_APP_KEY_BOT",
		APIBase:        srv.URL,
	})
	if err != nil {
		t.Fatalf("NewAppTokenProvider: %v", err)
	}
	got, err := prov.BotLogin(context.Background())
	if err != nil {
		t.Fatalf("BotLogin: %v", err)
	}
	if got != "treedb-reviewer[bot]" {
		t.Fatalf("got BotLogin=%q, want treedb-reviewer[bot]", got)
	}
	// Cached on second call
	got2, err := prov.BotLogin(context.Background())
	if err != nil || got2 != got || calls != 1 {
		t.Fatalf("expected cached BotLogin with 1 call, got (%q, %v, calls=%d)", got2, err, calls)
	}
}

func TestAppTokenProvider_InvalidateTokenAndTypedExchangeError(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(priv),
	})

	var (
		mode  int // 0=ok mint, 1=404 permanent, 2=503 transient
		calls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch mode {
		case 1:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Installation not found"}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"Service unavailable"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(fmt.Sprintf(`{"token":"tok-%d","expires_at":"2099-01-01T00:00:00Z"}`, calls)))
		}
	}))
	defer srv.Close()

	t.Setenv("TEST_GH_APP_KEY_INV", string(pemBytes))
	prov, err := NewAppTokenProvider(AppTokenConfig{
		AppID:          12345,
		InstallationID: 67890,
		PrivateKeyEnv:  "TEST_GH_APP_KEY_INV",
		APIBase:        srv.URL,
	})
	if err != nil {
		t.Fatalf("NewAppTokenProvider: %v", err)
	}
	tok1, err := prov.Token(context.Background())
	if err != nil || tok1 != "tok-1" {
		t.Fatalf("Token(1) = (%q, %v), want (tok-1, nil)", tok1, err)
	}
	// Invalidating a different token must NOT evict tok-1.
	prov.InvalidateToken("tok-other")
	tok1b, err := prov.Token(context.Background())
	if err != nil || tok1b != "tok-1" || calls != 1 {
		t.Fatalf("Token(cached) = (%q, %v, calls=%d), want tok-1/1", tok1b, err, calls)
	}
	// Invalidating tok-1 forces a fresh mint.
	prov.InvalidateToken("tok-1")
	tok2, err := prov.Token(context.Background())
	if err != nil || tok2 != "tok-2" || calls != 2 {
		t.Fatalf("Token(refreshed) = (%q, %v, calls=%d), want tok-2/2", tok2, err, calls)
	}

	// Permanent 404 token exchange error -> TokenExchangeError with IsTransient() == false.
	prov.InvalidateToken("tok-2")
	mode = 1
	_, err404 := prov.Token(context.Background())
	var tex404 *TokenExchangeError
	if !errors.As(err404, &tex404) || tex404.StatusCode != http.StatusNotFound || tex404.IsTransient() {
		t.Fatalf("expected non-transient 404 TokenExchangeError, got %T %v", err404, err404)
	}

	// Transient 503 token exchange error -> TokenExchangeError with IsTransient() == true.
	mode = 2
	_, err503 := prov.Token(context.Background())
	var tex503 *TokenExchangeError
	if !errors.As(err503, &tex503) || tex503.StatusCode != http.StatusServiceUnavailable || !tex503.IsTransient() {
		t.Fatalf("expected transient 503 TokenExchangeError, got %T %v", err503, err503)
	}
}
