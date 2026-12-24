package dashboard

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentLanding(t *testing.T) {
	h := NewStandalone(nil, nil)
	for path, marker := range map[string]string{
		"/dashboard":                          `id="root"`,
		"/dashboard/":                         "TreeDB.ai home",
		"/dashboard?repo=org/project":         "/dashboard/app/built/index.js",
		"/dashboard/?window=7d":               "/dashboard/app/built/index.css",
		"/dashboard/operations":               `id="root"`,
		"/dashboard/app/built/shared.js":      "/api/agents?",
		"/dashboard/app/built/agents.js":      "active_total_count",
		"/dashboard/outcomes.mjs":             "export",
		"/dashboard/site/site.css":            ".topbar",
		"/dashboard/site/theme.css":           "--accent-ink",
		"/dashboard/site/space-grotesk.woff2": "wOF2",
	} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", path, nil))
		if r.Code != 200 || !strings.Contains(r.Body.String(), marker) {
			t.Errorf("%s: missing %q (status %d)", path, marker, r.Code)
		}
	}
}
