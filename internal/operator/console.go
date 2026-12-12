package operator

import (
	"embed"
	"net/http"
)

//go:embed console
var console embed.FS

func serveConsole(mux *http.ServeMux) {
	for path, name := range map[string]string{"/{$}": "index.html", "/console.js": "console.js", "/console.css": "console.css"} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
			http.ServeFileFS(w, r, console, "console/"+name)
		})
	}
}
