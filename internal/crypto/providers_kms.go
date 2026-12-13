package crypto

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// DefaultKMSTimeout bounds every external KMS HTTP RPC when callers do not
	// supply an explicit Timeout or HTTPClient.
	DefaultKMSTimeout = 10 * time.Second

	// maxKMSResponseBytes caps KMS HTTP response bodies to prevent unbounded reads.
	maxKMSResponseBytes = 1 << 20 // 1 MiB
)

func kmsHTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = DefaultKMSTimeout
	}
	if base != nil {
		cp := *base
		if cp.Timeout <= 0 {
			cp.Timeout = timeout
		}
		return &cp
	}
	return &http.Client{Timeout: timeout}
}

func readBoundedBody(r io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, maxKMSResponseBytes))
}

func validateWrapInput(kekID string, dek []byte) error {
	if strings.TrimSpace(kekID) == "" {
		return fmt.Errorf("%w: empty kek_id", ErrInvalidKey)
	}
	if len(dek) != KeySize {
		return fmt.Errorf("%w: DEK length %d != %d", ErrInvalidKey, len(dek), KeySize)
	}
	return nil
}

func validateUnwrapInput(kekID string, wrappedDEK []byte) error {
	if strings.TrimSpace(kekID) == "" {
		return fmt.Errorf("%w: empty kek_id", ErrInvalidKey)
	}
	if len(wrappedDEK) == 0 {
		return fmt.Errorf("%w: empty wrapped DEK", ErrInvalidCiphertext)
	}
	return nil
}

// -----------------------------------------------------------------------------
// HashiCorp Vault Transit Engine KeyProvider
// -----------------------------------------------------------------------------

// VaultTransitConfig configures VaultTransitKeyProvider.
type VaultTransitConfig struct {
	Address    string        // e.g. "https://vault.example.com:8200" (or VAULT_ADDR)
	Mount      string        // default "transit"
	Token      string        // Vault token (or loaded from TokenEnv / VAULT_TOKEN)
	TokenEnv   string        // optional env var holding Vault token
	Namespace  string        // optional X-Vault-Namespace header
	HTTPClient *http.Client  // optional custom HTTP client (e.g. TLS/mTLS transport)
	Timeout    time.Duration // default DefaultKMSTimeout (10s)
}

// VaultTransitKeyProvider wraps and unwraps DEKs via HashiCorp Vault's Transit
// secrets engine HTTP API (/v1/<mount>/encrypt/<key> and /decrypt/<key>).
type VaultTransitKeyProvider struct {
	address   string
	mount     string
	token     string
	namespace string
	client    *http.Client
}

// NewVaultTransitKeyProvider validates cfg and constructs a fail-closed Vault
// Transit KeyProvider.
func NewVaultTransitKeyProvider(cfg VaultTransitConfig) (*VaultTransitKeyProvider, error) {
	addr := strings.TrimSpace(cfg.Address)
	if addr == "" {
		addr = strings.TrimSpace(os.Getenv("VAULT_ADDR"))
	}
	addr = strings.TrimRight(addr, "/")
	if addr == "" {
		return nil, fmt.Errorf("%w: vault address is required", ErrInvalidKey)
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" && strings.TrimSpace(cfg.TokenEnv) != "" {
		token = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.TokenEnv)))
	}
	if token == "" {
		return nil, fmt.Errorf("%w: vault token is required", ErrInvalidKey)
	}
	mount := strings.Trim(strings.TrimSpace(cfg.Mount), "/")
	if mount == "" {
		mount = "transit"
	}
	return &VaultTransitKeyProvider{
		address:   addr,
		mount:     mount,
		token:     token,
		namespace: strings.TrimSpace(cfg.Namespace),
		client:    kmsHTTPClient(cfg.HTTPClient, cfg.Timeout),
	}, nil
}

