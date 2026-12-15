package dashboard

import (
	"bytes"
	"embed"
	"net/http"
	"path"
	"strings"
)

//go:embed app
var appFiles embed.FS

var unifiedAppPage = func() []byte {
	page, _ := appFiles.ReadFile("app/index.html")
	brand, _ := agentFiles.ReadFile("site/brand.html")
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
