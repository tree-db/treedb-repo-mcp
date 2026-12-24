package dashboard

import (
	"bytes"
	"embed"
	"net/http"
	"path"
	"strings"
)

//go:embed app site outcomes.mjs
var appFiles embed.FS

var unifiedAppPage = func() []byte {
	page, _ := appFiles.ReadFile("app/built/index.html")
	brand, _ := appFiles.ReadFile("site/brand.html")
	return bytes.Replace(page, []byte("<!--brand-->"), brand, 1)
}()

func serveAppFile(w http.ResponseWriter, r *http.Request, relPath string) {
	clean := path.Clean("/" + relPath)
	if strings.Contains(clean, "..") {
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
	body, err := appFiles.ReadFile(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	serveStaticAsset(w, r, ct, "no-cache", body)
}

func serveSiteFile(w http.ResponseWriter, r *http.Request, relPath string) {
	clean := path.Clean("/" + relPath)
	if strings.Contains(clean, "..") {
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
	body, err := appFiles.ReadFile(name)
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
