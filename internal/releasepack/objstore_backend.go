package releasepack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/buger/jsonparser"
	"github.com/tree-db/treedb-repo-mcp/internal/jsoncodec"
	"treedb.dev/objstore"
)

const (
	// DefaultRollbackPointerKey is the relative object key used to retain a
	// previous live snapshot manifest so rollback-safe GC never sweeps it.
	DefaultRollbackPointerKey = "rollback-manifest.json"
	// DefaultLiveManifestKey is the relative object key of the live pointer
	// manifest managed by treedb.dev/objstore.
	DefaultLiveManifestKey = "manifest.json"
)

// ObjectStoreProvider identifies the object-storage backend flavor configured
// via ObjectStoreConfig.
type ObjectStoreProvider string

const (
	// ObjectStoreProviderR2 targets Cloudflare R2 via AWS SigV4.
	ObjectStoreProviderR2 ObjectStoreProvider = "r2"
	// ObjectStoreProviderS3 targets AWS S3 Standard via AWS SigV4.
	ObjectStoreProviderS3 ObjectStoreProvider = "s3"
	// ObjectStoreProviderS3Express targets AWS S3 Express One Zone directory
	// buckets via CreateSession + SigV4 ("s3express").
	ObjectStoreProviderS3Express ObjectStoreProvider = "s3express"
	// ObjectStoreProviderMinIO targets MinIO or generic S3-compatible servers
	// via AWS SigV4.
	ObjectStoreProviderMinIO ObjectStoreProvider = "minio"
	// ObjectStoreProviderGCS targets Google Cloud Storage XML/HMAC API via SigV4.
	ObjectStoreProviderGCS ObjectStoreProvider = "gcs"
	// ObjectStoreProviderFS targets a local filesystem directory (tests/staging).
	ObjectStoreProviderFS ObjectStoreProvider = "fs"
	// ObjectStoreProviderHTTP targets a plain HTTP endpoint (tests/pre-signed).
	ObjectStoreProviderHTTP ObjectStoreProvider = "http"
)

// ObjectStoreConfig configures a zero-SDK treedb.dev/objstore backend for
// publishing, pulling, verifying, and rollback-safe GC of treedb-repo-mcp
// snapshots without hitting the 998/1,000 GitHub Release asset limit (#637).
type ObjectStoreConfig struct {
	Provider        ObjectStoreProvider
	Endpoint        string
	Bucket          string
	Prefix          string
	Region          string
	AZID            string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Headers         map[string]string
	HTTPClient      *http.Client
	Now             func() time.Time
}

// LoadObjectStoreConfigFromEnv loads ObjectStoreConfig from TREEDB_OBJSTORE_*
// environment variables with standard AWS_* credential fallbacks. If getenv is
// nil, os.Getenv is used. Credentials are never logged or returned in errors.
func LoadObjectStoreConfigFromEnv(getenv func(string) string) ObjectStoreConfig {
	if getenv == nil {
		getenv = os.Getenv
	}
	firstNonEmpty := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(getenv(k)); v != "" {
				return v
			}
		}
		return ""
	}
	return ObjectStoreConfig{
		Provider:        ObjectStoreProvider(strings.ToLower(firstNonEmpty("TREEDB_OBJSTORE_PROVIDER"))),
		Endpoint:        firstNonEmpty("TREEDB_OBJSTORE_ENDPOINT"),
		Bucket:          firstNonEmpty("TREEDB_OBJSTORE_BUCKET"),
		Prefix:          firstNonEmpty("TREEDB_OBJSTORE_PREFIX"),
		Region:          firstNonEmpty("TREEDB_OBJSTORE_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"),
		AZID:            firstNonEmpty("TREEDB_OBJSTORE_AZID"),
		AccessKeyID:     firstNonEmpty("TREEDB_OBJSTORE_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID"),
		SecretAccessKey: firstNonEmpty("TREEDB_OBJSTORE_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY"),
		SessionToken:    firstNonEmpty("TREEDB_OBJSTORE_SESSION_TOKEN", "AWS_SESSION_TOKEN"),
	}
}

// Validate checks that ObjectStoreConfig has the required fields for its
// configured provider without exposing secret credential values.
func (c ObjectStoreConfig) Validate() error {
	p := ObjectStoreProvider(strings.ToLower(strings.TrimSpace(string(c.Provider))))
	if p == "" {
		return errors.New("releasepack: objstore provider is required")
	}
	switch p {
	case ObjectStoreProviderFS:
		if strings.TrimSpace(c.Endpoint) == "" {
			return errors.New("releasepack: objstore fs provider requires Endpoint (root directory)")
		}
		return nil
	case ObjectStoreProviderHTTP:
		if _, err := c.BaseURL(); err != nil {
			return err
		}
		return nil
	case ObjectStoreProviderS3Express:
		if strings.TrimSpace(c.Bucket) == "" {
			return errors.New("releasepack: objstore s3express provider requires Bucket")
		}
		if strings.TrimSpace(c.Region) == "" {
			return errors.New("releasepack: objstore s3express provider requires Region")
		}
		if strings.TrimSpace(c.AccessKeyID) == "" || strings.TrimSpace(c.SecretAccessKey) == "" {
			return errors.New("releasepack: objstore s3express provider requires AccessKeyID and SecretAccessKey")
		}
		return nil
	case ObjectStoreProviderR2, ObjectStoreProviderS3, ObjectStoreProviderMinIO, ObjectStoreProviderGCS:
		if _, err := c.BaseURL(); err != nil {
			return err
		}
		if strings.TrimSpace(c.AccessKeyID) == "" || strings.TrimSpace(c.SecretAccessKey) == "" {
			return fmt.Errorf("releasepack: objstore %s provider requires AccessKeyID and SecretAccessKey", p)
		}
		return nil
	default:
		return fmt.Errorf("releasepack: unsupported objstore provider %q", c.Provider)
	}
}

