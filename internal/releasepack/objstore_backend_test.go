package releasepack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"treedb.dev/objstore"
)

func TestLoadObjectStoreConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"TREEDB_OBJSTORE_PROVIDER":  " R2 ",
		"TREEDB_OBJSTORE_ENDPOINT":  "https://acct.r2.cloudflarestorage.com",
		"TREEDB_OBJSTORE_BUCKET":    "treedb-packs",
		"TREEDB_OBJSTORE_PREFIX":    "org/repo",
		"AWS_REGION":                "auto",
		"AWS_ACCESS_KEY_ID":         "akid-test",
		"AWS_SECRET_ACCESS_KEY":     "secret-test",
		"TREEDB_OBJSTORE_SESSION_TOKEN": "tok-test",
	}
	cfg := LoadObjectStoreConfigFromEnv(func(k string) string { return env[k] })
	if cfg.Provider != ObjectStoreProviderR2 {
		t.Fatalf("Provider = %q, want %q", cfg.Provider, ObjectStoreProviderR2)
	}
	if cfg.Region != "auto" || cfg.AccessKeyID != "akid-test" || cfg.SecretAccessKey != "secret-test" || cfg.SessionToken != "tok-test" {
		t.Fatalf("unexpected credentials/region: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
}

func TestObjectStoreConfigBaseURLAndValidate(t *testing.T) {
	cases := []struct {
		name    string
		cfg     ObjectStoreConfig
		wantURL string
		wantErr bool
	}{
		{
			name: "r2",
			cfg: ObjectStoreConfig{
				Provider:        ObjectStoreProviderR2,
				Endpoint:        "https://acct.r2.cloudflarestorage.com/",
				Bucket:          "packs",
				AccessKeyID:     "k",
				SecretAccessKey: "s",
			},
			wantURL: "https://acct.r2.cloudflarestorage.com/packs",
		},
		{
			name: "gcs default endpoint",
			cfg: ObjectStoreConfig{
				Provider:        ObjectStoreProviderGCS,
				Bucket:          "my-gcs-bucket",
				AccessKeyID:     "k",
				SecretAccessKey: "s",
			},
			wantURL: "https://storage.googleapis.com/my-gcs-bucket",
		},
		{
			name: "s3 default endpoint",
			cfg: ObjectStoreConfig{
				Provider:        ObjectStoreProviderS3,
				Bucket:          "my-s3-bucket",
				Region:          "us-west-2",
				AccessKeyID:     "k",
				SecretAccessKey: "s",
			},
			wantURL: "https://s3.us-west-2.amazonaws.com/my-s3-bucket",
		},
		{
			name: "minio custom endpoint",
			cfg: ObjectStoreConfig{
				Provider:        ObjectStoreProviderMinIO,
				Endpoint:        "http://127.0.0.1:9000/packs",
				Bucket:          "packs",
				AccessKeyID:     "k",
				SecretAccessKey: "s",
			},
			wantURL: "http://127.0.0.1:9000/packs",
		},
		{
			name: "fs ok",
			cfg: ObjectStoreConfig{
				Provider: ObjectStoreProviderFS,
				Endpoint: t.TempDir(),
			},
		},
		{
			name: "s3express ok",
			cfg: ObjectStoreConfig{
				Provider:        ObjectStoreProviderS3Express,
				Bucket:          "my-bucket--usw2-az1--x-s3",
				Region:          "us-west-2",
				AccessKeyID:     "k",
				SecretAccessKey: "s",
			},
		},
		{
			name: "missing creds rejected",
			cfg: ObjectStoreConfig{
				Provider: ObjectStoreProviderR2,
				Endpoint: "https://acct.r2.cloudflarestorage.com",
				Bucket:   "packs",
			},
			wantErr: true,
		},
		{
			name: "bucket traversal rejected",
			cfg: ObjectStoreConfig{
				Provider:        ObjectStoreProviderMinIO,
				Endpoint:        "http://127.0.0.1:9000",
				Bucket:          "../evil",
				AccessKeyID:     "k",
				SecretAccessKey: "s",
			},
			wantErr: true,
		},
		{
			name: "unknown provider rejected",
			cfg: ObjectStoreConfig{
				Provider: "ftp",
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantURL != "" {
				got, err := tc.cfg.BaseURL()
				if err != nil {
					t.Fatalf("BaseURL() error = %v", err)
				}
				if got != tc.wantURL {
					t.Fatalf("BaseURL() = %q, want %q", got, tc.wantURL)
				}
			}
		})
	}
}

func TestNewObjectStoreBackendSigV4Providers(t *testing.T) {
	for _, provider := range []ObjectStoreProvider{
		ObjectStoreProviderR2,
		ObjectStoreProviderS3,
		ObjectStoreProviderMinIO,
		ObjectStoreProviderGCS,
	} {
		t.Run(string(provider), func(t *testing.T) {
			var authHeader string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authHeader = r.Header.Get("Authorization")
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			b, err := NewObjectStoreBackend(ObjectStoreConfig{
				Provider:        provider,
				Endpoint:        srv.URL,
				Bucket:          "test-bucket",
				AccessKeyID:     "AKIAEXAMPLE",
				SecretAccessKey: "SECRETEXAMPLE",
				HTTPClient:      srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewObjectStoreBackend() error = %v", err)
			}
			if err := b.Put(context.Background(), "health/probe", []byte("ok"), "text/plain"); err != nil {
				t.Fatalf("Put() error = %v", err)
			}
			if !strings.HasPrefix(authHeader, "AWS4-HMAC-SHA256 ") {
				t.Fatalf("expected SigV4 Authorization header, got %q", authHeader)
			}
		})
	}
}

func writeTestArtifact(t *testing.T, dir, name string, data []byte) (fullPath, shaHex string, size int64) {
	t.Helper()
	fullPath = filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", fullPath, err)
	}
	if err := os.WriteFile(fullPath, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", fullPath, err)
	}
	sum := sha256.Sum256(data)
	return fullPath, hex.EncodeToString(sum[:]), int64(len(data))
}

func makeTestPack(t *testing.T, dir, shaTag string, builtAt time.Time, sharedSegData, uniqueSegData []byte, colData []byte) PackResult {
	t.Helper()
	packDir := filepath.Join(dir, shaTag)
	metaName := "treedb-index-meta-" + shaTag + ".tar.zst"
	metaPath, metaSHA, metaSize := writeTestArtifact(t, packDir, metaName, []byte("meta-archive-"+shaTag))

	sharedName := "value-l255-000001.log"
	sharedPath, sharedSHA, sharedSize := writeTestArtifact(t, packDir, sharedName, sharedSegData)

	uniqueName := "value-l0-000002.log"
	uniquePath, uniqueSHA, uniqueSize := writeTestArtifact(t, packDir, uniqueName, uniqueSegData)

	colName := "segment-000001.tca"
	colPath, colSHA, colSize := writeTestArtifact(t, packDir, colName, colData)

	m := Manifest{
		FormatVersion:            FormatVersion,
		PackKind:                 PackKindPhysical,
		SchemaVersion:            1,
		Repo:                     "tree-db/treedb-repo-mcp",
		IndexedSHA:               shaTag,
		BuiltAt:                  builtAt.UTC().Format(time.RFC3339),
		ArchiveName:              "treedb-index-" + shaTag + ".tar.zst",
		ArchiveSHA256:            metaSHA,
		ArchiveBytes:             metaSize,
		RemoteIndexArchiveName:   metaName,
		RemoteIndexArchiveSHA256: metaSHA,
		RemoteIndexArchiveBytes:  metaSize,
		RemoteSegments: []RemoteSegmentEntry{
			{Path: "treedb/leaf_vlog/" + sharedName, AssetName: sharedName, Bytes: sharedSize, SHA256: sharedSHA},
			{Path: "treedb/value_vlog/" + uniqueName, AssetName: uniqueName, Bytes: uniqueSize, SHA256: uniqueSHA},
			{Path: "treedb/column_assets/docs/assets/segments/" + colName, AssetName: colName, Bytes: colSize, SHA256: colSHA},
		},
		UnpackedBytes: metaSize + sharedSize + uniqueSize + colSize,
		Files: []FileEntry{
			{Path: "treedb/leaf_vlog/" + sharedName, Bytes: sharedSize, SHA256: sharedSHA},
		},
	}
	return PackResult{
		Manifest:               m,
		ArchivePath:            metaPath,
		RemoteIndexArchivePath: metaPath,
		RemoteSegmentPaths:     []string{sharedPath, uniquePath, colPath},
	}
}

func TestObjectStoreSnapshotAdapterRoundTripAndRollbackSafeGC(t *testing.T) {
	ctx := context.Background()
	storeRoot := t.TempDir()
	workDir := t.TempDir()

	backend, err := NewObjectStoreBackend(ObjectStoreConfig{
		Provider: ObjectStoreProviderFS,
		Endpoint: storeRoot,
	})
	if err != nil {
		t.Fatalf("NewObjectStoreBackend(fs): %v", err)
	}
	adapter, err := NewObjectStoreSnapshotAdapter(backend, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
	}

	t0 := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	sharedSeg := []byte("shared-immutable-leaf-vlog-segment-payload")

	// Publish snapshot 1 (will become rollback target).
	p1 := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, sharedSeg, []byte("unique-seg-1"), []byte("col-1"))
	r1, err := adapter.PublishPack(ctx, p1, PublishPackOptions{
		SnapshotID:         "snap-1",
		CreatedAt:          t0,
		RollbackPointerKey: DefaultRollbackPointerKey,
	})
	if err != nil {
		t.Fatalf("PublishPack(snap-1): %v", err)
	}
	if r1.ObjectsUploaded != 5 || r1.ObjectsReused != 0 {
		t.Fatalf("snap-1 upload counts = uploaded:%d reused:%d, want 5/0", r1.ObjectsUploaded, r1.ObjectsReused)
	}

	// Publish snapshot 2 (will be eligible for GC).
	p2 := makeTestPack(t, workDir, "bbbbbbbbbbbb", t0.Add(time.Minute), sharedSeg, []byte("unique-seg-2"), []byte("col-2"))
	r2, err := adapter.PublishPack(ctx, p2, PublishPackOptions{
		SnapshotID:   "snap-2",
		CreatedAt:    t0.Add(time.Minute),
		ExpectedETag: r1.ETag,
	})
	if err != nil {
		t.Fatalf("PublishPack(snap-2): %v", err)
	}
	if r2.ObjectsReused != 1 {
		t.Fatalf("snap-2 expected 1 reused content-addressed segment, got %d", r2.ObjectsReused)
	}

	// Save snap-1 explicitly as rollback target before promoting snap-3.
	snap1Raw, err := backend.Get(ctx, adapter.snapshotManifestKey("snap-1"))
	if err != nil {
		t.Fatalf("get snap-1 manifest: %v", err)
	}
	if err := backend.Put(ctx, adapter.joinKey(DefaultRollbackPointerKey), snap1Raw, "application/json"); err != nil {
		t.Fatalf("write rollback pointer: %v", err)
	}

	// Publish snapshot 3 (live pointer).
	p3 := makeTestPack(t, workDir, "cccccccccccc", t0.Add(2*time.Minute), sharedSeg, []byte("unique-seg-3"), []byte("col-3"))
	r3, err := adapter.PublishPack(ctx, p3, PublishPackOptions{
		SnapshotID:   "snap-3",
		CreatedAt:    t0.Add(2 * time.Minute),
		ExpectedETag: r2.ETag,
	})
	if err != nil {
		t.Fatalf("PublishPack(snap-3): %v", err)
	}
	if r3.ObjectsReused != 1 {
		t.Fatalf("snap-3 expected 1 reused segment, got %d", r3.ObjectsReused)
	}

	// Verify live manifest and companion releasepack manifest.
	snap, packM, etag, err := adapter.PullManifest(ctx, PullOptions{})
	if err != nil {
		t.Fatalf("PullManifest(live): %v", err)
	}
	if snap.SnapshotID != "snap-3" || etag == "" {
		t.Fatalf("unexpected live manifest: id=%q etag=%q", snap.SnapshotID, etag)
	}
	if packM == nil || packM.IndexedSHA != "cccccccccccc" {
		t.Fatalf("unexpected companion manifest: %+v", packM)
	}

	// Verify snapshot checksums pass.
	rep, err := adapter.VerifySnapshot(ctx, VerifySnapshotOptions{VerifyChecksums: true})
	if err != nil {
		t.Fatalf("VerifySnapshot(live): %v", err)
	}
	if rep.RemoteSegmentsOK != 2 || rep.RemoteColumnAssetOK != 1 || !rep.HasCompanionPack || !rep.ChecksumsVerified {
		t.Fatalf("unexpected verify report: %+v", rep)
	}

	// PullAsset verifies SHA-256 and fails closed on mismatch.
	dstOK := filepath.Join(workDir, "pulled-meta.tar.zst")
	n, err := adapter.PullAsset(ctx, rep.MetaKey, dstOK, snap.MetaSHA256)
	if err != nil || n != snap.MetaBytes {
		t.Fatalf("PullAsset(ok) = (%d, %v), want (%d, nil)", n, err, snap.MetaBytes)
	}
	dstBad := filepath.Join(workDir, "pulled-bad.tar.zst")
	if _, err := adapter.PullAsset(ctx, rep.MetaKey, dstBad, strings.Repeat("0", 64)); err == nil {
		t.Fatalf("PullAsset(bad sha) succeeded, want error")
	}
	if _, err := os.Stat(dstBad); !os.IsNotExist(err) {
		t.Fatalf("PullAsset(bad sha) left file behind: %v", err)
	}

	// Rollback-safe GC: keep only 1 recent snapshot (live snap-3) + rollback pointer (snap-1).
	// snap-2 must be deleted; snap-1 and snap-3 must both remain intact and verifiable.
	stats, err := adapter.GarbageCollect(ctx, ObjectStoreGCOptions{
		GCOptions: objstore.GCOptions{
			KeepRecentSnapshots: 1,
		},
		RollbackPointerKey: DefaultRollbackPointerKey,
	})
	if err != nil {
		t.Fatalf("GarbageCollect: %v", err)
	}
	if stats.ExpiredManifestsDeleted != 1 {
		t.Fatalf("ExpiredManifestsDeleted = %d, want 1 (stats=%+v)", stats.ExpiredManifestsDeleted, stats)
	}
	if _, err := adapter.VerifySnapshot(ctx, VerifySnapshotOptions{SnapshotID: "snap-1", VerifyChecksums: true}); err != nil {
		t.Fatalf("rollback snapshot snap-1 damaged after GC: %v", err)
	}
	if _, err := adapter.VerifySnapshot(ctx, VerifySnapshotOptions{SnapshotID: "snap-3", VerifyChecksums: true}); err != nil {
		t.Fatalf("live snapshot snap-3 damaged after GC: %v", err)
	}
	if _, err := backend.Stat(ctx, adapter.snapshotManifestKey("snap-2")); err == nil {
		t.Fatalf("expected snap-2 manifest to be deleted by GC")
	}

	// Corrupt rollback pointer must fail closed with zero deletions.
	if err := backend.Put(ctx, adapter.joinKey(DefaultRollbackPointerKey), []byte("{not-json"), "application/json"); err != nil {
		t.Fatalf("corrupt rollback pointer: %v", err)
	}
	if _, err := adapter.GarbageCollect(ctx, ObjectStoreGCOptions{
		RollbackPointerKey: DefaultRollbackPointerKey,
	}); err == nil {
		t.Fatalf("expected GarbageCollect to fail closed on corrupt rollback pointer")
	}
}

