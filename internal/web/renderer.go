package web

import (
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"strings"
)

// ActorView holds viewer-facing identity fields for the layout shell.
type ActorView struct {
	AccountID   string
	DisplayName string
	Email       string
	IsAdmin     bool
}

// GroupNavRow represents a single indented group entry in the sidebar.
type GroupNavRow struct {
	ID          string
	DisplayName string
	DepthClass  string // "", "d1", "d2", "d3"
	URL         string
	Active      bool
}

// TabItem represents a filter/queue/sub-tab navigation link.
type TabItem struct {
	Label  string
	URL    string
	Count  *int
	Active bool
}

// RecordRowView is a pre-formatted table row for inbox/records/uncategorized lists.
type RecordRowView struct {
	ID               string
	URL              string
	Title            string
	Subtitle         string
	ScopeDisplayName string
	DocumentKind     string
	RecordDate       string
	AmountDisplay    string
	ApprovalState    string
	ApprovalLabel    string
	QueueTags        []string
	AttachmentCount  int
	SplitEnabled     bool
}

// AuthView drives both /login and /bootstrap standalone forms.
type AuthView struct {
	IsBootstrap bool
	ActionURL   string
	CSRFToken   string
	Next        string
	Email       string
	DisplayName string
	Error       string
}

// InboxView drives /inbox.
type InboxView struct {
	ActiveQueue string
	Query       string
	SearchURL   string
	Tabs        []TabItem
	Rows        []RecordRowView
	NextURL     string
	AllActive   int
}

// RecordsView drives /records.
type RecordsView struct {
	Query        string
	DocumentKind string
	Split        string
	Warranty     bool
	SearchURL    string
	ResetURL     string
	Rows         []RecordRowView
	NextURL      string
}

// UncategorizedView drives /uncategorized.
type UncategorizedView struct {
	SubTab      string // inbox | records
	ActiveQueue string
	Query       string
	SearchURL   string
	SubTabs     []TabItem
	QueueTabs   []TabItem
	Rows        []RecordRowView
	NextURL     string
}

// ErrorView drives rendered 404/403/500 pages.
type ErrorView struct {
	StatusCode int
	Heading    string
	Message    string
	BackURL    string
	BackLabel  string
}

// PageData is the typed root view model passed to SSR page and fragment templates.
type PageData struct {
	Title          string
	ActiveNav      string
	Version        string
	StylesURL      string
	FragmentsJSURL string
	CSRFToken      string
	Actor          *ActorView
	ActiveCount    int
	Groups         []GroupNavRow
	Auth           *AuthView
	Inbox          *InboxView
	Records        *RecordsView
	Uncategorized  *UncategorizedView
	Error          *ErrorView
}

// Renderer renders embedded GoHTML pages and HTML fragments using typed view models.
type Renderer struct {
	stylesURL      string
	fragmentsJSURL string
	standalone     map[string]*template.Template
	pages          map[string]*template.Template
}

var ssrPageFiles = []string{
	"inbox.gohtml",
	"records.gohtml",
	"uncategorized.gohtml",
	"error.gohtml",
}

func newRenderer(tmplFS fs.FS, assets *assetRegistry) (*Renderer, error) {
	stylesURL, err := assets.AssetURL("styles.css")
	if err != nil {
		return nil, err
	}
	fragmentsURL, err := assets.AssetURL("fragments.js")
	if err != nil {
		return nil, err
	}

	base, err := template.ParseFS(tmplFS, "layout.gohtml", "fragment.gohtml")
	if err != nil {
		return nil, fmt.Errorf("parse base templates: %w", err)
	}

	pages := make(map[string]*template.Template, len(ssrPageFiles))
	for _, file := range ssrPageFiles {
		cl, err := base.Clone()
		if err != nil {
			return nil, fmt.Errorf("clone base template for %s: %w", file, err)
		}
		if _, err := cl.ParseFS(tmplFS, file); err != nil {
			return nil, fmt.Errorf("parse page template %s: %w", file, err)
		}
		pages[strings.TrimSuffix(file, ".gohtml")] = cl
	}

	authTmpl, err := template.ParseFS(tmplFS, "auth.gohtml")
	if err != nil {
		return nil, fmt.Errorf("parse auth template: %w", err)
	}

	return &Renderer{
		stylesURL:      stylesURL,
		fragmentsJSURL: fragmentsURL,
		standalone: map[string]*template.Template{
			"auth": authTmpl,
		},
		pages: pages,
	}, nil
}

func mustDefaultRenderer(assets *assetRegistry) *Renderer {
	sub, err := fs.Sub(embeddedTemplatesFS, "templates")
	if err != nil {
		panic(err)
	}
	r, err := newRenderer(sub, assets)
	if err != nil {
		panic(err)
	}
	return r
}

func (r *Renderer) prepare(data PageData) PageData {
	if strings.TrimSpace(data.Title) == "" {
		data.Title = "Records"
	}
	if data.StylesURL == "" {
		data.StylesURL = r.stylesURL
	}
	if data.FragmentsJSURL == "" {
		data.FragmentsJSURL = r.fragmentsJSURL
	}
	return data
}

// RenderPage writes a complete HTML document for page.
func (r *Renderer) RenderPage(w io.Writer, page string, data PageData) error {
	data = r.prepare(data)
	if t, ok := r.standalone[page]; ok {
		return t.ExecuteTemplate(w, page+".gohtml", data)
	}
	t, ok := r.pages[page]
	if !ok {
		return fmt.Errorf("unknown template page %q", page)
	}
	return t.ExecuteTemplate(w, "layout.gohtml", data)
}

// RenderFragment writes only the swappable #app-main HTML fragment for page.
func (r *Renderer) RenderFragment(w io.Writer, page string, data PageData) error {
	data = r.prepare(data)
	t, ok := r.pages[page]
	if !ok {
		return fmt.Errorf("unknown fragment page %q", page)
	}
	return t.ExecuteTemplate(w, "fragment.gohtml", data)
}
