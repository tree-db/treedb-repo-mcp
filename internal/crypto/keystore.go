package crypto

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/buger/jsonparser"

	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
)

const (
	// AlgorithmAES256GCM is the default DEK cipher algorithm identifier.
	AlgorithmAES256GCM = "aes-256-gcm"
	// DefaultTenantID is used when a span or context does not specify a tenant_id.
	DefaultTenantID = "default"
)

// DEKRecord stores metadata and the KEK-wrapped ciphertext of a per-tenant
// Data Encryption Key. Plaintext DEKs are never written to disk.
type DEKRecord struct {
	KeyID      string `json:"key_id"`
	TenantID   string `json:"tenant_id"`
	KEKID      string `json:"kek_id"`
	WrappedDEK []byte `json:"wrapped_dek,omitempty"`
	Alg        string `json:"alg"`
	CreatedAt  int64  `json:"created_at"`
	RevokedAt  int64  `json:"revoked_at,omitempty"`
}

// IsRevoked reports whether this DEK has been revoked (crypto-shredded).
func (r DEKRecord) IsRevoked() bool {
	return r.RevokedAt != 0 || len(r.WrappedDEK) == 0
}

func (r DEKRecord) clone() DEKRecord {
	cp := r
	if len(r.WrappedDEK) > 0 {
		cp.WrappedDEK = append([]byte(nil), r.WrappedDEK...)
	} else {
		cp.WrappedDEK = nil
	}
	return cp
}

type keyStoreFile struct {
	Version        int               `json:"version"`
	DefaultKEKID   string            `json:"default_kek_id"`
	ActiveByTenant map[string]string `json:"active_by_tenant"`
	DEKs           []DEKRecord       `json:"deks"`
}

type keyStorePathCoord struct {
	mu  sync.Mutex    // serializes read-modify-write across handles on the same path
	gen atomic.Uint64 // incremented after every persistLocked on this path
}

var (
	keyStoreCoordsMu sync.Mutex
	keyStoreCoords   = make(map[string]*keyStorePathCoord)
)

func getKeyStorePathCoord(path string) *keyStorePathCoord {
	clean := filepath.Clean(path)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(clean)); err == nil {
		clean = filepath.Join(dir, filepath.Base(clean))
	}
	keyStoreCoordsMu.Lock()
	defer keyStoreCoordsMu.Unlock()
	c, ok := keyStoreCoords[clean]
	if !ok {
		c = &keyStorePathCoord{}
		keyStoreCoords[clean] = c
	}
	return c
}

// KeyStore manages persisted wrapped DEKRecords on disk using atomic 0600
// temp-file rename writes, supporting zero-downtime KEK rotation and instant
// per-tenant crypto-shredding.
type KeyStore struct {
	path            string
	provider        KeyProvider
	coord           *keyStorePathCoord
	seenGen         atomic.Uint64
	lastFileSize    atomic.Int64
	lastModUnixNano atomic.Int64
	hasSnapshot     atomic.Bool

	mu                 sync.RWMutex
	defaultKEKID       string
	lastDiskDefaultKEK string
	byID               map[string]*DEKRecord
	activeByTenant     map[string]string
	onRevoke           []func(tenantID string, keyIDs []string)
}