type nonConditionalBackend struct {
	inner objstore.Backend
	puts  int
}

func (b *nonConditionalBackend) Get(ctx context.Context, key string) ([]byte, error) {
	return b.inner.Get(ctx, key)
}

func (b *nonConditionalBackend) GetRange(ctx context.Context, key string, off, length int64) ([]byte, error) {
	return b.inner.GetRange(ctx, key, off, length)
}

func (b *nonConditionalBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	b.puts++
	return b.inner.Put(ctx, key, data, contentType)
}

func (b *nonConditionalBackend) Stat(ctx context.Context, key string) (objstore.ObjectMeta, error) {
	return b.inner.Stat(ctx, key)
}

type failRollbackPutBackend struct {
	objstore.Backend
	objstore.ConditionalBackend
	rollbackKey string
	err         error
}

func (b *failRollbackPutBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if key == b.rollbackKey {
		return b.err
	}
	return b.Backend.Put(ctx, key, data, contentType)
}

func (b *failRollbackPutBackend) PutIfAbsent(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	if key == b.rollbackKey {
		return "", b.err
	}
	return b.ConditionalBackend.PutIfAbsent(ctx, key, data, contentType)
}

func (b *failRollbackPutBackend) PutIfMatch(ctx context.Context, key string, data []byte, contentType, expectedETag string) (string, error) {
	if key == b.rollbackKey {
		return "", b.err
	}
	return b.ConditionalBackend.PutIfMatch(ctx, key, data, contentType, expectedETag)
}

