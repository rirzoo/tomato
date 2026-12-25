// Package demo serves the demo page: one screen that plays every person in an
// order. The page uses only the public API, like any other client.
package demo

import (
	"embed"
	"net/http"
)

//go:embed static
var files embed.FS

// policy tells the browser to run only our own files. The one thing the page
// loads from elsewhere is the street map's images.
const policy = "default-src 'self'; img-src 'self' data: https://tile.openstreetmap.org; frame-ancestors 'none'; base-uri 'none'"

// Register puts the page at "/" and its files under "/static/".
func Register(mux *http.ServeMux) {
	server := http.FileServerFS(files)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		headers(w)
		http.ServeFileFS(w, r, files, "static/page.html")
	})
	for _, path := range []string{"GET /static/{file}", "GET /static/vendor/{file}"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			headers(w)
			server.ServeHTTP(w, r)
		})
	}
}

func headers(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", policy)
	w.Header().Set("Cache-Control", "public, max-age=300")
}
