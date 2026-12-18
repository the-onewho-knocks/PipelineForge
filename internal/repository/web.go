package repository

import (
	"embed"
	"net/http"
)

//go:embed web
var workspaceFiles embed.FS

func mountWorkspace(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, workspaceFiles, "web/index.html")
	})
	mux.HandleFunc("GET /assets/{file}", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, workspaceFiles, "web/assets/"+r.PathValue("file"))
	})
}
