package dashboard

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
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
	"testing"
	"time"

	"github.com/tree-db/treedb-repo-mcp/internal/config"
	"github.com/tree-db/treedb-repo-mcp/internal/daemon"
)

func newS3TestServer(t *testing.T) *httptest.Server {
	t.Helper()
	type listObj struct {
		Key          string `xml:"Key"`
		ETag         string `xml:"ETag"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type listRes struct {
		XMLName     xml.Name  `xml:"ListBucketResult"`
		Name        string    `xml:"Name"`
		Prefix      string    `xml:"Prefix"`
		IsTruncated bool      `xml:"IsTruncated"`
		Contents    []listObj `xml:"Contents"`
	}
	var (
		mu      sync.Mutex
		objects = make(map[string][]byte)
		etags   = make(map[string]string)
		seq     int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := strings.TrimPrefix(r.URL.Path, "/")
		bucket, key, _ := strings.Cut(rawPath, "/")
		switch r.Method {
		case http.MethodPut:
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			if r.Header.Get("If-None-Match") == "*" {
				if _, ok := objects[key]; ok {
					mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			if want := r.Header.Get("If-Match"); want != "" {
				if cur, ok := etags[key]; !ok || cur != want {
					mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			seq++
			etag := fmt.Sprintf(`"e-%d"`, seq)
			objects[key] = body
			etags[key] = etag
			mu.Unlock()
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			mu.Lock()
			b, ok := objects[key]
			etag := etags[key]
			mu.Unlock()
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
				mu.Lock()
				var keys []string
				for k := range objects {
					if prefix == "" || strings.HasPrefix(k, prefix) {
						keys = append(keys, k)
					}
				}
				sort.Strings(keys)
				res := listRes{Name: bucket, Prefix: prefix}
				now := time.Now().UTC().Format(time.RFC3339)
				for _, k := range keys {
					res.Contents = append(res.Contents, listObj{Key: k, ETag: etags[k], Size: int64(len(objects[k])), LastModified: now})
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				_, _ = io.WriteString(w, xml.Header)
				_ = xml.NewEncoder(w).Encode(res)
				return
			}
			mu.Lock()
			b, ok := objects[key]
			etag := etags[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = w.Write(b)
		case http.MethodDelete:
			mu.Lock()
			delete(objects, key)
			delete(etags, key)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestS3MultiDaemon(t *testing.T, allowAdmin bool, obj *config.ObjStoreConfig) *daemon.MultiDaemon {
	t.Helper()
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repoDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")

	reg := config.RegistryConfig{
		AllowRepoAdmin: allowAdmin,
		ObjStore:       obj,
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
	md, err := daemon.NewMultiWithRegistry("", reg, []config.NamedRepoConfig{cfg}, "", "", daemon.Options{DisableTracesDB: true})
	if err != nil {
		t.Fatalf("NewMultiWithRegistry: %v", err)
	}
	t.Cleanup(func() { _ = md.Close() })
	return md
}

func TestS3API_ValidationAuthAndBackup(t *testing.T) {
	// 1. Non-admin -> POST /api/s3/backup returns 403; GET /api/s3 reports can_trigger=false.
	mdNoAdmin := newTestS3MultiDaemon(t, false, nil)
	hNoAdmin := New(mdNoAdmin)

	recGet := httptest.NewRecorder()
	hNoAdmin.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/api/s3", nil))
	if recGet.Code != http.StatusOK {
		t.Fatalf("GET /api/s3 status=%d body=%s", recGet.Code, recGet.Body.String())
	}
	var stBody map[string]any
	if err := json.Unmarshal(recGet.Body.Bytes(), &stBody); err != nil {
		t.Fatal(err)
	}
	if stBody["enabled"] != false || stBody["can_trigger"] != false || stBody["configured"] != false {
		t.Fatalf("unexpected disabled GET /api/s3 body: %+v", stBody)
	}

	req403 := httptest.NewRequest(http.MethodPost, "/api/s3/backup", bytes.NewBufferString(`{}`))
	req403.Header.Set("Content-Type", "application/json")
	rec403 := httptest.NewRecorder()
	hNoAdmin.ServeHTTP(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST /api/s3/backup status=%d, want 403", rec403.Code)
	}

	// 2. Admin enabled + S3 stub -> exercise 405, 415, 400, 413, 404, and 200.
	const (
		akEnv = "TREEDB_TEST_DASH_S3_AK"
		skEnv = "TREEDB_TEST_DASH_S3_SK"
		akVal = "AKIA_DASH_SECRET_SENTINEL"
		skVal = "SUPER_SECRET_DASH_SENTINEL"
	)
	t.Setenv(akEnv, akVal)
	t.Setenv(skEnv, skVal)
	srv := newS3TestServer(t)

	md := newTestS3MultiDaemon(t, true, &config.ObjStoreConfig{
		Enabled:             true,
		Provider:            "s3",
		Bucket:              "dash-bucket",
		Region:              "us-west-2",
		EndpointURL:         srv.URL,
		Prefix:              "dash-test",
		UsePathStyle:        true,
		AccessKeyIDEnv:      akEnv,
		SecretAccessKeyEnv:  skEnv,
		BackupInterval:      "1h",
		KeepRecentSnapshots: 2,
		MinObjectAge:        "0s",
	})
	h := New(md)

	// Method checks.
	rec405Get := httptest.NewRecorder()
	h.ServeHTTP(rec405Get, httptest.NewRequest(http.MethodPost, "/api/s3", nil))
	if rec405Get.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/s3 status=%d, want 405", rec405Get.Code)
	}
	rec405Post := httptest.NewRecorder()
	h.ServeHTTP(rec405Post, httptest.NewRequest(http.MethodGet, "/api/s3/backup", nil))
	if rec405Post.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/s3/backup status=%d, want 405", rec405Post.Code)
	}

	// Exact media type checks (415).
	for _, ct := range []string{"", "text/plain", "application/jsonp", "application/json-invalid", "application/json; bad"} {
		req := httptest.NewRequest(http.MethodPost, "/api/s3/backup", bytes.NewBufferString(`{}`))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("Content-Type %q: status=%d, want 415", ct, rec.Code)
		}
	}

	// Strict JSON object checks (400).
	for _, badBody := range []string{"", "   \n\t ", "null", `{"unknown":1}`, `{"target":123}`, `[]`} {
		req := httptest.NewRequest(http.MethodPost, "/api/s3/backup", bytes.NewBufferString(badBody))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q: status=%d, want 400 (resp=%s)", badBody, rec.Code, rec.Body.String())
		}
	}

	// Oversized body check (413).
	req413 := httptest.NewRequest(http.MethodPost, "/api/s3/backup", bytes.NewBufferString(`{"target":"`+strings.Repeat("a", maxS3BackupBodyBytes)+`"}`))
	req413.Header.Set("Content-Type", "application/json")
	rec413 := httptest.NewRecorder()
	h.ServeHTTP(rec413, req413)
	if rec413.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: status=%d, want 413", rec413.Code)
	}

	// Unmatched target returns 404.
	req404 := httptest.NewRequest(http.MethodPost, "/api/s3/backup", bytes.NewBufferString(`{"target":"repo:missing"}`))
	req404.Header.Set("Content-Type", "application/json")
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unknown target: status=%d, want 404 (resp=%s)", rec404.Code, rec404.Body.String())
	}

	// Valid {} and {"target":""} with charset=utf-8 return 200.
	for _, okBody := range []string{`{}`, `{"target":""}`} {
		req := httptest.NewRequest(http.MethodPost, "/api/s3/backup", bytes.NewBufferString(okBody))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("body %q: status=%d, want 200 (resp=%s)", okBody, rec.Code, rec.Body.String())
		}
	}

	// GET /api/s3 reports can_trigger=true, enabled=true, and zero secrets.
	recOK := httptest.NewRecorder()
	h.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, "/api/s3", nil))
	if recOK.Code != http.StatusOK {
		t.Fatalf("GET /api/s3 status=%d", recOK.Code)
	}
	raw := recOK.Body.String()
	if strings.Contains(raw, akVal) || strings.Contains(raw, skVal) {
		t.Fatal("secret leaked in GET /api/s3 response")
	}
	var got map[string]any
	if err := json.Unmarshal(recOK.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["enabled"] != true || got["can_trigger"] != true || got["configured"] != true {
		t.Fatalf("unexpected enabled GET /api/s3 payload: %+v", got)
	}
	// Verify both upstream "meter" and legacy "s3" telemetry snapshots are populated.
	for _, field := range []string{"meter", "s3"} {
		snap, ok := got[field].(map[string]any)
		if !ok {
			t.Fatalf("expected %q snapshot object in GET /api/s3 payload: %+v", field, got)
		}
		if calls, _ := snap["total_calls"].(float64); calls <= 0 {
			t.Fatalf("expected %q.total_calls > 0, got %+v", field, snap)
		}
	}
}