func TestObjStorePublishPackRejectsUnsupportedFenceBeforeUpload(t *testing.T) {
	ctx := context.Background()
	fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
		Provider: ObjectStoreProviderFS,
		Endpoint: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewObjectStoreBackend(fs): %v", err)
	}
	nonCond := &nonConditionalBackend{inner: fsBackend}
	adapter, err := NewObjectStoreSnapshotAdapter(nonCond, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
	}

	t0 := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)
	pack := makeTestPack(t, t.TempDir(), "111111111111", t0, []byte("shared"), []byte("unique"), []byte("col"))

	_, err = adapter.PublishPack(ctx, pack, PublishPackOptions{
		SnapshotID:   "snap-fenced",
		CreatedAt:    t0,
		ExpectedETag: "etag-expected",
	})
	if err == nil {
		t.Fatalf("PublishPack with ExpectedETag on non-conditional backend succeeded, want error")
	}
	if !strings.Contains(err.Error(), "ExpectedETag") {
		t.Fatalf("expected error mentioning ExpectedETag, got: %v", err)
	}
	if nonCond.puts != 0 {
		t.Fatalf("expected zero uploads before rejecting unsupported ExpectedETag, got %d puts", nonCond.puts)
	}

	// Explicit AllowUnconditional permits unfenced publish on non-conditional backend.
	res, err := adapter.PublishPack(ctx, pack, PublishPackOptions{
		SnapshotID:         "snap-unfenced",
		CreatedAt:          t0,
		AllowUnconditional: true,
	})
	if err != nil {
		t.Fatalf("PublishPack with AllowUnconditional failed: %v", err)
	}
	if res.SnapshotManifest == nil || res.SnapshotManifest.SnapshotID != "snap-unfenced" {
		t.Fatalf("unexpected result manifest: %+v", res.SnapshotManifest)
	}
}

