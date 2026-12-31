package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tree-db/compress/zstd"

	treedb "treedb.dev"
	"treedb.dev/objstore"
	"treedb.dev/objstore/backup"
	"treedb.dev/objstore/meter"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
)

type mockS3ListObject struct {
	Key          string `xml:"Key"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	LastModified string `xml:"LastModified"`
}

type mockS3ListResult struct {
	XMLName               xml.Name           `xml:"ListBucketResult"`
	Name                  string             `xml:"Name"`
	Prefix                string             `xml:"Prefix"`
	IsTruncated           bool               `xml:"IsTruncated"`
	NextContinuationToken string             `xml:"NextContinuationToken,omitempty"`
	Contents              []mockS3ListObject `xml:"Contents"`
}

type mockS3Stub struct {
	srv     *httptest.Server
	mu      sync.Mutex
	objects map[string][]byte
	etags   map[string]string
	seq     int
	puts    atomic.Int64
}

func newMockS3Stub(t *testing.T) *mockS3Stub {
	t.Helper()
	st := &mockS3Stub{
		objects: make(map[string][]byte),
		etags:   make(map[string]string),
	}
	st.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := strings.TrimPrefix(r.URL.Path, "/")
		// With path-style addressing, first segment is the bucket name.
		bucket, key, _ := strings.Cut(rawPath, "/")

		switch r.Method {
		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			st.mu.Lock()
			if r.Header.Get("If-None-Match") == "*" {
				if _, exists := st.objects[key]; exists {
					st.mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			if want := r.Header.Get("If-Match"); want != "" {
				cur, exists := st.etags[key]
				if !exists || cur != want {
					st.mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			st.seq++
			etag := fmt.Sprintf(`"etag-%d"`, st.seq)
			st.objects[key] = body
			st.etags[key] = etag
			st.mu.Unlock()
			st.puts.Add(1)
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)

		case http.MethodHead:
			st.mu.Lock()
			b, ok := st.objects[key]
			etag := st.etags[key]
			st.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(b)))
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)

		case http.MethodGet:
			if r.URL.Query().Get("list-type") == "2" {
				prefix := r.URL.Query().Get("prefix")
				st.mu.Lock()
				var keys []string
				for k := range st.objects {
					if prefix == "" || strings.HasPrefix(k, prefix) {
						keys = append(keys, k)
					}
				}
				sort.Strings(keys)
				res := mockS3ListResult{
					Name:   bucket,
					Prefix: prefix,
				}
				now := time.Now().UTC().Format(time.RFC3339)
				for _, k := range keys {
					res.Contents = append(res.Contents, mockS3ListObject{
						Key:          k,
						ETag:         st.etags[k],
						Size:         int64(len(st.objects[k])),
						LastModified: now,
					})
				}
				st.mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, xml.Header)
				_ = xml.NewEncoder(w).Encode(res)
				return
			}
			st.mu.Lock()
			b, ok := st.objects[key]
			etag := st.etags[key]
			st.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
				var start, end int
				if _, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); err == nil && start >= 0 && end >= start && end < len(b) {
					w.Header().Set("ETag", etag)
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(b)))
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(b[start : end+1])
					return
				}
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)

		case http.MethodDelete:
			st.mu.Lock()
			delete(st.objects, key)
			delete(st.etags, key)
			st.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)

		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(st.srv.Close)
	return st
}

func (s *mockS3Stub) snapshot() map[string][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string][]byte, len(s.objects))
	for k, v := range s.objects {
		out[k] = append([]byte(nil), v...)
	}
	return out
}

func initTestGitRepoForS3(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
}

func tarEntries(data []byte) ([]string, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var (
		r      io.Reader = bytes.NewReader(data)
		closer func()
	)
	switch {
	case len(data) >= 4 && data[0] == 0x28 && data[1] == 0xb5 && data[2] == 0x2f && data[3] == 0xfd:
		zr, err := zstd.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, false
		}
		closer = zr.Close
		r = zr
	case len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b:
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, false
		}
		closer = func() { _ = gz.Close() }
		r = gz
	}
	if closer != nil {
		defer closer()
	}
	tr := tar.NewReader(r)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, false
		}
		names = append(names, hdr.Name)
	}
	return names, len(names) > 0
}

func TestMultiDaemonS3_DisabledAndStatusOmitsObjStore(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)
	dataDir := filepath.Join(tmp, "data")
	controlDir := filepath.Join(tmp, "control-db")
	tracesDir := filepath.Join(tmp, "traces-db")

	reg := config.RegistryConfig{
		ControlDBDir: controlDir,
		TracesDBDir:  tracesDir,
		ObjStore: &config.ObjStoreConfig{
			Enabled:  false,
			Provider: "s3",
			Bucket:   "unused-bucket",
		},
	}
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       dataDir,
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() {
		if err := md.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	rep := md.MultiStatus()
	if rep.ObjStore != nil {
		t.Fatalf("expected MultiStatusReport.ObjStore to be nil when disabled, got %+v", rep.ObjStore)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"objstore"`) {
		t.Fatalf("expected /status JSON to omit objstore when disabled, got: %s", raw)
	}
	if st := md.S3Status(); st.Enabled {
		t.Fatalf("expected S3Status.Enabled=false, got %+v", st)
	}
	if sum := md.S3ConfigSummary(); !sum.Configured || sum.Enabled || sum.Bucket != "unused-bucket" {
		t.Fatalf("unexpected S3ConfigSummary: %+v", sum)
	}
	if _, status, err := md.TriggerS3Backup(context.Background(), ""); status != http.StatusServiceUnavailable || !errors.Is(err, ErrS3BackupDisabled) {
		t.Fatalf("TriggerS3Backup disabled = (status=%d, err=%v), want (503, ErrS3BackupDisabled)", status, err)
	}
}

