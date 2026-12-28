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

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/s3backup"
	"github.com/tree-db/treedb-repo-mcp/internal/store"
	"github.com/tree-db/treedb-repo-mcp/internal/telemetry"
	"github.com/tree-db/treedb-repo-mcp/internal/traces"
	"treedb.dev/objstore"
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
	if c == nil || c.Timeout <= 0 {
		t.Fatalf("expected bounded HTTP client timeout, got %+v", c)
	}
	if tr, ok := c.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout <= 0 || tr.TLSHandshakeTimeout <= 0 {
		t.Fatalf("expected bounded transport timeouts, got %#v", c.Transport)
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
	if _, nfStatus, nfErr := md.TriggerS3Backup(context.Background(), "repo:does-not-exist"); nfStatus != http.StatusNotFound || !errors.Is(nfErr, s3backup.ErrTargetNotFound) {
		_ = md.Close()
		t.Fatalf("TriggerS3Backup unknown target = (status=%d, err=%v), want (404, ErrTargetNotFound)", nfStatus, nfErr)
	}

	// Verify S3Status and MultiStatusReport.ObjStore counters and zero secret leakage.
	st := md.S3Status()
	if !st.Enabled || st.S3 == nil || st.S3.TotalCalls == 0 {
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
	blockMgr, err := s3backup.NewManager(s3backup.Options{
		Backend: newNoopBackend(),
		TargetsFn: func() []s3backup.Target {
			return []s3backup.Target{{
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
	if conflictStatus != http.StatusConflict || !errors.Is(conflictErr, s3backup.ErrRunInProgress) {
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
		if _, err := retainedMgr.RunOnce(context.Background(), ""); !errors.Is(err, s3backup.ErrManagerStopped) {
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

func TestStageSnapshot_DetectsNewImmutableSegmentBeforeIndexCopy(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	vlogDir := filepath.Join(srcDir, "value_vlog")
	if err := os.MkdirAll(vlogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "index.db"), []byte("root-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vlogDir, "value-l0-000001.log"), []byte("seg-1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reproduce Codex P1 interleaving (#1054 comment 5072518600): create a new
	// immutable .log segment AND publish a new index.db referencing it AFTER the
	// initial walkSnapshotFiles but BEFORE index.db is copied.
	injected := false
	err := populateSnapshotStageOnceWithHook(ctx, srcDir, dstDir, func() {
		injected = true
		if err := os.WriteFile(filepath.Join(vlogDir, "value-l0-000002.log"), []byte("seg-2"), 0o600); err != nil {
			t.Errorf("write seg-2: %v", err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "index.db"), []byte("root-v2-refs-seg-2"), 0o600); err != nil {
			t.Errorf("update index.db: %v", err)
		}
	})
	if !injected {
		t.Fatal("expected hook to execute")
	}
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("expected immutable file inventory change error, got: %v", err)
	}

	// Retry (without interleaving) must succeed and include the new segment + root-v2.
	if err := clearDirContents(dstDir); err != nil {
		t.Fatal(err)
	}
	if err := populateSnapshotStageOnceWithHook(ctx, srcDir, dstDir, nil); err != nil {
		t.Fatalf("retry populateSnapshotStageOnceWithHook: %v", err)
	}
	gotIdx, err := os.ReadFile(filepath.Join(dstDir, "index.db"))
	if err != nil || string(gotIdx) != "root-v2-refs-seg-2" {
		t.Fatalf("staged index.db = (%q, %v), want root-v2-refs-seg-2", gotIdx, err)
	}
	gotSeg2, err := os.ReadFile(filepath.Join(dstDir, "value_vlog", "value-l0-000002.log"))
	if err != nil || string(gotSeg2) != "seg-2" {
		t.Fatalf("staged seg-2 = (%q, %v), want seg-2", gotSeg2, err)
	}
}

func TestStageSnapshot_DetectsImmutableSegmentGrowth(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	vlogDir := filepath.Join(srcDir, "value_vlog")
	if err := os.MkdirAll(vlogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "index.db"), []byte("root-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	segPath := filepath.Join(vlogDir, "value-l0-000001.log")
	if err := os.WriteFile(segPath, []byte("seg-1"), 0o600); err != nil {
		t.Fatal(err)
	}

	err := populateSnapshotStageOnceWithHook(ctx, srcDir, dstDir, func() {
		if err := os.WriteFile(segPath, []byte("seg-1-appended-bytes"), 0o600); err != nil {
			t.Errorf("grow seg-1: %v", err)
		}
	})
	if err != nil {
		// Expected if growth occurred after stat or during re-stat.
		return
	}
	// If growth finished before hardlinkOrCopyImmutable's preInfo stat,
	// ensure the staged segment contains the full consistent bytes.
	got, rErr := os.ReadFile(filepath.Join(dstDir, "value_vlog", "value-l0-000001.log"))
	if rErr != nil || string(got) != "seg-1-appended-bytes" {
		t.Fatalf("staged seg-1 = (%q, %v), want seg-1-appended-bytes", got, rErr)
	}
}

func TestStageSnapshot_CopiesLogSegmentsAndResolvesSymlinkedDBDir(t *testing.T) {
	ctx := context.Background()
	realDir := t.TempDir()
	vlogDir := filepath.Join(realDir, "value_vlog")
	colDir := filepath.Join(realDir, "column_assets")
	if err := os.MkdirAll(vlogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(colDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realDir, "index.db"), []byte("root-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	logSrc := filepath.Join(vlogDir, "value-l0-000001.log")
	if err := os.WriteFile(logSrc, []byte("seg-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	tcaSrc := filepath.Join(colDir, "part-000001.tca")
	if err := os.WriteFile(tcaSrc, []byte("asset-1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Stage via a symlinked DBDir; stageSnapshotDir resolves it once up front.
	linkDir := filepath.Join(t.TempDir(), "db-symlink")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Stage directly with populateSnapshotStageOnce (since PrepareSnapshot requires a real TreeDB index.db).
	stageDir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(filepath.Clean(linkDir))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := populateSnapshotStageOnce(ctx, resolved, stageDir); err != nil {
		t.Fatalf("populateSnapshotStageOnce: %v", err)
	}

	// .log must be copied (not hardlinked) so later live appends cannot mutate staged bytes.
	logDst := filepath.Join(stageDir, "value_vlog", "value-l0-000001.log")
	srcLogInfo, err := os.Stat(logSrc)
	if err != nil {
		t.Fatal(err)
	}
	dstLogInfo, err := os.Stat(logDst)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(srcLogInfo, dstLogInfo) {
		t.Fatal("expected .log segment to be copied, not hardlinked")
	}
	f, err := os.OpenFile(logSrc, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("-appended"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()
	gotLog, err := os.ReadFile(logDst)
	if err != nil || string(gotLog) != "seg-1" {
		t.Fatalf("staged .log mutated after live append: got=%q err=%v", gotLog, err)
	}

	// Write-once .tca column asset may stay hardlinked.
	tcaDst := filepath.Join(stageDir, "column_assets", "part-000001.tca")
	srcTCAInfo, err := os.Stat(tcaSrc)
	if err != nil {
		t.Fatal(err)
	}
	dstTCAInfo, err := os.Stat(tcaDst)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(srcTCAInfo, dstTCAInfo) {
		t.Fatal("expected write-once .tca asset to be hardlinked")
	}

	// Also exercise stageSnapshotDir end-to-end on a real symlinked TreeDB directory.
	repoDir := filepath.Join(t.TempDir(), "repo")
	initTestGitRepoForS3(t, repoDir)
	realDBRoot := t.TempDir()
	symDBRoot := filepath.Join(t.TempDir(), "db-link")
	cs, err := telemetry.OpenControlStore(realDBRoot)
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()
	if err := os.Symlink(cs.DBDir(), symDBRoot); err != nil {
		t.Fatalf("symlink db dir: %v", err)
	}
	staged, cleanup, err := stageSnapshotDir(ctx, symDBRoot, func(context.Context) error { return cs.Checkpoint() })
	if err != nil {
		t.Fatalf("stageSnapshotDir on symlinked dbDir: %v", err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(staged, "index.db")); err != nil {
		t.Fatalf("expected index.db in staged symlink snapshot: %v", err)
	}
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
	if !strings.HasPrefix(sanitizeS3Prefix("   "), "repo__") {
		t.Fatalf("expected fallback repo slug for blank input, got %q", sanitizeS3Prefix("   "))
	}
	if !strings.HasPrefix(sanitizeS3Prefix("../.."), "repo__") {
		t.Fatalf("expected fallback repo slug for traversal input, got %q", sanitizeS3Prefix("../.."))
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

func TestMultiDaemonS3_StartBackgroundSyncCancelsPeriodicRun(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)
	cfg := config.NamedRepoConfig{
		Name: "tree-db/demo",
		Config: config.Config{
			RepoDir:       repoDir,
			DataDir:       filepath.Join(tmp, "repo-data"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}
	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		TracesDBDir:  filepath.Join(tmp, "traces-db"),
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

	entered := make(chan struct{})
	canceled := make(chan struct{})
	var enterOnce sync.Once
	var cancelOnce sync.Once

	mgr, err := s3backup.NewManager(s3backup.Options{
		Backend:  newNoopBackend(),
		Interval: 15 * time.Millisecond,
		TargetsFn: func() []s3backup.Target {
			return []s3backup.Target{{
				Name:     "bg-test",
				Prefix:   "bg-test",
				LocalDir: md.ControlStore().DBDir(),
				StageDir: func(ctx context.Context) (string, func(), error) {
					enterOnce.Do(func() { close(entered) })
					<-ctx.Done()
					cancelOnce.Do(func() { close(canceled) })
					return "", nil, ctx.Err()
				},
			}}
		},
	})
	if err != nil {
		t.Fatalf("s3backup.NewManager: %v", err)
	}
	md.s3Mu.Lock()
	md.s3Mgr = mgr
	md.s3Mu.Unlock()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	waitBG := md.StartBackgroundSync(bgCtx)
	// Calling StartBackgroundSync again must be safe and not double-start.
	waitBG2 := md.StartBackgroundSync(bgCtx)

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		bgCancel()
		waitBG()
		waitBG2()
		t.Fatal("periodic S3 backup was not started by StartBackgroundSync(bgCtx)")
	}

	// Cancel bgCtx BEFORE calling Close(): in-flight periodic backup must cancel promptly.
	bgCancel()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		waitBG()
		waitBG2()
		t.Fatal("in-flight periodic S3 backup did not observe bgCtx cancellation")
	}

	waitBG()
	waitBG2()

	// Reverse order: initS3Backup called after StartBackgroundSync(bgCtx) must
	// tie the newly created manager to bgCtx and leave it inactive once bgCtx is canceled.
	const (
		akEnv = "TREEDB_TEST_S3_AK_REV_1055"
		skEnv = "TREEDB_TEST_S3_SK_REV_1055"
	)
	t.Setenv(akEnv, "AKIA_REV_1055")
	t.Setenv(skEnv, "SECRET_REV_1055")
	stub := newMockS3Stub(t)
	tmp2 := t.TempDir()
	repoDir2 := filepath.Join(tmp2, "repo")
	initTestGitRepoForS3(t, repoDir2)
	md2, err := NewMultiWithRegistry("", config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp2, "control-db"),
		TracesDBDir:  filepath.Join(tmp2, "traces-db"),
	}, []config.NamedRepoConfig{{
		Name: "tree-db/rev",
		Config: config.Config{
			RepoDir:       repoDir2,
			DataDir:       filepath.Join(tmp2, "repo-data"),
			DisableGitHub: true,
			DisableWatch:  true,
		},
	}}, "", "", Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry md2: %v", err)
	}
	defer md2.Close()

	bgCtx2, bgCancel2 := context.WithCancel(context.Background())
	waitBGRev := md2.StartBackgroundSync(bgCtx2)
	if err := md2.initS3Backup(&config.ObjStoreConfig{
		Enabled:            true,
		Provider:           "s3",
		Bucket:             "treedb-rev-test",
		Region:             "us-west-2",
		EndpointURL:        stub.srv.URL,
		Prefix:             "rev-1055",
		UsePathStyle:       true,
		AccessKeyIDEnv:     akEnv,
		SecretAccessKeyEnv: skEnv,
		BackupInterval:     "1h",
	}); err != nil {
		bgCancel2()
		waitBGRev()
		t.Fatalf("initS3Backup after StartBackgroundSync: %v", err)
	}
	if next := md2.S3Status().NextRunAt; next.IsZero() {
		bgCancel2()
		waitBGRev()
		t.Fatal("expected initS3Backup after StartBackgroundSync to start scheduler with active bgCtx")
	}
	bgCancel2()
	waitBGRev()
	if next := md2.S3Status().NextRunAt; !next.IsZero() {
		t.Fatalf("expected NextRunAt cleared after bgCtx cancel + waitBG, got %v", next)
	}
}

func TestMultiDaemonS3_StagingDirBudgetAndSweep(t *testing.T) {
	ctx := context.Background()
	stagingRoot := filepath.Join(t.TempDir(), "s3-stage")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	// Plant stale treedb-s3-snap-* dirs, an unrelated dir, an unrelated file,
	// a regular file with the snap prefix, and a symlink with the snap prefix.
	stale1 := filepath.Join(stagingRoot, "treedb-s3-snap-stale1")
	stale2 := filepath.Join(stagingRoot, "treedb-s3-snap-stale2")
	unrelatedDir := filepath.Join(stagingRoot, "keep-dir")
	unrelatedFile := filepath.Join(stagingRoot, "keep.txt")
	prefixedFile := filepath.Join(stagingRoot, "treedb-s3-snap-file")
	targetOutside := filepath.Join(t.TempDir(), "outside-dir")
	symlinkSnap := filepath.Join(stagingRoot, "treedb-s3-snap-symlink")
	for _, d := range []string{stale1, stale2, unrelatedDir, targetOutside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(stale1, "partial.log"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Populate marked LOCK files to represent orphaned dirs left by crashed daemons.
	for _, d := range []string{stale1, stale2} {
		if err := os.WriteFile(filepath.Join(d, snapshotStageLockFileName), []byte(stageOwnerMarker), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(unrelatedFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefixedFile, []byte("keep-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetOutside, symlinkSnap); err != nil {
		t.Fatal(err)
	}

	// Sweep removes only real treedb-s3-snap-* subdirectories with unlocked owner marker LOCK.
	sweepStaleSnapshotStageDirs(stagingRoot, nil)
	for _, gone := range []string{stale1, stale2} {
		_, err := os.Stat(gone)
		if stageDirLockSupported {
			if !os.IsNotExist(err) {
				t.Fatalf("expected stale dir %q removed, stat err=%v", gone, err)
			}
		} else if err != nil {
			t.Fatalf("expected stale dir %q preserved when locking unsupported, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{unrelatedDir, unrelatedFile, prefixedFile, targetOutside, symlinkSnap} {
		if _, err := os.Lstat(kept); err != nil {
			t.Fatalf("expected %q preserved, lstat err=%v", kept, err)
		}
	}

	// Empty stagingRoot is a safe no-op (must never touch OS temp dir).
	sweepStaleSnapshotStageDirs("", nil)

	// Verify explicit staging_dir placement and cleanup via initS3Backup + stageSnapshotDirWithOptions.
	const (
		akEnv = "TREEDB_TEST_S3_AK_STAGE_1055"
		skEnv = "TREEDB_TEST_S3_SK_STAGE_1055"
	)
	t.Setenv(akEnv, "AKIA_STAGE_1055")
	t.Setenv(skEnv, "SECRET_STAGE_1055")
	stub := newMockS3Stub(t)
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	initTestGitRepoForS3(t, repoDir)

	// Re-plant a stale orphaned dir (with marked unlocked LOCK) to verify initS3Backup triggers the sweep.
	staleInit := filepath.Join(stagingRoot, "treedb-s3-snap-from-crash")
	if err := os.MkdirAll(staleInit, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleInit, snapshotStageLockFileName), []byte(stageOwnerMarker), 0o600); err != nil {
		t.Fatal(err)
	}

	reg := config.RegistryConfig{
		ControlDBDir: filepath.Join(tmp, "control-db"),
		TracesDBDir:  filepath.Join(tmp, "traces-db"),
		ObjStore: &config.ObjStoreConfig{
			Enabled:            true,
			Provider:           "s3",
			Bucket:             "treedb-stage-test",
			Region:             "us-west-2",
			EndpointURL:        stub.srv.URL,
			Prefix:             "stage-1055",
			UsePathStyle:       true,
			AccessKeyIDEnv:     akEnv,
			SecretAccessKeyEnv: skEnv,
			StagingDir:         stagingRoot,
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
	md, err := NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", Options{})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	defer md.Close()

	if _, err := os.Stat(staleInit); stageDirLockSupported && !os.IsNotExist(err) {
		t.Fatalf("expected initS3Backup to sweep %q, stat err=%v", staleInit, err)
	} else if !stageDirLockSupported && err != nil {
		t.Fatalf("expected initS3Backup to preserve %q when locking unsupported, stat err=%v", staleInit, err)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("expected unrelated file preserved after initS3Backup: %v", err)
	}

	// initS3Backup must reject staging_dir nested inside any DB directory
	// (including control-db) BEFORE calling MkdirAll.
	nestedInControl := filepath.Join(md.ControlStore().DBDir(), "nested-stage-init")
	if err := md.initS3Backup(&config.ObjStoreConfig{
		Enabled:            true,
		Provider:           "s3",
		Bucket:             "treedb-stage-test",
		Region:             "us-west-2",
		EndpointURL:        stub.srv.URL,
		Prefix:             "stage-1055",
		UsePathStyle:       true,
		AccessKeyIDEnv:     akEnv,
		SecretAccessKeyEnv: skEnv,
		StagingDir:         nestedInControl,
	}); err == nil {
		t.Fatal("expected initS3Backup to reject staging_dir nested inside control-db")
	}
	if _, err := os.Stat(nestedInControl); !os.IsNotExist(err) {
		t.Fatalf("expected initS3Backup not to create nested dir %q, stat err=%v", nestedInControl, err)
	}

	cs := md.ControlStore()
	staged, cleanup, err := stageSnapshotDirWithOptions(ctx, cs.DBDir(), stagingRoot, 0, func(context.Context) error {
		return cs.Checkpoint()
	})
	if err != nil {
		t.Fatalf("stageSnapshotDirWithOptions: %v", err)
	}
	parentInfo, pErr := os.Stat(filepath.Dir(staged))
	rootInfo, rErr := os.Stat(stagingRoot)
	if pErr != nil || rErr != nil || !os.SameFile(parentInfo, rootInfo) {
		cleanup()
		t.Fatalf("staged dir %q not created inside stagingRoot %q (parentErr=%v rootErr=%v)", staged, stagingRoot, pErr, rErr)
	}
	if !strings.HasPrefix(filepath.Base(staged), snapshotStageDirPrefix) {
		cleanup()
		t.Fatalf("staged dir %q missing prefix %q", staged, snapshotStageDirPrefix)
	}
	cleanup()
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("expected staged dir %q removed on cleanup, err=%v", staged, err)
	}

	// Enforce staging_max_bytes: tiny budget must fail with ErrStagingBudgetExceeded
	// and remove the temporary staging subdirectory.
	beforeEntries, err := os.ReadDir(stagingRoot)
	if err != nil {
		t.Fatal(err)
	}
	if stagedOver, cleanupOver, err := stageSnapshotDirWithOptions(ctx, cs.DBDir(), stagingRoot, 8, func(context.Context) error {
		return cs.Checkpoint()
	}); err == nil {
		cleanupOver()
		t.Fatalf("expected ErrStagingBudgetExceeded for 8-byte cap, got dir=%q", stagedOver)
	} else if !errors.Is(err, ErrStagingBudgetExceeded) {
		t.Fatalf("expected ErrStagingBudgetExceeded, got %v", err)
	}
	afterEntries, err := os.ReadDir(stagingRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterEntries) != len(beforeEntries) {
		t.Fatalf("stagingRoot leaked temp dir on budget failure: before=%d after=%d", len(beforeEntries), len(afterEntries))
	}

	// Verify streaming byte budget also fails cleanly when copying a file whose
	// size exceeds the budget during copyFileWithDigest (not only pre-check).
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "index.db"), bytes.Repeat([]byte("a"), 64), 0o600); err != nil {
		t.Fatal(err)
	}
	budget := &stagingByteBudget{max: 32}
	buf := make([]byte, 16)
	if _, err := copyFileWithDigest(ctx, "index.db", filepath.Join(srcDir, "index.db"), filepath.Join(dstDir, "index.db"), buf, budget); !errors.Is(err, ErrStagingBudgetExceeded) {
		t.Fatalf("expected streaming copy ErrStagingBudgetExceeded, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dstDir, "index.db")); !os.IsNotExist(err) {
		t.Fatalf("expected partial dst file removed on budget error, stat err=%v", err)
	}
}

func TestSweepStaleSnapshotStageDirs(t *testing.T) {
	if !stageDirLockSupported {
		t.Skip("stage directory locking unsupported on this platform")
	}

	stagingRoot := filepath.Join(t.TempDir(), "stage-root")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	// (a) Actively locked marked dir must NOT be deleted.
	activeDir := filepath.Join(stagingRoot, "treedb-s3-snap-active")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlockActive, err := acquireStageDirLock(activeDir)
	if err != nil {
		t.Fatalf("acquireStageDirLock: %v", err)
	}
	defer unlockActive()
	if err := os.WriteFile(filepath.Join(activeDir, "index.db"), []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}

	// (b) Unlocked orphaned dir with exact owner marker MUST be deleted.
	orphanedDir := filepath.Join(stagingRoot, "treedb-s3-snap-orphaned")
	if err := os.MkdirAll(orphanedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanedDir, snapshotStageLockFileName), []byte(stageOwnerMarker), 0o600); err != nil {
		t.Fatal(err)
	}

	// (c) Unlocked dir with UNMARKED LOCK file must NOT be deleted.
	unmarkedLockDir := filepath.Join(stagingRoot, "treedb-s3-snap-unmarked-lock")
	if err := os.MkdirAll(unmarkedLockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmarkedLockDir, snapshotStageLockFileName), []byte("other-owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// (d) LOCK-less dir (even aged far into the past) must NEVER be deleted.
	oldTime := time.Now().Add(-24 * time.Hour)
	agedNoLock := filepath.Join(stagingRoot, "treedb-s3-snap-aged-nolock")
	if err := os.MkdirAll(agedNoLock, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(agedNoLock, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// Verify clearDirContents preserves the owner LOCK file.
	tmpClear := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmpClear, snapshotStageLockFileName), []byte(stageOwnerMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpClear, "index.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := clearDirContents(tmpClear); err != nil {
		t.Fatalf("clearDirContents: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpClear, snapshotStageLockFileName)); err != nil {
		t.Fatalf("expected clearDirContents to preserve LOCK: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmpClear, "index.db")); !os.IsNotExist(err) {
		t.Fatalf("expected clearDirContents to remove index.db, err=%v", err)
	}

	// Holding exclusive staging root lock causes sweeper to skip cleanly.
	releaseRootEx, acquired, err := acquireStagingRootLock(stagingRoot, true)
	if err != nil || !acquired {
		t.Fatalf("acquireStagingRootLock(exclusive): acquired=%t err=%v", acquired, err)
	}
	sweepStaleSnapshotStageDirs(stagingRoot, nil)
	releaseRootEx()
	if _, err := os.Stat(orphanedDir); err != nil {
		t.Fatalf("expected sweeper to skip while exclusive root lock is held, err=%v", err)
	}

	// Now sweep with free root lock.
	sweepStaleSnapshotStageDirs(stagingRoot, nil)

	for _, kept := range []string{activeDir, unmarkedLockDir, agedNoLock} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %q preserved, stat err=%v", kept, err)
		}
	}
	if _, err := os.Stat(orphanedDir); !os.IsNotExist(err) {
		t.Fatalf("expected marked unlocked orphaned dir %q removed, stat err=%v", orphanedDir, err)
	}

	// (e) Explicit os.TempDir() (direct, symlinked, or relative TMPDIR) must NOT be swept.
	tmpRoot := filepath.Join(t.TempDir(), "fake-os-tmp")
	if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(tmpRoot, "treedb-s3-snap-other-proc")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, snapshotStageLockFileName), []byte(stageOwnerMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	symToTmp := filepath.Join(t.TempDir(), "tmp-symlink")
	if err := os.Symlink(tmpRoot, symToTmp); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpRoot)
	sweepStaleSnapshotStageDirs(tmpRoot, nil)
	sweepStaleSnapshotStageDirs(symToTmp, nil)

	// Relative TMPDIR pointing to the exact same directory as absolute tmpRoot.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relTmp, err := filepath.Rel(origWD, tmpRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", relTmp)
	sweepStaleSnapshotStageDirs(tmpRoot, nil)

	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("expected os.TempDir() entry preserved across direct/symlink/relative TMPDIR checks, err=%v", err)
	}
}

func TestStageSnapshot_RejectsStagingInsideDBDir(t *testing.T) {
	ctx := context.Background()
	cs, err := telemetry.OpenControlStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenControlStore: %v", err)
	}
	defer cs.Close()
	dbDir := cs.DBDir()

	// staging_dir == dbDir must be rejected without creating temp dirs inside dbDir.
	before, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if dir, cleanup, err := stageSnapshotDirWithOptions(ctx, dbDir, dbDir, 0, func(context.Context) error { return cs.Checkpoint() }); err == nil {
		cleanup()
		t.Fatalf("expected error for staging_dir == dbDir, got dir=%q", dir)
	}
	after, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("unexpected entries created in dbDir: before=%d after=%d", len(before), len(after))
	}

	// staging_dir == <dbDir>/sub (non-existent) must be rejected without creating sub.
	nested := filepath.Join(dbDir, "staging-sub")
	if dir, cleanup, err := stageSnapshotDirWithOptions(ctx, dbDir, nested, 0, func(context.Context) error { return cs.Checkpoint() }); err == nil {
		cleanup()
		t.Fatalf("expected error for nested staging_dir %q, got dir=%q", nested, dir)
	}
	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Fatalf("expected nested staging_dir %q not created inside dbDir, stat err=%v", nested, err)
	}

	// Symlink resolving to dbDir (or beneath it) must also be rejected.
	symToDB := filepath.Join(t.TempDir(), "db-link")
	if err := os.Symlink(dbDir, symToDB); err != nil {
		t.Fatal(err)
	}
	if dir, cleanup, err := stageSnapshotDirWithOptions(ctx, dbDir, symToDB, 0, func(context.Context) error { return cs.Checkpoint() }); err == nil {
		cleanup()
		t.Fatalf("expected error for symlinked staging_dir == dbDir, got dir=%q", dir)
	}
	if dir, cleanup, err := stageSnapshotDirWithOptions(ctx, dbDir, filepath.Join(symToDB, "sub"), 0, func(context.Context) error { return cs.Checkpoint() }); err == nil {
		cleanup()
		t.Fatalf("expected error for symlinked nested staging_dir, got dir=%q", dir)
	}
}