func (p *VaultTransitKeyProvider) doJSON(ctx context.Context, path string, payload any) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("crypto/vault: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.address+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("crypto/vault: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vault-Token", p.token)
	if p.namespace != "" {
		req.Header.Set("X-Vault-Namespace", p.namespace)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("crypto/vault: request %s failed: %w", path, err)
	}
	defer resp.Body.Close()
	respBody, err := readBoundedBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("crypto/vault: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("crypto/vault: %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

func (p *VaultTransitKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	if err := validateWrapInput(kekID, dek); err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/v1/%s/encrypt/%s", p.mount, url.PathEscape(strings.TrimSpace(kekID)))
	respBody, err := p.doJSON(ctx, path, struct {
		Plaintext string `json:"plaintext"`
	}{
		Plaintext: base64.StdEncoding.EncodeToString(dek),
	})
	if err != nil {
		return nil, err
	}
	ct, err := jsonparser.GetString(respBody, "data", "ciphertext")
	if err != nil || strings.TrimSpace(ct) == "" {
		return nil, fmt.Errorf("crypto/vault: missing data.ciphertext in encrypt response: %v", err)
	}
	return []byte(ct), nil
}

func (p *VaultTransitKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	if err := validateUnwrapInput(kekID, wrappedDEK); err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/v1/%s/decrypt/%s", p.mount, url.PathEscape(strings.TrimSpace(kekID)))
	respBody, err := p.doJSON(ctx, path, struct {
		Ciphertext string `json:"ciphertext"`
	}{
		Ciphertext: string(wrappedDEK),
	})
	if err != nil {
		return nil, err
	}
	ptB64, err := jsonparser.GetString(respBody, "data", "plaintext")
	if err != nil || strings.TrimSpace(ptB64) == "" {
		return nil, fmt.Errorf("crypto/vault: missing data.plaintext in decrypt response: %v", err)
	}
	dek, err := base64.StdEncoding.DecodeString(ptB64)
	if err != nil {
		return nil, fmt.Errorf("crypto/vault: decode plaintext DEK: %w", err)
	}
	if len(dek) != KeySize {
		zeroBytes(dek)
		return nil, fmt.Errorf("%w: vault unwrapped DEK length %d != %d", ErrInvalidKey, len(dek), KeySize)
	}
	return dek, nil
}

// -----------------------------------------------------------------------------
// Google Cloud KMS REST KeyProvider
// -----------------------------------------------------------------------------

// GCPKMSConfig configures GCPKMSKeyProvider.
type GCPKMSConfig struct {
	Endpoint    string                                    // default "https://cloudkms.googleapis.com"
	Token       string                                    // static OAuth2 bearer token
	TokenEnv    string                                    // optional env var holding bearer token
	TokenSource func(ctx context.Context) (string, error) // optional dynamic token provider
	HTTPClient  *http.Client                              // optional custom HTTP client
	Timeout     time.Duration                             // default DefaultKMSTimeout (10s)
}

// GCPKMSKeyProvider wraps and unwraps DEKs via Google Cloud KMS REST API
// (/v1/<keyName>:encrypt and /v1/<keyName>:decrypt).
type GCPKMSKeyProvider struct {
	endpoint    string
	token       string
	tokenSource func(ctx context.Context) (string, error)
	client      *http.Client
}

// NewGCPKMSKeyProvider validates cfg and constructs a fail-closed GCP KMS
// KeyProvider.
func NewGCPKMSKeyProvider(cfg GCPKMSConfig) (*GCPKMSKeyProvider, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = "https://cloudkms.googleapis.com"
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" && strings.TrimSpace(cfg.TokenEnv) != "" {
		token = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.TokenEnv)))
	}
	if token == "" && cfg.TokenSource == nil {
		return nil, fmt.Errorf("%w: gcp kms bearer token or token_source is required", ErrInvalidKey)
	}
	return &GCPKMSKeyProvider{
		endpoint:    endpoint,
		token:       token,
		tokenSource: cfg.TokenSource,
		client:      kmsHTTPClient(cfg.HTTPClient, cfg.Timeout),
	}, nil
}

func (p *GCPKMSKeyProvider) bearerToken(ctx context.Context) (string, error) {
	if p.tokenSource != nil {
		tok, err := p.tokenSource(ctx)
		if err != nil {
			return "", fmt.Errorf("crypto/gcp-kms: fetch bearer token: %w", err)
		}
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return "", fmt.Errorf("%w: gcp kms token_source returned empty token", ErrInvalidKey)
		}
		return tok, nil
	}
	return p.token, nil
}