func TestMultiDaemonS3_FailClosedOnInvalidConfigOrMissingCreds(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "data1"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}

	// Invalid provider / missing bucket.
	regBad := config.RegistryConfig{
		ObjStore: &config.ObjStoreConfig{
			Enabled:  true,
			Provider: "bogus",
		},
	}
	if md, err := NewMultiWithRegistry("", regBad, []config.NamedRepoConfig{cfg}, "", "", Options{}); err == nil {
		_ = md.Close()
		t.Fatal("expected error for invalid objstore config")
	}

	// Missing credential env vars.
	t.Setenv("TREEDB_TEST_MISSING_AK_1050", "")
	t.Setenv("TREEDB_TEST_MISSING_SK_1050", "")
	cfg.Config.DataDir = filepath.Join(tmp, "data2")
	regMissing := config.RegistryConfig{
		ObjStore: &config.ObjStoreConfig{
			Enabled:            true,
			Provider:           "s3",
			Bucket:             "test-bucket",
			AccessKeyIDEnv:     "TREEDB_TEST_MISSING_AK_1050",
			SecretAccessKeyEnv: "TREEDB_TEST_MISSING_SK_1050",
		},
	}
	if md, err := NewMultiWithRegistry("", regMissing, []config.NamedRepoConfig{cfg}, "", "", Options{}); err == nil {
		_ = md.Close()
		t.Fatal("expected error for missing objstore credential env vars")
	}

	// Non-loopback HTTP endpoint rejected before passing credentials.
	t.Setenv("TREEDB_TEST_HTTP_AK_1050", "AKIA_HTTP_TEST")
	t.Setenv("TREEDB_TEST_HTTP_SK_1050", "SECRET_HTTP_TEST")
	cfg.Config.DataDir = filepath.Join(tmp, "data3")
	regHTTP := config.RegistryConfig{
		ObjStore: &config.ObjStoreConfig{
			Enabled:            true,
			Provider:           "minio",
			Bucket:             "test-bucket",
			EndpointURL:        "http://example.com:9000",
			AccessKeyIDEnv:     "TREEDB_TEST_HTTP_AK_1050",
			SecretAccessKeyEnv: "TREEDB_TEST_HTTP_SK_1050",
		},
	}
	if md, err := NewMultiWithRegistry("", regHTTP, []config.NamedRepoConfig{cfg}, "", "", Options{}); err == nil {
		_ = md.Close()
		t.Fatal("expected error for non-loopback http:// endpoint")
	} else if !strings.Contains(err.Error(), "https://") {
		t.Fatalf("expected https:// error for non-loopback http endpoint, got: %v", err)
	}

	for _, okEP := range []string{"http://127.0.0.1:9000", "http://localhost:9000", "http://[::1]:9000", "https://example.com:9000", ""} {
		if err := validateObjStoreEndpointScheme(okEP); err != nil {
			t.Fatalf("validateObjStoreEndpointScheme(%q) unexpected error: %v", okEP, err)
		}
	}
	if err := validateObjStoreEndpointScheme("http://192.168.1.50:9000"); err == nil {
		t.Fatal("expected error for non-loopback IPv4 http:// endpoint")
	}
	c := newS3HTTPClient()
	if c == nil || c.Timeout != 10*time.Minute {
		t.Fatalf("expected 10m HTTP client timeout, got %+v", c)
	}
	if tr, ok := c.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 60*time.Second || tr.TLSHandshakeTimeout != 15*time.Second || tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("expected bounded transport timeouts (60s resp header, 15s TLS handshake, 90s idle), got %#v", c.Transport)
	}
}

func TestNewObjStoreHTTPClient(t *testing.T) {
	client := newS3HTTPClient()
	if client == nil {
		t.Fatal("expected non-nil HTTP client")
	}
	if client.Timeout != 10*time.Minute {
		t.Fatalf("client.Timeout = %v, want %v", client.Timeout, 10*time.Minute)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport, got %T", client.Transport)
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("ResponseHeaderTimeout = %v, want %v", tr.ResponseHeaderTimeout, 60*time.Second)
	}
	if tr.TLSHandshakeTimeout != 15*time.Second {
		t.Fatalf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, 15*time.Second)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("IdleConnTimeout = %v, want %v", tr.IdleConnTimeout, 90*time.Second)
	}
}

