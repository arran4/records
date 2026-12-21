package web

import (
	"bytes"
	"embed"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed static/* templates/*.gohtml
var embeddedFS embed.FS

var indexTmpl = template.Must(template.ParseFS(embeddedFS, "templates/*.gohtml"))

type indexViewData struct {
	Title string
}

// RenderIndex writes the GoHTML application shell using the embedded template.
func RenderIndex(w io.Writer, title string) error {
	if strings.TrimSpace(title) == "" {
		title = "Records"
	}
	return indexTmpl.ExecuteTemplate(w, "index.gohtml", indexViewData{Title: title})
}

// NewHandler serves the embedded GoHTML shell and ES module web UI assets.
func NewHandler() http.Handler {
	sub, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := path.Clean(r.URL.Path)
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/") || p == "/mcp" || p == "/openapi.yaml" || p == "/healthz" {
			http.NotFound(w, r)
			return
		}
		if p == "/" {
			serveIndex(w)
			return
		}
		trimmed := strings.TrimPrefix(p, "/")
		if !strings.HasSuffix(trimmed, ".test.mjs") {
			if f, err := sub.Open(trimmed); err == nil {
				_ = f.Close()
				w.Header().Set("Cache-Control", "no-cache")
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		serveIndex(w)
	})
}

func serveIndex(w http.ResponseWriter) {
	var buf bytes.Buffer
	if err := RenderIndex(&buf, "Records"); err != nil {
		http.Error(w, "ui render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