// OpenKeyStore loads an existing wrapped DEK keystore at path or initializes a
// new empty keystore if the file does not yet exist.
func OpenKeyStore(path string, provider KeyProvider, defaultKEKID string) (*KeyStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("crypto: keystore path is required")
	}
	if provider == nil {
		return nil, errors.New("crypto: KeyProvider is required")
	}
	defaultKEKID = strings.TrimSpace(defaultKEKID)
	if defaultKEKID == "" {
		return nil, errors.New("crypto: default KEK ID is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("crypto: create keystore dir: %w", err)
	}

	coord := getKeyStorePathCoord(path)
	ks := &KeyStore{
		path:           path,
		provider:       provider,
		coord:          coord,
		defaultKEKID:   defaultKEKID,
		byID:           make(map[string]*DEKRecord),
		activeByTenant: make(map[string]string),
	}

	coord.mu.Lock()
	unlockFile, lockErr := lockKeyStoreFile(path + ".lock")
	if lockErr != nil {
		coord.mu.Unlock()
		return nil, lockErr
	}
	raw, statInfo, err := readFileWithStat(path)
	curGen := coord.gen.Load()
	unlockFile()
	coord.mu.Unlock()
	ks.seenGen.Store(curGen)
	if err == nil && statInfo != nil && statInfo.Size() > 0 {
		ks.lastFileSize.Store(statInfo.Size())
		ks.lastModUnixNano.Store(statInfo.ModTime().UnixNano())
		ks.hasSnapshot.Store(true)
	}
	if err != nil {
		if os.IsNotExist(err) {
			return ks, nil
		}
		return nil, fmt.Errorf("crypto: read keystore %q: %w", path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return ks, nil
	}
	if err := ks.loadJSON(raw); err != nil {
		return nil, fmt.Errorf("crypto: decode keystore %q: %w", path, err)
	}
	ks.lastDiskDefaultKEK = ks.defaultKEKID
	// Caller-specified defaultKEKID takes precedence when non-empty.
	ks.defaultKEKID = defaultKEKID
	return ks, nil
}

// Provider returns the underlying KeyProvider used for wrapping/unwrapping DEKs.
func (ks *KeyStore) Provider() KeyProvider {
	if ks == nil {
		return nil
	}
	return ks.provider
}

// RegisterRevokeHook registers a callback invoked immediately when a tenant's
// DEKs are revoked (e.g., to evict unwrapped DEKs from EnvelopeCipher's cache).
func (ks *KeyStore) RegisterRevokeHook(fn func(tenantID string, keyIDs []string)) {
	if ks == nil || fn == nil {
		return
	}
	ks.mu.Lock()
	ks.onRevoke = append(ks.onRevoke, fn)
	ks.mu.Unlock()
}

func normalizeTenantID(tenantID string) string {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return DefaultTenantID
	}
	return tenantID
}

func generateDEKKeyID(tenantID string) (string, error) {
	var randBuf [12]byte
	if _, err := io.ReadFull(rand.Reader, randBuf[:]); err != nil {
		return "", fmt.Errorf("crypto: generate key_id: %w", err)
	}
	return "dek_" + hex.EncodeToString(randBuf[:]), nil
}

// CreateDEK generates a fresh 32-byte CSPRNG DEK for tenantID, wraps it with
// the current default KEK via KeyProvider, persists the updated keystore
// atomically, and marks it as the active DEK for tenantID.
func (ks *KeyStore) CreateDEK(ctx context.Context, tenantID string) (DEKRecord, error) {
	if ks == nil {
		return DEKRecord{}, errors.New("crypto: nil KeyStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return DEKRecord{}, err
	}
	tenantID = normalizeTenantID(tenantID)
	ks.refreshIfStale()

	ks.mu.Lock()
	defer ks.mu.Unlock()
	if ks.coord != nil {
		ks.coord.mu.Lock()
		defer ks.coord.mu.Unlock()
		unlockFile, lockErr := lockKeyStoreFile(ks.path + ".lock")
		if lockErr != nil {
			return DEKRecord{}, lockErr
		}
		defer unlockFile()
		if _, err := ks.mergeDiskStateLocked(nil, "", false); err != nil {
			return DEKRecord{}, err
		}
	}
	return ks.createDEKLocked(ctx, tenantID)
}

func (ks *KeyStore) createDEKLocked(ctx context.Context, tenantID string) (DEKRecord, error) {
	dek := make([]byte, KeySize)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return DEKRecord{}, fmt.Errorf("crypto: generate DEK: %w", err)
	}
	defer zeroBytes(dek)

	wrapped, err := ks.provider.WrapDEK(ctx, ks.defaultKEKID, dek)
	if err != nil {
		return DEKRecord{}, fmt.Errorf("crypto: wrap DEK: %w", err)
	}
	keyID, err := generateDEKKeyID(tenantID)
	if err != nil {
		return DEKRecord{}, err
	}
	rec := &DEKRecord{
		KeyID:      keyID,
		TenantID:   tenantID,
		KEKID:      ks.defaultKEKID,
		WrappedDEK: wrapped,
		Alg:        AlgorithmAES256GCM,
		CreatedAt:  time.Now().UTC().UnixNano(),
	}
	prevActive, hadPrevActive := ks.activeByTenant[tenantID]
	ks.byID[keyID] = rec
	ks.activeByTenant[tenantID] = keyID
	if err := ks.persistWithCoordLocked(map[string]struct{}{keyID: {}}, tenantID, true); err != nil {
		delete(ks.byID, keyID)
		if hadPrevActive {
			ks.activeByTenant[tenantID] = prevActive
		} else {
			delete(ks.activeByTenant, tenantID)
		}
		return DEKRecord{}, err
	}
	return rec.clone(), nil
}

