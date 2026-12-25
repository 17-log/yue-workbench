package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed assets/*
var content embed.FS

func Handler(downloads Downloads) http.Handler {
	sub, _ := fs.Sub(content, "assets")
	files := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/",
			"/index.html",
			"/style.css",
			"/mark.svg",
			"/i18n.js",
			"/charts.js",
			"/ops.js",
			"/usage.js",
			"/portal-biz.js",
			"/playground.js",
			"/app.js":
			files.ServeHTTP(w, r)
		default:
			if !downloads.serve(w, r) {
				http.NotFound(w, r)
			}
		}
	})
}
