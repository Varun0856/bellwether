// Package dashboard serves the web UI. The files are compiled into the
// binary, so there is nothing extra to deploy.
//
// The UI holds no data of its own: it calls the read-only API from the
// browser with a key the person types in.
package dashboard

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var files embed.FS

// Handler serves the UI. It sets headers that stop the page from loading
// anything from anywhere but itself, which limits the damage of any
// script-injection bug.
func Handler() http.Handler {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the directory is embedded at build time, so this cannot happen
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		fileServer.ServeHTTP(w, r)
	})
}