// GetActiveDEK returns the active DEKRecord for tenantID. Returns ErrKeyNotFound
// if no DEK has been created for tenantID, or ErrKeyRevoked if the tenant's
// active DEK has been revoked.
func (ks *KeyStore) GetActiveDEK(ctx context.Context, tenantID string) (DEKRecord, error) {
	if ks == nil {
		return DEKRecord{}, errors.New("crypto: nil KeyStore")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return DEKRecord{}, err
		}
	}
	tenantID = normalizeTenantID(tenantID)
	if err := ks.refreshIfStale(); err != nil {
		return DEKRecord{}, err
	}

	ks.mu.RLock()
	defer ks.mu.RUnlock()
	keyID, ok := ks.activeByTenant[tenantID]
	if !ok {
		return DEKRecord{}, fmt.Errorf("%w: no active DEK for tenant %q", ErrKeyNotFound, tenantID)
	}
	rec, ok := ks.byID[keyID]
	if !ok {
		return DEKRecord{}, fmt.Errorf("%w: key_id %q", ErrKeyNotFound, keyID)
	}
	if rec.IsRevoked() {
		return rec.clone(), fmt.Errorf("%w: tenant %q key %q", ErrKeyRevoked, tenantID, keyID)
	}
	return rec.clone(), nil
}

