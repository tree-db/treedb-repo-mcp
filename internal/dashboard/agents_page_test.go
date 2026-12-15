package dashboard

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentLanding(t *testing.T) {
	h := NewStandalone(nil, nil)
	for path, marker := range map[string]string{
		"/dashboard":                          `id="viewRoot"`,
		"/dashboard/":                         "TreeDB.ai home",
		"/dashboard?repo=org/project":         "/dashboard/app/shell.js",
		"/dashboard/?window=7d":               "/dashboard/app/app.css",
		"/dashboard/operations":               `id="viewRoot"`,
		"/dashboard/app/views/agents.js":      "/api/agents?view=now",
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