func (p *GCPKMSKeyProvider) doJSON(ctx context.Context, path string, payload any) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tok, err := p.bearerToken(ctx)
	if err != nil {
		return nil, err
	}
	body, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("crypto/gcp-kms: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("crypto/gcp-kms: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("crypto/gcp-kms: request %s failed: %w", path, err)
	}
	defer resp.Body.Close()
	respBody, err := readBoundedBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("crypto/gcp-kms: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("crypto/gcp-kms: %s returned HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

func (p *GCPKMSKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	if err := validateWrapInput(kekID, dek); err != nil {
		return nil, err
	}
	keyName := strings.TrimPrefix(strings.TrimSpace(kekID), "/")
	path := "/v1/" + keyName + ":encrypt"
	respBody, err := p.doJSON(ctx, path, struct {
		Plaintext string `json:"plaintext"`
	}{
		Plaintext: base64.StdEncoding.EncodeToString(dek),
	})
	if err != nil {
		return nil, err
	}
	ctB64, err := jsonparser.GetString(respBody, "ciphertext")
	if err != nil || strings.TrimSpace(ctB64) == "" {
		return nil, fmt.Errorf("crypto/gcp-kms: missing ciphertext in encrypt response: %v", err)
	}
	ct, err := base64.StdEncoding.DecodeString(ctB64)
	if err != nil {
		return nil, fmt.Errorf("crypto/gcp-kms: decode ciphertext: %w", err)
	}
	return ct, nil
}

func (p *GCPKMSKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	if err := validateUnwrapInput(kekID, wrappedDEK); err != nil {
		return nil, err
	}
	keyName := strings.TrimPrefix(strings.TrimSpace(kekID), "/")
	path := "/v1/" + keyName + ":decrypt"
	respBody, err := p.doJSON(ctx, path, struct {
		Ciphertext string `json:"ciphertext"`
	}{
		Ciphertext: base64.StdEncoding.EncodeToString(wrappedDEK),
	})
	if err != nil {
		return nil, err
	}
	ptB64, err := jsonparser.GetString(respBody, "plaintext")
	if err != nil || strings.TrimSpace(ptB64) == "" {
		return nil, fmt.Errorf("crypto/gcp-kms: missing plaintext in decrypt response: %v", err)
	}
	dek, err := base64.StdEncoding.DecodeString(ptB64)
	if err != nil {
		return nil, fmt.Errorf("crypto/gcp-kms: decode plaintext DEK: %w", err)
	}
	if len(dek) != KeySize {
		zeroBytes(dek)
		return nil, fmt.Errorf("%w: gcp kms unwrapped DEK length %d != %d", ErrInvalidKey, len(dek), KeySize)
	}
	return dek, nil
}

// -----------------------------------------------------------------------------
// AWS KMS JSON-RPC 1.1 KeyProvider (with built-in SigV4 signing)
// -----------------------------------------------------------------------------

// AWSKMSConfig configures AWSKMSKeyProvider.
type AWSKMSConfig struct {
	Region          string // e.g. "us-east-1" (falls back to AWS_REGION)
	Endpoint        string // optional override (default https://kms.<region>.amazonaws.com)
	AccessKeyID     string // falls back to AWS_ACCESS_KEY_ID when Signer is nil
	SecretAccessKey string // falls back to AWS_SECRET_ACCESS_KEY when Signer is nil
	SessionToken    string // optional STS session token (falls back to AWS_SESSION_TOKEN)
	Signer          func(req *http.Request, body []byte, now time.Time) error
	HTTPClient      *http.Client
	Timeout         time.Duration // default DefaultKMSTimeout (10s)
}

// AWSKMSKeyProvider wraps and unwraps DEKs via AWS KMS JSON-RPC 1.1
// (TrentService.Encrypt and TrentService.Decrypt) signed with AWS SigV4.
type AWSKMSKeyProvider struct {
	region          string
	endpoint        string
	accessKeyID     string
	secretAccessKey string
	sessionToken    string
	signer          func(req *http.Request, body []byte, now time.Time) error
	client          *http.Client
}

// NewAWSKMSKeyProvider validates cfg and constructs a fail-closed AWS KMS
// KeyProvider.
func NewAWSKMSKeyProvider(cfg AWSKMSConfig) (*AWSKMSKeyProvider, error) {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		if region == "" {
			return nil, fmt.Errorf("%w: aws kms region is required", ErrInvalidKey)
		}
		endpoint = fmt.Sprintf("https://kms.%s.amazonaws.com", region)
	}
	if cfg.Signer == nil {
		if region == "" {
			return nil, fmt.Errorf("%w: aws kms region is required for SigV4 signing", ErrInvalidKey)
		}
		ak := strings.TrimSpace(cfg.AccessKeyID)
		sk := strings.TrimSpace(cfg.SecretAccessKey)
		st := strings.TrimSpace(cfg.SessionToken)
		if ak == "" {
			ak = strings.TrimSpace(os.Getenv("AWS_ACCESS_KEY_ID"))
		}
		if sk == "" {
			sk = strings.TrimSpace(os.Getenv("AWS_SECRET_ACCESS_KEY"))
		}
		if st == "" {
			st = strings.TrimSpace(os.Getenv("AWS_SESSION_TOKEN"))
		}
		if ak == "" || sk == "" {
			return nil, fmt.Errorf("%w: aws kms credentials (access_key_id and secret_access_key) or custom Signer are required", ErrInvalidKey)
		}
		return &AWSKMSKeyProvider{
			region:          region,
			endpoint:        endpoint,
			accessKeyID:     ak,
			secretAccessKey: sk,
			sessionToken:    st,
			client:          kmsHTTPClient(cfg.HTTPClient, cfg.Timeout),
		}, nil
	}
	return &AWSKMSKeyProvider{
		region:   region,
		endpoint: endpoint,
		signer:   cfg.Signer,
		client:   kmsHTTPClient(cfg.HTTPClient, cfg.Timeout),
	}, nil
}