// effectiveRegion resolves the SigV4 signing region for the provider.
func (c ObjectStoreConfig) effectiveRegion() string {
	if r := strings.TrimSpace(c.Region); r != "" {
		return r
	}
	switch ObjectStoreProvider(strings.ToLower(strings.TrimSpace(string(c.Provider)))) {
	case ObjectStoreProviderR2, ObjectStoreProviderGCS:
		return "auto"
	default:
		return "us-east-1"
	}
}

// BaseURL returns the normalized HTTP(S) bucket base URL for URL-addressed
// providers (r2, s3, minio, gcs, http).
func (c ObjectStoreConfig) BaseURL() (string, error) {
	p := ObjectStoreProvider(strings.ToLower(strings.TrimSpace(string(c.Provider))))
	endpoint := strings.TrimSpace(c.Endpoint)
	bucket := strings.Trim(strings.TrimSpace(c.Bucket), "/")

	if endpoint == "" {
		switch p {
		case ObjectStoreProviderGCS:
			endpoint = "https://storage.googleapis.com"
		case ObjectStoreProviderS3:
			if bucket == "" {
				return "", errors.New("releasepack: objstore s3 provider requires Bucket or Endpoint")
			}
			endpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", c.effectiveRegion())
		default:
			return "", fmt.Errorf("releasepack: objstore %s provider requires Endpoint", p)
		}
	}

	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("releasepack: invalid objstore endpoint %q", endpoint)
	}

	if bucket != "" {
		if strings.ContainsAny(bucket, `/\`) || bucket == "." || bucket == ".." {
			return "", fmt.Errorf("releasepack: invalid objstore bucket %q", c.Bucket)
		}
		basePath := strings.TrimRight(u.Path, "/")
		if !strings.HasSuffix(basePath, "/"+bucket) {
			u.Path = basePath + "/" + bucket
		}
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// NewObjectStoreBackend constructs a treedb.dev/objstore Backend from cfg.
//
// Upgrade hook: treedb.dev v0.1.24 exposes NewS3SigV4Backend,
// NewS3ExpressBackend, NewHTTPBackend, and NewFSBackend. Once treedb.dev is
// upgraded to a release providing objstore.NewR2Backend /
// objstore.NewS3CompatBackend, switch the r2/s3/minio/gcs cases to call them
// directly.
func NewObjectStoreBackend(cfg ObjectStoreConfig) (objstore.Backend, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	p := ObjectStoreProvider(strings.ToLower(strings.TrimSpace(string(cfg.Provider))))
	switch p {
	case ObjectStoreProviderFS:
		return objstore.NewFSBackend(strings.TrimSpace(cfg.Endpoint))
	case ObjectStoreProviderHTTP:
		baseURL, err := cfg.BaseURL()
		if err != nil {
			return nil, err
		}
		return objstore.NewHTTPBackend(baseURL, cfg.HTTPClient, cfg.Headers), nil
	case ObjectStoreProviderS3Express:
		return objstore.NewS3ExpressBackend(objstore.S3ExpressConfig{
			Bucket:          strings.TrimSpace(cfg.Bucket),
			AZID:            strings.TrimSpace(cfg.AZID),
			Region:          strings.TrimSpace(cfg.Region),
			AccessKeyID:     strings.TrimSpace(cfg.AccessKeyID),
			SecretAccessKey: strings.TrimSpace(cfg.SecretAccessKey),
			SessionToken:    strings.TrimSpace(cfg.SessionToken),
			EndpointURL:     strings.TrimSpace(cfg.Endpoint),
			Now:             cfg.Now,
		}, cfg.HTTPClient, cfg.Headers)
	case ObjectStoreProviderR2, ObjectStoreProviderS3, ObjectStoreProviderMinIO, ObjectStoreProviderGCS:
		baseURL, err := cfg.BaseURL()
		if err != nil {
			return nil, err
		}
		return objstore.NewS3SigV4Backend(baseURL, objstore.SigV4Config{
			AccessKeyID:     strings.TrimSpace(cfg.AccessKeyID),
			SecretAccessKey: strings.TrimSpace(cfg.SecretAccessKey),
			SessionToken:    strings.TrimSpace(cfg.SessionToken),
			Region:          cfg.effectiveRegion(),
			Service:         "s3",
			Now:             cfg.Now,
		}, cfg.HTTPClient, cfg.Headers)
	default:
		return nil, fmt.Errorf("releasepack: unsupported objstore provider %q", cfg.Provider)
	}
}

// ObjectStoreSnapshotAdapter adapts treedb.dev/objstore for publishing,
// pulling, verifying, and rollback-safe garbage collection of treedb-repo-mcp
// release packs alongside existing GitHub Release consumers.
type ObjectStoreSnapshotAdapter struct {
	backend objstore.Backend
	prefix  string
}

// NewObjectStoreSnapshotAdapter constructs an adapter scoped to prefix inside
// backend. Prefix may be empty for bucket-root namespaces.
func NewObjectStoreSnapshotAdapter(backend objstore.Backend, prefix string) (*ObjectStoreSnapshotAdapter, error) {
	if backend == nil {
		return nil, errors.New("releasepack: objstore backend is nil")
	}
	cleanPrefix, err := cleanObjStorePrefix(prefix)
	if err != nil {
		return nil, err
	}
	return &ObjectStoreSnapshotAdapter{
		backend: backend,
		prefix:  cleanPrefix,
	}, nil
}

// Backend returns the underlying objstore.Backend.
func (a *ObjectStoreSnapshotAdapter) Backend() objstore.Backend {
	return a.backend
}

// Prefix returns the canonical key prefix managed by this adapter.
func (a *ObjectStoreSnapshotAdapter) Prefix() string {
	return a.prefix
}

func cleanObjStorePrefix(prefix string) (string, error) {
	trimmed := strings.TrimSpace(strings.ReplaceAll(prefix, "\\", "/"))
	trimmed = strings.Trim(trimmed, "/")
	if trimmed == "" {
		return "", nil
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("releasepack: invalid objstore prefix %q", prefix)
		}
	}
	return path.Clean(trimmed), nil
}

func (a *ObjectStoreSnapshotAdapter) joinKey(rel string) string {
	rel = strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/")), "/")
	if a.prefix == "" {
		return rel
	}
	return a.prefix + "/" + rel
}

func (a *ObjectStoreSnapshotAdapter) snapshotManifestKey(snapID string) string {
	return a.joinKey("snapshots/" + snapID + "/" + DefaultLiveManifestKey)
}

func (a *ObjectStoreSnapshotAdapter) snapshotPackManifestKey(snapID string) string {
	return a.joinKey("snapshots/" + snapID + "/" + ManifestFileName)
}

func (a *ObjectStoreSnapshotAdapter) relativeMetaFile(snapID, name string) string {
	return "snapshots/" + snapID + "/" + path.Base(name)
}

func (a *ObjectStoreSnapshotAdapter) snapshotAssetKey(snapID, name string) string {
	return a.joinKey(a.relativeMetaFile(snapID, name))
}

func (a *ObjectStoreSnapshotAdapter) resolveObjectKey(rel string) string {
	return a.joinKey(rel)
}

func (a *ObjectStoreSnapshotAdapter) relativeContentObjectKey(shaHex, assetName string) string {
	shaHex = strings.ToLower(strings.TrimSpace(shaHex))
	return "objects/" + shaHex[:2] + "/" + shaHex + "/" + path.Base(assetName)
}

// PublishPackOptions configures ObjectStoreSnapshotAdapter.PublishPack.
type PublishPackOptions struct {
	// SnapshotID overrides the generated snapshot ID. Must be a single safe
	// path segment without slashes.
	SnapshotID string
	// CreatedAt overrides the RFC3339UTC manifest timestamp.
	CreatedAt time.Time
	// BlockSize records the remote range block size on the objstore manifest.
	BlockSize int64
	// ExpectedETag enables CAS-fenced promotion on ConditionalBackend. When
	// empty and the backend supports ConditionalBackend, PublishPack attempts
	// create-if-absent semantics.
	ExpectedETag string
	// AllowUnconditional permits publishing via objstore.PublishManifest when
	// the backend does not implement ConditionalBackend or when overwriting an
	// existing live manifest without ExpectedETag.
	AllowUnconditional bool
	// RollbackPointerKey, when non-empty, saves the previously live
	// SnapshotManifest bytes to <prefix>/<RollbackPointerKey> after promoting
	// the new snapshot so rollback-safe GC retains it.
	RollbackPointerKey string
}

// PublishPackResult summarizes objects uploaded and the committed manifest.
type PublishPackResult struct {
	SnapshotManifest *objstore.SnapshotManifest
	ETag             string
	ObjectsUploaded  int
	ObjectsReused    int
	BytesUploaded    int64
}

// RollbackPointerError is returned by PublishPack when the live manifest
// commit succeeded but updating the rollback pointer failed. Callers can
// detect it via errors.As, inspect the committed PublishPackResult, and retry
// only the rollback pointer write.
type RollbackPointerError struct {
	SnapshotID string
	ETag       string
	Key        string
	Err        error
}

func (e *RollbackPointerError) Error() string {
	return fmt.Sprintf("releasepack: snapshot %q committed (etag %q) but update rollback pointer %q failed: %v", e.SnapshotID, e.ETag, e.Key, e.Err)
}

func (e *RollbackPointerError) Unwrap() error {
	return e.Err
}

// PublishPack uploads a built releasepack.PackResult using treedb.dev/objstore's
// GC-native layout (<prefix>/snapshots/<snapID>/... and
// <prefix>/objects/<2-hex>/<64-hex>/...), stores the companion
// treedb-index-manifest.json for existing releasepack consumers, and commits
// the live pointer manifest.
func (a *ObjectStoreSnapshotAdapter) PublishPack(ctx context.Context, res PackResult, opts PublishPackOptions) (PublishPackResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var out PublishPackResult

	snapID := strings.TrimSpace(opts.SnapshotID)
	if snapID == "" {
		var err error
		snapID, err = defaultSnapshotID(res.Manifest, opts.CreatedAt)
		if err != nil {
			return out, err
		}
	}
	if strings.ContainsAny(snapID, `/\`) || snapID == "." || snapID == ".." {
		return out, fmt.Errorf("releasepack: invalid snapshot_id %q", snapID)
	}

	// Reject unsupported promotion fences and invalid rollback pointer keys
	// before uploading any object.
	rollbackPointerKey, err := normalizeRollbackPointerKey(opts.RollbackPointerKey)
	if err != nil {
		return out, err
	}
	expectedETag := strings.TrimSpace(opts.ExpectedETag)
	condBackend, hasCondInterface := a.backend.(objstore.ConditionalBackend)
	supportsCond := hasCondInterface && objstore.SupportsConditional(a.backend)
	if !supportsCond && !opts.AllowUnconditional {
		if expectedETag != "" {
			return out, errors.New("releasepack: backend does not support conditional publish for ExpectedETag; set AllowUnconditional to proceed unfenced")
		}
		return out, errors.New("releasepack: backend does not support conditional publish; set AllowUnconditional to proceed unfenced")
	}
	useConditional := supportsCond && !opts.AllowUnconditional
	var immutableCond objstore.ConditionalBackend
	if supportsCond {
		immutableCond = condBackend
	}

	createdAt := opts.CreatedAt.UTC()
	if createdAt.IsZero() {
		if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(res.Manifest.BuiltAt)); err == nil {
			createdAt = ts.UTC()
		} else {
			createdAt = time.Now().UTC()
		}
	}

	// Capture existing live manifest bytes before promotion if rollback retention is requested.
	var prevLiveRaw []byte
	if rollbackPointerKey != "" {
		raw, err := a.backend.Get(ctx, a.joinKey(DefaultLiveManifestKey))
		if err == nil {
			if prevManifest, jsonErr := decodeSnapshotManifestJSON(raw); jsonErr == nil && prevManifest.SnapshotID != "" && prevManifest.SnapshotID != snapID {
				prevLiveRaw = raw
			}
		} else if !errors.Is(err, objstore.ErrNotFound) {
			return out, fmt.Errorf("releasepack: read previous live manifest for rollback pointer: %w", err)
		}
	}

	// Choose the meta archive: prefer the tiny index-only archive when emitted.
	metaPath := strings.TrimSpace(res.RemoteIndexArchivePath)
	metaName := strings.TrimSpace(res.Manifest.RemoteIndexArchiveName)
	metaSHA := strings.ToLower(strings.TrimSpace(res.Manifest.RemoteIndexArchiveSHA256))
	metaBytes := res.Manifest.RemoteIndexArchiveBytes
	if metaPath == "" {
		metaPath = strings.TrimSpace(res.ArchivePath)
		metaName = strings.TrimSpace(res.Manifest.ArchiveName)
		metaSHA = strings.ToLower(strings.TrimSpace(res.Manifest.ArchiveSHA256))
		metaBytes = res.Manifest.ArchiveBytes
	}
	if metaPath == "" {
		return out, errors.New("releasepack: PackResult is missing archive path")
	}
	if metaName == "" {
		metaName = filepath.Base(metaPath)
	}
	metaData, err := os.ReadFile(metaPath)
	if err != nil {
		return out, fmt.Errorf("releasepack: read meta archive %q: %w", metaPath, err)
	}
	metaSum := sha256.Sum256(metaData)
	actualMetaSHA := hex.EncodeToString(metaSum[:])
	actualMetaBytes := int64(len(metaData))
	if metaBytes > 0 && actualMetaBytes != metaBytes {
		return out, fmt.Errorf("releasepack: meta archive %q size mismatch: got %d want %d", metaPath, actualMetaBytes, metaBytes)
	}
	if metaSHA != "" && actualMetaSHA != metaSHA {
		return out, fmt.Errorf("releasepack: meta archive %q sha256 mismatch: got %s want %s", metaPath, actualMetaSHA, metaSHA)
	}
	if metaSHA == "" {
		metaSHA = actualMetaSHA
	}
	if metaBytes <= 0 {
		metaBytes = actualMetaBytes
	}

	// Prepare companion manifest bytes and upload immutable snapshot metadata.
	packManifestBytes, err := EncodeManifestJSON(res.Manifest)
	if err != nil {
		return out, fmt.Errorf("releasepack: marshal companion manifest: %w", err)
	}
	metaKey := a.snapshotAssetKey(snapID, metaName)
	metaUploaded, err := a.putImmutableBytes(ctx, immutableCond, metaKey, metaData, "application/zstd")
	if err != nil {
		return out, fmt.Errorf("releasepack: upload meta archive %q: %w", metaKey, err)
	}
	if metaUploaded {
		out.ObjectsUploaded++
		out.BytesUploaded += int64(len(metaData))
	} else {
		out.ObjectsReused++
	}

	// Upload content-addressed remote segments & column assets.
	segPathByBase := make(map[string]string, len(res.RemoteSegmentPaths))
	for _, p := range res.RemoteSegmentPaths {
		segPathByBase[filepath.Base(p)] = p
	}
	var objSegs []objstore.RemoteObjectRef
	var objCols []objstore.RemoteObjectRef
	for _, seg := range res.Manifest.RemoteSegments {
		localPath, ok := segPathByBase[path.Base(seg.AssetName)]
		if !ok {
			return out, fmt.Errorf("releasepack: missing local path for remote segment asset %q", seg.AssetName)
		}
		shaHex := strings.ToLower(strings.TrimSpace(seg.SHA256))
		if len(shaHex) != 64 {
			return out, fmt.Errorf("releasepack: invalid sha256 %q for remote segment %q", seg.SHA256, seg.Path)
		}
		relObjKey := a.relativeContentObjectKey(shaHex, seg.AssetName)
		objKey := a.joinKey(relObjKey)
		uploaded, nBytes, err := a.putFileIfNeeded(ctx, immutableCond, objKey, localPath, seg.Bytes, shaHex, "application/octet-stream")
		if err != nil {
			return out, fmt.Errorf("releasepack: upload remote segment %q: %w", objKey, err)
		}
		if uploaded {
			out.ObjectsUploaded++
			out.BytesUploaded += nBytes
		} else {
			out.ObjectsReused++
		}

		relPath := strings.TrimPrefix(path.Clean(strings.ReplaceAll(seg.Path, "\\", "/")), "treedb/")
		ref := objstore.RemoteObjectRef{
			Path:      relPath,
			ObjectKey: relObjKey,
			Bytes:     seg.Bytes,
			SHA256:    shaHex,
		}
		if IsRemoteColumnAssetPath(seg.Path) && strings.HasSuffix(relPath, ".tca") {
			objCols = append(objCols, ref)
		} else {
			objSegs = append(objSegs, ref)
		}
	}

	// Upload companion releasepack treedb-index-manifest.json under the versioned snapshot prefix.
	packManifestKey := a.snapshotPackManifestKey(snapID)
	packUploaded, err := a.putImmutableBytes(ctx, immutableCond, packManifestKey, packManifestBytes, "application/json")
	if err != nil {
		return out, fmt.Errorf("releasepack: upload companion manifest %q: %w", packManifestKey, err)
	}
	if packUploaded {
		out.ObjectsUploaded++
		out.BytesUploaded += int64(len(packManifestBytes))
	} else {
		out.ObjectsReused++
	}

	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = objstore.DefaultBlockSize
	}
	objManifest := &objstore.SnapshotManifest{
		SchemaVersion:      objstore.SnapshotManifestSchemaVersion,
		SnapshotID:         snapID,
		CreatedAtUTC:       createdAt.Format(time.RFC3339Nano),
		MetaFile:           a.relativeMetaFile(snapID, metaName),
		MetaSHA256:         metaSHA,
		MetaBytes:          metaBytes,
		BlockSize:          blockSize,
		RemoteSegments:     objSegs,
		RemoteColumnAssets: objCols,
	}

	var newETag string
	if useConditional {
		newETag, err = objstore.PublishManifestConditional(ctx, condBackend, a.prefix, objManifest, expectedETag)
		if err != nil {
			return out, fmt.Errorf("releasepack: conditional publish manifest: %w", err)
		}
	} else {
		if err := objstore.PublishManifest(ctx, a.backend, a.prefix, objManifest); err != nil {
			return out, fmt.Errorf("releasepack: publish manifest: %w", err)
		}
	}

	// Populate committed manifest and ETag before rollback pointer update so
	// callers can inspect the committed result and retry only the rollback write.
	out.SnapshotManifest = objManifest
	out.ETag = newETag

	// Update rollback pointer only after live pointer promotion succeeded,
	// fenced on the just-committed live manifest ETag so a delayed older
	// publisher never overwrites a newer publisher's rollback target.
	if len(prevLiveRaw) > 0 && rollbackPointerKey != "" {
		rbKey := a.joinKey(rollbackPointerKey)
		if err := a.UpdateRollbackPointer(ctx, rollbackPointerKey, newETag, prevLiveRaw); err != nil {
			return out, &RollbackPointerError{
				SnapshotID: snapID,
				ETag:       newETag,
				Key:        rbKey,
				Err:        err,
			}
		}
	}

	return out, nil
}

// UpdateRollbackPointer writes prevLiveRaw to <prefix>/<rollbackPointerKey>
// only when the live manifest ETag still matches expectedLiveETag. When the
// backend implements ConditionalBackend, the rollback pointer write itself is
// also guarded with PutIfAbsent/PutIfMatch and re-checked against the live
// manifest ETag on ErrPreconditionFailed so a delayed older publisher never
// overwrites a newer publisher's rollback target.
//
// Callers retrying a RollbackPointerError from PublishPack should pass the
// committed PublishPackResult.ETag as expectedLiveETag.
func (a *ObjectStoreSnapshotAdapter) UpdateRollbackPointer(ctx context.Context, rollbackPointerKey, expectedLiveETag string, prevLiveRaw []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(prevLiveRaw) == 0 {
		return nil
	}
	normKey, err := normalizeRollbackPointerKey(rollbackPointerKey)
	if err != nil {
		return err
	}
	if normKey == "" {
		return errors.New("releasepack: rollback pointer key is required")
	}
	rbKey := a.joinKey(normKey)
	expectedLiveETag = strings.TrimSpace(expectedLiveETag)

	condBackend, hasCondInterface := a.backend.(objstore.ConditionalBackend)
	supportsCond := hasCondInterface && objstore.SupportsConditional(a.backend)

	if expectedLiveETag == "" {
		return a.backend.Put(ctx, rbKey, prevLiveRaw, "application/json")
	}

	if !supportsCond {
		if err := a.checkLiveETag(ctx, expectedLiveETag); err != nil {
			return err
		}
		return a.backend.Put(ctx, rbKey, prevLiveRaw, "application/json")
	}

	const maxRetries = 4
	for attempt := 0; attempt < maxRetries; attempt++ {
		if err := a.checkLiveETag(ctx, expectedLiveETag); err != nil {
			return err
		}
		existing, rbETag, err := a.getWithETag(ctx, rbKey)
		if errors.Is(err, objstore.ErrNotFound) {
			_, err = condBackend.PutIfAbsent(ctx, rbKey, prevLiveRaw, "application/json")
		} else if err == nil {
			if bytes.Equal(existing, prevLiveRaw) {
				return nil
			}
			_, err = condBackend.PutIfMatch(ctx, rbKey, prevLiveRaw, "application/json", rbETag)
		} else {
			return err
		}
		if err == nil {
			return nil
		}
		if !errors.Is(err, objstore.ErrPreconditionFailed) {
			return err
		}
	}
	return fmt.Errorf("rollback pointer update for %q conflicted after %d attempts: %w", rbKey, maxRetries, objstore.ErrPreconditionFailed)
}

func (a *ObjectStoreSnapshotAdapter) checkLiveETag(ctx context.Context, expectedETag string) error {
	liveKey := a.joinKey(DefaultLiveManifestKey)
	meta, err := a.backend.Stat(ctx, liveKey)
	if err != nil {
		return fmt.Errorf("stat live manifest %q: %w", liveKey, err)
	}
	liveETag := strings.TrimSpace(meta.ETag)
	if liveETag != expectedETag {
		return fmt.Errorf("live manifest etag %q != expected etag %q: %w", liveETag, expectedETag, objstore.ErrPreconditionFailed)
	}
	return nil
}

func (a *ObjectStoreSnapshotAdapter) getWithETag(ctx context.Context, key string) ([]byte, string, error) {
	if gwe, ok := a.backend.(objstore.GetWithETagBackend); ok {
		return gwe.GetWithETag(ctx, key)
	}
	meta, err := a.backend.Stat(ctx, key)
	if err != nil {
		return nil, "", err
	}
	data, err := a.backend.Get(ctx, key)
	if err != nil {
		return nil, "", err
	}
	return data, strings.TrimSpace(meta.ETag), nil
}

func normalizeRollbackPointerKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return "", fmt.Errorf("releasepack: invalid rollback pointer key %q: path traversal not allowed", raw)
		}
	}
	cleaned := strings.TrimPrefix(path.Clean(normalized), "/")
	if cleaned == "" || cleaned == "." {
		return "", fmt.Errorf("releasepack: invalid rollback pointer key %q", raw)
	}
	if cleaned == DefaultLiveManifestKey {
		return "", fmt.Errorf("releasepack: rollback pointer key %q must not match live manifest key %q", raw, DefaultLiveManifestKey)
	}
	if cleaned == "snapshots" || strings.HasPrefix(cleaned, "snapshots/") {
		return "", fmt.Errorf("releasepack: rollback pointer key %q must not overlap reserved snapshots/ namespace", raw)
	}
	if cleaned == "objects" || strings.HasPrefix(cleaned, "objects/") {
		return "", fmt.Errorf("releasepack: rollback pointer key %q must not overlap reserved objects/ namespace", raw)
	}
	return cleaned, nil
}

// putImmutableBytes writes data to key using PutIfAbsent when condBackend is
// non-nil. On ErrPreconditionFailed it reads back the existing object and
// reuses it only if bytes match identically; otherwise it returns an immutable
// object collision error. On non-conditional backends (condBackend == nil) it
// falls back to verify-before-put.
func (a *ObjectStoreSnapshotAdapter) putImmutableBytes(ctx context.Context, condBackend objstore.ConditionalBackend, key string, data []byte, contentType string) (uploaded bool, err error) {
	if condBackend != nil {
		if _, err := condBackend.PutIfAbsent(ctx, key, data, contentType); err == nil {
			return true, nil
		} else if !errors.Is(err, objstore.ErrPreconditionFailed) {
			return false, err
		}
		existing, err := a.backend.Get(ctx, key)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(existing, data) {
			return false, fmt.Errorf("immutable object collision for %q: existing content differs", key)
		}
		return false, nil
	}

	exists, err := a.verifyImmutableBytesOrAbsent(ctx, key, data)
	if err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	if err := a.backend.Put(ctx, key, data, contentType); err != nil {
		return false, err
	}
	return true, nil
}

// verifyImmutableBytesOrAbsent checks whether key exists in the backend. If it
// does not exist, returns (false, nil). If it exists with identical bytes,
// returns (true, nil). If it exists with different size or content, returns an
// immutability collision error without mutating the stored object.
func (a *ObjectStoreSnapshotAdapter) verifyImmutableBytesOrAbsent(ctx context.Context, key string, data []byte) (exists bool, err error) {
	meta, err := a.backend.Stat(ctx, key)
	if err != nil {
		if errors.Is(err, objstore.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if meta.Size != int64(len(data)) {
		return true, fmt.Errorf("immutable object collision for %q: existing size %d != %d", key, meta.Size, len(data))
	}
	existing, err := a.backend.Get(ctx, key)
	if err != nil {
		return true, err
	}
	if !bytes.Equal(existing, data) {
		return true, fmt.Errorf("immutable object collision for %q: existing content differs", key)
	}
	return true, nil
}

func (a *ObjectStoreSnapshotAdapter) putFileIfNeeded(ctx context.Context, condBackend objstore.ConditionalBackend, key, localPath string, expectedBytes int64, expectedSHA, contentType string) (uploaded bool, nBytes int64, err error) {
	data, err := os.ReadFile(localPath)
	if err != nil {
		return false, 0, err
	}
	if expectedBytes < 0 || int64(len(data)) != expectedBytes {
		return false, 0, fmt.Errorf("local object size mismatch for %q: got %d want %d", key, len(data), expectedBytes)
	}
	sum := sha256.Sum256(data)
	actualSHA := hex.EncodeToString(sum[:])
	if actualSHA != expectedSHA {
		return false, 0, fmt.Errorf("local object sha256 mismatch for %q: got %s want %s", key, actualSHA, expectedSHA)
	}
	uploaded, err = a.putImmutableBytes(ctx, condBackend, key, data, contentType)
	if err != nil {
		return false, 0, err
	}
	if uploaded {
		return true, int64(len(data)), nil
	}
	return false, 0, nil
}

func defaultSnapshotID(m Manifest, createdAt time.Time) (string, error) {
	sha := strings.ToLower(strings.TrimSpace(m.IndexedSHA))
	if len(sha) > 12 {
		sha = sha[:12]
	}
	if sha == "" {
		sha = "snapshot"
	}
	ts := createdAt.UTC()
	if ts.IsZero() {
		if parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(m.BuiltAt)); err == nil {
			ts = parsed.UTC()
		} else {
			ts = time.Now().UTC()
		}
	}
	return fmt.Sprintf("snap-%s-%s", ts.Format("20060102T150405Z"), sha), nil
}

func hashLocalFile(filePath string) (shaHex string, size int64, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// PullOptions configures pulling manifests or verifying snapshots.
type PullOptions struct {
	// SnapshotID reads a specific versioned snapshot instead of the live pointer.
	SnapshotID string
	// ManifestKey overrides the relative live pointer manifest key (defaults to
	// "manifest.json"). Ignored when SnapshotID is set.
	ManifestKey string
}

// PullManifest fetches and parses the objstore.SnapshotManifest, its ETag (if
// supported by the backend), and the companion releasepack.Manifest when present.
func (a *ObjectStoreSnapshotAdapter) PullManifest(ctx context.Context, opts PullOptions) (*objstore.SnapshotManifest, *Manifest, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	key := a.manifestKeyForPull(opts)
	var (
		raw  []byte
		etag string
		err  error
	)
	if gwe, ok := a.backend.(objstore.GetWithETagBackend); ok {
		raw, etag, err = gwe.GetWithETag(ctx, key)
	} else {
		raw, err = a.backend.Get(ctx, key)
	}
	if err != nil {
		return nil, nil, "", err
	}
	snapManifest, err := decodeSnapshotManifestJSON(raw)
	if err != nil {
		return nil, nil, "", fmt.Errorf("releasepack: parse objstore manifest %q: %w", key, err)
	}
	if snapManifest.SnapshotID == "" {
		return nil, nil, "", fmt.Errorf("releasepack: objstore manifest %q missing snapshot_id", key)
	}

	var packManifest *Manifest
	packKey := a.snapshotPackManifestKey(snapManifest.SnapshotID)
	packRaw, err := a.backend.Get(ctx, packKey)
	if err == nil {
		parsed, parseErr := ParseManifestJSON(packRaw)
		if parseErr != nil {
			return nil, nil, "", fmt.Errorf("releasepack: parse companion manifest %q: %w", packKey, parseErr)
		}
		packManifest = &parsed
	} else if !errors.Is(err, objstore.ErrNotFound) {
		return nil, nil, "", fmt.Errorf("releasepack: fetch companion manifest %q: %w", packKey, err)
	}

	return &snapManifest, packManifest, etag, nil
}

func (a *ObjectStoreSnapshotAdapter) manifestKeyForPull(opts PullOptions) string {
	if snapID := strings.TrimSpace(opts.SnapshotID); snapID != "" {
		return a.snapshotManifestKey(snapID)
	}
	mk := strings.TrimSpace(opts.ManifestKey)
	if mk == "" {
		mk = DefaultLiveManifestKey
	}
	return a.joinKey(mk)
}

// PullAsset downloads key to dstPath atomically and verifies its SHA-256 digest
// when expectedSHA256 is non-empty.
func (a *ObjectStoreSnapshotAdapter) PullAsset(ctx context.Context, key, dstPath, expectedSHA256 string) (int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	data, err := a.backend.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	if exp := strings.ToLower(strings.TrimSpace(expectedSHA256)); exp != "" {
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != exp {
			return 0, fmt.Errorf("releasepack: sha256 mismatch for %q: got %s want %s", key, got, exp)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".objstore-pull-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, bytes.NewReader(data)); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Rename(tmpName, dstPath); err != nil {
		return 0, err
	}
	cleanup = false
	return int64(len(data)), nil
}

// VerifySnapshotOptions configures ObjectStoreSnapshotAdapter.VerifySnapshot.
type VerifySnapshotOptions struct {
	SnapshotID      string
	ManifestKey     string
	VerifyChecksums bool
}

// SnapshotVerifyReport summarizes the result of VerifySnapshot.
type SnapshotVerifyReport struct {
	SnapshotID          string
	MetaKey             string
	MetaBytes           int64
	RemoteSegmentsOK    int
	RemoteColumnAssetOK int
	HasCompanionPack    bool
	ChecksumsVerified   bool
}

// VerifySnapshot verifies that the manifest, meta archive, and every referenced
// remote segment/column asset exist with matching sizes (and SHA-256 digests
// when VerifyChecksums is true).
func (a *ObjectStoreSnapshotAdapter) VerifySnapshot(ctx context.Context, opts VerifySnapshotOptions) (*SnapshotVerifyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	snap, pack, _, err := a.PullManifest(ctx, PullOptions{
		SnapshotID:  opts.SnapshotID,
		ManifestKey: opts.ManifestKey,
	})
	if err != nil {
		return nil, err
	}
	metaKey := a.resolveObjectKey(snap.MetaFile)
	if err := a.verifyObject(ctx, metaKey, snap.MetaBytes, snap.MetaSHA256, opts.VerifyChecksums); err != nil {
		return nil, fmt.Errorf("releasepack: verify meta archive %q: %w", metaKey, err)
	}
	for _, seg := range snap.RemoteSegments {
		segKey := a.resolveObjectKey(seg.ObjectKey)
		if err := a.verifyObject(ctx, segKey, seg.Bytes, seg.SHA256, opts.VerifyChecksums); err != nil {
			return nil, fmt.Errorf("releasepack: verify remote segment %q: %w", segKey, err)
		}
	}
	for _, col := range snap.RemoteColumnAssets {
		colKey := a.resolveObjectKey(col.ObjectKey)
		if err := a.verifyObject(ctx, colKey, col.Bytes, col.SHA256, opts.VerifyChecksums); err != nil {
			return nil, fmt.Errorf("releasepack: verify remote column asset %q: %w", colKey, err)
		}
	}
	return &SnapshotVerifyReport{
		SnapshotID:          snap.SnapshotID,
		MetaKey:             metaKey,
		MetaBytes:           snap.MetaBytes,
		RemoteSegmentsOK:    len(snap.RemoteSegments),
		RemoteColumnAssetOK: len(snap.RemoteColumnAssets),
		HasCompanionPack:    pack != nil,
		ChecksumsVerified:   opts.VerifyChecksums,
	}, nil
}

func (a *ObjectStoreSnapshotAdapter) verifyObject(ctx context.Context, key string, expectedBytes int64, expectedSHA string, checkHash bool) error {
	meta, err := a.backend.Stat(ctx, key)
	if err != nil {
		return err
	}
	if meta.Size != expectedBytes {
		return fmt.Errorf("size mismatch: got %d want %d", meta.Size, expectedBytes)
	}
	if !checkHash {
		return nil
	}
	data, err := a.backend.Get(ctx, key)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if !strings.EqualFold(got, strings.TrimSpace(expectedSHA)) {
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, expectedSHA)
	}
	return nil
}

// ObjectStoreGCOptions configures rollback-safe garbage collection.
type ObjectStoreGCOptions struct {
	objstore.GCOptions
	// RollbackPointerKey names a relative pointer manifest key (e.g.
	// DefaultRollbackPointerKey) whose referenced SnapshotID must always be
	// pinned and retained during GC.
	//
	// Upgrade hook: treedb.dev v0.1.24 does not yet expose
	// GCOptions.RollbackPointerKey; once upgraded, forward this field directly
	// to objstore.GarbageCollectRemote.
	RollbackPointerKey string
}

// GarbageCollect runs objstore.GarbageCollectRemote while additionally pinning
// any snapshot referenced by opts.RollbackPointerKey. If the rollback pointer
// exists but cannot be parsed, GC fails closed with zero deletions.
func (a *ObjectStoreSnapshotAdapter) GarbageCollect(ctx context.Context, opts ObjectStoreGCOptions) (objstore.GCStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gcOpts := opts.GCOptions
	if rbKey := strings.TrimSpace(opts.RollbackPointerKey); rbKey != "" {
		fullKey := a.joinKey(rbKey)
		raw, err := a.backend.Get(ctx, fullKey)
		if err != nil {
			if !errors.Is(err, objstore.ErrNotFound) {
				return objstore.GCStats{}, fmt.Errorf("releasepack: gc read rollback pointer %q: %w", fullKey, err)
			}
		} else {
			rbManifest, err := decodeSnapshotManifestJSON(raw)
			if err != nil {
				return objstore.GCStats{}, fmt.Errorf("releasepack: gc parse rollback pointer %q: %w", fullKey, err)
			}
			if rbManifest.SnapshotID == "" {
				return objstore.GCStats{}, fmt.Errorf("releasepack: gc rollback pointer %q missing snapshot_id", fullKey)
			}
			gcOpts.PinnedSnapshotIDs = appendUnique(gcOpts.PinnedSnapshotIDs, rbManifest.SnapshotID)
		}
	}
	return objstore.GarbageCollectRemote(ctx, a.backend, a.prefix, gcOpts)
}

func appendUnique(dst []string, val string) []string {
	for _, existing := range dst {
		if existing == val {
			return dst
		}
	}
	return append(dst, val)
}

func decodeSnapshotManifestJSON(raw []byte) (objstore.SnapshotManifest, error) {
	var m objstore.SnapshotManifest
	var scratch []byte
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return m, errors.New("empty snapshot manifest JSON")
	}
	err := jsoncodec.DecodeObjectStrict(trimmed, func(key, val []byte, dt jsonparser.ValueType) error {
		var fErr error
		switch string(key) {
		case "schema_version":
			m.SchemaVersion, fErr = jsoncodec.Int(val, dt)
		case "snapshot_id":
			m.SnapshotID, fErr = jsoncodec.String(val, dt, &scratch)
		case "created_at_utc":
			m.CreatedAtUTC, fErr = jsoncodec.String(val, dt, &scratch)
		case "meta_file":
			m.MetaFile, fErr = jsoncodec.String(val, dt, &scratch)
		case "meta_sha256":
			m.MetaSHA256, fErr = jsoncodec.String(val, dt, &scratch)
		case "meta_bytes":
			m.MetaBytes, fErr = jsoncodec.Int64(val, dt)
		case "block_size":
			m.BlockSize, fErr = jsoncodec.Int64(val, dt)
		case "remote_segments":
			m.RemoteSegments, fErr = decodeRemoteObjectRefs(val, dt, &scratch)
		case "remote_column_assets":
			m.RemoteColumnAssets, fErr = decodeRemoteObjectRefs(val, dt, &scratch)
		case "partition_id":
			m.PartitionID, fErr = jsoncodec.String(val, dt, &scratch)
		case "consensus_epoch":
			m.ConsensusEpoch, fErr = jsoncodec.Uint64(val, dt)
		case "consensus_term":
			m.ConsensusTerm, fErr = jsoncodec.Uint64(val, dt)
		case "consensus_index":
			m.ConsensusIndex, fErr = jsoncodec.Uint64(val, dt)
		case "gc_generation":
			m.GCGeneration, fErr = jsoncodec.Uint64(val, dt)
		case "gc_lease_id":
			m.GCLeaseID, fErr = jsoncodec.String(val, dt, &scratch)
		case "gc_lease_expires_at_utc":
			m.GCLeaseExpiresAtUTC, fErr = jsoncodec.String(val, dt, &scratch)
		}
		return fErr
	})
	return m, err
}

func decodeRemoteObjectRefs(val []byte, dt jsonparser.ValueType, scratch *[]byte) ([]objstore.RemoteObjectRef, error) {
	if dt == jsonparser.Null {
		return nil, nil
	}
	var refs []objstore.RemoteObjectRef
	err := jsoncodec.DecodeArray(val, func(elem []byte, elemType jsonparser.ValueType) error {
		if elemType != jsonparser.Object {
			return fmt.Errorf("expected object in remote object refs array, got %s", elemType)
		}
		var ref objstore.RemoteObjectRef
		if err := jsoncodec.DecodeObject(elem, func(k, v []byte, vt jsonparser.ValueType) error {
			var fErr error
			switch string(k) {
			case "path":
				ref.Path, fErr = jsoncodec.String(v, vt, scratch)
			case "object_key":
				ref.ObjectKey, fErr = jsoncodec.String(v, vt, scratch)
			case "bytes":
				ref.Bytes, fErr = jsoncodec.Int64(v, vt)
			case "sha256":
				ref.SHA256, fErr = jsoncodec.String(v, vt, scratch)
			case "etag":
				ref.ETag, fErr = jsoncodec.String(v, vt, scratch)
			case "mod_time_unix_nano":
				ref.ModTimeUnixNano, fErr = jsoncodec.Int64(v, vt)
			}
			return fErr
		}); err != nil {
			return err
		}
		refs = append(refs, ref)
		return nil
	})
	return refs, err
}
