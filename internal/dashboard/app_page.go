package dashboard

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

const unbuiltDashboardHint = "dashboard assets not built; run 'make dashboard' or 'npm --prefix web/dashboard run build'"

//go:embed all:dist app/core site outcomes.mjs
var appFiles embed.FS

var unifiedAppPage, unifiedAppPageBuilt = renderUnifiedAppPage(appFiles)

func renderUnifiedAppPage(fsys fs.FS) ([]byte, bool) {
	if fsys == nil {
		return nil, false
	}
	page, err := fs.ReadFile(fsys, "dist/index.html")
	if err != nil || len(bytes.TrimSpace(page)) == 0 {
		return nil, false
	}
	brand, _ := fs.ReadFile(fsys, "site/brand.html")
	return bytes.Replace(page, []byte("<!--brand-->"), brand, 1), true
}

func (h *Handler) unifiedAppHTML() ([]byte, bool) {
	if h != nil && h.dashboardFS != nil {
		return renderUnifiedAppPage(h.dashboardFS)
	}
	return unifiedAppPage, unifiedAppPageBuilt
}

func (h *Handler) dashboardAssetFS() fs.FS {
	if h != nil && h.dashboardFS != nil {
		return h.dashboardFS
	}
	return appFiles
}

func serveUnbuiltDashboard(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(unbuiltDashboardHint + "\n"))
}

func (h *Handler) serveDistFile(w http.ResponseWriter, r *http.Request, relPath string) {
	serveDistFileFromFS(w, r, h.dashboardAssetFS(), relPath)
}

func serveDistFileFromFS(w http.ResponseWriter, r *http.Request, fsys fs.FS, relPath string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if strings.Contains(relPath, "..") {
		http.NotFound(w, r)
		return
	}
	clean := path.Clean("/" + relPath)
	if clean == "/" || strings.Contains(clean, "..") || strings.HasPrefix(path.Base(clean), ".") {
		http.NotFound(w, r)
		return
	}
	name := "dist" + clean
	ct := map[string]string{
		".css":  "text/css; charset=utf-8",
		".js":   "text/javascript; charset=utf-8",
		".mjs":  "text/javascript; charset=utf-8",
		".html": "text/html; charset=utf-8",
		".svg":  "image/svg+xml",
	}[path.Ext(name)]
	if ct == "" {
		http.NotFound(w, r)
		return
	}
	body, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveStaticAsset(w, r, ct, "no-cache", body)
}

func (h *Handler) serveAppFile(w http.ResponseWriter, r *http.Request, relPath string) {
	serveAppFileFromFS(w, r, h.dashboardAssetFS(), relPath)
}

func serveAppFileFromFS(w http.ResponseWriter, r *http.Request, fsys fs.FS, relPath string) {
	if strings.Contains(relPath, "..") {
		http.NotFound(w, r)
		return
	}
	clean := path.Clean("/" + relPath)
	if clean == "/" || strings.Contains(clean, "..") || strings.HasPrefix(path.Base(clean), ".") {
		http.NotFound(w, r)
		return
	}
	name := "app" + clean
	ct := map[string]string{
		".css":  "text/css; charset=utf-8",
		".js":   "text/javascript; charset=utf-8",
		".mjs":  "text/javascript; charset=utf-8",
		".html": "text/html; charset=utf-8",
		".svg":  "image/svg+xml",
	}[path.Ext(name)]
	if ct == "" {
		http.NotFound(w, r)
		return
	}
	body, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveStaticAsset(w, r, ct, "no-cache", body)
}

func (h *Handler) serveSiteFile(w http.ResponseWriter, r *http.Request, relPath string) {
	serveSiteFileFromFS(w, r, h.dashboardAssetFS(), relPath)
}

func serveSiteFileFromFS(w http.ResponseWriter, r *http.Request, fsys fs.FS, relPath string) {
	if strings.Contains(relPath, "..") {
		http.NotFound(w, r)
		return
	}
	clean := path.Clean("/" + relPath)
	if clean == "/" || strings.Contains(clean, "..") || strings.HasPrefix(path.Base(clean), ".") {
		http.NotFound(w, r)
		return
	}
	name := "site" + clean
	ct := map[string]string{
		".woff2": "font/woff2",
		".css":   "text/css; charset=utf-8",
		".js":    "text/javascript; charset=utf-8",
		".mjs":   "text/javascript; charset=utf-8",
		".txt":   "text/plain; charset=utf-8",
		".svg":   "image/svg+xml",
	}[path.Ext(name)]
	if ct == "" {
		http.NotFound(w, r)
		return
	}
	body, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveStaticAsset(w, r, ct, "no-cache", body)
}

func serveOutcomesFile(w http.ResponseWriter, r *http.Request) {
	body, err := appFiles.ReadFile("outcomes.mjs")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveStaticAsset(w, r, "text/javascript; charset=utf-8", "no-cache", body)
}
