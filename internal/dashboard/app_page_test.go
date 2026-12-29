package dashboard

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

// reactLibrary holds React itself, which the rules for our own page code are not about.
const reactLibrary = "dist/react.js"

func requireBuiltDashboardAssets(t *testing.T) {
	t.Helper()
	if !unifiedAppPageBuilt {
		t.Fatalf("dashboard assets not built (missing internal/dashboard/dist/index.html); run 'make dashboard' before testing dashboard assets")
	}
}

// readAllEmbeddedAppAssets returns unifiedAppPage concatenated with every
// non-test file embedded under internal/dashboard/dist/** and internal/dashboard/app/**,
// except reactLibrary.
func readAllEmbeddedAppAssets(t *testing.T) string {
	t.Helper()
	requireBuiltDashboardAssets(t)
	var sb strings.Builder
	sb.Write(unifiedAppPage)
	sb.WriteByte('\n')
	for _, root := range []string{"dist", "app"} {
		err := fs.WalkDir(appFiles, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if strings.HasSuffix(p, ".test.mjs") || strings.HasPrefix(path.Base(p), ".") || p == reactLibrary {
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
			t.Fatalf("readAllEmbeddedAppAssets(%s): %v", root, err)
		}
	}
	return sb.String()
}

func TestDashboard_UnbuiltDistReturns503(t *testing.T) {
	for _, tc := range []struct {
		name string
		fsys fstest.MapFS
	}{
		{
			name: "missing_index_html",
			fsys: fstest.MapFS{
				"dist/.gitkeep":     {Data: nil},
				"site/brand.html":   {Data: []byte("<span>TreeDB</span>")},
				"app/core/shell.js": {Data: []byte("export const ok = true;\n")},
			},
		},
		{
			name: "empty_index_html",
			fsys: fstest.MapFS{
				"dist/.gitkeep":     {Data: nil},
				"dist/index.html":   {Data: []byte("   \n")},
				"site/brand.html":   {Data: []byte("<span>TreeDB</span>")},
				"app/core/shell.js": {Data: []byte("export const ok = true;\n")},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewStandalone(nil, nil)
			h.dashboardFS = tc.fsys

			for _, p := range []string{
				"/dashboard",
				"/dashboard/",
				"/dashboard/operations",
				"/dashboard/traces",
				"/dashboard/agents",
			} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("GET %s: status=%d, want 503", p, rec.Code)
				}
				if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
					t.Fatalf("GET %s: Cache-Control=%q, want no-store", p, cc)
				}
				if !strings.Contains(rec.Body.String(), unbuiltDashboardHint) {
					t.Fatalf("GET %s: body=%q, want build hint %q", p, rec.Body.String(), unbuiltDashboardHint)
				}
			}

			// Non-GET still fails with 405 Method Not Allowed.
			recPost := httptest.NewRecorder()
			h.ServeHTTP(recPost, httptest.NewRequest(http.MethodPost, "/dashboard", nil))
			if recPost.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST /dashboard: status=%d, want 405", recPost.Code)
			}

			// Missing dist assets, dotfiles, and traversal paths return 404.
			for _, p := range []string{
				"/dashboard/dist/index.js",
				"/dashboard/dist/.gitkeep",
				"/dashboard/dist/../site/brand.html",
			} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
				if rec.Code != http.StatusNotFound {
					t.Fatalf("GET %s: status=%d, want 404", p, rec.Code)
				}
			}

			// Core assets and favicon remain served cleanly without built dist.
			for _, p := range []string{"/dashboard/app/core/shell.js", "/favicon.svg"} {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s: status=%d, want 200", p, rec.Code)
				}
			}
		})
	}
}

