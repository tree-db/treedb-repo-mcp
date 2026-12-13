package crypto

import (
	"container/list"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/tree-db/compress/zstd"
)

const (
	// CompressThresholdBytes is the minimum plaintext length (in bytes) at
	// which EnvelopeCipher applies ZSTD compress-then-encrypt.
	CompressThresholdBytes = 512

	// DefaultMaxCachedDEKs is the hard upper bound on unwrapped DEKs retained
	// in memory by EnvelopeCipher.
	DefaultMaxCachedDEKs = 512

	// DefaultDEKCacheTTL is the maximum lifetime of a cached unwrapped DEK
	// before it is evicted and re-unwrapped from KeyStore/KeyProvider.
	DefaultDEKCacheTTL = 5 * time.Minute

	wireVersionV1 byte = 1
	wireFlagZSTD  byte = 1 << 0
)

type tenantCtxKey struct{}

// WithTenantID attaches tenantID to ctx so EnvelopeCipher.Encrypt selects the
// tenant's active DEK while conforming to the standard PayloadCipher signature.
func WithTenantID(ctx context.Context, tenantID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tenantCtxKey{}, tenantID)
}

// TenantIDFromContext extracts the tenant ID previously attached via WithTenantID.
func TenantIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(tenantCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// EnvelopeCipherOptions configures EnvelopeCipher compression and bounded DEK
// cache behavior.
type EnvelopeCipherOptions struct {
	CompressThreshold int              // default 512 bytes; < 0 disables compression
	MaxCachedDEKs     int              // default 512, hard-capped at DefaultMaxCachedDEKs
	CacheTTL          time.Duration    // default 5m
	Now               func() time.Time // optional clock override for deterministic tests
}

func (o EnvelopeCipherOptions) withDefaults() EnvelopeCipherOptions {
	if o.CompressThreshold == 0 {
		o.CompressThreshold = CompressThresholdBytes
	}
	if o.MaxCachedDEKs <= 0 || o.MaxCachedDEKs > DefaultMaxCachedDEKs {
		o.MaxCachedDEKs = DefaultMaxCachedDEKs
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = DefaultDEKCacheTTL
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return o
}

type cachedDEK struct {
	keyID     string
	tenantID  string
	aead      cipher.AEAD
	expiresAt time.Time
	elem      *list.Element
}

// EnvelopeCipher implements Tier-2 compress-then-encrypt envelope encryption
// (ZSTD >= 512B + AES-256-GCM with CSPRNG 12-byte nonces and header+caller AAD)
// backed by a persisted KeyStore and a strictly bounded LRU/TTL unwrapped DEK cache.
//
// Wire format (v1):
//
//	byte 0       : version (0x01)
//	byte 1       : flags (bit 0 = ZSTD compressed)
//	bytes 2..3   : uint16 big-endian len(key_id)
//	bytes 4..4+k : key_id UTF-8 bytes
//	next 12B     : AES-256-GCM nonce (CSPRNG)
//	remaining    : AES-256-GCM ciphertext || 16B tag
//
// Both the wire header and caller-supplied AAD are authenticated as GCM AAD.
type EnvelopeCipher struct {
	ks   *KeyStore
	opts EnvelopeCipherOptions

	mu    sync.Mutex
	cache map[string]*cachedDEK
	lru   *list.List

	zstdEncPool sync.Pool
	zstdDecPool sync.Pool
	bufPool     sync.Pool
}

// NewEnvelopeCipher constructs an EnvelopeCipher backed by ks and automatically
// subscribes to ks revocation hooks for instant crypto-shredding cache eviction.
func NewEnvelopeCipher(ks *KeyStore, opts EnvelopeCipherOptions) (*EnvelopeCipher, error) {
	if ks == nil {
		return nil, errors.New("crypto: KeyStore is required")
	}
	opts = opts.withDefaults()
	c := &EnvelopeCipher{
		ks:    ks,
		opts:  opts,
		cache: make(map[string]*cachedDEK, min(opts.MaxCachedDEKs, 64)),
		lru:   list.New(),
	}
	c.zstdEncPool.New = func() any {
		w, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			return nil
		}
		return w
	}
	c.zstdDecPool.New = func() any {
		r, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil
		}
		return r
	}
	c.bufPool.New = func() any {
		b := make([]byte, 0, 4096)
		return &b
	}
	ks.RegisterRevokeHook(func(tenantID string, keyIDs []string) {
		c.EvictTenant(tenantID)
		for _, id := range keyIDs {
			c.EvictKey(id)
		}
	})
	return c, nil
}

