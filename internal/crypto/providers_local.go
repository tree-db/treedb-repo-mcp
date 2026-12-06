package crypto

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

// KeySize is the required symmetric key length in bytes (AES-256).
const KeySize = 32

// NonceSize is the AES-GCM standard nonce size in bytes.
const NonceSize = 12

var (
	// ErrInvalidKey is returned when a KEK or DEK is missing, malformed, or wrong length.
	ErrInvalidKey = errors.New("crypto: invalid key")
	// ErrKeyNotFound is returned when a requested KEK or DEK ID does not exist.
	ErrKeyNotFound = errors.New("crypto: key not found")
	// ErrKeyRevoked is returned when a DEK has been revoked (crypto-shredded).
	ErrKeyRevoked = errors.New("crypto: data encryption key revoked")
	// ErrInvalidCiphertext is returned when ciphertext framing or header is malformed.
	ErrInvalidCiphertext = errors.New("crypto: invalid ciphertext")
	// ErrDecryptFailed is returned when AEAD authentication fails.
	ErrDecryptFailed = errors.New("crypto: authentication failed")
)

// KeyProvider wraps and unwraps per-tenant Data Encryption Keys (DEKs) using a
// Key Encryption Key (KEK) identified by kekID.
type KeyProvider interface {
	WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error)
	UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error)
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// parseKeyMaterial decodes a 32-byte key from raw binary (exact 32 bytes),
// 64-character hex, or standard/raw base64.
func parseKeyMaterial(raw []byte, allowRawBinary bool) ([]byte, error) {
	if allowRawBinary && len(raw) == KeySize {
		out := make([]byte, KeySize)
		copy(out, raw)
		return out, nil
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return nil, fmt.Errorf("%w: empty key material", ErrInvalidKey)
	}
	if len(s) == KeySize*2 {
		if b, err := hex.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%w: expected 32-byte key (hex or base64)", ErrInvalidKey)
}

func wrapDEKWithAEAD(aead cipher.AEAD, kekID string, dek []byte) ([]byte, error) {
	if len(dek) != KeySize {
		return nil, fmt.Errorf("%w: DEK length %d != %d", ErrInvalidKey, len(dek), KeySize)
	}
	if strings.TrimSpace(kekID) == "" {
		return nil, fmt.Errorf("%w: empty kek_id", ErrInvalidKey)
	}
	out := make([]byte, NonceSize, NonceSize+len(dek)+aead.Overhead())
	if _, err := io.ReadFull(rand.Reader, out); err != nil {
		return nil, fmt.Errorf("crypto: generate wrap nonce: %w", err)
	}
	out = aead.Seal(out, out[:NonceSize], dek, []byte(kekID))
	return out, nil
}

func unwrapDEKWithAEAD(aead cipher.AEAD, kekID string, wrappedDEK []byte) ([]byte, error) {
	if strings.TrimSpace(kekID) == "" {
		return nil, fmt.Errorf("%w: empty kek_id", ErrInvalidKey)
	}
	if len(wrappedDEK) < NonceSize+aead.Overhead()+1 {
		return nil, fmt.Errorf("%w: wrapped DEK too short", ErrInvalidCiphertext)
	}
	nonce := wrappedDEK[:NonceSize]
	ct := wrappedDEK[NonceSize:]
	dek, err := aead.Open(nil, nonce, ct, []byte(kekID))
	if err != nil {
		return nil, fmt.Errorf("%w: unwrap DEK (%s): %v", ErrDecryptFailed, kekID, err)
	}
	if len(dek) != KeySize {
		zeroBytes(dek)
		return nil, fmt.Errorf("%w: unwrapped DEK length %d != %d", ErrInvalidKey, len(dek), KeySize)
	}
	return dek, nil
}

func newGCMFromKey(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("%w: key length %d != %d", ErrInvalidKey, len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("crypto: aes.NewCipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("crypto: cipher.NewGCM: %w", err)
	}
	return aead, nil
}

// EnvKeyProvider wraps and unwraps DEKs using a 32-byte KEK loaded from an
// environment variable (hex or base64 encoded). Fails closed if unset or malformed.
type EnvKeyProvider struct {
	mu    sync.RWMutex
	aead  cipher.AEAD
	kekID string // optional pinned KEK ID; empty accepts any non-empty kekID
}

// NewEnvKeyProvider loads a 32-byte hex or base64 KEK from envVar.
func NewEnvKeyProvider(envVar string) (*EnvKeyProvider, error) {
	return NewEnvKeyProviderWithKEKID(envVar, "")
}

// NewEnvKeyProviderWithKEKID loads a 32-byte KEK from envVar and optionally
// restricts operations to expectedKEKID when non-empty.
func NewEnvKeyProviderWithKEKID(envVar, expectedKEKID string) (*EnvKeyProvider, error) {
	envVar = strings.TrimSpace(envVar)
	if envVar == "" {
		return nil, fmt.Errorf("%w: empty env var name", ErrInvalidKey)
	}
	val, ok := os.LookupEnv(envVar)
	if !ok || strings.TrimSpace(val) == "" {
		return nil, fmt.Errorf("%w: env var %q is unset or empty", ErrInvalidKey, envVar)
	}
	key, err := parseKeyMaterial([]byte(val), false)
	if err != nil {
		return nil, fmt.Errorf("crypto: env var %q: %w", envVar, err)
	}
	defer zeroBytes(key)
	aead, err := newGCMFromKey(key)
	if err != nil {
		return nil, err
	}
	return &EnvKeyProvider{
		aead:  aead,
		kekID: strings.TrimSpace(expectedKEKID),
	}, nil
}

func (p *EnvKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.aead == nil {
		return nil, fmt.Errorf("%w: EnvKeyProvider closed", ErrInvalidKey)
	}
	if p.kekID != "" && kekID != p.kekID {
		return nil, fmt.Errorf("%w: kek_id %q does not match provider %q", ErrKeyNotFound, kekID, p.kekID)
	}
	return wrapDEKWithAEAD(p.aead, kekID, dek)
}

func (p *EnvKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.aead == nil {
		return nil, fmt.Errorf("%w: EnvKeyProvider closed", ErrInvalidKey)
	}
	if p.kekID != "" && kekID != p.kekID {
		return nil, fmt.Errorf("%w: kek_id %q does not match provider %q", ErrKeyNotFound, kekID, p.kekID)
	}
	return unwrapDEKWithAEAD(p.aead, kekID, wrappedDEK)
}

// FileKeyProvider wraps and unwraps DEKs using a 32-byte KEK loaded from a
// local keyfile. Fails closed if the file has any group or other permission
// bits set (mode&0o077 != 0) or if the key length is not 32 bytes.
type FileKeyProvider struct {
	mu    sync.RWMutex
	aead  cipher.AEAD
	kekID string
}

// NewFileKeyProvider loads a 32-byte KEK from path (raw 32 bytes, hex, or
// base64) after verifying that file permissions have no group/other bits set.
func NewFileKeyProvider(path string) (*FileKeyProvider, error) {
	return NewFileKeyProviderWithKEKID(path, "")
}

// LoadRawKeyFromFile reads and parses a 32-byte symmetric key from a regular
// file with strict 0600 permissions (no group/world access). The caller should
// zero the returned slice after constructing its cipher/keyring.
func LoadRawKeyFromFile(path string) ([]byte, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("%w: empty keyfile path", ErrInvalidKey)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("crypto: open keyfile %q: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("crypto: stat keyfile %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: keyfile %q is not a regular file", ErrInvalidKey, path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("%w: keyfile %q has insecure permissions %04o (require 0600 / no group or world access)", ErrInvalidKey, path, perm)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("crypto: read keyfile %q: %w", path, err)
	}
	defer zeroBytes(raw)
	key, err := parseKeyMaterial(raw, true)
	if err != nil {
		return nil, fmt.Errorf("crypto: keyfile %q: %w", path, err)
	}
	return key, nil
}

// LoadRawKeyFromEnv reads and parses a 32-byte symmetric key (64-char hex or
// base64) from the named environment variable. The caller should zero the
// returned slice after constructing its cipher/keyring.
func LoadRawKeyFromEnv(envVar string) ([]byte, error) {
	envVar = strings.TrimSpace(envVar)
	if envVar == "" {
		return nil, fmt.Errorf("%w: empty environment variable name", ErrInvalidKey)
	}
	val := os.Getenv(envVar)
	if strings.TrimSpace(val) == "" {
		return nil, fmt.Errorf("%w: environment variable %q is unset or empty", ErrInvalidKey, envVar)
	}
	key, err := parseKeyMaterial([]byte(val), false)
	if err != nil {
		return nil, fmt.Errorf("crypto: env %q: %w", envVar, err)
	}
	return key, nil
}

// NewFileKeyProviderWithKEKID loads a 32-byte KEK from path and optionally
// restricts operations to expectedKEKID when non-empty.
func NewFileKeyProviderWithKEKID(path, expectedKEKID string) (*FileKeyProvider, error) {
	key, err := LoadRawKeyFromFile(path)
	if err != nil {
		return nil, err
	}
	defer zeroBytes(key)
	aead, err := newGCMFromKey(key)
	if err != nil {
		return nil, err
	}
	return &FileKeyProvider{
		aead:  aead,
		kekID: strings.TrimSpace(expectedKEKID),
	}, nil
}

func (p *FileKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.aead == nil {
		return nil, fmt.Errorf("%w: FileKeyProvider closed", ErrInvalidKey)
	}
	if p.kekID != "" && kekID != p.kekID {
		return nil, fmt.Errorf("%w: kek_id %q does not match provider %q", ErrKeyNotFound, kekID, p.kekID)
	}
	return wrapDEKWithAEAD(p.aead, kekID, dek)
}

func (p *FileKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.aead == nil {
		return nil, fmt.Errorf("%w: FileKeyProvider closed", ErrInvalidKey)
	}
	if p.kekID != "" && kekID != p.kekID {
		return nil, fmt.Errorf("%w: kek_id %q does not match provider %q", ErrKeyNotFound, kekID, p.kekID)
	}
	return unwrapDEKWithAEAD(p.aead, kekID, wrappedDEK)
}

// StaticKeyProvider maps explicit kekIDs to 32-byte KEKs in memory. Useful for
// multi-KEK zero-downtime rotation and unit tests.
type StaticKeyProvider struct {
	mu    sync.RWMutex
	aeads map[string]cipher.AEAD
}

// NewStaticKeyProvider constructs a KeyProvider from a map of kekID -> 32-byte KEK.
func NewStaticKeyProvider(keys map[string][]byte) (*StaticKeyProvider, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: no KEKs configured", ErrInvalidKey)
	}
	aeads := make(map[string]cipher.AEAD, len(keys))
	for id, key := range keys {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, fmt.Errorf("%w: empty kek_id", ErrInvalidKey)
		}
		if _, dup := aeads[id]; dup {
			return nil, fmt.Errorf("%w: duplicate normalized kek_id %q", ErrInvalidKey, id)
		}
		aead, err := newGCMFromKey(key)
		if err != nil {
			return nil, fmt.Errorf("crypto: kek %q: %w", id, err)
		}
		aeads[id] = aead
	}
	return &StaticKeyProvider{aeads: aeads}, nil
}