func TestMultiDaemonS3_EnabledBackupTargetsStatusAndClose(t *testing.T) {
	const (
		akEnv     = "TREEDB_TEST_S3_AK_1050"
		skEnv     = "TREEDB_TEST_S3_SK_1050"
		akVal     = "AKIA_TEST_SECRET_ID_1050"
		skVal     = "SUPER_SECRET_KEY_VALUE_DO_NOT_LEAK_1050"
		bucket    = "treedb-test-bucket"
		keyPrefix = "host-test"
	)
	t.Setenv(akEnv, akVal)
	t.Setenv(skEnv, skVal)

	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)
	dataDir := filepath.Join(tmp, "repo-data")
	controlDir := filepath.Join(tmp, "control-db")
	tracesDir := filepath.Join(tmp, "traces-db")

	// Plant a sibling gh-cache file that MUST never be archived into S3.
	ghCacheDir := filepath.Join(dataDir, "gh-cache")
	if err := os.MkdirAll(ghCacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ghCacheDir, "should-not-upload.json"), []byte(`{"sentinel":"gh-cache"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	includeTrue := true
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintf(&logBuf, format+"\n", args...)
	}

	reg := config.RegistryConfig{
		ControlDBDir: controlDir,
		TracesDBDir:  tracesDir,
		ObjStore: &config.ObjStoreConfig{
			Enabled:             true,
			Provider:            "s3",
			Bucket:              bucket,
			Region:              "us-west-2",
			EndpointURL:         stub.srv.URL,
			Prefix:              keyPrefix,
			UsePathStyle:        true,
			AccessKeyIDEnv:      akEnv,
			SecretAccessKeyEnv:  skEnv,
			BackupInterval:      "1h",
			KeepRecentSnapshots: 2,
			MinObjectAge:        "0s",
			IncludeControlDB:    &includeTrue,
			IncludeTracesDB:     &includeTrue,
			IncludeRepos:        &includeTrue,
		},
	}
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       dataDir,
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}

	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{Logf: logf})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}

	// Verify exact physical DBDir accessors (and traces.Dir() stays unchanged).
	if got, want := md.ControlStore().DBDir(), filepath.Join(controlDir, "db"); got != want {
		_ = md.Close()
		t.Fatalf("ControlStore.DBDir() = %q, want %q", got, want)
	}
	if got, want := md.TraceStore().Dir(), tracesDir; got != want {
		_ = md.Close()
		t.Fatalf("TraceStore.Dir() = %q, want %q", got, want)
	}
	if got, want := md.TraceStore().DBDir(), filepath.Join(tracesDir, "db"); got != want {
		_ = md.Close()
		t.Fatalf("TraceStore.DBDir() = %q, want %q", got, want)
	}
	mr := md.Repos()[0]
	if got, want := mr.ActiveStore().DBDir(), filepath.Join(dataDir, "treedb"); got != want {
		_ = md.Close()
		t.Fatalf("Store.DBDir() = %q, want %q", got, want)
	}

	// Trigger manual backup across all 3 targets.
	sum, status, err := md.TriggerS3Backup(context.Background(), "")
	if err != nil || status != http.StatusOK {
		_ = md.Close()
		t.Fatalf("TriggerS3Backup = (status=%d, err=%v)", status, err)
	}
	if sum.TargetsRun != 3 || sum.TargetsOK != 3 || sum.TargetsFailed != 0 {
		_ = md.Close()
		t.Fatalf("unexpected RunSummary: %+v", sum)
	}

	// Verify remote snapshot objects exist for each target and exclude gh-cache.
	objs := stub.snapshot()
	if len(objs) == 0 {
		_ = md.Close()
		t.Fatal("expected uploaded S3 objects, got 0")
	}
	var sawControl, sawTraces, sawRepo, sawRepoMeta, sawRepoIndex bool
	wantRepoPrefix := keyPrefix + "/repos/" + sanitizeS3Prefix("tree-db/demo") + "/"
	for k, data := range objs {
		if strings.HasPrefix(k, keyPrefix+"/control-db/") {
			sawControl = true
		}
		if strings.HasPrefix(k, keyPrefix+"/traces-db/") {
			sawTraces = true
		}
		if strings.HasPrefix(k, wantRepoPrefix) {
			sawRepo = true
		}
		if strings.Contains(k, "gh-cache") || strings.Contains(k, "should-not-upload") {
			_ = md.Close()
			t.Fatalf("unexpected parent sibling file uploaded to S3 key %q", k)
		}
		if strings.HasSuffix(k, "/meta.tar.zst") {
			entries, ok := tarEntries(data)
			if !ok {
				_ = md.Close()
				t.Fatalf("failed to decode zstd tar archive %q", k)
			}
			for _, name := range entries {
				if strings.Contains(name, "gh-cache") || strings.Contains(name, "should-not-upload") {
					_ = md.Close()
					t.Fatalf("archive %q unexpectedly contains parent sibling entry %q", k, name)
				}
				if strings.HasPrefix(k, wantRepoPrefix) && (name == "index.db" || name == "./index.db") {
					sawRepoIndex = true
				}
			}
			if strings.HasPrefix(k, wantRepoPrefix) {
				sawRepoMeta = true
			}
		} else if entries, ok := tarEntries(data); ok {
			for _, name := range entries {
				if strings.Contains(name, "gh-cache") || strings.Contains(name, "should-not-upload") {
					_ = md.Close()
					t.Fatalf("archive %q unexpectedly contains parent sibling entry %q", k, name)
				}
			}
		}
		if bytes.Contains(data, []byte("should-not-upload")) {
			_ = md.Close()
			t.Fatalf("uploaded object %q unexpectedly contains gh-cache sentinel", k)
		}
	}
	if !sawControl || !sawTraces || !sawRepo {
		_ = md.Close()
		t.Fatalf("missing expected remote target prefixes: control=%t traces=%t repo=%t", sawControl, sawTraces, sawRepo)
	}
	if !sawRepoMeta || !sawRepoIndex {
		_ = md.Close()
		t.Fatalf("expected repo meta.tar.zst with index.db entry: sawRepoMeta=%t sawRepoIndex=%t", sawRepoMeta, sawRepoIndex)
	}

	// Unmatched non-empty target returns 404 ErrTargetNotFound.
	if _, nfStatus, nfErr := md.TriggerS3Backup(context.Background(), "repo:does-not-exist"); nfStatus != http.StatusNotFound || !errors.Is(nfErr, backup.ErrTargetNotFound) {
		_ = md.Close()
		t.Fatalf("TriggerS3Backup unknown target = (status=%d, err=%v), want (404, ErrTargetNotFound)", nfStatus, nfErr)
	}

	// Verify S3Status and MultiStatusReport.ObjStore counters and zero secret leakage.
	st := md.S3Status()
	if !st.Enabled || st.Meter == nil || st.Meter.TotalCalls == 0 {
		_ = md.Close()
		t.Fatalf("expected enabled S3Status with total_calls > 0, got %+v", st)
	}
	if len(st.Targets) != 3 {
		_ = md.Close()
		t.Fatalf("expected 3 target statuses, got %d", len(st.Targets))
	}
	gotNames := make(map[string]bool, len(st.Targets))
	for _, ts := range st.Targets {
		gotNames[ts.Name] = true
		if ts.RunsOK < 1 {
			_ = md.Close()
			t.Fatalf("target %q runs_ok = %d, want >= 1", ts.Name, ts.RunsOK)
		}
	}
	for _, wantName := range []string{"control-db", "traces-db", "repo:tree-db/demo"} {
		if !gotNames[wantName] {
			_ = md.Close()
			t.Fatalf("expected target %q in status targets, got %+v", wantName, st.Targets)
		}
	}

	multiRep := md.MultiStatus()
	if multiRep.ObjStore == nil || !multiRep.ObjStore.Enabled {
		_ = md.Close()
		t.Fatalf("expected MultiStatusReport.ObjStore populated and enabled, got %+v", multiRep.ObjStore)
	}
	statusJSON, err := json.Marshal(multiRep)
	if err != nil {
		_ = md.Close()
		t.Fatal(err)
	}
	// Verify GET /status payload preserves both upstream "meter" and legacy "s3" telemetry snapshots.
	var statusPayload map[string]any
	if err := json.Unmarshal(statusJSON, &statusPayload); err != nil {
		_ = md.Close()
		t.Fatalf("unmarshal MultiStatusReport JSON: %v", err)
	}
	objMap, ok := statusPayload["objstore"].(map[string]any)
	if !ok {
		_ = md.Close()
		t.Fatalf("expected objstore object in MultiStatusReport JSON, got %s", statusJSON)
	}
	for _, field := range []string{"meter", "s3"} {
		snap, ok := objMap[field].(map[string]any)
		if !ok {
			_ = md.Close()
			t.Fatalf("expected objstore.%s in /status payload, got %s", field, statusJSON)
		}
		if calls, _ := snap["total_calls"].(float64); calls <= 0 {
			_ = md.Close()
			t.Fatalf("expected objstore.%s.total_calls > 0, got %+v", field, snap)
		}
	}
	cfgJSON, err := json.Marshal(md.S3ConfigSummary())
	if err != nil {
		_ = md.Close()
		t.Fatal(err)
	}
	logMu.Lock()
	logs := logBuf.String()
	logMu.Unlock()
	for label, payload := range map[string]string{
		"statusJSON": string(statusJSON),
		"cfgJSON":    string(cfgJSON),
		"logs":       logs,
	} {
		if strings.Contains(payload, akVal) || strings.Contains(payload, skVal) {
			_ = md.Close()
			t.Fatalf("secret leaked in %s", label)
		}
	}

	// Verify ExcludeRepos filtering.
	md.regMu.Lock()
	md.regConfig.ObjStore.ExcludeRepos = []string{"tree-db/demo", "traces-db"}
	md.regMu.Unlock()
	filtered := md.s3Targets()
	if len(filtered) != 1 || filtered[0].Name != "control-db" {
		_ = md.Close()
		t.Fatalf("expected only control-db after ExcludeRepos, got %+v", filtered)
	}

	// Verify TriggerS3Backup returns 409 Conflict when a backup run is already active.
	entered := make(chan struct{})
	release := make(chan struct{})
	md.s3Mu.Lock()
	origMgr := md.s3Mgr
	blockMgr, err := backup.NewManager(backup.Options{
		Backend: newNoopBackend(),
		TargetsFn: func() []backup.Target {
			return []backup.Target{{
				Name:     "blocker",
				Prefix:   "blocker",
				LocalDir: mr.ActiveStore().DBDir(),
				Checkpoint: func(context.Context) error {
					close(entered)
					<-release
					return errors.New("stop")
				},
			}}
		},
	})
	if err != nil {
		md.s3Mu.Unlock()
		_ = md.Close()
		t.Fatal(err)
	}
	md.s3Mgr = blockMgr
	md.s3Mu.Unlock()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _, _ = md.TriggerS3Backup(context.Background(), "")
	}()
	<-entered
	_, conflictStatus, conflictErr := md.TriggerS3Backup(context.Background(), "")
	close(release)
	<-doneCh
	if conflictStatus != http.StatusConflict || !errors.Is(conflictErr, backup.ErrRunInProgress) {
		_ = md.Close()
		t.Fatalf("overlapping TriggerS3Backup = (status=%d, err=%v), want (409, ErrRunInProgress)", conflictStatus, conflictErr)
	}

	md.s3Mu.Lock()
	md.s3Mgr = origMgr
	md.s3Mu.Unlock()

	// Save refs to verify Close stops s3Mgr against retained pointers and
	// Checkpoint fails closed after Close().
	cs := md.ControlStore()
	ts := md.TraceStore()
	stRef := mr.ActiveStore()
	retainedMgr := md.s3MgrRef()

	if err := md.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if retainedMgr != nil {
		if _, err := retainedMgr.RunOnce(context.Background(), ""); !errors.Is(err, backup.ErrManagerStopped) {
			t.Fatalf("expected ErrManagerStopped on retained manager after Close, got %v", err)
		}
	}

	if err := cs.Checkpoint(); err == nil {
		t.Fatal("expected ControlStore.Checkpoint on closed store to return error")
	}
	if err := ts.Checkpoint(context.Background()); err == nil {
		t.Fatal("expected TraceStore.Checkpoint on closed store to return error")
	}
	if err := stRef.Checkpoint(); err == nil {
		t.Fatal("expected Store.Checkpoint on closed store to return error")
	}
	var nilCS *telemetry.ControlStore
	var nilTS *traces.TraceStore
	var nilSt *store.Store
	if err := nilCS.Checkpoint(); err == nil {
		t.Fatal("expected nil ControlStore.Checkpoint to return error")
	}
	if err := nilTS.Checkpoint(context.Background()); err == nil {
		t.Fatal("expected nil TraceStore.Checkpoint to return error")
	}
	if err := nilSt.Checkpoint(); err == nil {
		t.Fatal("expected nil Store.Checkpoint to return error")
	}
}

func TestMultiDaemonS3_RepoNamedControlDBDoesNotCollide(t *testing.T) {
	const (
		akEnv     = "TREEDB_TEST_S3_AK_COLLIDE_1050"
		skEnv     = "TREEDB_TEST_S3_SK_COLLIDE_1050"
		bucket    = "treedb-test-collide"
		keyPrefix = "host-collide"
	)
	t.Setenv(akEnv, "AKIA_TEST_COLLIDE")
	t.Setenv(skEnv, "SECRET_TEST_COLLIDE")

	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)
	includeTrue := true

	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		TracesDBDir:  filepath.Join(tmp, "traces-db"),
		ObjStore: &config.ObjStoreConfig{
			Enabled:             true,
			Provider:            "s3",
			Bucket:              bucket,
			Region:              "us-west-2",
			EndpointURL:         stub.srv.URL,
			Prefix:              keyPrefix,
			UsePathStyle:        true,
			AccessKeyIDEnv:      akEnv,
			SecretAccessKeyEnv:  skEnv,
			BackupInterval:      "1h",
			KeepRecentSnapshots: 2,
			MinObjectAge:        "0s",
			IncludeControlDB:    &includeTrue,
			IncludeTracesDB:     &includeTrue,
			IncludeRepos:        &includeTrue,
		},
	}
	cfg := config.NamedRepoConfig{
		Name: "control-db",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "repo-data"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() {
		if err := md.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	sum, status, err := md.TriggerS3Backup(context.Background(), "")
	if err != nil || status != http.StatusOK {
		t.Fatalf("TriggerS3Backup = (status=%d, err=%v)", status, err)
	}
	if sum.TargetsRun != 3 || sum.TargetsOK != 3 || sum.TargetsFailed != 0 {
		t.Fatalf("unexpected RunSummary: %+v", sum)
	}
	gotNames := make(map[string]bool, len(sum.Results))
	for _, r := range sum.Results {
		gotNames[r.Name] = true
	}
	for _, want := range []string{"control-db", "traces-db", "repo:control-db"} {
		if !gotNames[want] {
			t.Fatalf("missing target %q in RunSummary results: %+v", want, sum.Results)
		}
	}

	// ExcludeRepos must continue matching the raw repository name ("control-db"),
	// not the namespaced target name ("repo:control-db").
	md.regMu.Lock()
	md.regConfig.ObjStore.ExcludeRepos = []string{"control-db"}
	md.regMu.Unlock()
	filtered := md.s3Targets()
	if len(filtered) != 1 || filtered[0].Name != "traces-db" {
		t.Fatalf("expected only traces-db after ExcludeRepos=[control-db], got %+v", filtered)
	}
}

func TestMultiDaemonS3_EncryptedTracesDBBackup(t *testing.T) {
	const (
		akEnv = "TREEDB_TEST_S3_AK_ENC_TRACES"
		skEnv = "TREEDB_TEST_S3_SK_ENC_TRACES"
	)
	t.Setenv(akEnv, "AKIA_ENC_TRACES")
	t.Setenv(skEnv, "SECRET_ENC_TRACES")

	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)
	stagingDir := filepath.Join(tmp, "staging")

	key := bytes.Repeat([]byte{0x42}, 32)
	ring, err := treedb.NewSingleKeyRing(1, key)
	if err != nil {
		t.Fatalf("NewSingleKeyRing: %v", err)
	}
	wrongRing, err := treedb.NewSingleKeyRing(1, bytes.Repeat([]byte{0x99}, 32))
	if err != nil {
		t.Fatalf("NewSingleKeyRing(wrong): %v", err)
	}

	includeTrue := true
	includeFalse := false
	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		TracesDBDir:  filepath.Join(tmp, "traces-db"),
		ObjStore: &config.ObjStoreConfig{
			Enabled:             true,
			Provider:            "s3",
			Bucket:              "enc-traces-bucket",
			Region:              "us-west-2",
			EndpointURL:         stub.srv.URL,
			Prefix:              "enc-host",
			UsePathStyle:        true,
			AccessKeyIDEnv:      akEnv,
			SecretAccessKeyEnv:  skEnv,
			BackupInterval:      "1h",
			KeepRecentSnapshots: 2,
			MinObjectAge:        "0s",
			StagingDir:          stagingDir,
			IncludeTracesDB:     &includeTrue,
			IncludeControlDB:    &includeFalse,
			IncludeRepos:        &includeFalse,
		},
	}
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "repo-data"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	md, err := NewMultiWithRegistryOTLP("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{}, OTLPConfig{
		TracesEncryptionKeyRing: ring,
	})
	if err != nil {
		t.Fatalf("NewMultiWithRegistryOTLP: %v", err)
	}
	defer func() {
		if err := md.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	ctx := context.Background()
	now := time.Now().UTC().UnixNano()
	if _, err := md.TraceStore().WriteSpans(ctx, []traces.SpanRecord{{
		TraceID:    "tr-enc-backup-1",
		SpanID:     "sp-enc-backup-1",
		AgentID:    "agent-enc",
		Model:      "gpt-5",
		OpName:     "chat",
		Status:     "ok",
		StartNs:    now,
		DurationMs: 42,
		InputText:  "TOP-SECRET-PROMPT-CONTENT-FOR-ENCRYPTED-BACKUP",
		OutputText: "TOP-SECRET-COMPLETION-CONTENT-FOR-ENCRYPTED-BACKUP",
	}}); err != nil {
		t.Fatalf("WriteSpans: %v", err)
	}

	sum, status, err := md.TriggerS3Backup(ctx, "traces-db")
	if err != nil || status != http.StatusOK {
		t.Fatalf("TriggerS3Backup(traces-db) = (status=%d, err=%v)", status, err)
	}
	if sum.TargetsRun != 1 || sum.TargetsOK != 1 || sum.TargetsFailed != 0 {
		t.Fatalf("unexpected RunSummary for encrypted traces-db: %+v", sum)
	}

	objs := stub.snapshot()
	sawTraces := false
	sawTracesMeta := false
	for k, data := range objs {
		if strings.HasPrefix(k, "enc-host/traces-db/") {
			sawTraces = true
			if strings.HasSuffix(k, "/meta.tar.zst") {
				sawTracesMeta = true
				entries, ok := tarEntries(data)
				if !ok {
					t.Fatalf("failed to decode encrypted traces meta archive %q", k)
				}
				for _, entry := range entries {
					if filepath.Base(entry) == "LOCK" {
						t.Fatalf("encrypted traces archive %q unexpectedly includes LOCK entry %q", k, entry)
					}
				}
			}
		}
	}
	if !sawTraces || !sawTracesMeta {
		t.Fatalf("expected encrypted traces-db snapshot + meta archive under enc-host/traces-db/: sawTraces=%t sawTracesMeta=%t", sawTraces, sawTracesMeta)
	}

	// Verify that staging an encrypted store fails closed when EncryptionKeyRing is wrong.
	if staged, cleanup, stageErr := objstore.StageSnapshotDir(ctx, md.TraceStore().DBDir(), objstore.StageDirOptions{
		StagingRoot:       stagingDir,
		EncryptionKeyRing: wrongRing,
		LiveDB: stageLiveDBAdapter{
			dir:        md.TraceStore().DBDir(),
			dirInfo:    md.TraceStore().DirInfo,
			checkpoint: md.TraceStore().Checkpoint,
		},
	}); stageErr == nil {
		cleanup()
		t.Fatalf("expected StageSnapshotDir with wrong keyring to fail closed, got %q", staged)
	}
}

func TestMultiDaemonS3_StagingDirOverlapRejectedAtStartupAndRegisterRepo(t *testing.T) {
	const (
		akEnv = "TREEDB_TEST_S3_AK_OVERLAP"
		skEnv = "TREEDB_TEST_S3_SK_OVERLAP"
	)
	t.Setenv(akEnv, "AKIA_OVERLAP")
	t.Setenv(skEnv, "SECRET_OVERLAP")

	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo1")
	initTestGitRepoForS3(t, repoDir)
	repo2Dir := filepath.Join(tmp, "repo2")
	initTestGitRepoForS3(t, repo2Dir)
	data1Dir := filepath.Join(tmp, "data1")
	controlDir := filepath.Join(tmp, "control-db")
	tracesDir := filepath.Join(tmp, "traces-db")
	managedDataDir := filepath.Join(tmp, "managed-data")

	baseObj := func(stagingDir string) *config.ObjStoreConfig {
		return &config.ObjStoreConfig{
			Enabled:             true,
			Provider:            "s3",
			Bucket:              "overlap-bucket",
			Region:              "us-west-2",
			EndpointURL:         stub.srv.URL,
			Prefix:              "overlap-host",
			UsePathStyle:        true,
			AccessKeyIDEnv:      akEnv,
			SecretAccessKeyEnv:  skEnv,
			BackupInterval:      "1h",
			KeepRecentSnapshots: 2,
			MinObjectAge:        "0s",
			StagingDir:          stagingDir,
		}
	}
	cfg1 := config.NamedRepoConfig{
		Name: "tree-db/demo1",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       data1Dir,
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}

	// 1. Startup must reject staging_dir inside control-db/db, traces-db/db, or repo treedb dir.
	for name, badStage := range map[string]string{
		"control_db": filepath.Join(controlDir, "db", "stage"),
		"traces_db":  filepath.Join(tracesDir, "db", "stage"),
		"repo_db":    filepath.Join(data1Dir, "treedb", "stage"),
	} {
		t.Run("startup_"+name, func(t *testing.T) {
			reg := config.RegistryConfig{
				ControlDBDir: controlDir,
				TracesDBDir:  tracesDir,
				ObjStore:     baseObj(badStage),
			}
			md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg1}, "", "", Options{})
			if err == nil {
				_ = md.Close()
				t.Fatalf("expected startup error when staging_dir=%q overlaps %s", badStage, name)
			}
			if !strings.Contains(err.Error(), "staging_dir") {
				t.Fatalf("expected staging_dir error, got: %v", err)
			}
		})
	}

	// 2. Startup succeeds when staging_dir does not overlap initial DBs,
	//    and RegisterRepo rejects a dynamic repo whose DBDir overlaps staging_dir.
	overlapStage := filepath.Join(managedDataDir, "tree-db__overlap-db", "treedb", "stage")
	reg := config.RegistryConfig{
		AllowRepoAdmin: true,
		ControlDBDir:   filepath.Join(tmp, "control-ok"),
		TracesDBDir:    filepath.Join(tmp, "traces-ok"),
		ManagedDataDir: managedDataDir,
		ObjStore:       baseObj(overlapStage),
	}
	cfgOK := config.NamedRepoConfig{
		Name: "tree-db/demo-ok",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "data-ok"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfgOK}, "", "", Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry(disjoint): %v", err)
	}
	defer func() {
		if err := md.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	_, regErr := md.RegisterRepo(context.Background(), RegisterRepoRequest{
		Name:             "tree-db/overlap",
		Path:             repo2Dir,
		SkipSnapshotPull: true,
	})
	if regErr == nil {
		t.Fatal("expected RegisterRepo to reject repo whose DBDir overlaps objstore staging_dir")
	}
	if !strings.Contains(regErr.Error(), "staging_dir") {
		t.Fatalf("expected staging_dir overlap error from RegisterRepo, got: %v", regErr)
	}
}

func TestMultiDaemonS3_BackgroundSyncCancelsAndStopsCleanly(t *testing.T) {
	const (
		akEnv = "TREEDB_TEST_S3_AK_BG"
		skEnv = "TREEDB_TEST_S3_SK_BG"
	)
	t.Setenv(akEnv, "AKIA_BG")
	t.Setenv(skEnv, "SECRET_BG")

	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)

	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		ObjStore: &config.ObjStoreConfig{
			Enabled:             true,
			Provider:            "s3",
			Bucket:              "bg-bucket",
			Region:              "us-west-2",
			EndpointURL:         stub.srv.URL,
			Prefix:              "bg-host",
			UsePathStyle:        true,
			AccessKeyIDEnv:      akEnv,
			SecretAccessKeyEnv:  skEnv,
			BackupInterval:      "1h",
			KeepRecentSnapshots: 2,
			MinObjectAge:        "0s",
			StagingDir:          filepath.Join(tmp, "staging"),
		},
	}
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "data"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() {
		if err := md.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	// Before StartBackgroundSync, periodic loop is not yet started (NextRunAt is zero).
	if st := md.S3Status(); !st.NextRunAt.IsZero() {
		t.Fatalf("expected zero NextRunAt before StartBackgroundSync, got %v", st.NextRunAt)
	}

	bgCtx, cancel := context.WithCancel(context.Background())
	retainedMgr := md.s3MgrRef()
	waitBG := md.StartBackgroundSync(bgCtx)
	if st := md.S3Status(); st.NextRunAt.IsZero() {
		cancel()
		waitBG()
		t.Fatal("expected non-zero NextRunAt after StartBackgroundSync")
	}

	cancel()
	waitDone := make(chan struct{})
	go func() {
		waitBG()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("waitBG() deadlocked or timed out stopping backup manager")
	}
	if retainedMgr != nil {
		if _, err := retainedMgr.RunOnce(context.Background(), ""); !errors.Is(err, backup.ErrManagerStopped) {
			t.Fatalf("expected ErrManagerStopped after waitBG(), got %v", err)
		}
	}
}

func TestMultiDaemonS3_StopClearsStatusAndOmitsObjStore(t *testing.T) {
	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)

	t.Setenv("TEST_S3_STOP_AK", "AKIA_STOP_TEST")
	t.Setenv("TEST_S3_STOP_SK", "SECRET_STOP_TEST")

	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		ObjStore: &config.ObjStoreConfig{
			Enabled:             true,
			Provider:            "s3",
			Bucket:              "stop-test-bucket",
			Region:              "us-east-1",
			EndpointURL:         stub.srv.URL,
			UsePathStyle:        true,
			Prefix:              "stop-test",
			AccessKeyIDEnv:      "TEST_S3_STOP_AK",
			SecretAccessKeyEnv:  "TEST_S3_STOP_SK",
			BackupInterval:      "1h",
			KeepRecentSnapshots: 2,
			MinObjectAge:        "0s",
			StagingDir:          filepath.Join(tmp, "staging"),
		},
	}
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "data"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer func() {
		if err := md.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	// Before shutdown, /api/s3 backing status is enabled and /status includes objstore.
	if st := md.S3Status(); !st.Enabled {
		t.Fatalf("expected S3Status().Enabled=true before shutdown, got %+v", st)
	}
	beforeRep := md.MultiStatus()
	if beforeRep.ObjStore == nil || !beforeRep.ObjStore.Enabled {
		t.Fatalf("expected MultiStatus().ObjStore enabled before shutdown, got %+v", beforeRep.ObjStore)
	}
	beforeJSON, err := json.Marshal(beforeRep)
	if err != nil {
		t.Fatalf("marshal before status: %v", err)
	}
	if !strings.Contains(string(beforeJSON), `"objstore"`) {
		t.Fatalf("expected /status JSON to include objstore before shutdown, got: %s", beforeJSON)
	}

	bgCtx, cancel := context.WithCancel(context.Background())
	waitBG := md.StartBackgroundSync(bgCtx)

	// Exercise concurrent readers racing with stopS3Backup under -race.
	stopReaders := make(chan struct{})
	var readerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
					_ = md.S3Status()
					_ = md.MultiStatus()
				}
			}
		}()
	}

	cancel()
	waitBG()
	close(stopReaders)
	readerWG.Wait()

	// After shutdown, s3Mgr is cleared so /api/s3 reports enabled: false,
	// /status omits objstore, and POST /api/s3/backup returns 503.
	if md.s3MgrRef() != nil {
		t.Fatalf("expected s3Mgr to be cleared after stopS3Backup")
	}
	afterSt := md.S3Status()
	if afterSt.Enabled {
		t.Fatalf("expected S3Status().Enabled=false after shutdown, got %+v", afterSt)
	}
	if afterSt.Meter != nil {
		t.Fatalf("expected S3Status().Meter=nil after shutdown, got %+v", afterSt.Meter)
	}
	if afterSt.Targets == nil || len(afterSt.Targets) != 0 {
		t.Fatalf("expected empty non-nil Targets slice after shutdown, got %#v", afterSt.Targets)
	}
	afterRep := md.MultiStatus()
	if afterRep.ObjStore != nil {
		t.Fatalf("expected MultiStatus().ObjStore=nil after shutdown, got %+v", afterRep.ObjStore)
	}
	afterJSON, err := json.Marshal(afterRep)
	if err != nil {
		t.Fatalf("marshal after status: %v", err)
	}
	if strings.Contains(string(afterJSON), `"objstore"`) {
		t.Fatalf("expected /status JSON to omit objstore after shutdown, got: %s", afterJSON)
	}
	if _, status, err := md.TriggerS3Backup(context.Background(), ""); status != http.StatusServiceUnavailable || !errors.Is(err, ErrS3BackupDisabled) {
		t.Fatalf("TriggerS3Backup after shutdown = (status=%d, err=%v), want (503, ErrS3BackupDisabled)", status, err)
	}

	// Idempotent second stop call.
	md.stopS3Backup()
}

func TestSanitizeS3Prefix(t *testing.T) {
	// Deterministic, flat single-segment, safe characters, readable slug + 12-hex hash.
	samples := []string{
		"tree-db/treedb-repo-mcp",
		"team/a+b",
		"team/a_b",
		"team/a",
		"team/a__1234567890ab",
		"repo",
		"repo/snapshots/child",
		"/../a\\b c/../d/",
		"   ",
		"../..",
	}
	seen := make(map[string]string, len(samples))
	for _, in := range samples {
		got := sanitizeS3Prefix(in)
		if got != sanitizeS3Prefix(in) {
			t.Fatalf("sanitizeS3Prefix(%q) not deterministic", in)
		}
		if got == "" || strings.Contains(got, "/") || strings.Contains(got, "\\") || strings.Contains(got, "..") {
			t.Fatalf("sanitizeS3Prefix(%q) = %q is not a safe flat single segment", in, got)
		}
		idx := strings.LastIndex(got, "__")
		if idx <= 0 || len(got)-idx-2 != 12 {
			t.Fatalf("sanitizeS3Prefix(%q) = %q missing __<12hex> suffix", in, got)
		}
		if prev, dup := seen[got]; dup {
			t.Fatalf("sanitizeS3Prefix collision: %q and %q both produced %q", prev, in, got)
		}
		seen[got] = in
	}

	// Explicit regression checks for Codex P2 (#1054 comment 5072175649).
	if p1, p2 := sanitizeS3Prefix("team/a+b"), sanitizeS3Prefix("team/a_b"); p1 == p2 {
		t.Fatalf("expected distinct prefixes for team/a+b and team/a_b, both got %q", p1)
	}
	if p1, p2 := sanitizeS3Prefix("repo"), sanitizeS3Prefix("repo/snapshots/child"); p1 == p2 || strings.HasPrefix(p2, p1+"/") || strings.HasPrefix(p1, p2+"/") {
		t.Fatalf("expected non-overlapping namespaces for repo and repo/snapshots/child, got %q and %q", p1, p2)
	}
	if !strings.HasPrefix(sanitizeS3Prefix("tree-db/treedb-repo-mcp"), "tree-db__treedb-repo-mcp__") {
		t.Fatalf("expected readable slug prefix, got %q", sanitizeS3Prefix("tree-db/treedb-repo-mcp"))
	}
	// Preserve legacy mixed-case, single-dot, and full-length repository backup namespaces.
	if got := sanitizeS3Prefix("Team/My.Repo"); !strings.HasPrefix(got, "Team__My.Repo__") {
		t.Fatalf("sanitizeS3Prefix(Team/My.Repo) = %q, want prefix Team__My.Repo__", got)
	}
	longRepo := "Org-Name/" + strings.Repeat("a", 60) + ".v2"
	if got := sanitizeS3Prefix(longRepo); !strings.HasPrefix(got, "Org-Name__"+strings.Repeat("a", 60)+".v2__") {
		t.Fatalf("sanitizeS3Prefix(longRepo) unexpectedly truncated or altered slug: %q", got)
	}
	if !strings.HasPrefix(sanitizeS3Prefix("   "), "repo__") {
		t.Fatalf("expected fallback repo slug for blank input, got %q", sanitizeS3Prefix("   "))
	}
	if !strings.HasPrefix(sanitizeS3Prefix("../.."), "repo__") {
		t.Fatalf("expected fallback repo slug for traversal input, got %q", sanitizeS3Prefix("../.."))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestObjStoreProviderOptions_R2AddressingCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cfg          config.ObjStoreConfig
		wantHost     string
		wantPath     string
		wantVHostOpt bool
	}{
		{
			name: "r2_account_id_virtual_host_default",
			cfg: config.ObjStoreConfig{
				Enabled:      true,
				Provider:     "r2",
				Bucket:       "treedb-bkt",
				AccountID:    "acct123",
				UsePathStyle: false,
			},
			wantHost:     "treedb-bkt.acct123.r2.cloudflarestorage.com",
			wantPath:     "/host185/manifest.json",
			wantVHostOpt: true,
		},
		{
			name: "r2_custom_endpoint_virtual_host",
			cfg: config.ObjStoreConfig{
				Enabled:      true,
				Provider:     "r2",
				Bucket:       "treedb-bkt",
				EndpointURL:  "https://r2.example.com",
				UsePathStyle: false,
			},
			wantHost:     "treedb-bkt.r2.example.com",
			wantPath:     "/host185/manifest.json",
			wantVHostOpt: true,
		},
		{
			name: "r2_custom_endpoint_path_style",
			cfg: config.ObjStoreConfig{
				Enabled:      true,
				Provider:     "r2",
				Bucket:       "treedb-bkt",
				EndpointURL:  "https://r2.example.com",
				UsePathStyle: true,
			},
			wantHost:     "r2.example.com",
			wantPath:     "/treedb-bkt/host185/manifest.json",
			wantVHostOpt: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotHost, gotPath string
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					gotHost = req.URL.Host
					gotPath = req.URL.Path
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"ETag": {`"e1"`}, "Content-Length": {"2"}},
						Body:       io.NopCloser(strings.NewReader("ok")),
					}, nil
				}),
			}
			opts := objStoreProviderOptions(&tc.cfg, "AKIA_TEST", "SECRET_TEST", "", client)
			if opts.UseVirtualHost != tc.wantVHostOpt {
				t.Fatalf("UseVirtualHost = %t, want %t", opts.UseVirtualHost, tc.wantVHostOpt)
			}
			backend, _, err := meter.NewProviderMeteredBackend(opts)
			if err != nil {
				t.Fatalf("NewProviderMeteredBackend: %v", err)
			}
			if _, err := backend.Stat(context.Background(), "host185/manifest.json"); err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if gotHost != tc.wantHost || gotPath != tc.wantPath {
				t.Fatalf("request = (host=%q, path=%q), want (host=%q, path=%q)", gotHost, gotPath, tc.wantHost, tc.wantPath)
			}
		})
	}
}

type noopBackend struct{}

func newNoopBackend() noopBackend { return noopBackend{} }

func (noopBackend) Put(context.Context, string, []byte, string) error { return nil }
func (noopBackend) Get(context.Context, string) ([]byte, error)       { return nil, os.ErrNotExist }
func (noopBackend) GetRange(context.Context, string, int64, int64) ([]byte, error) {
	return nil, os.ErrNotExist
}
func (noopBackend) Stat(context.Context, string) (objstore.ObjectMeta, error) {
	return objstore.ObjectMeta{}, objstore.ErrNotFound
}
