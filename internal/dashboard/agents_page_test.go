package dashboard

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentLanding(t *testing.T) {
	requireBuiltDashboardAssets(t)
	h := NewStandalone(nil, nil)
	for path, marker := range map[string]string{
		"/dashboard":                          `id="root"`,
		"/dashboard/":                         "TreeDB.ai home",
		"/dashboard?repo=org/project":         "/dashboard/dist/index.js",
		"/dashboard/?window=7d":               "/dashboard/dist/index.css",
		"/dashboard/operations":               `id="root"`,
		"/dashboard/dist/shared.js":           "/api/agents?",
		"/dashboard/dist/agents.js":           "active_total_count",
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