func TestObjStorePublishPackImmutabilityCollision(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	backend, err := NewObjectStoreBackend(ObjectStoreConfig{
		Provider: ObjectStoreProviderFS,
		Endpoint: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewObjectStoreBackend(fs): %v", err)
	}
	adapter, err := NewObjectStoreSnapshotAdapter(backend, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
	}

	t0 := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	p1 := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, []byte("shared-1"), []byte("unique-1"), []byte("col-1"))
	r1, err := adapter.PublishPack(ctx, p1, PublishPackOptions{
		SnapshotID: "snap-immutable",
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("PublishPack(initial): %v", err)
	}

	origMetaKey := adapter.resolveObjectKey(r1.SnapshotManifest.MetaFile)
	origMeta, err := backend.Get(ctx, origMetaKey)
	if err != nil {
		t.Fatalf("get orig meta: %v", err)
	}
	origPackKey := adapter.snapshotPackManifestKey("snap-immutable")
	origPack, err := backend.Get(ctx, origPackKey)
	if err != nil {
		t.Fatalf("get orig companion manifest: %v", err)
	}

	// Attempt to re-publish same SnapshotID with different companion manifest / meta bytes.
	pCollision := makeTestPack(t, workDir, "bbbbbbbbbbbb", t0, []byte("shared-2"), []byte("unique-2"), []byte("col-2"))
	if _, err := adapter.PublishPack(ctx, pCollision, PublishPackOptions{
		SnapshotID:   "snap-immutable",
		CreatedAt:    t0,
		ExpectedETag: r1.ETag,
	}); err == nil {
		t.Fatalf("expected immutability collision error for companion manifest overwrite")
	}

	gotPack, err := backend.Get(ctx, origPackKey)
	if err != nil || string(gotPack) != string(origPack) {
		t.Fatalf("companion manifest was mutated on failed promotion: err=%v", err)
	}
	gotMeta, err := backend.Get(ctx, origMetaKey)
	if err != nil || string(gotMeta) != string(origMeta) {
		t.Fatalf("meta archive was mutated on failed promotion: err=%v", err)
	}

	// Re-publishing identical meta archive name with different content under the same SnapshotID must also fail.
	pMetaCollision := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, []byte("shared-1"), []byte("unique-1"), []byte("col-1"))
	differentMeta := []byte(strings.Repeat("x", len(origMeta)))
	if err := os.WriteFile(pMetaCollision.RemoteIndexArchivePath, differentMeta, 0o644); err != nil {
		t.Fatalf("overwrite local meta: %v", err)
	}
	if _, err := adapter.PublishPack(ctx, pMetaCollision, PublishPackOptions{
		SnapshotID:   "snap-immutable",
		CreatedAt:    t0,
		ExpectedETag: r1.ETag,
	}); err == nil {
		t.Fatalf("expected immutability collision error for same-size meta archive content mismatch")
	}
	gotMeta, err = backend.Get(ctx, origMetaKey)
	if err != nil || string(gotMeta) != string(origMeta) {
		t.Fatalf("meta archive was mutated on same-size collision: err=%v", err)
	}
}

