package web

import (
	"bytes"
	"strings"
	"testing"
	"testing/fstest"
)

func TestRendererWithMapFSAndRealTemplates(t *testing.T) {
	// 1. Verify programmable template seam with fstest.MapFS and zero DB/HTTP.
	assets := mustBuildEmbeddedAssets()
	mapFS := fstest.MapFS{
		"layout.gohtml":          &fstest.MapFile{Data: []byte(`<!doctype html><html><head><title>{{.Title}}</title></head><body><main id="app-main">{{template "content" .}}</main></body></html>`)},
		"fragment.gohtml":        &fstest.MapFile{Data: []byte(`<div id="app-main" data-page-title="{{.Title}}" data-active-nav="{{.ActiveNav}}">{{template "content" .}}</div>`)},
		"guide_editor.gohtml":    &fstest.MapFile{Data: []byte(`{{define "guide_editor"}}{{end}}`)},
		"auth.gohtml":            &fstest.MapFile{Data: []byte(`<form action="{{.Auth.ActionURL}}">{{.Auth.Error}}</form>`)},
		"inbox.gohtml":           &fstest.MapFile{Data: []byte(`{{define "content"}}<h1>{{.Title}}</h1>{{range .Inbox.Rows}}<p>{{.Title}}</p>{{end}}{{end}}`)},
		"trash.gohtml":           &fstest.MapFile{Data: []byte(`{{define "content"}}<p>trash</p>{{end}}`)},
		"records.gohtml":         &fstest.MapFile{Data: []byte(`{{define "content"}}<p>records</p>{{end}}`)},
		"uncategorized.gohtml":   &fstest.MapFile{Data: []byte(`{{define "content"}}<p>uncat</p>{{end}}`)},
		"record_new.gohtml":      &fstest.MapFile{Data: []byte(`{{define "content"}}<p>new</p>{{end}}`)},
		"record_detail.gohtml":   &fstest.MapFile{Data: []byte(`{{define "content"}}<h1>{{.RecordDetail.Title}}</h1>{{end}}`)},
		"inventory.gohtml":       &fstest.MapFile{Data: []byte(`{{define "content"}}<p>inv</p>{{end}}`)},
		"group.gohtml":           &fstest.MapFile{Data: []byte(`{{define "content"}}<p>grp</p>{{end}}`)},
		"ledger.gohtml":          &fstest.MapFile{Data: []byte(`{{define "content"}}<p>led</p>{{end}}`)},
		"contacts.gohtml":        &fstest.MapFile{Data: []byte(`{{define "content"}}<p>ct</p>{{end}}`)},
		"merchants.gohtml":       &fstest.MapFile{Data: []byte(`{{define "content"}}<p>m</p>{{end}}`)},
		"merchant_detail.gohtml": &fstest.MapFile{Data: []byte(`{{define "content"}}<p>md</p>{{end}}`)},
		"rules.gohtml":           &fstest.MapFile{Data: []byte(`{{define "content"}}<p>r</p>{{end}}`)},
		"connections.gohtml":     &fstest.MapFile{Data: []byte(`{{define "content"}}<p>c</p>{{end}}`)},
		"settings.gohtml":        &fstest.MapFile{Data: []byte(`{{define "content"}}<p>s</p>{{end}}`)},
		"notifications.gohtml":   &fstest.MapFile{Data: []byte(`{{define "content"}}<p>n</p>{{end}}`)},
		"error.gohtml":           &fstest.MapFile{Data: []byte(`{{define "content"}}<p>{{.Error.Message}}</p>{{end}}`)},
	}
	r, err := newRenderer(mapFS, assets)
	if err != nil {
		t.Fatalf("newRenderer(MapFS): %v", err)
	}
	data := PageData{
		Title:     "Inbox <Test>",
		ActiveNav: "inbox",
		Inbox: &InboxView{
			Rows: []RecordRowView{{Title: "Cafe <script>alert(1)</script>"}},
		},
	}
	var full, frag bytes.Buffer
	if err := r.RenderPage(&full, "inbox", data); err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	if err := r.RenderFragment(&frag, "inbox", data); err != nil {
		t.Fatalf("RenderFragment: %v", err)
	}
	if !strings.Contains(full.String(), "<!doctype html>") || !strings.Contains(full.String(), "Cafe &lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("unexpected full output: %s", full.String())
	}
	if strings.Contains(frag.String(), "<!doctype html>") || !strings.Contains(frag.String(), `data-active-nav="inbox"`) || !strings.Contains(frag.String(), "Cafe &lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("unexpected fragment output: %s", frag.String())
	}

	// 2. Verify real embedded GoHTML templates parse and reference fingerprinted fragments.js.
	realR := mustDefaultRenderer(assets)
	fragURL, err := assets.AssetURL("fragments.js")
	if err != nil {
		t.Fatalf("missing fingerprinted fragments.js: %v", err)
	}
	var realBuf bytes.Buffer
	if err := realR.RenderPage(&realBuf, "inbox", PageData{
		Title:     "Inbox",
		ActiveNav: "inbox",
		Version:   "test",
		Actor:     &ActorView{DisplayName: "You"},
		Inbox:     &InboxView{ActiveQueue: "all_active", SearchURL: "/inbox"},
	}); err != nil {
		t.Fatalf("real RenderPage(inbox): %v", err)
	}
	if !strings.Contains(realBuf.String(), fragURL) {
		t.Fatalf("expected fingerprinted fragments.js %q in layout HTML", fragURL)
	}
}