// Algorithm returns the payload encryption algorithm identifier recorded on spans.
func (c *EnvelopeCipher) Algorithm() string {
	return AlgorithmAES256GCM
}

// ActiveKeyID returns the active DEK key_id for tenantID (creating one on first
// use if the tenant has not been revoked).
func (c *EnvelopeCipher) ActiveKeyID(ctx context.Context, tenantID string) (string, error) {
	if c == nil || c.ks == nil {
		return "", errors.New("crypto: nil EnvelopeCipher")
	}
	if keyID, ok, err := c.ks.activeKeyIDFast(ctx, tenantID); err != nil {
		return "", err
	} else if ok {
		return keyID, nil
	}
	rec, err := c.ks.GetOrCreateActiveDEK(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return rec.KeyID, nil
}

// activeKeyIDFast returns the active key_id under RLock without cloning WrappedDEK.
func (ks *KeyStore) activeKeyIDFast(ctx context.Context, tenantID string) (string, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
	}
	tenantID = normalizeTenantID(tenantID)
	if err := ks.refreshIfStale(); err != nil {
		return "", false, err
	}
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	keyID, ok := ks.activeByTenant[tenantID]
	if !ok {
		return "", false, nil
	}
	rec, exists := ks.byID[keyID]
	if !exists {
		return "", false, nil
	}
	if rec.IsRevoked() {
		return "", false, fmt.Errorf("%w: tenant %q key %q", ErrKeyRevoked, tenantID, keyID)
	}
	return keyID, true, nil
}

