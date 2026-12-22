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

// RecordNewView drives /records/new.
type RecordNewView struct {
	Groups         []GroupNavRow
	SelectedScope  string
	ProcessingMode string
	CaptureNote    string
	SeparateCases  bool
	Error          string
}

// AttachmentView represents an evidence file attached to a record.
type AttachmentView struct {
	Index      int
	ID         string
	Name       string
	Role       string
	MimeType   string
	SizeBytes  int64
	SHA256     string
	ContentURL string
	PreviewURL string
	Active     bool
	IsImage    bool
	IsPDF      bool
	IsText     bool
}

// PartyOptionView represents a selectable payer or split participant.
type PartyOptionView struct {
	Key   string
	Kind  string
	ID    string
	Label string
}

// SplitGroupOption represents an accessible group available as split shorthand.
type SplitGroupOption struct {
	ID          string
	DisplayName string
	MemberCount int
}

// LineItemView represents one editable line item in record review.
type LineItemView struct {
	Index      int
	ID         string
	Kind       string
	Desc       string
	Qty        string
	TotalInput string
}

// FundingRowView represents one merchant payment/funding row.
type FundingRowView struct {
	Index       int
	PartyKey    string
	AmountInput string
	Provenance  string
}

// AllocationRowView represents one whole-expense split participant row.
type AllocationRowView struct {
	PartyKey        string
	Label           string
	Method          string
	Value           string
	ResolvedDisplay string
}

// DiscrepancyView formats a validation discrepancy or warning.
type DiscrepancyView struct {
	Code     string
	Message  string
	Expected string
	Observed string
}

// ValidationView separates blocking errors, discrepancies, and advisory warnings.
type ValidationView struct {
	Clean               bool
	FinancialUnresolved bool
	BlockingErrors      []string
	Discrepancies       []DiscrepancyView
	Warnings            []DiscrepancyView
}

// EventView represents one timeline event/comment entry.
type EventView struct {
	Type      string
	ActorName string
	ActorKind string
	CreatedAt string
	Comment   string
	IsComment bool
}

// RevisionView represents one immutable revision entry.
type RevisionView struct {
	ID             string
	RevisionNumber int
	Kind           string
	ActorKind      string
	Model          string
}

// ReviewActionsView governs which review actions are offered (mirrors deriveReviewActions).
type ReviewActionsView struct {
	StatusBanner      string
	IsArchived        bool
	IsApproved        bool
	CanApprove        bool
	CanApproveSkipAI  bool
	CanQueueAI        bool
	QueueAILabel      string
	CanReleaseAI      bool
	CanOverride       bool
	CanRejectProposal bool
}

// RecordDetailView drives /records/{id}, /records/{id}/review, and /records/{id}/evidence.
type RecordDetailView struct {
	ID                         string
	RevisionID                 string
	RevisionShort              string
	Title                      string
	ScopeKind                  string
	ScopeGroupID               string
	ScopeValue                 string
	ScopeDisplayName           string
	ProcessingMode             string
	ApprovalState              string
	ApprovalLabel              string
	QueueTags                  []string
	CaptureNote                string
	AttachMode                 bool
	Notice                     string
	Error                      string
	ConflictNotice             string
	SuggestedScopeLabel        string
	SuggestedScopeKind         string
	SuggestedScopeGroupID      string
	Questions                  []string
	UnresolvedProposedContacts []string
	Attachments                []AttachmentView
	ActiveAttachment           *AttachmentView
	TextPreview                string
	Groups                     []GroupNavRow
	Vendors                    []string
	PartyOptions               []PartyOptionView
	SplitGroups                []SplitGroupOption
	DocumentKind               string
	VendorName                 string
	VendorLocationName         string
	RecordDate                 string
	PaymentDate                string
	Reference                  string
	Currency                   string
	TotalInput                 string
	PaymentStatus              string
	PaymentMethod              string
	LabelsInput                string
	Itemisation                string
	SplitEnabled               bool
	Lines                      []LineItemView
	Funding                    []FundingRowView
	FundingTotalDisplay        string
	TotalDisplay               string
	WholeAllocations           []AllocationRowView
	Validation                 ValidationView
	Events                     []EventView
	Revisions                  []RevisionView
	Actions                    ReviewActionsView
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
	RecordNew      *RecordNewView
	RecordDetail   *RecordDetailView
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
	"record_new.gohtml",
	"record_detail.gohtml",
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