func TestObjStorePublishPackRollbackPointerErrorPopulatesCommittedResult(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
		Provider: ObjectStoreProviderFS,
		Endpoint: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewObjectStoreBackend(fs): %v", err)
	}
	condFS, ok := fsBackend.(objstore.ConditionalBackend)
	if !ok {
		t.Fatalf("expected FS backend to implement ConditionalBackend")
	}

	baseAdapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
	}
	t0 := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	p1 := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, []byte("shared"), []byte("unique-1"), []byte("col-1"))
	r1, err := baseAdapter.PublishPack(ctx, p1, PublishPackOptions{
		SnapshotID: "snap-1",
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("PublishPack(snap-1): %v", err)
	}

	sentinel := errors.New("simulated rollback pointer failure")
	rbKey := baseAdapter.joinKey(DefaultRollbackPointerKey)
	failAdapter, err := NewObjectStoreSnapshotAdapter(&failRollbackPutBackend{
		Backend:            fsBackend,
		ConditionalBackend: condFS,
		rollbackKey:        rbKey,
		err:                sentinel,
	}, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter(fail): %v", err)
	}

	p2 := makeTestPack(t, workDir, "bbbbbbbbbbbb", t0.Add(time.Minute), []byte("shared"), []byte("unique-2"), []byte("col-2"))
	r2, err := failAdapter.PublishPack(ctx, p2, PublishPackOptions{
		SnapshotID:         "snap-2",
		CreatedAt:          t0.Add(time.Minute),
		ExpectedETag:       r1.ETag,
		RollbackPointerKey: DefaultRollbackPointerKey,
	})
	if err == nil {
		t.Fatalf("expected RollbackPointerError, got nil")
	}
	var rbErr *RollbackPointerError
	if !errors.As(err, &rbErr) {
		t.Fatalf("expected errors.As(*RollbackPointerError), got %T: %v", err, err)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected errors.Is(err, sentinel), got: %v", err)
	}
	if r2.SnapshotManifest == nil || r2.SnapshotManifest.SnapshotID != "snap-2" {
		t.Fatalf("expected committed SnapshotManifest snap-2, got %+v", r2.SnapshotManifest)
	}
	if r2.ETag == "" || r2.ETag == r1.ETag {
		t.Fatalf("expected updated committed ETag, got r2=%q r1=%q", r2.ETag, r1.ETag)
	}
	if rbErr.SnapshotID != "snap-2" || rbErr.ETag != r2.ETag || rbErr.Key != rbKey {
		t.Fatalf("unexpected RollbackPointerError fields: %+v", rbErr)
	}

	// Verify live manifest really points to snap-2.
	live, _, liveETag, err := baseAdapter.PullManifest(ctx, PullOptions{})
	if err != nil {
		t.Fatalf("PullManifest(live): %v", err)
	}
	if live.SnapshotID != "snap-2" || liveETag != r2.ETag {
		t.Fatalf("live manifest = (%q, %q), want (snap-2, %q)", live.SnapshotID, liveETag, r2.ETag)
	}
}

type racingConditionalBackend struct {
	objstore.Backend
	cond            objstore.ConditionalBackend
	raceKey         string
	raceData        []byte
	raceContentType string
	raced           bool
	puts            []string
	putIfAbsents    []string
}

func (b *racingConditionalBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	b.puts = append(b.puts, key)
	return b.Backend.Put(ctx, key, data, contentType)
}

func (b *racingConditionalBackend) PutIfAbsent(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	b.putIfAbsents = append(b.putIfAbsents, key)
	if !b.raced && key == b.raceKey {
		b.raced = true
		// Simulate a concurrent writer creating key right before our PutIfAbsent.
		if _, err := b.cond.PutIfAbsent(ctx, key, b.raceData, b.raceContentType); err != nil {
			return "", err
		}
	}
	return b.cond.PutIfAbsent(ctx, key, data, contentType)
}

func (b *racingConditionalBackend) PutIfMatch(ctx context.Context, key string, data []byte, contentType, expectedETag string) (string, error) {
	return b.cond.PutIfMatch(ctx, key, data, contentType, expectedETag)
}

func TestObjStorePublishPackAtomicPutIfAbsentRace(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 22, 5, 0, 0, 0, time.UTC)

	t.Run("identical bytes reused", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		condFS, ok := fsBackend.(objstore.ConditionalBackend)
		if !ok {
			t.Fatalf("expected FS backend to implement ConditionalBackend")
		}

		p := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, []byte("shared-race"), []byte("unique-race"), []byte("col-race"))
		metaData, err := os.ReadFile(p.RemoteIndexArchivePath)
		if err != nil {
			t.Fatalf("read meta: %v", err)
		}
		baseAdapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		raceKey := baseAdapter.snapshotAssetKey("snap-race-ok", p.Manifest.RemoteIndexArchiveName)

		rb := &racingConditionalBackend{
			Backend:         fsBackend,
			cond:            condFS,
			raceKey:         raceKey,
			raceData:        metaData,
			raceContentType: "application/zstd",
		}
		adapter, err := NewObjectStoreSnapshotAdapter(rb, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter(race): %v", err)
		}

		res, err := adapter.PublishPack(ctx, p, PublishPackOptions{
			SnapshotID: "snap-race-ok",
			CreatedAt:  t0,
		})
		if err != nil {
			t.Fatalf("PublishPack() unexpected error on identical concurrent create: %v", err)
		}
		if !rb.raced {
			t.Fatalf("expected concurrent race to trigger on %q", raceKey)
		}
		if res.ObjectsReused != 1 || res.ObjectsUploaded != 4 {
			t.Fatalf("counts = uploaded:%d reused:%d, want 4/1", res.ObjectsUploaded, res.ObjectsReused)
		}
		if len(rb.puts) != 0 {
			t.Fatalf("expected zero unconditional Put calls for immutable writes, got %v", rb.puts)
		}
		if len(rb.putIfAbsents) < 5 {
			t.Fatalf("expected PutIfAbsent calls for all immutable objects, got %d", len(rb.putIfAbsents))
		}
	})

	t.Run("differing bytes rejected", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		condFS, ok := fsBackend.(objstore.ConditionalBackend)
		if !ok {
			t.Fatalf("expected FS backend to implement ConditionalBackend")
		}

		p := makeTestPack(t, workDir, "bbbbbbbbbbbb", t0, []byte("shared-race-2"), []byte("unique-race-2"), []byte("col-race-2"))
		seg0 := p.Manifest.RemoteSegments[0]
		conflictBytes := []byte(strings.Repeat("Z", int(seg0.Bytes)))

		baseAdapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		raceKey := baseAdapter.joinKey(baseAdapter.relativeContentObjectKey(seg0.SHA256, seg0.AssetName))

		rb := &racingConditionalBackend{
			Backend:         fsBackend,
			cond:            condFS,
			raceKey:         raceKey,
			raceData:        conflictBytes,
			raceContentType: "application/octet-stream",
		}
		adapter, err := NewObjectStoreSnapshotAdapter(rb, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter(race): %v", err)
		}

		_, err = adapter.PublishPack(ctx, p, PublishPackOptions{
			SnapshotID: "snap-race-conflict",
			CreatedAt:  t0,
		})
		if err == nil {
			t.Fatalf("expected immutable object collision error on differing concurrent create, got nil")
		}
		if !strings.Contains(err.Error(), "immutable object collision") {
			t.Fatalf("expected error containing 'immutable object collision', got: %v", err)
		}
		if !rb.raced {
			t.Fatalf("expected concurrent race to trigger on %q", raceKey)
		}
		got, err := fsBackend.Get(ctx, raceKey)
		if err != nil || string(got) != string(conflictBytes) {
			t.Fatalf("raced object was overwritten: err=%v got=%q", err, string(got))
		}
		if len(rb.puts) != 0 {
			t.Fatalf("expected zero unconditional Put calls, got %v", rb.puts)
		}
	})
}

