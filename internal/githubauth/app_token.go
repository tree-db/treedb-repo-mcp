package githubauth

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultGitHubAPIBase is the default GitHub REST API origin for App token exchange.
	DefaultGitHubAPIBase = "https://api.github.com"

	defaultRefreshSkew = 10 * time.Minute
	defaultHTTPTimeout = 20 * time.Second
	maxTokenRespBytes  = 1 << 20 // 1 MiB
)

// ParseRSAPrivateKeyPEM parses a PEM-encoded PKCS#1 or PKCS#8 RSA private key.
func ParseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("githubauth: no PEM block found in private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("githubauth: parse RSA private key (PKCS#1/PKCS#8): %w", err)
	}
	rsaKey, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("githubauth: private key is %T, want *rsa.PrivateKey", parsed)
	}
	return rsaKey, nil
}

// SignAppJWT signs a short-lived RS256 GitHub App JWT (iat=now-60s, exp=now+9m).
func SignAppJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	if appID <= 0 {
		return "", errors.New("githubauth: app_id must be > 0")
	}
	if key == nil {
		return "", errors.New("githubauth: private key is nil")
	}
	headerJSON := `{"alg":"RS256","typ":"JWT"}`
	payload, err := jsoncodec.Marshal(struct {
		IAT int64  `json:"iat"`
		EXP int64  `json:"exp"`
		ISS string `json:"iss"`
	}{
		IAT: now.Add(-60 * time.Second).Unix(),
		EXP: now.Add(9 * time.Minute).Unix(),
		ISS: strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	signingInput := enc.EncodeToString([]byte(headerJSON)) + "." + enc.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("githubauth: sign JWT: %w", err)
	}
	return signingInput + "." + enc.EncodeToString(sig), nil
}

// AppTokenConfig configures an AppTokenProvider.
type AppTokenConfig struct {
	AppID          int64
	InstallationID int64
	PrivateKey     *rsa.PrivateKey
	PrivateKeyFile string
	PrivateKeyEnv  string
	APIBase        string
	HTTPClient     *http.Client
}

// TokenExchangeError reports a non-2xx HTTP response from GitHub App auth
// endpoints (installation token exchange or GET /app) while preserving status
// and rate-limit metadata.
type TokenExchangeError struct {
	Endpoint       string
	StatusCode     int
	RateLimited    bool
	RetryAfter     string
	RateLimitReset string
	Body           string
}

func (e *TokenExchangeError) Error() string {
	if e == nil {
		return ""
	}
	op := strings.TrimSpace(e.Endpoint)
	if op == "" {
		op = "installation token exchange"
	}
	return fmt.Sprintf("githubauth: %s returned HTTP %d: %s", op, e.StatusCode, e.Body)
}

// IsTransient reports whether the token exchange error is temporary (5xx, 429,
// 408, or rate-limited 403) rather than a permanent credential/installation error.
func (e *TokenExchangeError) IsTransient() bool {
	if e == nil {
		return false
	}
	return e.RateLimited ||
		e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode >= 500
}

// AppTokenProvider mints and caches GitHub App installation access tokens with
// proactive refresh before expiry and serialized refresh concurrency.
type AppTokenProvider struct {
	appID          int64
	installationID int64
	key            *rsa.PrivateKey
	apiBase        string
	httpClient     *http.Client
	refreshSkew    time.Duration
	nowFn          func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
	cachedBot string
}

// NewAppTokenProvider validates cfg, loads/parses the RSA private key if needed,
// and returns a ready-to-use AppTokenProvider.
func NewAppTokenProvider(cfg AppTokenConfig) (*AppTokenProvider, error) {
	if cfg.AppID <= 0 {
		return nil, errors.New("githubauth: app_id must be > 0")
	}
	if cfg.InstallationID <= 0 {
		return nil, errors.New("githubauth: installation_id must be > 0")
	}
	key := cfg.PrivateKey
	if key == nil {
		var pemBytes []byte
		switch {
		case strings.TrimSpace(cfg.PrivateKeyFile) != "":
			var err error
			pemBytes, err = os.ReadFile(strings.TrimSpace(cfg.PrivateKeyFile))
			if err != nil {
				return nil, fmt.Errorf("githubauth: read private_key_file: %w", err)
			}
		case strings.TrimSpace(cfg.PrivateKeyEnv) != "":
			val := strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.PrivateKeyEnv)))
			if val == "" {
				return nil, fmt.Errorf("githubauth: env %s is empty", strings.TrimSpace(cfg.PrivateKeyEnv))
			}
			pemBytes = []byte(strings.ReplaceAll(val, `\n`, "\n"))
		default:
			return nil, errors.New("githubauth: private_key_file or private_key_env is required")
		}
		var err error
		key, err = ParseRSAPrivateKeyPEM(pemBytes)
		if err != nil {
			return nil, err
		}
	}
	apiBase := strings.TrimRight(strings.TrimSpace(cfg.APIBase), "/")
	if apiBase == "" {
		apiBase = DefaultGitHubAPIBase
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &AppTokenProvider{
		appID:          cfg.AppID,
		installationID: cfg.InstallationID,
		key:            key,
		apiBase:        apiBase,
		httpClient:     client,
		refreshSkew:    defaultRefreshSkew,
	}, nil
}

