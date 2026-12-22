package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed templates/*.gohtml
var embeddedTemplatesFS embed.FS

var (
	indexTmpl    = template.Must(template.ParseFS(embeddedTemplatesFS, "templates/*.gohtml"))
	defaultIndex = mustRenderIndexPage("Records", defaultAssets)
)

type indexViewData struct {
	Title     string
	StylesURL string
	AppJSURL  string
}

type renderedPage struct {
	Bytes []byte
	ETag  string
}

func renderIndexWithRegistry(w io.Writer, title string, reg *assetRegistry) error {
	if strings.TrimSpace(title) == "" {
		title = "Records"
	}
	stylesURL, err := reg.AssetURL("styles.css")
	if err != nil {
		return err
	}
	appJSURL, err := reg.AssetURL("app.js")
	if err != nil {
		return err
	}
	return indexTmpl.ExecuteTemplate(w, "index.gohtml", indexViewData{
		Title:     title,
		StylesURL: stylesURL,
		AppJSURL:  appJSURL,
	})
}

func mustRenderIndexPage(title string, reg *assetRegistry) renderedPage {
	var buf bytes.Buffer
	if err := renderIndexWithRegistry(&buf, title, reg); err != nil {
		panic(err)
	}
	b := buf.Bytes()
	sum := sha256.Sum256(b)
	return renderedPage{
		Bytes: b,
		ETag:  fmt.Sprintf(`"%s"`, hex.EncodeToString(sum[:])),
	}
}

// RenderIndex writes the GoHTML application shell using the embedded template
// and fingerprinted asset URLs.
func RenderIndex(w io.Writer, title string) error {
	return renderIndexWithRegistry(w, title, defaultAssets)
}

// NewHandler serves the embedded GoHTML shell and content-addressed ES module web UI assets.
func NewHandler() http.Handler {
	return newHandlerWithRegistry(defaultAssets, defaultIndex)
}

func newHandlerWithRegistry(reg *assetRegistry, index renderedPage) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := path.Clean(r.URL.Path)
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/") || p == "/mcp" || p == "/openapi.yaml" || p == "/healthz" {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(p, "/assets/") {
			reg.ServeHTTP(w, r)
			return
		}
		if p == "/" {
			serveRenderedIndex(w, r, index)
			return
		}
		// Never fall back to SPA HTML for direct static asset or test script paths.
		ext := strings.ToLower(path.Ext(p))
		if ext == ".js" || ext == ".css" || ext == ".mjs" {
			http.NotFound(w, r)
			return
		}
		serveRenderedIndex(w, r, index)
	})
}

func serveRenderedIndex(w http.ResponseWriter, r *http.Request, page renderedPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", page.ETag)
	http.ServeContent(w, r, "index.html", time.Time{}, bytes.NewReader(page.Bytes))
}
