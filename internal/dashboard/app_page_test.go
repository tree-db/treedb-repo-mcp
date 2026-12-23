package dashboard

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// reactLibrary holds React itself, which the rules for our own page code are not about.
const reactLibrary = "app/built/react.js"

// readAllEmbeddedAppAssets returns unifiedAppPage concatenated with every
// non-test file embedded under internal/dashboard/app/**, except reactLibrary.
func readAllEmbeddedAppAssets(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	sb.Write(unifiedAppPage)
	sb.WriteByte('\n')
	err := fs.WalkDir(appFiles, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if strings.HasSuffix(p, ".test.mjs") || p == reactLibrary {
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

func TestDashboardReadablePathsRedirect(t *testing.T) {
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
		for _, marker := range []string{`id="viewRoot"`, `TreeDB.ai home`, `/dashboard/site/studio.css`, `/dashboard/app/app.css`, `/dashboard/app/shell.js`} {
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
		if strings.HasSuffix(p, ".test.mjs") || p == reactLibrary {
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
		{"/dashboard/site/studio.css", "text/css", `.view-switch`},
		{"/dashboard/site/icons.mjs", "text/javascript", `ICON_PATHS`},
		{"/dashboard/site/theme.css", "text/css", `--accent-ink`},
		{"/dashboard/site/fonts.css", "text/css", `@font-face`},
		{"/dashboard/site/space-grotesk.woff2", "font/woff2", `wOF2`},
		{"/dashboard/app/app.css", "text/css", `--ok:`},
		{"/dashboard/app/state.js", "text/javascript", `LEGACY_HASH_TO_VIEW`},
		{"/dashboard/app/api.js", "text/javascript", `export async function del(`},
		{"/dashboard/app/components.js", "text/javascript", `export function definitionGrid(`},
		{"/dashboard/app/shell.js", "text/javascript", `__treedbNavigate`},
		{"/dashboard/app/views/home.js", "text/javascript", `id: 'home'`},
		{"/dashboard/app/views/chart.js", "text/javascript", `createChart`},
		{"/dashboard/app/views/home.css", "text/css", `@import 'chart.css'`},
		{"/dashboard/app/views/chart.css", "text/css", `.chart-plot`},
		{"/dashboard/app/views/issues.css", "text/css", `@import 'chart.css'`},
		{"/dashboard/app/built/agents.js", "text/javascript", `/dashboard/app/views/agent-rules.js`},
		{"/dashboard/app/built/compute.js", "text/javascript", `/dashboard/app/views/compute-rules.js`},
		{"/dashboard/app/built/knowledge.js", "text/javascript", `/dashboard/app/views/knowledge-rules.js`},
		{"/dashboard/app/built/home.js", "text/javascript", `/dashboard/app/views/home-rules.js`},
		{"/dashboard/app/built/issues.js", "text/javascript", `/dashboard/app/views/issue-rules.js`},
		{"/dashboard/app/built/messages.js", "text/javascript", `/dashboard/app/views/message-rules.js`},
		{"/dashboard/app/built/repos.js", "text/javascript", `/dashboard/app/views/repos-rules.js`},
		{"/dashboard/app/built/runs.js", "text/javascript", `/dashboard/app/views/run-rules.js`},
		{"/dashboard/app/built/settings.js", "text/javascript", `/dashboard/app/views/settings-rules.js`},
		{"/dashboard/app/built/telemetry.js", "text/javascript", `/dashboard/app/views/telemetry-rules.js`},
		{"/dashboard/app/built/shared.js", "text/javascript", `./react.js`},
		{"/dashboard/app/built/react.js", "text/javascript", ``},
		{"/dashboard/app/views/settings.js", "text/javascript", `id: 'settings'`},
		{"/dashboard/app/views/settings.css", "text/css", `.settings-line`},
		{"/dashboard/app/views/agents.js", "text/javascript", `id: 'agents'`},
		{"/dashboard/app/views/runs.js", "text/javascript", `id: 'runs'`},
		{"/dashboard/app/views/compute.js", "text/javascript", `id: 'compute'`},
		{"/dashboard/app/views/messages.js", "text/javascript", `id: 'messages'`},
		{"/dashboard/app/views/knowledge.js", "text/javascript", `id: 'knowledge'`},
		{"/dashboard/app/views/repos.js", "text/javascript", `id: 'repos'`},
		{"/dashboard/app/views/telemetry.js", "text/javascript", `id: 'telemetry'`},
		{"/dashboard/app/views/agents.css", "text/css", ``},
		{"/dashboard/app/views/runs.css", "text/css", ``},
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

func TestEmbeddedAppStrictPaletteParity(t *testing.T) {
	hexColorRe := regexp.MustCompile(`(?i)#[0-9a-f]{3,8}\b`)
	rgbColorRe := regexp.MustCompile(`(?i)\brgba?\s*\(`)
	forbiddenHighlightRe := regexp.MustCompile(`(?i)border-(top|left)-color\s*:|border-(top|left)\s*:\s*[2-9]px`)

	checkedCSS := 0
	err := fs.WalkDir(appFiles, "app", func(p string, d fs.DirEntry, err error) error {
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
		t.Fatalf("walk embedded app css: %v", err)
	}
	if checkedCSS == 0 {
		t.Fatal("expected at least one embedded CSS file to be checked")
	}

	// Ensure index.html loads treedb.ai/palette's studio.css directly and components.js shares icons.mjs.
	idxBytes, err := appFiles.ReadFile("app/index.html")
	if err != nil {
		t.Fatalf("read app/index.html: %v", err)
	}
	for _, want := range []string{`/dashboard/site/theme.css`, `/dashboard/site/fonts.css`, `/dashboard/site/studio.css`} {
		if !strings.Contains(string(idxBytes), want) {
			t.Errorf("app/index.html missing shared palette asset %q", want)
		}
	}
	compBytes, err := appFiles.ReadFile("app/components.js")
	if err != nil {
		t.Fatalf("read app/components.js: %v", err)
	}
	if !strings.Contains(string(compBytes), `../site/icons.mjs`) {
		t.Errorf("app/components.js must import shared TreeDB.ai icons from ../site/icons.mjs")
	}
}