func TestObjStorePublishPackRejectsInvalidRollbackPointerKeyBeforeUpload(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)
	pack := makeTestPack(t, t.TempDir(), "cccccccccccc", t0, []byte("shared"), []byte("unique"), []byte("col"))

	invalidKeys := []string{
		DefaultLiveManifestKey,
		"/" + DefaultLiveManifestKey,
		"./" + DefaultLiveManifestKey,
		"sub/../" + DefaultLiveManifestKey,
		"snapshots",
		"snapshots/snap-1/manifest.json",
		"/snapshots/foo.json",
		`snapshots\foo.json`,
		"objects",
		"objects/aa/bb/seg.log",
		"./objects/foo",
		".",
		"/",
	}

	for _, key := range invalidKeys {
		t.Run(key, func(t *testing.T) {
			fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
				Provider: ObjectStoreProviderFS,
				Endpoint: t.TempDir(),
			})
			if err != nil {
				t.Fatalf("NewObjectStoreBackend(fs): %v", err)
			}
			condFS, ok := fsBackend.(objstore.ConditionalBackend)
			if !ok {
				t.Fatalf("expected FS backend to implement ConditionalBackend")
			}
			spy := &racingConditionalBackend{Backend: fsBackend, cond: condFS}
			adapter, err := NewObjectStoreSnapshotAdapter(spy, "org/repo")
			if err != nil {
				t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
			}

			_, err = adapter.PublishPack(ctx, pack, PublishPackOptions{
				SnapshotID:         "snap-bad-rb",
				CreatedAt:          t0,
				RollbackPointerKey: key,
			})
			if err == nil {
				t.Fatalf("PublishPack with RollbackPointerKey=%q succeeded, want error", key)
			}
			if len(spy.puts) != 0 || len(spy.putIfAbsents) != 0 {
				t.Fatalf("expected zero uploads for invalid RollbackPointerKey=%q, got puts=%v putIfAbsents=%v", key, spy.puts, spy.putIfAbsents)
			}
		})
	}

	t.Run("normalizes valid nested rollback pointer key", func(t *testing.T) {
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		adapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		r1, err := adapter.PublishPack(ctx, pack, PublishPackOptions{
			SnapshotID: "snap-1",
			CreatedAt:  t0,
		})
		if err != nil {
			t.Fatalf("PublishPack(snap-1): %v", err)
		}
		p2 := makeTestPack(t, t.TempDir(), "dddddddddddd", t0.Add(time.Minute), []byte("shared"), []byte("unique-2"), []byte("col-2"))
		if _, err := adapter.PublishPack(ctx, p2, PublishPackOptions{
			SnapshotID:         "snap-2",
			CreatedAt:          t0.Add(time.Minute),
			ExpectedETag:       r1.ETag,
			RollbackPointerKey: `./pointers\rollback.json`,
		}); err != nil {
			t.Fatalf("PublishPack(snap-2): %v", err)
		}
		if _, err := fsBackend.Stat(ctx, "org/repo/pointers/rollback.json"); err != nil {
			t.Fatalf("expected normalized rollback pointer at org/repo/pointers/rollback.json: %v", err)
		}
	})
}

type interleaveRollbackBackend struct {
	objstore.Backend
	cond        objstore.ConditionalBackend
	rollbackKey string
	interleaved bool
	onRollback  func(ctx context.Context) error
}

func (b *interleaveRollbackBackend) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if !b.interleaved && key == b.rollbackKey && b.onRollback != nil {
		b.interleaved = true
		if err := b.onRollback(ctx); err != nil {
			return err
		}
	}
	return b.Backend.Put(ctx, key, data, contentType)
}

func (b *interleaveRollbackBackend) PutIfAbsent(ctx context.Context, key string, data []byte, contentType string) (string, error) {
	if !b.interleaved && key == b.rollbackKey && b.onRollback != nil {
		b.interleaved = true
		if err := b.onRollback(ctx); err != nil {
			return "", err
		}
	}
	return b.cond.PutIfAbsent(ctx, key, data, contentType)
}

