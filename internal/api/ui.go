package api

import (
	"net/http"
	"strings"

	"embed"
)

// The web UI is embedded in the server binary — no separate static
// deployment, no build tooling. Plain HTML + dependency-free JS; the
// same binary serves the REST API and the human's interface to it.
//
//go:embed ui
var uiFS embed.FS

// handleUI serves the embedded single-page app under /ui/. Files are
// served with X-Content-Type-Options: nosniff and no-store (the app is a
// single index.html plus assets; caching it invites stale UI against a
// newer server after a redeploy).
func handleUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")

	path := strings.TrimPrefix(r.URL.Path, "/ui")
	path = strings.TrimPrefix(path, "/")
	if path == "" {
		path = "index.html"
	}

	f, err := uiFS.Open("ui/" + path)
	if err != nil {
		// SPA fallback: unknown paths render the app itself.
		http.ServeFileFS(w, r, uiFS, "ui/index.html")
		return
	}
	f.Close()
	http.ServeFileFS(w, r, uiFS, "ui/"+path)
}