func TestDashboardReadablePathsRedirect(t *testing.T) {
	requireBuiltDashboardAssets(t)
	h := NewStandalone(nil, nil)
	for path, want := range map[string]string{
		"/dashboard/traces": "/dashboard?subview=traces&view=telemetry",
		"/dashboard/traces?repo=org/project&trace_id=t1": "/dashboard?repo=org%2Fproject&subview=traces&trace_id=t1&view=telemetry",
		"/dashboard/agents?window=7d":                    "/dashboard?view=agents&window=7d",
		"/dashboard/agents?view=repos&subview=list":      "/dashboard?view=agents",
		"/dashboard/agents?subview=checkpoints":          "/dashboard?subview=checkpoints&view=agents",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != want {
			t.Errorf("GET %s: status=%d Location=%q, want 302 %q", path, rec.Code, rec.Header().Get("Location"), want)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/dashboard/traces", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /dashboard/traces: status=%d, want 405", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/dashboard/unknown", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /dashboard/unknown: status=%d, want 404", rec.Code)
	}
}

func TestUnifiedDashboardRoutingAndBookmarks(t *testing.T) {
	requireBuiltDashboardAssets(t)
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
		for _, marker := range []string{`id="root"`, `TreeDB.ai home`, `/dashboard/site/studio.css`, `/dashboard/dist/index.css`, `/dashboard/dist/index.js`} {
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
		"/dashboard/app/built/index.html",
		"/dashboard/app/built/index.js",
		"/dashboard/dist/messages_beta.js",
		"/dashboard/dist/messages_beta.css",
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
	requireBuiltDashboardAssets(t)
	checked := 0
	for _, root := range []string{"dist", "app"} {
		err := fs.WalkDir(appFiles, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			ext := filepath.Ext(p)
			if ext != ".html" && ext != ".css" && ext != ".js" && ext != ".mjs" {
				return nil
			}
			if strings.HasSuffix(p, ".test.mjs") || strings.HasPrefix(path.Base(p), ".") || p == reactLibrary {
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
			t.Fatalf("walk embedded %s files: %v", root, err)
		}
	}
	if checked == 0 {
		t.Fatal("expected at least one embedded app asset to be checked")
	}
}

func TestUnifiedAppShellRoutesAndGuards(t *testing.T) {
	requireBuiltDashboardAssets(t)
	h := NewStandalone(nil, nil)

	routes := []struct {
		path   string
		ct     string
		marker string
	}{
		{"/dashboard", "text/html", `id="root"`},
		{"/dashboard/operations", "text/html", `TreeDB.ai home`},
		{"/dashboard/outcomes.mjs", "text/javascript", `export`},
		{"/dashboard/site/site.css", "text/css", `.topbar`},
		{"/dashboard/site/studio.css", "text/css", `.view-switch`},
		{"/dashboard/site/icons.mjs", "text/javascript", `ICON_PATHS`},
		{"/dashboard/site/theme.css", "text/css", `--accent-ink`},
		{"/dashboard/site/fonts.css", "text/css", `@font-face`},
		{"/dashboard/site/space-grotesk.woff2", "font/woff2", `wOF2`},
		{"/dashboard/app/core/tokens.css", "text/css", `/dashboard/site/theme.css`},
		{"/dashboard/app/core/shell.js", "text/javascript", `export`},
		{"/dashboard/dist/index.html", "text/html", `/dashboard/dist/index.js`},
		{"/dashboard/dist/index.css", "text/css", `--ok:`},
		{"/dashboard/dist/index.js", "text/javascript", `./shared.js`},
		{"/dashboard/dist/shared.js", "text/javascript", `__treedbNavigate`},
		{"/dashboard/dist/react.js", "text/javascript", ``},
		{"/dashboard/dist/agents.js", "text/javascript", `active_total_count`},
		{"/dashboard/dist/compute.js", "text/javascript", `leasesPanel`},
		{"/dashboard/dist/knowledge.js", "text/javascript", `memoryPanel`},
		{"/dashboard/dist/home.js", "text/javascript", `/api/traces/rollups`},
		{"/dashboard/dist/issues.js", "text/javascript", `issues`},
		{"/dashboard/dist/messages.js", "text/javascript", `/api/messages`},
		{"/dashboard/dist/repos.js", "text/javascript", `/api/auto-reviews`},
		{"/dashboard/dist/runs.js", "text/javascript", `runs-table`},
		{"/dashboard/dist/settings.js", "text/javascript", `/api/alerts`},
		{"/dashboard/dist/telemetry.js", "text/javascript", `eventsSection`},
		{"/dashboard/dist/home.css", "text/css", `.chart-plot`},
		{"/dashboard/dist/issues.css", "text/css", `.chart-plot`},
		{"/dashboard/dist/settings.css", "text/css", `.settings-line`},
		{"/dashboard/dist/agents.css", "text/css", ``},
		{"/dashboard/dist/runs.css", "text/css", ``},
		{"/dashboard/dist/compute.css", "text/css", ``},
		{"/dashboard/dist/messages.css", "text/css", ``},
		{"/dashboard/dist/knowledge.css", "text/css", ``},
		{"/dashboard/dist/repos.css", "text/css", ``},
		{"/dashboard/dist/telemetry.css", "text/css", ``},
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
		if strings.HasPrefix(tc.path, "/dashboard/dist/") && strings.HasSuffix(tc.path, ".js") {
			if strings.Contains(rec.Body.String(), "/dashboard/app/views/") || strings.Contains(rec.Body.String(), "@app/") {
				t.Fatalf("GET %s: contains forbidden legacy external import", tc.path)
			}
		}
	}

	// Traversal, missing files, dotfiles, and retired legacy vanilla shell/view files must return 404.
	for _, bad := range []string{
		"/dashboard/dist/.gitkeep",
		"/dashboard/dist/../site/brand.html",
		"/dashboard/dist/does-not-exist.js",
		"/dashboard/dist/messages_beta.js",
		"/dashboard/dist/messages_beta.css",
		"/dashboard/app/../site/brand.html",
		"/dashboard/app/does-not-exist.js",
		"/dashboard/app/built/index.html",
		"/dashboard/app/shell.js",
		"/dashboard/app/app.css",
		"/dashboard/app/views/agent-rules.js",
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

func TestEmbeddedAppStrictPaletteParity(t *testing.T) {
	requireBuiltDashboardAssets(t)
	hexColorRe := regexp.MustCompile(`(?i)#[0-9a-f]{3,8}\b`)
	rgbColorRe := regexp.MustCompile(`(?i)\brgba?\s*\(`)
	forbiddenHighlightRe := regexp.MustCompile(`(?i)border-(top|left)-color\s*:|border-(top|left)\s*:\s*[2-9]px`)

	checkedCSS := 0
	for _, root := range []string{"dist", "app"} {
		err := fs.WalkDir(appFiles, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(p) != ".css" {
				return err
			}
			checkedCSS++
			raw, rErr := appFiles.ReadFile(p)
			if rErr != nil {
				return rErr
			}
			// Strip CSS block comments before scanning for raw colors or highlight bars.
			content := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(raw), "")
			if m := hexColorRe.FindString(content); m != "" {
				t.Errorf("%s contains raw hex color %q; derive strictly from /dashboard/site/theme.css and studio.css tokens", p, m)
			}
			if m := rgbColorRe.FindString(content); m != "" {
				t.Errorf("%s contains raw rgb/rgba color %q; derive strictly from /dashboard/site/theme.css and studio.css tokens", p, m)
			}
			if m := forbiddenHighlightRe.FindString(content); m != "" {
				t.Errorf("%s contains forbidden top/left highlight rule %q", p, m)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk embedded %s css: %v", root, err)
		}
	}
	if checkedCSS == 0 {
		t.Fatal("expected at least one embedded CSS file to be checked")
	}

	// Ensure built index.html loads treedb.ai/palette's studio.css directly and shared.js bundles icons.mjs.
	idxBytes, err := appFiles.ReadFile("dist/index.html")
	if err != nil {
		t.Fatalf("read dist/index.html: %v", err)
	}
	for _, want := range []string{`/dashboard/site/theme.css`, `/dashboard/site/fonts.css`, `/dashboard/site/studio.css`} {
		if !strings.Contains(string(idxBytes), want) {
			t.Errorf("dist/index.html missing shared palette asset %q", want)
		}
	}
	sharedBytes, err := appFiles.ReadFile("dist/shared.js")
	if err != nil {
		t.Fatalf("read dist/shared.js: %v", err)
	}
	if !strings.Contains(string(sharedBytes), `m12 3 10 17H2L12 3Zm0 6v5m0 3h.01`) {
		t.Errorf("dist/shared.js must bundle shared TreeDB.ai icons from internal/dashboard/site/icons.mjs")
	}
}