// GetOrCreateActiveDEK returns the active DEKRecord for tenantID, creating one
// on first use. If the tenant's active DEK has been revoked, it fails closed
// with ErrKeyRevoked instead of silently re-provisioning a key.
func (ks *KeyStore) GetOrCreateActiveDEK(ctx context.Context, tenantID string) (DEKRecord, error) {
	if ks == nil {
		return DEKRecord{}, errors.New("crypto: nil KeyStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return DEKRecord{}, err
	}
	tenantID = normalizeTenantID(tenantID)
	if err := ks.refreshIfStale(); err != nil {
		return DEKRecord{}, err
	}

	// Fast path under RLock.
	ks.mu.RLock()
	if keyID, ok := ks.activeByTenant[tenantID]; ok {
		rec, exists := ks.byID[keyID]
		if exists {
			cp := rec.clone()
			ks.mu.RUnlock()
			if cp.IsRevoked() {
				return cp, fmt.Errorf("%w: tenant %q key %q", ErrKeyRevoked, tenantID, keyID)
			}
			return cp, nil
		}
	}
	ks.mu.RUnlock()

	// Slow path: acquire write lock and double-check before creating.
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if ks.coord != nil {
		ks.coord.mu.Lock()
		defer ks.coord.mu.Unlock()
		unlockFile, lockErr := lockKeyStoreFile(ks.path + ".lock")
		if lockErr != nil {
			return DEKRecord{}, lockErr
		}
		defer unlockFile()
		if _, err := ks.mergeDiskStateLocked(nil, "", false); err != nil {
			return DEKRecord{}, err
		}
	}
	if keyID, ok := ks.activeByTenant[tenantID]; ok {
		if rec, exists := ks.byID[keyID]; exists {
			if rec.IsRevoked() {
				return rec.clone(), fmt.Errorf("%w: tenant %q key %q", ErrKeyRevoked, tenantID, keyID)
			}
			return rec.clone(), nil
		}
	}
	return ks.createDEKLocked(ctx, tenantID)
}

// GetDEKByID returns the DEKRecord for keyID. Returns ErrKeyRevoked if the DEK
// has been revoked (crypto-shredded), or ErrKeyNotFound if unknown.
func (ks *KeyStore) GetDEKByID(keyID string) (DEKRecord, error) {
	if ks == nil {
		return DEKRecord{}, errors.New("crypto: nil KeyStore")
	}
	if err := ks.refreshIfStale(); err != nil {
		return DEKRecord{}, err
	}
	ks.mu.RLock()
	defer ks.mu.RUnlock()
	rec, ok := ks.byID[keyID]
	if !ok {
		return DEKRecord{}, fmt.Errorf("%w: key_id %q", ErrKeyNotFound, keyID)
	}
	if rec.IsRevoked() {
		return rec.clone(), fmt.Errorf("%w: key_id %q", ErrKeyRevoked, keyID)
	}
	return rec.clone(), nil
}

// RewrapAllDEKs performs zero-downtime KEK rotation by unwrapping every active
// (non-revoked) DEK currently wrapped under oldKEK and re-wrapping it under
// newKEK, then persisting atomically. Existing ciphertext payloads in traces-db
// require zero rewrite because the underlying DEK bytes and key_id are unchanged.
func (ks *KeyStore) RewrapAllDEKs(ctx context.Context, oldKEK, newKEK string) (int, error) {
	if ks == nil {
		return 0, errors.New("crypto: nil KeyStore")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	oldKEK = strings.TrimSpace(oldKEK)
	newKEK = strings.TrimSpace(newKEK)
	if oldKEK == "" || newKEK == "" {
		return 0, fmt.Errorf("%w: oldKEK and newKEK are required", ErrInvalidKey)
	}
	if err := ks.refreshIfStale(); err != nil {
		return 0, err
	}

	ks.mu.Lock()
	defer ks.mu.Unlock()
	if ks.coord != nil {
		ks.coord.mu.Lock()
		defer ks.coord.mu.Unlock()
		unlockFile, lockErr := lockKeyStoreFile(ks.path + ".lock")
		if lockErr != nil {
			return 0, lockErr
		}
		defer unlockFile()
		if _, err := ks.mergeDiskStateLocked(nil, "", false); err != nil {
			return 0, err
		}
	}

	type rewrappedEntry struct {
		rec        *DEKRecord
		newWrapped []byte
	}
	var updates []rewrappedEntry

	for _, rec := range ks.byID {
		if rec.IsRevoked() || rec.KEKID != oldKEK {
			continue
		}
		dek, err := ks.provider.UnwrapDEK(ctx, oldKEK, rec.WrappedDEK)
		if err != nil {
			return 0, fmt.Errorf("crypto: unwrap DEK %s under %q: %w", rec.KeyID, oldKEK, err)
		}
		wrapped, err := ks.provider.WrapDEK(ctx, newKEK, dek)
		zeroBytes(dek)
		if err != nil {
			return 0, fmt.Errorf("crypto: rewrap DEK %s under %q: %w", rec.KeyID, newKEK, err)
		}
		updates = append(updates, rewrappedEntry{rec: rec, newWrapped: wrapped})
	}

	if len(updates) == 0 && ks.defaultKEKID == newKEK {
		return 0, nil
	}

	// Stage updates and persist atomically; roll back in-memory state if persist fails.
	type prevState struct {
		rec        *DEKRecord
		oldKEK     string
		oldWrapped []byte
	}
	prev := make([]prevState, len(updates))
	for i, u := range updates {
		prev[i] = prevState{rec: u.rec, oldKEK: u.rec.KEKID, oldWrapped: u.rec.WrappedDEK}
		u.rec.KEKID = newKEK
		u.rec.WrappedDEK = u.newWrapped
	}
	prevDefault := ks.defaultKEKID
	if ks.defaultKEKID == oldKEK {
		// Validate that the destination KEK is usable before switching the default,
		// even when there are no existing DEKs to rewrap.
		if len(updates) == 0 {
			var probe [KeySize]byte
			if _, err := ks.provider.WrapDEK(ctx, newKEK, probe[:]); err != nil {
				return 0, fmt.Errorf("crypto: validate destination kek %q: %w", newKEK, err)
			}
		}
		ks.defaultKEKID = newKEK
	}

	preserveIDs := make(map[string]struct{}, len(updates))
	for _, u := range updates {
		preserveIDs[u.rec.KeyID] = struct{}{}
	}
	if err := ks.persistWithCoordLocked(preserveIDs, "", ks.defaultKEKID == newKEK); err != nil {
		for _, p := range prev {
			p.rec.KEKID = p.oldKEK
			p.rec.WrappedDEK = p.oldWrapped
		}
		ks.defaultKEKID = prevDefault
		return 0, err
	}
	return len(updates), nil
}

// RevokeTenantDEK performs instant crypto-shredding for tenantID: every DEK
// belonging to tenantID has its wrapped key material zeroed and deleted, its
// RevokedAt timestamp persisted atomically, and all registered EnvelopeCipher
// caches evicted immediately.
func (ks *KeyStore) RevokeTenantDEK(ctx context.Context, tenantID string) (int, error) {
	if ks == nil {
		return 0, errors.New("crypto: nil KeyStore")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
	tenantID = normalizeTenantID(tenantID)
	if err := ks.refreshIfStale(); err != nil {
		return 0, err
	}

	ks.mu.Lock()
	var unlockFile func()
	if ks.coord != nil {
		ks.coord.mu.Lock()
		var lockErr error
		unlockFile, lockErr = lockKeyStoreFile(ks.path + ".lock")
		if lockErr != nil {
			ks.coord.mu.Unlock()
			ks.mu.Unlock()
			return 0, lockErr
		}
		if _, err := ks.mergeDiskStateLocked(nil, "", false); err != nil {
			unlockFile()
			ks.coord.mu.Unlock()
			ks.mu.Unlock()
			return 0, err
		}
	}
	now := time.Now().UTC().UnixNano()
	type revokeBackup struct {
		rec        *DEKRecord
		oldWrapped []byte
		oldRevoked int64
	}
	var backups []revokeBackup
	var revokedIDs []string
	for _, rec := range ks.byID {
		if rec.TenantID != tenantID {
			continue
		}
		backups = append(backups, revokeBackup{
			rec:        rec,
			oldWrapped: rec.WrappedDEK,
			oldRevoked: rec.RevokedAt,
		})
		if !rec.IsRevoked() {
			revokedIDs = append(revokedIDs, rec.KeyID)
		}
		rec.WrappedDEK = nil
		if rec.RevokedAt == 0 {
			rec.RevokedAt = now
		}
	}
	if err := ks.persistWithCoordLocked(nil, "", false); err != nil {
		for _, b := range backups {
			b.rec.WrappedDEK = b.oldWrapped
			b.rec.RevokedAt = b.oldRevoked
		}
		if unlockFile != nil {
			unlockFile()
		}
		if ks.coord != nil {
			ks.coord.mu.Unlock()
		}
		ks.mu.Unlock()
		return 0, err
	}
	if unlockFile != nil {
		unlockFile()
	}
	if ks.coord != nil {
		ks.coord.mu.Unlock()
	}
	for _, b := range backups {
		if len(b.oldWrapped) > 0 {
			zeroBytes(b.oldWrapped)
		}
	}
	hooks := append([]func(string, []string){}, ks.onRevoke...)
	ks.mu.Unlock()

	for _, fn := range hooks {
		fn(tenantID, revokedIDs)
	}
	return len(revokedIDs), nil
}

// IsKeyRevoked reports whether keyID is known to be revoked in this KeyStore.
// Fails closed (returns true) if refreshing cross-handle state fails.
func (ks *KeyStore) IsKeyRevoked(keyID string) bool {
	if ks == nil {
		return false
	}
	if err := ks.refreshIfStale(); err != nil {
		return true
	}
	ks.mu.RLock()
	rec, ok := ks.byID[keyID]
	revoked := ok && rec.IsRevoked()
	ks.mu.RUnlock()
	return revoked
}

// checkKeyNotRevoked refreshes cross-handle state (failing closed on refresh
// error) and reports ErrKeyRevoked if keyID has been revoked.
func (ks *KeyStore) checkKeyNotRevoked(keyID string) error {
	if ks == nil {
		return errors.New("crypto: nil KeyStore")
	}
	if err := ks.refreshIfStale(); err != nil {
		return err
	}
	ks.mu.RLock()
	rec, ok := ks.byID[keyID]
	revoked := ok && rec.IsRevoked()
	ks.mu.RUnlock()
	if revoked {
		return fmt.Errorf("%w: dek %q revoked", ErrKeyRevoked, keyID)
	}
	return nil
}

// refreshIfStale synchronizes in-memory state with persisted changes written
// by other KeyStore handles in the same process (via coord.gen) or in external
// processes such as the operator CLI (via os.Stat size/mtime detection).
// It intentionally does not invoke onRevoke callbacks so callers holding
// external locks (e.g., EnvelopeCipher.mu) can never deadlock; EnvelopeCipher
// checks checkKeyNotRevoked / GetDEKByID on every lookup and evicts revoked keys.
// seenGen and stat metadata are only advanced after a successful merge so
// transient read/decode errors fail closed and are retried on subsequent lookups.
func (ks *KeyStore) refreshIfStale() error {
	if ks == nil || ks.coord == nil {
		return nil
	}
	if ks.coord.gen.Load() == ks.seenGen.Load() {
		info, statErr := os.Stat(ks.path)
		if statErr == nil {
			if ks.hasSnapshot.Load() &&
				info.Size() == ks.lastFileSize.Load() &&
				info.ModTime().UnixNano() == ks.lastModUnixNano.Load() {
				return nil
			}
		} else if os.IsNotExist(statErr) {
			// Fast path: before the first snapshot is ever committed, a missing
			// file is expected. If a concurrent writer committed the first
			// snapshot between os.Stat and this check (hasSnapshot/coord.gen
			// advanced), fall through to the locked slow path below; if the
			// file was genuinely deleted after a committed update, the locked
			// slow path still fails closed.
			if !ks.hasSnapshot.Load() && ks.coord.gen.Load() == 0 {
				return nil
			}
		} else {
			// Non-ENOENT stat error (e.g., EACCES/EIO): fail closed.
			return fmt.Errorf("crypto: stat keystore %q: %w", ks.path, statErr)
		}
	}
	ks.mu.Lock()
	ks.coord.mu.Lock()
	info, err := ks.mergeDiskStateLocked(nil, "", false)
	if err == nil && (ks.coord.gen.Load() > 0 || ks.hasSnapshot.Load()) && (info == nil || info.Size() == 0) {
		err = fmt.Errorf("crypto: keystore %q missing or empty after committed update", ks.path)
	}
	if err == nil {
		ks.seenGen.Store(ks.coord.gen.Load())
		if info != nil && info.Size() > 0 {
			ks.lastFileSize.Store(info.Size())
			ks.lastModUnixNano.Store(info.ModTime().UnixNano())
			ks.hasSnapshot.Store(true)
		}
	}
	ks.coord.mu.Unlock()
	ks.mu.Unlock()
	return err
}

func readFileWithStat(path string) ([]byte, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return raw, info, nil
}

// mergeDiskStateLocked merges both live and revoked DEK records, committed KEK
// rotations, defaultKEKID updates, and active tenant mappings from disk into ks.
// Locally staged mutations in preserveLocalIDs (and active mapping for
// preserveLocalTenant, or defaultKEKID when preserveLocalDefault is true) are
// retained over older disk values. Returns the FileInfo of the exact open file
// descriptor that was read so stat metadata always matches loaded bytes.
// Caller must hold ks.mu and ks.coord.mu.
func (ks *KeyStore) mergeDiskStateLocked(preserveLocalIDs map[string]struct{}, preserveLocalTenant string, preserveLocalDefault bool) (os.FileInfo, error) {
	existingRaw, info, err := readFileWithStat(ks.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("crypto: refresh keystore %q: %w", ks.path, err)
	}
	if len(strings.TrimSpace(string(existingRaw))) == 0 {
		return info, nil
	}
	var diskKS KeyStore
	diskKS.byID = make(map[string]*DEKRecord)
	diskKS.activeByTenant = make(map[string]string)
	if err := diskKS.loadJSON(existingRaw); err != nil {
		return nil, fmt.Errorf("crypto: decode refreshed keystore %q: %w", ks.path, err)
	}
	if !preserveLocalDefault && diskKS.defaultKEKID != "" && diskKS.defaultKEKID != ks.lastDiskDefaultKEK {
		ks.defaultKEKID = diskKS.defaultKEKID
	}
	if diskKS.defaultKEKID != "" {
		ks.lastDiskDefaultKEK = diskKS.defaultKEKID
	}
	for id, diskRec := range diskKS.byID {
		if diskRec.IsRevoked() {
			if localRec, ok := ks.byID[id]; ok {
				if len(localRec.WrappedDEK) > 0 {
					zeroBytes(localRec.WrappedDEK)
					localRec.WrappedDEK = nil
				}
				if localRec.RevokedAt == 0 {
					localRec.RevokedAt = diskRec.RevokedAt
				}
			} else {
				ks.byID[id] = diskRec
			}
		} else {
			if localRec, ok := ks.byID[id]; !ok {
				ks.byID[id] = diskRec
			} else if !localRec.IsRevoked() {
				if _, preserve := preserveLocalIDs[id]; !preserve {
					// Incorporate committed updates (e.g., cross-handle KEK rotation).
					localRec.KEKID = diskRec.KEKID
					localRec.WrappedDEK = append([]byte(nil), diskRec.WrappedDEK...)
				}
			}
		}
	}
	for tenant, diskKeyID := range diskKS.activeByTenant {
		if tenant == preserveLocalTenant {
			continue
		}
		ks.activeByTenant[tenant] = diskKeyID
	}
	return info, nil
}

// persistWithCoordLocked merges any disk updates and writes ks atomically.
// Caller must hold ks.mu and (when non-nil) ks.coord.mu + interprocess flock.
func (ks *KeyStore) persistWithCoordLocked(preserveLocalIDs map[string]struct{}, preserveLocalTenant string, preserveLocalDefault bool) error {
	// Preserve live DEKs, KEK rotations, active mappings, and revocations written by other handles.
	if _, err := ks.mergeDiskStateLocked(preserveLocalIDs, preserveLocalTenant, preserveLocalDefault); err != nil {
		return err
	}

	deks := make([]DEKRecord, 0, len(ks.byID))
	for _, rec := range ks.byID {
		deks = append(deks, rec.clone())
	}
	sort.Slice(deks, func(i, j int) bool {
		if deks[i].CreatedAt != deks[j].CreatedAt {
			return deks[i].CreatedAt < deks[j].CreatedAt
		}
		return deks[i].KeyID < deks[j].KeyID
	})
	doc := keyStoreFile{
		Version:        1,
		DefaultKEKID:   ks.defaultKEKID,
		ActiveByTenant: ks.activeByTenant,
		DEKs:           deks,
	}
	data, err := jsoncodec.MarshalIndent(&doc, "", "  ")
	if err != nil {
		return fmt.Errorf("crypto: marshal keystore: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(ks.path)
	tmp, err := os.CreateTemp(dir, ".keystore-*.tmp")
	if err != nil {
		return fmt.Errorf("crypto: create temp keystore: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("crypto: chmod temp keystore: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("crypto: write temp keystore: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("crypto: sync temp keystore: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("crypto: close temp keystore: %w", err)
	}
	if err := os.Rename(tmpPath, ks.path); err != nil {
		return fmt.Errorf("crypto: atomic rename keystore: %w", err)
	}
	cleanup = false
	if dirF, err := os.Open(dir); err == nil {
		syncErr := dirF.Sync()
		_ = dirF.Close()
		if syncErr != nil {
			return fmt.Errorf("crypto: sync keystore dir: %w", syncErr)
		}
	}
	ks.lastDiskDefaultKEK = ks.defaultKEKID
	if info, statErr := os.Stat(ks.path); statErr == nil && info.Size() > 0 {
		ks.lastFileSize.Store(info.Size())
		ks.lastModUnixNano.Store(info.ModTime().UnixNano())
		ks.hasSnapshot.Store(true)
	}
	if ks.coord != nil {
		ks.seenGen.Store(ks.coord.gen.Add(1))
	}
	return nil
}

func (ks *KeyStore) loadJSON(raw []byte) error {
	var scratch []byte
	return jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		switch string(key) {
		case "default_kek_id":
			s, err := jsoncodec.String(val, dt, &scratch)
			if err != nil {
				return err
			}
			ks.defaultKEKID = s
		case "active_by_tenant":
			if dt == jsonparser.Null {
				return nil
			}
			return jsoncodec.DecodeObject(val, func(tk, tv []byte, tdt jsonparser.ValueType) error {
				s, err := jsoncodec.String(tv, tdt, &scratch)
				if err != nil {
					return err
				}
				ks.activeByTenant[string(tk)] = s
				return nil
			})
		case "deks":
			if dt == jsonparser.Null {
				return nil
			}
			return jsoncodec.DecodeArray(val, func(elem []byte, edt jsonparser.ValueType) error {
				rec, err := decodeDEKRecord(elem, &scratch)
				if err != nil {
					return err
				}
				if rec.KeyID != "" {
					cp := rec
					ks.byID[rec.KeyID] = &cp
				}
				return nil
			})
		}
		return nil
	})
}

func decodeDEKRecord(raw []byte, scratch *[]byte) (DEKRecord, error) {
	var rec DEKRecord
	err := jsoncodec.DecodeObject(raw, func(key, val []byte, dt jsonparser.ValueType) error {
		var err error
		switch string(key) {
		case "key_id":
			rec.KeyID, err = jsoncodec.String(val, dt, scratch)
		case "tenant_id":
			rec.TenantID, err = jsoncodec.String(val, dt, scratch)
		case "kek_id":
			rec.KEKID, err = jsoncodec.String(val, dt, scratch)
		case "wrapped_dek":
			if dt == jsonparser.Null {
				rec.WrappedDEK = nil
				return nil
			}
			var b64 string
			b64, err = jsoncodec.String(val, dt, scratch)
			if err != nil {
				return err
			}
			if b64 != "" {
				rec.WrappedDEK, err = base64.StdEncoding.DecodeString(b64)
			}
		case "alg":
			rec.Alg, err = jsoncodec.String(val, dt, scratch)
		case "created_at":
			rec.CreatedAt, err = jsoncodec.Int64(val, dt)
		case "revoked_at":
			rec.RevokedAt, err = jsoncodec.Int64(val, dt)
		}
		return err
	})
	return rec, err
}

// DEKStatus exposes non-secret metadata for a single DEK entry in a keystore.
type DEKStatus struct {
	KeyID     string `json:"key_id"`
	TenantID  string `json:"tenant_id"`
	KEKID     string `json:"kek_id"`
	Alg       string `json:"alg"`
	CreatedAt int64  `json:"created_at"`
	RevokedAt int64  `json:"revoked_at,omitempty"`
	Revoked   bool   `json:"revoked"`
	Active    bool   `json:"active"`
}

// KeyStoreStatus summarizes a keystore file without requiring KEK credentials.
type KeyStoreStatus struct {
	Path         string      `json:"path"`
	DefaultKEKID string      `json:"default_kek_id"`
	TotalDEKs    int         `json:"total_deks"`
	ActiveDEKs   int         `json:"active_deks"`
	RevokedDEKs  int         `json:"revoked_deks"`
	Tenants      int         `json:"tenants"`
	DEKs         []DEKStatus `json:"deks"`
}

type noOpDeniedProvider struct{}

func (noOpDeniedProvider) WrapDEK(context.Context, string, []byte) ([]byte, error) {
	return nil, errors.New("crypto: KEK wrap unavailable in offline keystore operation")
}

func (noOpDeniedProvider) UnwrapDEK(context.Context, string, []byte) ([]byte, error) {
	return nil, errors.New("crypto: KEK unwrap unavailable in offline keystore operation")
}

// InspectKeyStore loads non-secret metadata from an existing keystore file
// without requiring KEK credentials.
func InspectKeyStore(path string) (KeyStoreStatus, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return KeyStoreStatus{}, errors.New("crypto: keystore path is required")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return KeyStoreStatus{}, fmt.Errorf("crypto: read keystore %q: %w", path, err)
	}
	ks := &KeyStore{
		path:           path,
		byID:           make(map[string]*DEKRecord),
		activeByTenant: make(map[string]string),
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := ks.loadJSON(raw); err != nil {
			return KeyStoreStatus{}, fmt.Errorf("crypto: decode keystore %q: %w", path, err)
		}
	}
	st := KeyStoreStatus{
		Path:         path,
		DefaultKEKID: ks.defaultKEKID,
		TotalDEKs:    len(ks.byID),
		Tenants:      len(ks.activeByTenant),
		DEKs:         make([]DEKStatus, 0, len(ks.byID)),
	}
	for _, rec := range ks.byID {
		revoked := rec.IsRevoked()
		active := !revoked && ks.activeByTenant[rec.TenantID] == rec.KeyID
		if revoked {
			st.RevokedDEKs++
		} else {
			st.ActiveDEKs++
		}
		st.DEKs = append(st.DEKs, DEKStatus{
			KeyID:     rec.KeyID,
			TenantID:  rec.TenantID,
			KEKID:     rec.KEKID,
			Alg:       rec.Alg,
			CreatedAt: rec.CreatedAt,
			RevokedAt: rec.RevokedAt,
			Revoked:   revoked,
			Active:    active,
		})
	}
	sort.Slice(st.DEKs, func(i, j int) bool {
		if st.DEKs[i].TenantID != st.DEKs[j].TenantID {
			return st.DEKs[i].TenantID < st.DEKs[j].TenantID
		}
		if st.DEKs[i].CreatedAt != st.DEKs[j].CreatedAt {
			return st.DEKs[i].CreatedAt < st.DEKs[j].CreatedAt
		}
		return st.DEKs[i].KeyID < st.DEKs[j].KeyID
	})
	return st, nil
}

// ShredTenantInKeyStore revokes and zeroes all DEKs belonging to tenantID in an
// existing keystore file without requiring KEK credentials.
func ShredTenantInKeyStore(ctx context.Context, path, tenantID string) (int, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return 0, errors.New("crypto: keystore path is required")
	}
	if strings.TrimSpace(tenantID) == "" {
		return 0, errors.New("crypto: tenant_id is required")
	}
	coord := getKeyStorePathCoord(path)
	coord.mu.Lock()
	unlockFile, lockErr := lockKeyStoreFile(path + ".lock")
	if lockErr != nil {
		coord.mu.Unlock()
		return 0, lockErr
	}
	raw, statInfo, err := readFileWithStat(path)
	curGen := coord.gen.Load()
	unlockFile()
	coord.mu.Unlock()
	if err != nil {
		return 0, fmt.Errorf("crypto: read keystore %q: %w", path, err)
	}
	ks := &KeyStore{
		path:           path,
		provider:       noOpDeniedProvider{},
		coord:          coord,
		byID:           make(map[string]*DEKRecord),
		activeByTenant: make(map[string]string),
	}
	ks.seenGen.Store(curGen)
	if statInfo != nil && statInfo.Size() > 0 {
		ks.lastFileSize.Store(statInfo.Size())
		ks.lastModUnixNano.Store(statInfo.ModTime().UnixNano())
		ks.hasSnapshot.Store(true)
	}
	if len(strings.TrimSpace(string(raw))) > 0 {
		if err := ks.loadJSON(raw); err != nil {
			return 0, fmt.Errorf("crypto: decode keystore %q: %w", path, err)
		}
		ks.lastDiskDefaultKEK = ks.defaultKEKID
	}
	return ks.RevokeTenantDEK(ctx, tenantID)
}