func (b *interleaveRollbackBackend) PutIfMatch(ctx context.Context, key string, data []byte, contentType, expectedETag string) (string, error) {
	if !b.interleaved && key == b.rollbackKey && b.onRollback != nil {
		b.interleaved = true
		if err := b.onRollback(ctx); err != nil {
			return "", err
		}
	}
	return b.cond.PutIfMatch(ctx, key, data, contentType, expectedETag)
}

func TestObjStorePublishPackFencesOutOfOrderRollbackUpdate(t *testing.T) {
	ctx := context.Background()
	workDir := t.TempDir()
	fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
		Provider: ObjectStoreProviderFS,
		Endpoint: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewObjectStoreBackend(fs): %v", err)
	}
	condFS, ok := fsBackend.(objstore.ConditionalBackend)
	if !ok {
		t.Fatalf("expected FS backend to implement ConditionalBackend")
	}
	baseAdapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
	}

	t0 := time.Date(2026, 12, 22, 7, 0, 0, 0, time.UTC)
	p1 := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, []byte("shared"), []byte("u1"), []byte("c1"))
	r1, err := baseAdapter.PublishPack(ctx, p1, PublishPackOptions{
		SnapshotID: "snap-1",
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("PublishPack(snap-1): %v", err)
	}
	snap1Raw, err := fsBackend.Get(ctx, baseAdapter.joinKey(DefaultLiveManifestKey))
	if err != nil {
		t.Fatalf("get snap-1 live manifest: %v", err)
	}

	p2 := makeTestPack(t, workDir, "bbbbbbbbbbbb", t0.Add(time.Minute), []byte("shared"), []byte("u2"), []byte("c2"))
	p3 := makeTestPack(t, workDir, "cccccccccccc", t0.Add(2*time.Minute), []byte("shared"), []byte("u3"), []byte("c3"))

	rbKey := baseAdapter.joinKey(DefaultRollbackPointerKey)
	var r3 PublishPackResult
	delayedBackend := &interleaveRollbackBackend{
		Backend:     fsBackend,
		cond:        condFS,
		rollbackKey: rbKey,
		onRollback: func(ctx context.Context) error {
			// Publisher A (snap-2) just committed live manifest; before A writes
			// rollback-manifest.json=snap-1, Publisher B promotes snap-2 -> snap-3
			// and sets rollback-manifest.json=snap-2.
			_, liveETag, err := baseAdapter.getWithETag(ctx, baseAdapter.joinKey(DefaultLiveManifestKey))
			if err != nil {
				return err
			}
			r3, err = baseAdapter.PublishPack(ctx, p3, PublishPackOptions{
				SnapshotID:         "snap-3",
				CreatedAt:          t0.Add(2 * time.Minute),
				ExpectedETag:       liveETag,
				RollbackPointerKey: DefaultRollbackPointerKey,
			})
			return err
		},
	}
	delayedAdapter, err := NewObjectStoreSnapshotAdapter(delayedBackend, "org/repo")
	if err != nil {
		t.Fatalf("NewObjectStoreSnapshotAdapter(delayed): %v", err)
	}

	r2, err := delayedAdapter.PublishPack(ctx, p2, PublishPackOptions{
		SnapshotID:         "snap-2",
		CreatedAt:          t0.Add(time.Minute),
		ExpectedETag:       r1.ETag,
		RollbackPointerKey: DefaultRollbackPointerKey,
	})
	if err == nil {
		t.Fatalf("expected delayed Publisher A rollback update to be fenced out, got nil")
	}
	if !delayedBackend.interleaved {
		t.Fatalf("expected interleaved Publisher B promotion to run")
	}
	var rbErr *RollbackPointerError
	if !errors.As(err, &rbErr) {
		t.Fatalf("expected *RollbackPointerError, got %T: %v", err, err)
	}
	if !errors.Is(err, objstore.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed, got: %v", err)
	}

	// Retrying the stale rollback update must also fail closed.
	if err := baseAdapter.UpdateRollbackPointer(ctx, DefaultRollbackPointerKey, r2.ETag, snap1Raw); !errors.Is(err, objstore.ErrPreconditionFailed) {
		t.Fatalf("expected UpdateRollbackPointer retry with stale ETag to fail with ErrPreconditionFailed, got: %v", err)
	}

	// Rollback pointer must still point to snap-2 (Publisher B's target), not snap-1.
	rbRaw, err := fsBackend.Get(ctx, rbKey)
	if err != nil {
		t.Fatalf("get rollback pointer: %v", err)
	}
	rbManifest, err := decodeSnapshotManifestJSON(rbRaw)
	if err != nil {
		t.Fatalf("decode rollback pointer: %v", err)
	}
	if rbManifest.SnapshotID != "snap-2" {
		t.Fatalf("rollback pointer SnapshotID = %q, want snap-2", rbManifest.SnapshotID)
	}

	// Live manifest must still point to snap-3.
	live, _, liveETag, err := baseAdapter.PullManifest(ctx, PullOptions{})
	if err != nil {
		t.Fatalf("PullManifest(live): %v", err)
	}
	if live.SnapshotID != "snap-3" || liveETag != r3.ETag {
		t.Fatalf("live manifest = (%q, %q), want (snap-3, %q)", live.SnapshotID, liveETag, r3.ETag)
	}
}

