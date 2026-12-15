package dashboard

import (
	"bytes"
	"embed"
	"net/http"
	"path"
)

//go:embed agents.html agents.css agents.js outcomes.mjs site
var agentFiles embed.FS

var agentPage = func() []byte {
	page, _ := agentFiles.ReadFile("agents.html")
	brand, _ := agentFiles.ReadFile("site/brand.html")
	return bytes.Replace(page, []byte("<!--brand-->"), brand, 1)
}()

func serveAgentFile(w http.ResponseWriter, r *http.Request, name string) {
	ct := map[string]string{
		".woff2": "font/woff2", ".css": "text/css", ".js": "text/javascript", ".mjs": "text/javascript", ".txt": "text/plain",
	}[path.Ext(name)]
	body, err := agentFiles.ReadFile(name)
	if err != nil || ct == "" {
		http.NotFound(w, r)
		return
	}
	serveStaticAsset(w, r, ct, "no-cache", body)
}
