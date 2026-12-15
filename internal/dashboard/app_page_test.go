package dashboard

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// readAllEmbeddedAppAssets returns unifiedAppPage concatenated with every
// non-test file embedded under internal/dashboard/app/**.
func readAllEmbeddedAppAssets(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	sb.Write(unifiedAppPage)
	sb.WriteByte('\n')
	err := fs.WalkDir(appFiles, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".test.mjs") {
			return nil
		}
		raw, rErr := appFiles.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		sb.Write(raw)
		sb.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatalf("readAllEmbeddedAppAssets: %v", err)
	}
	return sb.String()
}

func TestUnifiedDashboardRoutingAndBookmarks(t *testing.T) {
	h := NewStandalone(nil, nil)

	htmlPaths := []string{
		"/dashboard",
		"/dashboard/",
		"/dashboard/operations",
		"/dashboard?repo=org/project&window=7d",
		"/dashboard/?window=30d",
		"/dashboard/operations?repo=org/project&window=1h",
	}
	for _, p := range htmlPaths {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d, want 200", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Fatalf("GET %s: Content-Type=%q, want text/html", p, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("GET %s: Cache-Control=%q, want no-store", p, cc)
		}
		body := rec.Body.String()
		for _, marker := range []string{`id="viewRoot"`, `TreeDB.ai home`, `/dashboard/app/app.css`, `/dashboard/app/shell.js`} {
			if !strings.Contains(body, marker) {
				t.Fatalf("GET %s: missing marker %q", p, marker)
			}
		}
	}

	// Non-GET on HTML dashboard routes must return 405 Method Not Allowed.
	for _, p := range []string{"/dashboard", "/dashboard/", "/dashboard/operations"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(method, p, nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s: status=%d, want 405", method, p, rec.Code)
			}
		}
	}
}

func TestRetiredLegacyDashboardRoutesReturn404(t *testing.T) {
	h := NewStandalone(nil, nil)
	retired := []string{
		"/dashboard/agents.js",
		"/dashboard/agents.css",
		"/dashboard/next",
		"/dashboard/next/",
	}
	for _, p := range retired {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status=%d, want 404", p, rec.Code)
		}
	}
}

func TestEmbeddedAppZeroMotionNoClampNoInlineOnclick(t *testing.T) {
	checked := 0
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
		checked++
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
	if checked == 0 {
		t.Fatal("expected at least one embedded app asset to be checked")
	}
}

func TestUnifiedAppShellRoutesAndGuards(t *testing.T) {
	h := NewStandalone(nil, nil)

	routes := []struct {
		path   string
		ct     string
		marker string
	}{
		{"/dashboard", "text/html", `id="viewRoot"`},
		{"/dashboard/operations", "text/html", `TreeDB.ai home`},
		{"/dashboard/outcomes.mjs", "text/javascript", `export`},
		{"/dashboard/site/site.css", "text/css", `.topbar`},
		{"/dashboard/site/theme.css", "text/css", `--accent-ink`},
		{"/dashboard/site/fonts.css", "text/css", `@font-face`},
		{"/dashboard/site/space-grotesk.woff2", "font/woff2", `wOF2`},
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

	// Traversal and missing files must return 404.
	for _, bad := range []string{
		"/dashboard/app/../site/brand.html",
		"/dashboard/app/does-not-exist.js",
		"/dashboard/site/../outcomes.mjs",
		"/dashboard/site/does-not-exist.css",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, bad, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: status=%d, want 404", bad, rec.Code)
		}
	}
}