func TestObjStorePublishPackVerifiesArtifactDigestsBeforePromotion(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 22, 8, 0, 0, 0, time.UTC)

	t.Run("meta archive digest mismatch", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		adapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		p := makeTestPack(t, workDir, "aaaaaaaaaaaa", t0, []byte("shared"), []byte("u1"), []byte("c1"))
		corrupt := []byte(strings.Repeat("X", int(p.Manifest.RemoteIndexArchiveBytes)))
		if err := os.WriteFile(p.RemoteIndexArchivePath, corrupt, 0o644); err != nil {
			t.Fatalf("corrupt meta archive: %v", err)
		}
		if _, err := adapter.PublishPack(ctx, p, PublishPackOptions{SnapshotID: "snap-bad-meta-sha", CreatedAt: t0}); err == nil {
			t.Fatalf("expected sha256 mismatch error for meta archive, got nil")
		} else if !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected sha256 mismatch error, got: %v", err)
		}
		if _, err := fsBackend.Stat(ctx, adapter.joinKey(DefaultLiveManifestKey)); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("live manifest should not be promoted on meta digest mismatch: %v", err)
		}
	})

	t.Run("meta archive size mismatch", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		adapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		p := makeTestPack(t, workDir, "bbbbbbbbbbbb", t0, []byte("shared"), []byte("u1"), []byte("c1"))
		if err := os.WriteFile(p.RemoteIndexArchivePath, []byte("short"), 0o644); err != nil {
			t.Fatalf("truncate meta archive: %v", err)
		}
		if _, err := adapter.PublishPack(ctx, p, PublishPackOptions{SnapshotID: "snap-bad-meta-size", CreatedAt: t0}); err == nil {
			t.Fatalf("expected size mismatch error for meta archive, got nil")
		} else if !strings.Contains(err.Error(), "size mismatch") {
			t.Fatalf("expected size mismatch error, got: %v", err)
		}
		if _, err := fsBackend.Stat(ctx, adapter.joinKey(DefaultLiveManifestKey)); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("live manifest should not be promoted on meta size mismatch: %v", err)
		}
	})

	t.Run("segment digest mismatch", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		adapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		p := makeTestPack(t, workDir, "cccccccccccc", t0, []byte("shared-seg"), []byte("u1"), []byte("c1"))
		corrupt := []byte(strings.Repeat("Y", int(p.Manifest.RemoteSegments[0].Bytes)))
		if err := os.WriteFile(p.RemoteSegmentPaths[0], corrupt, 0o644); err != nil {
			t.Fatalf("corrupt segment: %v", err)
		}
		if _, err := adapter.PublishPack(ctx, p, PublishPackOptions{SnapshotID: "snap-bad-seg-sha", CreatedAt: t0}); err == nil {
			t.Fatalf("expected sha256 mismatch error for segment, got nil")
		} else if !strings.Contains(err.Error(), "sha256 mismatch") {
			t.Fatalf("expected sha256 mismatch error, got: %v", err)
		}
		if _, err := fsBackend.Stat(ctx, adapter.joinKey(DefaultLiveManifestKey)); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("live manifest should not be promoted on segment digest mismatch: %v", err)
		}
	})

	t.Run("segment size mismatch", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		adapter, err := NewObjectStoreSnapshotAdapter(fsBackend, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		p := makeTestPack(t, workDir, "dddddddddddd", t0, []byte("shared-seg-size"), []byte("u1"), []byte("c1"))
		if err := os.WriteFile(p.RemoteSegmentPaths[0], []byte("x"), 0o644); err != nil {
			t.Fatalf("truncate segment: %v", err)
		}
		if _, err := adapter.PublishPack(ctx, p, PublishPackOptions{SnapshotID: "snap-bad-seg-size", CreatedAt: t0}); err == nil {
			t.Fatalf("expected size mismatch error for segment, got nil")
		} else if !strings.Contains(err.Error(), "size mismatch") {
			t.Fatalf("expected size mismatch error, got: %v", err)
		}
		if _, err := fsBackend.Stat(ctx, adapter.joinKey(DefaultLiveManifestKey)); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("live manifest should not be promoted on segment size mismatch: %v", err)
		}
	})

	t.Run("non-conditional reused segment digest mismatch", func(t *testing.T) {
		workDir := t.TempDir()
		fsBackend, err := NewObjectStoreBackend(ObjectStoreConfig{
			Provider: ObjectStoreProviderFS,
			Endpoint: t.TempDir(),
		})
		if err != nil {
			t.Fatalf("NewObjectStoreBackend(fs): %v", err)
		}
		nonCond := &nonConditionalBackend{inner: fsBackend}
		adapter, err := NewObjectStoreSnapshotAdapter(nonCond, "org/repo")
		if err != nil {
			t.Fatalf("NewObjectStoreSnapshotAdapter: %v", err)
		}
		p := makeTestPack(t, workDir, "eeeeeeeeeeee", t0, []byte("shared-reused-seg"), []byte("u1"), []byte("c1"))
		seg0 := p.Manifest.RemoteSegments[0]
		objKey := adapter.joinKey(adapter.relativeContentObjectKey(seg0.SHA256, seg0.AssetName))
		corruptRemote := []byte(strings.Repeat("Q", int(seg0.Bytes)))
		if err := fsBackend.Put(ctx, objKey, corruptRemote, "application/octet-stream"); err != nil {
			t.Fatalf("seed corrupt remote segment: %v", err)
		}

		if _, err := adapter.PublishPack(ctx, p, PublishPackOptions{
			SnapshotID:         "snap-reused-bad-sha",
			CreatedAt:          t0,
			AllowUnconditional: true,
		}); err == nil {
			t.Fatalf("expected collision error for same-size corrupted reused segment, got nil")
		} else if !strings.Contains(err.Error(), "immutable object collision") {
			t.Fatalf("expected immutable object collision error, got: %v", err)
		}
		got, err := fsBackend.Get(ctx, objKey)
		if err != nil || string(got) != string(corruptRemote) {
			t.Fatalf("existing remote object was overwritten: err=%v got=%q", err, string(got))
		}
		if _, err := fsBackend.Stat(ctx, adapter.joinKey(DefaultLiveManifestKey)); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("live manifest should not be promoted on reused segment digest mismatch: %v", err)
		}
	})
}