// Encrypt compresses plaintext with ZSTD when len(plaintext) >= CompressThreshold
// (falling back to uncompressed if ZSTD does not shrink the payload), then
// encrypts using the tenant's active AES-256-GCM DEK with a fresh CSPRNG nonce.
func (c *EnvelopeCipher) Encrypt(ctx context.Context, aad, plaintext []byte) ([]byte, error) {
	if c == nil || c.ks == nil {
		return nil, errors.New("crypto: nil EnvelopeCipher")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	tenantID := normalizeTenantID(TenantIDFromContext(ctx))
	keyID, err := c.ActiveKeyID(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if len(keyID) == 0 || len(keyID) > 0xffff {
		return nil, fmt.Errorf("%w: invalid key_id length %d", ErrInvalidKey, len(keyID))
	}

	aead, err := c.getOrUnwrapAEAD(ctx, keyID)
	if err != nil {
		return nil, err
	}

	flags := byte(0)
	body := plaintext
	var pooledBuf *[]byte
	if c.opts.CompressThreshold > 0 && len(plaintext) >= c.opts.CompressThreshold {
		if enc, ok := c.zstdEncPool.Get().(*zstd.Encoder); ok && enc != nil {
			pooledBuf = c.bufPool.Get().(*[]byte)
			comp := enc.EncodeAll(plaintext, (*pooledBuf)[:0])
			c.zstdEncPool.Put(enc)
			*pooledBuf = comp
			if len(comp) < len(plaintext) {
				flags |= wireFlagZSTD
				body = comp
			}
		}
	}
	if pooledBuf != nil {
		defer func() {
			if cap(*pooledBuf) <= 256<<10 {
				*pooledBuf = (*pooledBuf)[:0]
				c.bufPool.Put(pooledBuf)
			}
		}()
	}

	headerLen := 4 + len(keyID)
	totalCap := headerLen + NonceSize + len(body) + aead.Overhead()
	out := make([]byte, headerLen+NonceSize, totalCap)
	out[0] = wireVersionV1
	out[1] = flags
	binary.BigEndian.PutUint16(out[2:4], uint16(len(keyID)))
	copy(out[4:headerLen], keyID)

	nonce := out[headerLen : headerLen+NonceSize]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("crypto: generate nonce: %w", err)
	}

	var aadStack [256]byte
	gcmAAD := buildGCMAAD(aadStack[:0], out[:headerLen], aad)
	out = aead.Seal(out, nonce, body, gcmAAD)
	return out, nil
}

// Decrypt authenticates the wire header + caller AAD, decrypts the AES-256-GCM
// ciphertext using the DEK identified in the wire header, and decompresses ZSTD
// if the compression flag is set. Returns ErrKeyRevoked if the DEK was revoked.
func (c *EnvelopeCipher) Decrypt(ctx context.Context, aad, ciphertext []byte) ([]byte, error) {
	if c == nil || c.ks == nil {
		return nil, errors.New("crypto: nil EnvelopeCipher")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ciphertext) < 4 {
		return nil, fmt.Errorf("%w: ciphertext too short (%d bytes)", ErrInvalidCiphertext, len(ciphertext))
	}
	if ciphertext[0] != wireVersionV1 {
		return nil, fmt.Errorf("%w: unsupported envelope version %d", ErrInvalidCiphertext, ciphertext[0])
	}
	flags := ciphertext[1]
	if flags&^wireFlagZSTD != 0 {
		return nil, fmt.Errorf("%w: unknown envelope flags %#x", ErrInvalidCiphertext, flags)
	}
	keyIDLen := int(binary.BigEndian.Uint16(ciphertext[2:4]))
	headerLen := 4 + keyIDLen
	if keyIDLen == 0 || len(ciphertext) < headerLen+NonceSize+16 {
		return nil, fmt.Errorf("%w: truncated envelope ciphertext", ErrInvalidCiphertext)
	}

	header := ciphertext[:headerLen]
	keyIDBytes := ciphertext[4:headerLen]
	nonce := ciphertext[headerLen : headerLen+NonceSize]
	ctBody := ciphertext[headerLen+NonceSize:]

	aead, err := c.getOrUnwrapAEADBytes(ctx, keyIDBytes)
	if err != nil {
		return nil, err
	}

	var aadStack [256]byte
	gcmAAD := buildGCMAAD(aadStack[:0], header, aad)

	if flags&wireFlagZSTD == 0 {
		pt, err := aead.Open(nil, nonce, ctBody, gcmAAD)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrDecryptFailed, err)
		}
		return pt, nil
	}

	// Compressed path: decrypt into a pooled scratch buffer before ZSTD decode.
	pooledBuf := c.bufPool.Get().(*[]byte)
	decBuf, err := aead.Open((*pooledBuf)[:0], nonce, ctBody, gcmAAD)
	if err != nil {
		if cap(*pooledBuf) <= 256<<10 {
			*pooledBuf = (*pooledBuf)[:0]
			c.bufPool.Put(pooledBuf)
		}
		return nil, fmt.Errorf("%w: %v", ErrDecryptFailed, err)
	}
	*pooledBuf = decBuf
	defer func() {
		if cap(*pooledBuf) <= 256<<10 {
			*pooledBuf = (*pooledBuf)[:0]
			c.bufPool.Put(pooledBuf)
		}
	}()

	dec, ok := c.zstdDecPool.Get().(*zstd.Decoder)
	if !ok || dec == nil {
		return nil, errors.New("crypto: zstd decoder unavailable")
	}
	pt, err := dec.DecodeAll(decBuf, nil)
	c.zstdDecPool.Put(dec)
	if err != nil {
		return nil, fmt.Errorf("%w: zstd decompress: %v", ErrInvalidCiphertext, err)
	}
	return pt, nil
}

func buildGCMAAD(dst, header, callerAAD []byte) []byte {
	dst = append(dst, header...)
	dst = append(dst, callerAAD...)
	return dst
}

func (c *EnvelopeCipher) getOrUnwrapAEADBytes(ctx context.Context, keyIDBytes []byte) (cipher.AEAD, error) {
	keyID := string(keyIDBytes)
	if err := c.ks.checkKeyNotRevoked(keyID); err != nil {
		if errors.Is(err, ErrKeyRevoked) {
			c.EvictKey(keyID)
		}
		return nil, err
	}
	now := c.opts.Now()
	c.mu.Lock()
	if ent, ok := c.cache[keyID]; ok {
		if now.Before(ent.expiresAt) {
			c.lru.MoveToFront(ent.elem)
			aead := ent.aead
			c.mu.Unlock()
			return aead, nil
		}
		c.removeEntryLocked(ent)
	}
	c.mu.Unlock()
	return c.unwrapAndCacheAEAD(ctx, keyID)
}

