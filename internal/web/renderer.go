package web

import (
	"embed"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"strings"

	"github.com/arran4/records"
)

//go:embed templates/*.gohtml
var embeddedTemplatesFS embed.FS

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

// SystemLabelView renders a canonical workflow-state system label separately from user labels (#123).
type SystemLabelView struct {
	Key      string
	Label    string
	TagClass string
}

// RecordRowView is a pre-formatted table row for inbox/records/uncategorized lists.
type RecordRowView struct {
	ID               string
	URL              string
	Title            string
	MerchantLocation string
	Subtitle         string
	ScopeDisplayName string
	DocumentKind     string
	RecordDate       string
	CreatedDate      string
	ApprovedDate     string
	AmountDisplay    string
	ApprovalState    string
	ApprovalLabel    string
	LifecycleStage   string
	LifecycleLabel   string
	OpenInfoRequests int
	QueueTags        []string
	Labels           []string
	SystemLabels     []SystemLabelView
	AttachmentCount  int
	SplitEnabled     bool
	CopyAIPrompt     string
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

// ContextualNoteView renders a versioned contextual instruction/note near its UI context.
type ContextualNoteView struct {
	ID             string
	ContextKind    string
	TargetID       string
	Title          string
	Body           string
	CurrentVersion int64
	UpdatedAt      string
}

// InboxView drives /inbox.
type InboxView struct {
	ActiveQueue     string
	Query           string
	Filter          string
	FilterError     string
	SortBy          string
	SortDir         string
	SearchURL       string
	RefreshURL      string
	Tabs            []TabItem
	Rows            []RecordRowView
	NextURL         string
	AllActive       int
	Notice          string
	UndoRecordID    string
	ContextualNotes []ContextualNoteView
	Guide           *GuideEditorView
}

// TrashRowView renders one dismissed record row on /trash.
type TrashRowView struct {
	ID               string
	URL              string
	Title            string
	Subtitle         string
	ScopeDisplayName string
	DismissedAt      string
	DismissReason    string
	AmountDisplay    string
}

// TrashView drives /trash.
type TrashView struct {
	Notice string
	Error  string
	Rows   []TrashRowView
}

// RecordsView drives /records.
type RecordsView struct {
	Query        string
	Filter       string
	FilterError  string
	DocumentKind string
	Split        string
	Labels       string
	LabelMatch   string
	SortBy       string
	SortDir      string
	Warranty     bool
	SearchURL    string
	RefreshURL   string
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
	Index                  int
	ID                     string
	Name                   string
	Role                   string
	EvidenceGroupID        string
	SupersedesAttachmentID string
	IsPreferred            bool
	IsOriginal             bool
	HasTransform           bool
	MimeType               string
	SizeBytes              int64
	SizeDisplay            string
	SHA256                 string
	ContentURL             string
	PreviewURL             string
	Active                 bool
	IsImage                bool
	IsPDF                  bool
	IsText                 bool
	IsDecodableImage       bool
}

// PartyOptionView represents a selectable payer or split participant.
type PartyOptionView struct {
	Key        string
	Kind       string
	ID         string
	Label      string
	Status     string // active | provisional
	IsOverflow bool
}

// SplitGroupOption represents an accessible group available as split shorthand.
type SplitGroupOption struct {
	ID          string
	DisplayName string
	MemberCount int
}

// LineItemView represents one editable line item in record review.
// AttributeRowView renders an extensible record metadata key/value pair (#106).
type AttributeRowView struct {
	Key        string
	Value      string
	OrigValue  string
	IsTyped    bool
	Provenance string
	Confidence string
}

type LineItemView struct {
	Index               int
	ID                  string
	Kind                string
	Desc                string
	ObservedDescription string
	NormalizedName      string
	Qty                 string
	TotalInput          string
	AllocationSummary   string
	MetaSummary         string
	IsFee               bool
	FeePolicy           string
	LineAllocations     []AllocationRowView
	MatrixValues        map[string]string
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

// ProvenanceView summarizes server-observed capture or processing origin.
type ProvenanceView struct {
	Channel           string
	ActorName         string
	ActorKind         string
	ClientName        string
	ObservedAt        string
	SelfReportedModel string
}

// InfoRequestView represents one explicit information request on a record.
type InfoRequestView struct {
	ID             string
	Question       string
	AuthorName     string
	AuthorKind     string
	Blocking       bool
	Status         string
	ResolutionNote string
	ResolvedByName string
	CreatedAt      string
	IsOpen         bool
}

// PromptActionView renders one built-in or custom contextual AI prompt action (#132).
type PromptActionView struct {
	ID          string
	Label       string
	Description string
	Text        string
	Primary     bool
	IsCustom    bool
	RenderError string
}

// RecordDetailView drives /records/{id}, /records/{id}/review, and /records/{id}/evidence.
type RecordDetailView struct {
	ID                         string
	RevisionID                 string
	RevisionShort              string
	Title                      string
	TitleInput                 string
	MerchantLocation           string
	CaptureProvenance          *ProvenanceView
	LastProcessingProvenance   *ProvenanceView
	ScopeKind                  string
	ScopeGroupID               string
	ScopeValue                 string
	ScopeDisplayName           string
	ProcessingMode             string
	AIEligible                 bool
	ApprovalState              string
	ApprovalLabel              string
	LifecycleStage             string
	LifecycleLabel             string
	OpenInfoRequestCount       int
	InformationRequests        []InfoRequestView
	QueueTags                  []string
	CaptureNote                string
	AttachMode                 bool
	IsDismissed                bool
	DismissedAt                string
	DismissReason              string
	Notice                     string
	Error                      string
	SplitNotice                string
	SplitWarning               string
	SplitError                 string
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
	UserLabels                 []string
	SystemLabels               []SystemLabelView
	Itemisation                string
	Attributes                 []AttributeRowView
	SplitEnabled               bool
	SplitMode                  string // none | overall | per_item
	FeePolicy                  string
	HasPerItemAllocations      bool
	DormantOverallAllocsJSON   string
	ActiveSplitParticipants    []PartyOptionView
	SplitPreviewHasSummary     bool
	SplitPreviewRows           []AllocationRowView
	SplitPreviewFunded         string
	SplitPreviewAllocated      string
	SplitPreviewDiff           string
	Lines                      []LineItemView
	Funding                    []FundingRowView
	FundingTotalDisplay        string
	FundingDifferenceDisplay   string
	RemainingUnpaidInput       string
	HalfTotalInput             string
	TenthTotalInput            string
	FundingError               string
	TotalDisplay               string
	WholeAllocations           []AllocationRowView
	Validation                 ValidationView
	PotentialDuplicates        []DuplicateRowView
	Events                     []EventView
	Revisions                  []RevisionView
	Actions                    ReviewActionsView
	ContextualNotes            []ContextualNoteView
	Guide                      *GuideEditorView
	PrimaryPromptAction        *PromptActionView
	SecondaryPromptActions     []PromptActionView
}

// DuplicateRowView renders a non-destructive potential duplicate banner item.
type DuplicateRowView struct {
	RecordID         string
	URL              string
	Title            string
	Reason           string
	ScopeDisplayName string
}

// AssetRowView formats one inventory/warranty asset.
type AssetRowView struct {
	ID               string
	Name             string
	Quantity         string
	ScopeDisplayName string
	OwnerLabel       string
	VendorName       string
	Model            string
	Serial           string
	PurchaseDate     string
	WarrantyUntil    string
	WarrantyDuration string
	RecordURL        string
}

// InventoryView drives /inventory.
type InventoryView struct {
	Query          string
	WarrantyActive bool
	Assets         []AssetRowView
	Groups         []GroupNavRow
	PartyOptions   []PartyOptionView
	Notice         string
	Error          string
}

// GroupMemberView displays a group member row.
type GroupMemberView struct {
	DisplayName string
	PartyKind   string
	Role        string
}

// NoteRuleView formats a context note or standing rule.
type NoteRuleView struct {
	ID      string
	Title   string
	Body    string
	Enabled bool
}

// GroupView drives /groups/{id}.
type GroupView struct {
	ID              string
	DisplayName     string
	DefaultCurrency string
	IsPersonal      bool
	SubTab          string
	ActiveQueue     string
	Query           string
	SubTabs         []TabItem
	QueueTabs       []TabItem
	Members         []GroupMemberView
	Contacts        []ContactRowView
	Rows            []RecordRowView
	Assets          []AssetRowView
	Notes           []NoteRuleView
	Rules           []NoteRuleView
	Guide           *GuideEditorView
	Notice          string
	Error           string
}

// BalanceRowView formats one party balance row in a group ledger.
type BalanceRowView struct {
	PartyLabel  string
	Currency    string
	Contributed string
	Allocated   string
	RepaidOut   string
	RepaidIn    string
	Net         string
	NetClass    string
}

// PairwiseRowView formats one pairwise summary line.
type PairwiseRowView struct {
	Debtor   string
	Creditor string
	Amount   string
}

// RepaymentRowView formats one recorded repayment.
type RepaymentRowView struct {
	From      string
	To        string
	Amount    string
	RepaidAt  string
	Reference string
	Note      string
}

// UnresolvedLedgerRow formats an approved split excluded from ledger balances.
type UnresolvedLedgerRow struct {
	RecordURL  string
	VendorName string
	RecordDate string
	Total      string
}

// LedgerView drives /groups/{id}/ledger.
type LedgerView struct {
	GroupID           string
	GroupDisplayName  string
	DefaultCurrency   string
	MemberCount       int
	SubTabs           []TabItem
	Note              string
	Balances          []BalanceRowView
	PairwiseSummaries []PairwiseRowView
	Unresolved        []UnresolvedLedgerRow
	Repayments        []RepaymentRowView
	PartyOptions      []PartyOptionView
	Notice            string
	Error             string
}

// ContactRowView displays a contact row.
type ContactRowView struct {
	ID              string
	DisplayName     string
	Email           string
	Phone           string
	Notes           string
	Status          string // active | provisional
	Linked          bool
	LinkedAccountID string
	SourceCaseIDs   []string
	CanDelete       bool
}

// ContactsView drives /contacts.
type ContactsView struct {
	Contacts       []ContactRowView
	ActiveContacts []ContactRowView
	Notice         string
	Error          string
}

// MerchantRowView displays a merchant summary row.
type MerchantRowView struct {
	ID            string
	CanonicalName string
	Aliases       string
	Status        string // active | provisional
	SourceCaseIDs []string
	CanDelete     bool
	LocationCount int
	URL           string
}

// MerchantsView drives /merchants.
type MerchantsView struct {
	Query     string
	Merchants []MerchantRowView
	Notice    string
	Error     string
}

// MerchantLocationView displays a branch/store location.
type MerchantLocationView struct {
	ID            string
	DisplayName   string
	Address       string
	Locality      string
	Country       string
	StoreNumber   string
	Status        string // active | provisional
	SourceCaseIDs []string
	CanDelete     bool
}

// MerchantDetailView drives /merchants/{id}.
type MerchantDetailView struct {
	ID            string
	CanonicalName string
	Aliases       string
	Status        string // active | provisional
	SourceCaseIDs []string
	CanDelete     bool
	Locations     []MerchantLocationView
	Notice        string
	Error         string
}

// RulesView drives /rules.
type RulesView struct {
	GroupID         string
	GroupName       string
	Notes           []NoteRuleView
	Rules           []NoteRuleView
	Guide           *GuideEditorView
	PromptTemplates []records.PromptTemplate
	Notice          string
	Error           string
}

// RevealedSecretView displays a one-time generated token or OAuth client secret.
type RevealedSecretView struct {
	Title string
	Note  string
	Items []struct {
		Label string
		Value string
	}
}

// TokenRowView displays a scoped agent API key row.
type TokenRowView struct {
	ID        string
	Name      string
	Prefix    string
	Boundary  string
	RevokedAt string
}

// OAuthClientRowView displays a registered OAuth client row.
type OAuthClientRowView struct {
	ID           string
	Name         string
	Source       string
	AuthMethod   string
	RedirectURIs []string
	Boundary     string
	RevokedAt    string
}

// OAuthGrantRowView displays an OAuth consent grant row.
type OAuthGrantRowView struct {
	ID         string
	ClientID   string
	ClientName string
	Boundary   string
	LastUsedAt string
	RevokedAt  string
}

// ConnectionsView drives /connections.
type ConnectionsView struct {
	MCPURL       string
	OAuthEnabled bool
	AllowDCR     bool
	Stories      []struct {
		ID           string
		Label        string
		Description  string
		Restrictions string
		Default      bool
		Implemented  bool
	}
	OAuthClients   []OAuthClientRowView
	OAuthGrants    []OAuthGrantRowView
	Tokens         []TokenRowView
	RevealedSecret *RevealedSecretView
	Notice         string
	Error          string
}

// AccountRowView displays a local user account row.
type AccountRowView struct {
	DisplayName string
	Email       string
	IsAdmin     bool
}

// SettingsView drives /settings.
type SettingsView struct {
	Timezone     string
	ParentGroups []GroupNavRow
	Contacts     []ContactRowView
	IsAdmin      bool
	Users        []AccountRowView
	Notice       string
	Error        string
}

// PageData is the typed root view model passed to SSR page and fragment templates.
// NotificationView formats one persisted notification entry.
type NotificationView struct {
	ID        string
	CaseID    string
	RecordURL string
	Kind      string
	Message   string
	Unread    bool
	CreatedAt string
}

// NotificationsView drives /notifications.
type NotificationsView struct {
	Items       []NotificationView
	UnreadCount int
	Notice      string
}

type PageData struct {
	Title               string
	ActiveNav           string
	Version             string
	StylesURL           string
	FaviconURL          string
	FragmentsJSURL      string
	CSRFToken           string
	Actor               *ActorView
	ActiveCount         int
	TrashCount          int
	UnreadNotifications int
	Groups              []GroupNavRow
	Auth                *AuthView
	Inbox               *InboxView
	Trash               *TrashView
	Records             *RecordsView
	Uncategorized       *UncategorizedView
	RecordNew           *RecordNewView
	RecordDetail        *RecordDetailView
	Inventory           *InventoryView
	Group               *GroupView
	Ledger              *LedgerView
	Contacts            *ContactsView
	Merchants           *MerchantsView
	MerchantDetail      *MerchantDetailView
	Rules               *RulesView
	Connections         *ConnectionsView
	Settings            *SettingsView
	Notifications       *NotificationsView
	Error               *ErrorView
}

// Renderer renders embedded GoHTML pages and HTML fragments using typed view models.
type Renderer struct {
	stylesURL      string
	faviconURL     string
	fragmentsJSURL string
	standalone     map[string]*template.Template
	pages          map[string]*template.Template
}

var ssrPageFiles = []string{
	"inbox.gohtml",
	"trash.gohtml",
	"records.gohtml",
	"uncategorized.gohtml",
	"record_new.gohtml",
	"record_detail.gohtml",
	"inventory.gohtml",
	"group.gohtml",
	"ledger.gohtml",
	"contacts.gohtml",
	"merchants.gohtml",
	"merchant_detail.gohtml",
	"rules.gohtml",
	"connections.gohtml",
	"settings.gohtml",
	"notifications.gohtml",
	"error.gohtml",
}

func newRenderer(tmplFS fs.FS, assets *assetRegistry) (*Renderer, error) {
	stylesURL, err := assets.AssetURL("styles.css")
	if err != nil {
		return nil, err
	}
	faviconURL, err := assets.AssetURL("favicon.svg")
	if err != nil {
		return nil, err
	}
	fragmentsURL, err := assets.AssetURL("fragments.js")
	if err != nil {
		return nil, err
	}

	base, err := template.ParseFS(tmplFS, "layout.gohtml", "fragment.gohtml", "guide_editor.gohtml")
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
		faviconURL:     faviconURL,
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
	if data.FaviconURL == "" {
		data.FaviconURL = r.faviconURL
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