func (p *StaticKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	aead, ok := p.aeads[kekID]
	p.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: unknown kek_id %q", ErrKeyNotFound, kekID)
	}
	return wrapDEKWithAEAD(aead, kekID, dek)
}

func (p *StaticKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.RLock()
	aead, ok := p.aeads[kekID]
	p.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: unknown kek_id %q", ErrKeyNotFound, kekID)
	}
	return unwrapDEKWithAEAD(aead, kekID, wrappedDEK)
}

// MultiKeyProvider routes WrapDEK and UnwrapDEK by kekID across multiple
// underlying KeyProviders (e.g., old FileKeyProvider + new FileKeyProvider
// during zero-downtime KEK rotation).
type MultiKeyProvider struct {
	mu        sync.RWMutex
	providers map[string]KeyProvider
}

// NewMultiKeyProvider constructs a KeyProvider routing each kekID to its provider.
func NewMultiKeyProvider(providers map[string]KeyProvider) (*MultiKeyProvider, error) {
	if len(providers) == 0 {
		return nil, fmt.Errorf("%w: no key providers configured", ErrInvalidKey)
	}
	cp := make(map[string]KeyProvider, len(providers))
	for id, prov := range providers {
		id = strings.TrimSpace(id)
		if id == "" || prov == nil {
			return nil, fmt.Errorf("%w: invalid provider entry %q", ErrInvalidKey, id)
		}
		if _, dup := cp[id]; dup {
			return nil, fmt.Errorf("%w: duplicate normalized kek_id %q", ErrInvalidKey, id)
		}
		cp[id] = prov
	}
	return &MultiKeyProvider{providers: cp}, nil
}

func (p *MultiKeyProvider) WrapDEK(ctx context.Context, kekID string, dek []byte) ([]byte, error) {
	p.mu.RLock()
	prov, ok := p.providers[kekID]
	p.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: unknown kek_id %q", ErrKeyNotFound, kekID)
	}
	return prov.WrapDEK(ctx, kekID, dek)
}

func (p *MultiKeyProvider) UnwrapDEK(ctx context.Context, kekID string, wrappedDEK []byte) ([]byte, error) {
	p.mu.RLock()
	prov, ok := p.providers[kekID]
	p.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: unknown kek_id %q", ErrKeyNotFound, kekID)
	}
	return prov.UnwrapDEK(ctx, kekID, wrappedDEK)
}