func (c *EnvelopeCipher) getOrUnwrapAEAD(ctx context.Context, keyID string) (cipher.AEAD, error) {
	if err := c.ks.checkKeyNotRevoked(keyID); err != nil {
		if errors.Is(err, ErrKeyRevoked) {
			c.EvictKey(keyID)
		}
		return nil, err
	}
	now := c.opts.Now()
	c.mu.Lock()
	if ent, ok := c.cache[keyID]; ok {
		if now.Before(ent.expiresAt) {
			c.lru.MoveToFront(ent.elem)
			aead := ent.aead
			c.mu.Unlock()
			return aead, nil
		}
		c.removeEntryLocked(ent)
	}
	c.mu.Unlock()
	return c.unwrapAndCacheAEAD(ctx, keyID)
}

func (c *EnvelopeCipher) unwrapAndCacheAEAD(ctx context.Context, keyID string) (cipher.AEAD, error) {
	rec, err := c.ks.GetDEKByID(keyID)
	if err != nil {
		return nil, err
	}
	dek, err := c.ks.Provider().UnwrapDEK(ctx, rec.KEKID, rec.WrappedDEK)
	if err != nil {
		return nil, fmt.Errorf("crypto: unwrap DEK %s: %w", keyID, err)
	}
	aead, err := newGCMFromKey(dek)
	zeroBytes(dek)
	if err != nil {
		return nil, err
	}

	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	// Re-check revocation after acquiring cache lock to close any race with
	// concurrent RevokeTenantDEK.
	if _, checkErr := c.ks.GetDEKByID(keyID); checkErr != nil {
		return nil, checkErr
	}

	if existing, ok := c.cache[keyID]; ok {
		existing.aead = aead
		existing.tenantID = rec.TenantID
		existing.expiresAt = now.Add(c.opts.CacheTTL)
		c.lru.MoveToFront(existing.elem)
		return aead, nil
	}

	for len(c.cache) >= c.opts.MaxCachedDEKs {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeEntryLocked(back.Value.(*cachedDEK))
	}

	ent := &cachedDEK{
		keyID:     keyID,
		tenantID:  rec.TenantID,
		aead:      aead,
		expiresAt: now.Add(c.opts.CacheTTL),
	}
	ent.elem = c.lru.PushFront(ent)
	c.cache[keyID] = ent
	return aead, nil
}

func (c *EnvelopeCipher) removeEntryLocked(ent *cachedDEK) {
	if ent == nil {
		return
	}
	delete(c.cache, ent.keyID)
	if ent.elem != nil {
		c.lru.Remove(ent.elem)
		ent.elem = nil
	}
	ent.aead = nil
}

// EvictKey immediately removes keyID from the in-memory DEK cache.
func (c *EnvelopeCipher) EvictKey(keyID string) {
	if c == nil || keyID == "" {
		return
	}
	c.mu.Lock()
	if ent, ok := c.cache[keyID]; ok {
		c.removeEntryLocked(ent)
	}
	c.mu.Unlock()
}

// EvictTenant immediately removes all cached DEKs belonging to tenantID.
func (c *EnvelopeCipher) EvictTenant(tenantID string) {
	if c == nil {
		return
	}
	tenantID = normalizeTenantID(tenantID)
	c.mu.Lock()
	for _, ent := range c.cache {
		if ent.tenantID == tenantID {
			c.removeEntryLocked(ent)
		}
	}
	c.mu.Unlock()
}

// PruneExpired removes all TTL-expired entries from the DEK cache and returns
// the number of evicted entries.
func (c *EnvelopeCipher) PruneExpired() int {
	if c == nil {
		return 0
	}
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	evicted := 0
	for _, ent := range c.cache {
		if !now.Before(ent.expiresAt) {
			c.removeEntryLocked(ent)
			evicted++
		}
	}
	return evicted
}

// CachedDEKCount returns the current number of unwrapped DEKs in the bounded cache.
func (c *EnvelopeCipher) CachedDEKCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.cache)
}
