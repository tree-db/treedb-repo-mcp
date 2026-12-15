package dashboard

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestUnifiedAppShellRoutesAndGuards(t *testing.T) {
	h := NewStandalone(nil, nil)

	routes := []struct {
		path   string
		ct     string
		marker string
	}{
		{"/dashboard/next", "text/html", `id="viewRoot"`},
		{"/dashboard/next", "text/html", `TreeDB.ai home`},
		{"/dashboard/next", "text/html", `/dashboard/app/app.css`},
		{"/dashboard/next", "text/html", `/dashboard/app/shell.js`},
		{"/dashboard/app/app.css", "text/css", `--ok:`},
		{"/dashboard/app/state.js", "text/javascript", `LEGACY_HASH_TO_VIEW`},
		{"/dashboard/app/api.js", "text/javascript", `export async function del(`},
		{"/dashboard/app/components.js", "text/javascript", `export function definitionGrid(`},
		{"/dashboard/app/shell.js", "text/javascript", `__treedbNavigate`},
		{"/dashboard/app/views/agents.js", "text/javascript", `id: 'agents'`},
		{"/dashboard/app/views/compute.js", "text/javascript", `id: 'compute'`},
		{"/dashboard/app/views/messages.js", "text/javascript", `id: 'messages'`},
		{"/dashboard/app/views/knowledge.js", "text/javascript", `id: 'knowledge'`},
		{"/dashboard/app/views/repos.js", "text/javascript", `id: 'repos'`},
		{"/dashboard/app/views/telemetry.js", "text/javascript", `id: 'telemetry'`},
		{"/dashboard/app/views/agents.css", "text/css", ``},
		{"/dashboard/app/views/compute.css", "text/css", ``},
		{"/dashboard/app/views/messages.css", "text/css", ``},
		{"/dashboard/app/views/knowledge.css", "text/css", ``},
		{"/dashboard/app/views/repos.css", "text/css", ``},
		{"/dashboard/app/views/telemetry.css", "text/css", ``},
	}

	for _, tc := range routes {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200", tc.path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.ct) {
			t.Fatalf("GET %s: Content-Type=%q, want %q", tc.path, ct, tc.ct)
		}
		if tc.marker != "" && !strings.Contains(rec.Body.String(), tc.marker) {
			t.Fatalf("GET %s: missing marker %q", tc.path, tc.marker)
		}
	}

	// Non-GET on /dashboard/next must return 405.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/dashboard/next", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /dashboard/next: status=%d, want 405", rec.Code)
	}

	// Traversal and missing files must return 404.
	for _, bad := range []string{"/dashboard/app/../agents.html", "/dashboard/app/does-not-exist.js"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status=%d, want 404", bad, rec.Code)
		}
	}

	// Zero-motion, zero -webkit-line-clamp, zero inline onclick= across ALL embedded app files.
	err := fs.WalkDir(appFiles, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := filepath.Ext(p)
		if ext != ".html" && ext != ".css" && ext != ".js" && ext != ".mjs" {
			return nil
		}
		if strings.HasSuffix(p, ".test.mjs") {
			return nil
		}
		raw, rErr := appFiles.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		content := string(raw)
		for _, forbidden := range []string{"@keyframes", "transition:", "-webkit-line-clamp", "onclick="} {
			if strings.Contains(content, forbidden) {
				t.Errorf("%s contains forbidden token %q", p, forbidden)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk embedded app files: %v", err)
	}
}
