package dashboard

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAgentLanding(t *testing.T) {
	h := NewStandalone(nil, nil)
	for path, marker := range map[string]string{
		"/dashboard":                          "Loading agents",
		"/dashboard/":                         "TreeDB.ai home",
		"/dashboard?repo=org/project":         "workspaceViewTabs",
		"/dashboard/?window=7d":               "workspaceViewTabs",
		"/dashboard/operations":               "workspaceViewTabs",
		"/dashboard/agents.js":                "/api/agents?view=now",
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