func (p *AppTokenProvider) now() time.Time {
	if p != nil && p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now().UTC()
}

// Token returns a valid installation access token, minting or refreshing it
// automatically when absent or within refreshSkew of expiry.
func (p *AppTokenProvider) Token(ctx context.Context) (string, error) {
	if p == nil {
		return "", errors.New("githubauth: nil AppTokenProvider")
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" && now.Add(p.refreshSkew).Before(p.expiresAt) {
		return p.token, nil
	}

	jwtToken, err := SignAppJWT(p.appID, p.key, now)
	if err != nil {
		return "", err
	}
	endpoint := fmt.Sprintf("%s/app/installations/%d/access_tokens", p.apiBase, p.installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader([]byte(`{}`)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "treedb-repo-mcp-githubauth")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("githubauth: exchange installation token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenRespBytes))
	if err != nil {
		return "", fmt.Errorf("githubauth: read token response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		trimmedBody := strings.TrimSpace(string(body))
		lowerBody := strings.ToLower(trimmedBody)
		retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && (strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
				retryAfter != "" ||
				strings.Contains(lowerBody, "rate limit") ||
				strings.Contains(lowerBody, "abuse detection")))
		var rateLimitReset string
		if rateLimited {
			rateLimitReset = strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset"))
		}
		return "", &TokenExchangeError{
			StatusCode:     resp.StatusCode,
			RateLimited:    rateLimited,
			RetryAfter:     retryAfter,
			RateLimitReset: rateLimitReset,
			Body:           trimmedBody,
		}
	}
	var parsed struct {
		Token     string
		ExpiresAt string
	}
	var scratch []byte
	if err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "token":
			parsed.Token, fErr = jsoncodec.String(val, dt, &scratch)
		case "expires_at":
			parsed.ExpiresAt, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	}); err != nil {
		return "", fmt.Errorf("githubauth: decode token response: %w", err)
	}
	if strings.TrimSpace(parsed.Token) == "" {
		return "", errors.New("githubauth: installation token response missing token")
	}
	exp := now.Add(55 * time.Minute)
	if parsed.ExpiresAt != "" {
		if t, err := time.Parse(time.RFC3339, parsed.ExpiresAt); err == nil {
			exp = t.UTC()
		}
	}
	p.token = strings.TrimSpace(parsed.Token)
	p.expiresAt = exp
	return p.token, nil
}

// InvalidateToken clears the cached installation access token only when it
// still equals rejected, so a concurrently refreshed token is never evicted.
func (p *AppTokenProvider) InvalidateToken(rejected string) {
	if p == nil {
		return
	}
	rejected = strings.TrimSpace(rejected)
	if rejected == "" {
		return
	}
	p.mu.Lock()
	if p.token == rejected {
		p.token = ""
		p.expiresAt = time.Time{}
	}
	p.mu.Unlock()
}

// BotLogin resolves and caches the GitHub App's bot login ("<slug>[bot]") by
// calling GET /app authenticated with an App JWT.
func (p *AppTokenProvider) BotLogin(ctx context.Context) (string, error) {
	if p == nil {
		return "", errors.New("githubauth: nil AppTokenProvider")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cachedBot != "" {
		return p.cachedBot, nil
	}
	now := time.Now().UTC()
	if p.nowFn != nil {
		now = p.nowFn().UTC()
	}
	jwtToken, err := SignAppJWT(p.appID, p.key, now)
	if err != nil {
		return "", err
	}
	endpoint := p.apiBase + "/app"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("githubauth: build /app request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+jwtToken)
	req.Header.Set("User-Agent", "treedb-repo-mcp")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("githubauth: GET /app: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("githubauth: read /app response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		trimmedBody := strings.TrimSpace(string(body))
		lowerBody := strings.ToLower(trimmedBody)
		retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
		rateLimited := resp.StatusCode == http.StatusTooManyRequests ||
			(resp.StatusCode == http.StatusForbidden && (strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" ||
				retryAfter != "" ||
				strings.Contains(lowerBody, "rate limit") ||
				strings.Contains(lowerBody, "abuse detection")))
		var rateLimitReset string
		if rateLimited {
			rateLimitReset = strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset"))
		}
		return "", &TokenExchangeError{
			Endpoint:       "GET /app",
			StatusCode:     resp.StatusCode,
			RateLimited:    rateLimited,
			RetryAfter:     retryAfter,
			RateLimitReset: rateLimitReset,
			Body:           trimmedBody,
		}
	}
	var slug string
	var scratch []byte
	if err := jsoncodec.DecodeObject(body, func(key, val []byte, dt jsonparser.ValueType) error {
		if string(key) == "slug" {
			var fErr error
			slug, fErr = jsoncodec.String(val, dt, &scratch)
			return fErr
		}
		return nil
	}); err != nil {
		return "", fmt.Errorf("githubauth: decode /app response: %w", err)
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return "", errors.New("githubauth: GET /app response missing slug")
	}
	p.cachedBot = slug + "[bot]"
	return p.cachedBot, nil
}