func (p *AWSKMSKeyProvider) doRPC(ctx context.Context, target string, payload any) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := jsoncodec.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("crypto/aws-kms: marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("crypto/aws-kms: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", target)

	now := time.Now().UTC()
	if p.signer != nil {
		if err := p.signer(req, body, now); err != nil {
			return nil, fmt.Errorf("crypto/aws-kms: sign request: %w", err)
		}
	} else {
		if err := signAWSV4(req, body, now, p.region, "kms", p.accessKeyID, p.secretAccessKey, p.sessionToken); err != nil {
			return nil, fmt.Errorf("crypto/aws-kms: sigv4 sign: %w", err)
		}
	}

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("crypto/aws-kms: %s failed: %w", target, err)
	}
	defer resp.Body.Close()
	respBody, err := readBoundedBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("crypto/aws-kms: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("crypto/aws-kms: %s returned HTTP %d: %s", target, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

func (p *AWSKMSKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	if err := validateWrapInput(kekID, dek); err != nil {
		return nil, err
	}
	respBody, err := p.doRPC(ctx, "TrentService.Encrypt", struct {
		KeyID     string `json:"KeyId"`
		Plaintext string `json:"Plaintext"`
	}{
		KeyID:     strings.TrimSpace(kekID),
		Plaintext: base64.StdEncoding.EncodeToString(dek),
	})
	if err != nil {
		return nil, err
	}
	ctB64, err := jsonparser.GetString(respBody, "CiphertextBlob")
	if err != nil || strings.TrimSpace(ctB64) == "" {
		return nil, fmt.Errorf("crypto/aws-kms: missing CiphertextBlob in Encrypt response: %v", err)
	}
	ct, err := base64.StdEncoding.DecodeString(ctB64)
	if err != nil {
		return nil, fmt.Errorf("crypto/aws-kms: decode CiphertextBlob: %w", err)
	}
	return ct, nil
}

func (p *AWSKMSKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	if err := validateUnwrapInput(kekID, wrappedDEK); err != nil {
		return nil, err
	}
	respBody, err := p.doRPC(ctx, "TrentService.Decrypt", struct {
		KeyID          string `json:"KeyId"`
		CiphertextBlob string `json:"CiphertextBlob"`
	}{
		KeyID:          strings.TrimSpace(kekID),
		CiphertextBlob: base64.StdEncoding.EncodeToString(wrappedDEK),
	})
	if err != nil {
		return nil, err
	}
	ptB64, err := jsonparser.GetString(respBody, "Plaintext")
	if err != nil || strings.TrimSpace(ptB64) == "" {
		return nil, fmt.Errorf("crypto/aws-kms: missing Plaintext in Decrypt response: %v", err)
	}
	dek, err := base64.StdEncoding.DecodeString(ptB64)
	if err != nil {
		return nil, fmt.Errorf("crypto/aws-kms: decode Plaintext DEK: %w", err)
	}
	if len(dek) != KeySize {
		zeroBytes(dek)
		return nil, fmt.Errorf("%w: aws kms unwrapped DEK length %d != %d", ErrInvalidKey, len(dek), KeySize)
	}
	return dek, nil
}

// signAWSV4 signs req using AWS Signature Version 4 (AWS4-HMAC-SHA256) with
// zero external dependencies.
func signAWSV4(req *http.Request, payload []byte, now time.Time, region, service, accessKeyID, secretAccessKey, sessionToken string) error {
	if req == nil || req.URL == nil {
		return errors.New("nil request or URL")
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	dateStamp := now.UTC().Format("20060102")
	payloadHashSum := sha256.Sum256(payload)
	payloadHash := hex.EncodeToString(payloadHashSum[:])

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Header.Set("X-Amz-Date", amzDate)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}

	headersToSign := map[string]string{
		"content-type": strings.TrimSpace(req.Header.Get("Content-Type")),
		"host":         host,
		"x-amz-date":   amzDate,
		"x-amz-target": strings.TrimSpace(req.Header.Get("X-Amz-Target")),
	}
	if sessionToken != "" {
		headersToSign["x-amz-security-token"] = sessionToken
	}

	names := make([]string, 0, len(headersToSign))
	for k := range headersToSign {
		names = append(names, k)
	}
	sort.Strings(names)

	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(headersToSign[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(names, ";")

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		req.URL.RawQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	credentialScope := fmt.Sprintf("%s/%s/%s/aws4_request", dateStamp, region, service)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		hex.EncodeToString(crSum[:]),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretAccessKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKeyID, credentialScope, signedHeaders, signature)
	req.Header.Set("Authorization", authHeader)
	return nil
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}
