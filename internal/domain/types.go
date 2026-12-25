package domain

import "time"

type ActorKind string

const (
	ActorHuman  ActorKind = "human"
	ActorAgent  ActorKind = "agent"
	ActorSystem ActorKind = "system"
)

// Scope strings granted to agent tokens. Human sessions have full account authority.
const (
	ScopeContextRead         = "context:read"
	ScopeCasesRead           = "cases:read"
	ScopeCasesCapture        = "cases:capture"
	ScopeCasesDismiss        = "cases:dismiss"
	ScopeAttachmentsRead     = "attachments:read"
	ScopeAttachmentsPreviews = "attachments:preview_only"
	ScopeTasksClaim          = "tasks:claim"
	ScopeProposalsWrite      = "proposals:write"
	ScopeAssetsRead          = "assets:read"
	ScopeVendorsWrite        = "vendors:write"
	ScopeHumanApprove        = "human:approve"
	ScopeOfflineAccess       = "offline_access"
)

type Actor struct {
	Kind               ActorKind
	AccountID          string
	DisplayName        string
	Email              string
	SelfContactID      string
	TokenID            string
	Scopes             map[string]bool
	AllowedGroupIDs    map[string]bool // Empty when unrestricted across caller's groups.
	HasGroupFilter     bool
	AllowUncategorized bool
	IsAdmin            bool
	Timezone           string
}

func (a *Actor) HasScope(scope string) bool {
	if a == nil {
		return false
	}
	if a.Kind == ActorHuman {
		return true
	}
	return a.Scopes[scope]
}

func (a *Actor) CanAccessGroup(groupID string) bool {
	if a == nil || groupID == "" {
		return false
	}
	if a.Kind == ActorHuman || !a.HasGroupFilter {
		return true
	}
	return a.AllowedGroupIDs[groupID]
}

func (a *Actor) CanAccessUncategorized() bool {
	if a == nil {
		return false
	}
	if a.Kind == ActorHuman {
		return true
	}
	return a.AllowUncategorized
}

type Account struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	DisplayName   string `json:"display_name"`
	IsAdmin       bool   `json:"is_admin"`
	SelfContactID string `json:"self_contact_id"`
	Timezone      string `json:"timezone,omitempty"`
	CreatedAt     string `json:"created_at"`
}

type Session struct {
	ID        string    `json:"id"`
	AccountID string    `json:"account_id"`
	CSRFToken string    `json:"csrf_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

type AgentToken struct {
	ID                 string   `json:"id"`
	AccountID          string   `json:"account_id"`
	Name               string   `json:"name"`
	TokenPrefix        string   `json:"token_prefix"`
	Scopes             []string `json:"scopes"`
	GroupAccessMode    string   `json:"group_access_mode"`
	AllowedGroupIDs    []string `json:"allowed_group_ids"`
	AllowUncategorized bool     `json:"allow_uncategorized"`
	RevokedAt          string   `json:"revoked_at,omitempty"`
	LastUsedAt         string   `json:"last_used_at,omitempty"`
	CreatedAt          string   `json:"created_at"`
}

// OAuthClient represents a registered OAuth 2.1 client without exposing secret hashes.
type OAuthClient struct {
	ID                      string   `json:"id"`
	OwnerAccountID          string   `json:"owner_account_id,omitempty"`
	Name                    string   `json:"name"`
	RegistrationSource      string   `json:"registration_source"` // manual | dynamic
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	ClientSecretPrefix      string   `json:"client_secret_prefix,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	Scopes                  []string `json:"scopes"`
	GroupAccessMode         string   `json:"group_access_mode"`
	AllowedGroupIDs         []string `json:"allowed_group_ids"`
	AllowUncategorized      bool     `json:"allow_uncategorized"`
	RevokedAt               string   `json:"revoked_at,omitempty"`
	CreatedAt               string   `json:"created_at"`
	UpdatedAt               string   `json:"updated_at"`
}

// OAuthGrant represents a user-consented OAuth grant bound to a client and scoped agent permissions.
type OAuthGrant struct {
	ID                       string   `json:"id"`
	ClientID                 string   `json:"client_id"`
	ClientName               string   `json:"client_name"`
	ClientRegistrationSource string   `json:"client_registration_source"`
	AccountID                string   `json:"account_id"`
	Resource                 string   `json:"resource"`
	Scopes                   []string `json:"scopes"`
	GroupAccessMode          string   `json:"group_access_mode"`
	AllowedGroupIDs          []string `json:"allowed_group_ids"`
	AllowUncategorized       bool     `json:"allow_uncategorized"`
	LastUsedAt               string   `json:"last_used_at,omitempty"`
	RevokedAt                string   `json:"revoked_at,omitempty"`
	CreatedAt                string   `json:"created_at"`
}

// OAuthTokenResponse is the standard RFC 6749 token endpoint response payload.
type OAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type PartyKind string

const (
	PartyMember  PartyKind = "member"
	PartyContact PartyKind = "contact"
	PartyGroup   PartyKind = "group"
	PartyUnknown PartyKind = "unknown"
)

type PartyRef struct {
	Kind  PartyKind `json:"kind"`
	ID    string    `json:"id,omitempty"`
	Label string    `json:"label,omitempty"`
}

type ScopeKind string

const (
	ScopeUncategorized ScopeKind = "uncategorized"
	ScopeGroup         ScopeKind = "group"
)

type Scope struct {
	Kind    ScopeKind `json:"kind"`
	GroupID string    `json:"group_id,omitempty"`
}

type Contact struct {
	ID              string   `json:"id"`
	OwnerAccountID  string   `json:"owner_account_id"`
	LinkedAccountID string   `json:"linked_account_id,omitempty"`
	DisplayName     string   `json:"display_name"`
	Email           string   `json:"email,omitempty"`
	Phone           string   `json:"phone,omitempty"`
	Notes           string   `json:"notes,omitempty"`
	Status          string   `json:"status,omitempty"` // active | provisional
	SourceCaseIDs   []string `json:"source_case_ids,omitempty"`
	CanDelete       bool     `json:"can_delete,omitempty"`
	CreatedAt       string   `json:"created_at"`
	UpdatedAt       string   `json:"updated_at"`
}

type GroupMember struct {
	ID          string    `json:"id"`
	GroupID     string    `json:"group_id"`
	PartyKind   PartyKind `json:"party_kind"`
	PartyID     string    `json:"party_id"`
	AccountID   string    `json:"account_id,omitempty"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	CreatedAt   string    `json:"created_at"`
}

type Group struct {
	ID                 string        `json:"id"`
	ParentID           *string       `json:"parent_id,omitempty"`
	Name               *string       `json:"name,omitempty"`
	DisplayName        string        `json:"display_name"`
	IsPersonal         bool          `json:"is_personal"`
	IsDirect           bool          `json:"is_direct"`
	CreatedByAccountID string        `json:"created_by_account_id"`
	ApprovalPolicy     string        `json:"approval_policy"`
	DefaultCurrency    string        `json:"default_currency"`
	Members            []GroupMember `json:"members"`
	CreatedAt          string        `json:"created_at"`
	UpdatedAt          string        `json:"updated_at"`
}

type VendorLocation struct {
	ID            string   `json:"id"`
	VendorID      string   `json:"vendor_id"`
	DisplayName   string   `json:"display_name"`
	Address       string   `json:"address,omitempty"`
	Locality      string   `json:"locality,omitempty"`
	Country       string   `json:"country,omitempty"`
	StoreNumber   string   `json:"store_number,omitempty"`
	Status        string   `json:"status,omitempty"` // active | provisional
	SourceCaseIDs []string `json:"source_case_ids,omitempty"`
	CanDelete     bool     `json:"can_delete,omitempty"`
	CreatedAt     string   `json:"created_at"`
	UpdatedAt     string   `json:"updated_at"`
}

type Vendor struct {
	ID             string           `json:"id"`
	OwnerAccountID string           `json:"owner_account_id"`
	GroupID        *string          `json:"group_id,omitempty"`
	CanonicalName  string           `json:"canonical_name"`
	Aliases        []string         `json:"aliases"`
	Status         string           `json:"status,omitempty"` // active | provisional
	SourceCaseIDs  []string         `json:"source_case_ids,omitempty"`
	CanDelete      bool             `json:"can_delete,omitempty"`
	Locations      []VendorLocation `json:"locations,omitempty"`
	CreatedAt      string           `json:"created_at"`
	UpdatedAt      string           `json:"updated_at"`
}

type ContextNoteVersion struct {
	ID            string `json:"id"`
	NoteID        string `json:"note_id"`
	Version       int64  `json:"version"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	AuthorActorID string `json:"author_actor_id"`
	AuthorName    string `json:"author_name,omitempty"`
	CreatedAt     string `json:"created_at"`
}

type ContextNote struct {
	ID             string               `json:"id"`
	ScopeKind      string               `json:"scope_kind"`             // account | group (legacy visibility container)
	ContextKind    string               `json:"context_kind,omitempty"` // account | group | vendor | record | queue
	TargetID       string               `json:"target_id,omitempty"`    // group_id | vendor_id | record_id
	OwnerAccountID string               `json:"owner_account_id"`
	GroupID        *string              `json:"group_id,omitempty"`
	Title          string               `json:"title"`
	Body           string               `json:"body"`
	CurrentVersion int64                `json:"current_version"`
	Versions       []ContextNoteVersion `json:"versions,omitempty"`
	CreatedAt      string               `json:"created_at"`
	UpdatedAt      string               `json:"updated_at"`
}

type StandingRule struct {
	ID             string  `json:"id"`
	ScopeKind      string  `json:"scope_kind"` // account | group
	OwnerAccountID string  `json:"owner_account_id"`
	GroupID        *string `json:"group_id,omitempty"`
	Title          string  `json:"title"`
	Body           string  `json:"body"`
	Enabled        bool    `json:"enabled"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
}

type Notification struct {
	ID        string `json:"id"`
	AccountID string `json:"account_id"`
	CaseID    string `json:"case_id,omitempty"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	ReadAt    string `json:"read_at,omitempty"`
	CreatedAt string `json:"created_at"`
}

type PotentialDuplicate struct {
	RecordID         string `json:"record_id"`
	Title            string `json:"title,omitempty"`
	VendorName       string `json:"vendor_name,omitempty"`
	RecordDate       string `json:"record_date,omitempty"`
	Currency         string `json:"currency,omitempty"`
	TotalMinor       *int64 `json:"total_minor,omitempty"`
	MatchKind        string `json:"match_kind"` // exact_evidence_sha256 | candidate_facts
	Reason           string `json:"reason"`
	ScopeDisplayName string `json:"scope_display_name,omitempty"`
}

type ProcessingMode string

const (
	ModeNormal     ProcessingMode = "normal"
	ModeHumanFirst ProcessingMode = "human_first"
	ModeHumanOnly  ProcessingMode = "human_only"
)

type ApprovalState string

const (
	StateDraft                   ApprovalState = "draft"
	StatePendingReview           ApprovalState = "pending_review"
	StateApproved                ApprovalState = "approved"
	StateApprovedWithDiscrepancy ApprovalState = "approved_with_discrepancy"
	StateArchived                ApprovalState = "archived"
)

type DocumentKind string

const (
	KindReceipt  DocumentKind = "receipt"
	KindInvoice  DocumentKind = "invoice"
	KindMessage  DocumentKind = "message"
	KindDocument DocumentKind = "document"
	KindOther    DocumentKind = "other"
)

type PaymentStatus string

const (
	PaymentPaid    PaymentStatus = "paid"
	PaymentUnpaid  PaymentStatus = "unpaid"
	PaymentPartial PaymentStatus = "partial"
	PaymentUnknown PaymentStatus = "unknown"
)

type Contribution struct {
	Payer       PartyRef `json:"payer"`
	AmountMinor *int64   `json:"amount_minor,omitempty"`
	Provenance  string   `json:"provenance,omitempty"` // explicit | inferred | unknown
	Confidence  string   `json:"confidence,omitempty"`
}

type Allocation struct {
	Participant   PartyRef `json:"participant"`
	LineID        string   `json:"line_id,omitempty"`
	Method        string   `json:"method"` // amount | percent | shares | quantity
	Value         string   `json:"value"`  // exact decimal/integer string
	ResolvedMinor *int64   `json:"resolved_minor,omitempty"`
}

type LineItem struct {
	ID                  string         `json:"id,omitempty"`
	Kind                string         `json:"kind,omitempty"` // item (default) | fee | delivery | discount | adjustment
	Description         string         `json:"description"`
	ObservedDescription string         `json:"observed_description,omitempty"` // verbatim text printed on receipt (#77)
	NormalizedName      string         `json:"normalized_name,omitempty"`      // readable product name (#77)
	Quantity            string         `json:"quantity,omitempty"`
	Unit                string         `json:"unit,omitempty"`
	SKU                 string         `json:"sku,omitempty"`
	UnitPriceMinor      *int64         `json:"unit_price_minor,omitempty"`
	LineTotalMinor      *int64         `json:"line_total_minor,omitempty"`
	TaxMinor            *int64         `json:"tax_minor,omitempty"`
	DiscountMinor       *int64         `json:"discount_minor,omitempty"`
	FeePolicy           string         `json:"fee_policy,omitempty"` // optional per-fee policy override (#100)
	Attributes          map[string]any `json:"attributes,omitempty"`
	Allocations         []Allocation   `json:"allocations,omitempty"`
}

type AssetProposal struct {
	LineID              string   `json:"line_id"`
	Promote             bool     `json:"promote,omitempty"`
	Quantity            string   `json:"quantity,omitempty"`
	Name                string   `json:"name"`
	Owner               PartyRef `json:"owner,omitempty"`
	WarrantyUntil       string   `json:"warranty_until,omitempty"`
	WarrantyDuration    string   `json:"warranty_duration,omitempty"`
	WarrantyNotes       string   `json:"warranty_notes,omitempty"`
	Serial              string   `json:"serial,omitempty"`
	Model               string   `json:"model,omitempty"`
	SourceAttachmentIDs []string `json:"source_attachment_ids,omitempty"`
	AssetID             string   `json:"asset_id,omitempty"`
}

type AttributeValue struct {
	Value      any    `json:"value"`
	Provenance string `json:"provenance,omitempty"`
	Confidence string `json:"confidence,omitempty"`
}

// ProposedContact describes a contact referenced in a record's funding, allocations,
// or asset ownership that has not yet been created in the owner's contact list.
// Contacts are created (or matched without mutation) only when a human approves.
type ProposedContact struct {
	TempID            string `json:"temp_id"`
	DisplayName       string `json:"display_name"`
	Email             string `json:"email,omitempty"`
	Phone             string `json:"phone,omitempty"`
	Notes             string `json:"notes,omitempty"`
	ResolvedContactID string `json:"resolved_contact_id,omitempty"`
}

type RecordFacts struct {
	Title              string        `json:"title,omitempty"` // optional concise descriptive title (#71)
	DocumentKind       DocumentKind  `json:"document_kind"`
	VendorID           string        `json:"vendor_id,omitempty"`
	VendorName         string        `json:"vendor_name,omitempty"`
	VendorLocationID   string        `json:"vendor_location_id,omitempty"`
	VendorLocationName string        `json:"vendor_location_name,omitempty"`
	RecordDate         string        `json:"record_date,omitempty"`
	PaymentDate        string        `json:"payment_date,omitempty"`
	Currency           string        `json:"currency,omitempty"`
	TotalMinor         *int64        `json:"total_minor,omitempty"`
	TaxMinor           *int64        `json:"tax_minor,omitempty"`
	DiscountMinor      *int64        `json:"discount_minor,omitempty"`
	PaymentStatus      PaymentStatus `json:"payment_status,omitempty"`
	PaymentMethod      string        `json:"payment_method,omitempty"`
	Reference          string        `json:"reference,omitempty"`
	Labels             []string      `json:"labels,omitempty"`
	Lines              []LineItem    `json:"lines,omitempty"`
	// Itemisation records extraction completeness: complete, partial,
	// summary_only (document has no purchase lines) or unreadable. Empty means
	// not yet attempted. It is never a substitute for lines when they are legible.
	Itemisation      string                    `json:"itemisation,omitempty"`
	Funding          []Contribution            `json:"funding,omitempty"`
	SplitEnabled     bool                      `json:"split_enabled,omitempty"`
	SplitMode        string                    `json:"split_mode,omitempty"`  // none | overall | per_item
	FeePolicy        string                    `json:"fee_policy,omitempty"`  // payer_pays_all | equal | proportional_value | proportional_quantity | custom_shares | percentages | explicit_amounts
	Allocations      []Allocation              `json:"allocations,omitempty"` // optional whole-expense allocations
	ProposedContacts []ProposedContact         `json:"proposed_contacts,omitempty"`
	AssetProposals   []AssetProposal           `json:"asset_proposals,omitempty"`
	Attributes       map[string]AttributeValue `json:"attributes,omitempty"`
}

type Discrepancy struct {
	Code     string `json:"code"`
	Category string `json:"category"` // financial | completeness | reference
	Message  string `json:"message"`
	Expected string `json:"expected,omitempty"`
	Observed string `json:"observed,omitempty"`
}

type ValidationReport struct {
	Valid          bool          `json:"valid"`
	BlockingErrors []string      `json:"blocking_errors,omitempty"`
	Discrepancies  []Discrepancy `json:"discrepancies,omitempty"`
	// Warnings are advisory completeness notes (e.g. missing line items). They
	// are shown to reviewers and agents but do not require an approval override.
	Warnings             []Discrepancy    `json:"warnings,omitempty"`
	HasFinancialMismatch bool             `json:"has_financial_mismatch"`
	LineSumMinor         *int64           `json:"line_sum_minor,omitempty"`
	FundingSumMinor      int64            `json:"funding_sum_minor"`
	AllocatedSumMinor    int64            `json:"allocated_sum_minor"`
	AllocationByParty    map[string]int64 `json:"allocation_by_party,omitempty"`
	ContributionByParty  map[string]int64 `json:"contribution_by_party,omitempty"`
	Summary              string           `json:"summary,omitempty"`
}

type Attachment struct {
	ID                     string         `json:"id"`
	CaseID                 string         `json:"case_id"`
	Role                   string         `json:"role"` // original | preview
	DerivedFromID          string         `json:"derived_from_id,omitempty"`
	EvidenceGroupID        string         `json:"evidence_group_id,omitempty"`
	SupersedesAttachmentID string         `json:"supersedes_attachment_id,omitempty"`
	IsPreferred            bool           `json:"is_preferred"`
	Transform              map[string]any `json:"transform,omitempty"`
	Name                   string         `json:"name"`
	MimeType               string         `json:"mime_type"`
	SizeBytes              int64          `json:"size_bytes"`
	SHA256                 string         `json:"sha256"`
	Source                 string         `json:"source"`
	UploadedByActorID      string         `json:"uploaded_by_actor_id"`
	CreatedAt              string         `json:"created_at"`
}

// EvidenceUpload represents a short-lived scoped upload target for direct binary PUT or multipart POST.
// When RecordID is empty, uploaded bytes are staged under ArtifactID until passed to capture;
// when RecordID is set, uploading attaches the evidence directly to that existing record.
type EvidenceUpload struct {
	ArtifactID     string   `json:"artifact_id"`
	Status         string   `json:"status"` // pending | uploaded | attached | expired
	Role           string   `json:"role"`   // original | preview
	RecordID       string   `json:"record_id,omitempty"`
	AttachmentID   string   `json:"attachment_id,omitempty"`
	Filename       string   `json:"filename"`
	MimeType       string   `json:"mime_type,omitempty"`
	SizeBytes      int64    `json:"size_bytes"`
	SHA256         string   `json:"sha256,omitempty"`
	MaxBytes       int64    `json:"max_bytes"`
	ExpectedSHA256 string   `json:"expected_sha256,omitempty"`
	UploadURL      string   `json:"upload_url,omitempty"`
	UploadMethods  []string `json:"upload_methods,omitempty"`
	RecordURL      string   `json:"record_url,omitempty"`
	AttachURL      string   `json:"attach_url,omitempty"`
	ExpiresAt      string   `json:"expires_at"`
	UploadedAt     string   `json:"uploaded_at,omitempty"`
	AttachedAt     string   `json:"attached_at,omitempty"`
	CreatedAt      string   `json:"created_at"`
}

// EvidenceDownload represents a short-lived, read-only signed HTTP download link for one attachment.
type EvidenceDownload struct {
	DownloadID   string `json:"download_id"`
	RecordID     string `json:"record_id"`
	AttachmentID string `json:"attachment_id"`
	Role         string `json:"role"`
	Filename     string `json:"filename"`
	MimeType     string `json:"mime_type"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA256       string `json:"sha256"`
	DownloadURL  string `json:"download_url"`
	ExpiresAt    string `json:"expires_at"`
	CreatedAt    string `json:"created_at"`
}

type CaseRevision struct {
	ID                  string           `json:"id"`
	CaseID              string           `json:"case_id"`
	ParentRevisionID    string           `json:"parent_revision_id,omitempty"`
	RevisionNumber      int              `json:"revision_number"`
	Kind                string           `json:"kind"`
	ActorID             string           `json:"actor_id"`
	ActorKind           string           `json:"actor_kind"`
	OriginInstanceID    string           `json:"origin_instance_id"`
	Facts               RecordFacts      `json:"facts"`
	SuggestedScope      *Scope           `json:"suggested_scope,omitempty"`
	RawExtraction       map[string]any   `json:"raw_extraction,omitempty"`
	Model               string           `json:"model,omitempty"`
	SourceAttachmentIDs []string         `json:"source_attachment_ids,omitempty"`
	Questions           []string         `json:"questions,omitempty"`
	Validation          ValidationReport `json:"validation"`
	CreatedAt           string           `json:"created_at"`
}

type CaseEvent struct {
	ID               string         `json:"id"`
	CaseID           string         `json:"case_id"`
	RevisionID       string         `json:"revision_id,omitempty"`
	BaseRevisionID   string         `json:"base_revision_id,omitempty"`
	ActorID          string         `json:"actor_id"`
	ActorKind        string         `json:"actor_kind"`
	ActorName        string         `json:"actor_name"`
	OriginInstanceID string         `json:"origin_instance_id"`
	Type             string         `json:"type"`
	Comment          string         `json:"comment,omitempty"`
	Payload          map[string]any `json:"payload,omitempty"`
	CreatedAt        string         `json:"created_at"`
}

type AITask struct {
	ID                  string `json:"id"`
	CaseID              string `json:"case_id"`
	Kind                string `json:"kind"` // triage | redo | enhance
	State               string `json:"state"`
	BaseRevisionID      string `json:"base_revision_id"`
	Reason              string `json:"reason,omitempty"`
	RequestedByActorID  string `json:"requested_by_actor_id"`
	LeaseID             string `json:"lease_id,omitempty"`
	LeasedByActorID     string `json:"leased_by_actor_id,omitempty"`
	LeaseExpiresAt      string `json:"lease_expires_at,omitempty"`
	CompletedRevisionID string `json:"completed_revision_id,omitempty"`
	ErrorMessage        string `json:"error_message,omitempty"`
	CreatedAt           string `json:"created_at"`
	UpdatedAt           string `json:"updated_at"`
}

// Provenance describes server-observed ingestion or processing origin (#76).
// SelfReportedModel is explicitly unverified client/agent metadata.
type Provenance struct {
	Channel           string `json:"channel"` // web | rest | mcp_http | mcp_stdio | unknown
	ActorID           string `json:"actor_id,omitempty"`
	ActorKind         string `json:"actor_kind,omitempty"`
	ActorName         string `json:"actor_name,omitempty"`
	ClientName        string `json:"client_name,omitempty"`
	ObservedAt        string `json:"observed_at,omitempty"`
	SelfReportedModel string `json:"self_reported_model,omitempty"`
}

// LifecycleStage is the single clear primary status shown for a record (#75).
const (
	LifecycleAwaitingPopulation      = "awaiting_population"
	LifecycleAIQueued                = "ai_queued"
	LifecycleProcessing              = "processing"
	LifecycleReadyForReview          = "ready_for_review"
	LifecycleApproved                = "approved"
	LifecycleApprovedWithDiscrepancy = "approved_with_discrepancy"
	LifecycleArchived                = "archived"
)

// InformationRequest represents an explicit missing-information question/note on a record.
type InformationRequest struct {
	ID                string `json:"id"`
	CaseID            string `json:"case_id"`
	Question          string `json:"question"`
	AuthorActorID     string `json:"author_actor_id"`
	AuthorKind        string `json:"author_kind"`
	AuthorName        string `json:"author_name"`
	Blocking          bool   `json:"blocking"`
	Status            string `json:"status"` // open | resolved
	ResolutionNote    string `json:"resolution_note,omitempty"`
	ResolvedByActorID string `json:"resolved_by_actor_id,omitempty"`
	ResolvedByName    string `json:"resolved_by_name,omitempty"`
	ResolvedAt        string `json:"resolved_at,omitempty"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

type Case struct {
	ID                       string               `json:"id"`
	OwnerAccountID           string               `json:"owner_account_id"`
	Scope                    Scope                `json:"scope"`
	ScopeDisplayName         string               `json:"scope_display_name"`
	RevisionID               string               `json:"revision_id"`
	ApprovedRevisionID       string               `json:"approved_revision_id,omitempty"`
	ProcessingMode           ProcessingMode       `json:"processing_mode"`
	ApprovalState            ApprovalState        `json:"approval_state"`
	LifecycleStage           string               `json:"lifecycle_stage"`
	AIEligible               bool                 `json:"ai_eligible"`
	HasPendingProposal       bool                 `json:"has_pending_proposal"`
	HasAIProposal            bool                 `json:"has_ai_proposal"`
	AIStatus                 string               `json:"ai_status"`
	QueueMemberships         []string             `json:"queue_memberships"`
	SystemLabels             []string             `json:"system_labels,omitempty"`
	AIReleased               bool                 `json:"ai_released"`
	CaptureNote              string               `json:"capture_note,omitempty"`
	CaptureProvenance        *Provenance          `json:"capture_provenance,omitempty"`
	LastProcessingProvenance *Provenance          `json:"last_processing_provenance,omitempty"`
	FinancialUnresolved      bool                 `json:"financial_unresolved"`
	Discrepancies            []Discrepancy        `json:"discrepancies,omitempty"`
	Validation               ValidationReport     `json:"validation"`
	Attachments              []Attachment         `json:"attachments"`
	Facts                    RecordFacts          `json:"facts"`
	LinkedAssets             []Asset              `json:"linked_assets,omitempty"`
	PendingAITask            *AITask              `json:"pending_ai_task,omitempty"`
	InformationRequests      []InformationRequest `json:"information_requests,omitempty"`
	OpenInfoRequestCount     int                  `json:"open_info_request_count"`
	SuggestedScope           *Scope               `json:"suggested_scope,omitempty"`
	Questions                []string             `json:"questions,omitempty"`
	OriginInstanceID         string               `json:"origin_instance_id"`
	DismissedAt              string               `json:"dismissed_at,omitempty"`
	DismissReason            string               `json:"dismiss_reason,omitempty"`
	IsDismissed              bool                 `json:"is_dismissed,omitempty"`
	ApprovedAt               string               `json:"approved_at,omitempty"`
	CreatedAt                string               `json:"created_at"`
	UpdatedAt                string               `json:"updated_at"`
}

type QueueCounts struct {
	AllActive        int `json:"all_active"`
	HumanTriage      int `json:"human_triage"`
	HumanReview      int `json:"human_review"`
	AIProcessing     int `json:"ai_processing"`
	NeedsInformation int `json:"needs_information"`
	History          int `json:"history"`
}

type CaseListResult struct {
	Items      []Case      `json:"items"`
	NextCursor *string     `json:"next_cursor"`
	Counts     QueueCounts `json:"counts"`
}

type Asset struct {
	ID                  string   `json:"id"`
	OwnerAccountID      string   `json:"owner_account_id"`
	Scope               Scope    `json:"scope"`
	ScopeDisplayName    string   `json:"scope_display_name"`
	Owner               PartyRef `json:"owner"`
	CaseID              string   `json:"case_id,omitempty"`
	LineID              string   `json:"line_id,omitempty"`
	Name                string   `json:"name"`
	Quantity            string   `json:"quantity"`
	Model               string   `json:"model,omitempty"`
	Serial              string   `json:"serial,omitempty"`
	VendorID            string   `json:"vendor_id,omitempty"`
	VendorName          string   `json:"vendor_name,omitempty"`
	VendorLocationName  string   `json:"vendor_location_name,omitempty"`
	PurchaseDate        string   `json:"purchase_date,omitempty"`
	WarrantyUntil       string   `json:"warranty_until,omitempty"`
	WarrantyDuration    string   `json:"warranty_duration,omitempty"`
	WarrantyNotes       string   `json:"warranty_notes,omitempty"`
	SourceAttachmentIDs []string `json:"source_attachment_ids,omitempty"`
	Notes               string   `json:"notes,omitempty"`
	OriginInstanceID    string   `json:"origin_instance_id"`
	CreatedAt           string   `json:"created_at"`
	UpdatedAt           string   `json:"updated_at"`
}

type Repayment struct {
	ID               string   `json:"id"`
	GroupID          string   `json:"group_id"`
	From             PartyRef `json:"from"`
	To               PartyRef `json:"to"`
	Currency         string   `json:"currency"`
	AmountMinor      int64    `json:"amount_minor"`
	LinkedCaseID     string   `json:"linked_case_id,omitempty"`
	RepaidAt         string   `json:"repaid_at"`
	Reference        string   `json:"reference,omitempty"`
	Note             string   `json:"note,omitempty"`
	RecordedByID     string   `json:"recorded_by_actor_id"`
	OriginInstanceID string   `json:"origin_instance_id"`
	CreatedAt        string   `json:"created_at"`
}

type PartyBalance struct {
	Party            PartyRef `json:"party"`
	Currency         string   `json:"currency"`
	ContributedMinor int64    `json:"contributed_minor"`
	AllocatedMinor   int64    `json:"allocated_minor"`
	RepaidOutMinor   int64    `json:"repaid_out_minor"`
	RepaidInMinor    int64    `json:"repaid_in_minor"`
	NetMinor         int64    `json:"net_minor"` // >0 owed to party; <0 party owes
}

type PairwiseDebt struct {
	Currency    string   `json:"currency"`
	Debtor      PartyRef `json:"debtor"`
	Creditor    PartyRef `json:"creditor"`
	AmountMinor int64    `json:"amount_minor"`
}

type UnresolvedLedgerCase struct {
	CaseID        string        `json:"case_id"`
	VendorName    string        `json:"vendor_name,omitempty"`
	RecordDate    string        `json:"record_date,omitempty"`
	Currency      string        `json:"currency"`
	TotalMinor    *int64        `json:"total_minor,omitempty"`
	Discrepancies []Discrepancy `json:"discrepancies,omitempty"`
}

type Ledger struct {
	GroupID           string                 `json:"group_id"`
	GroupDisplayName  string                 `json:"group_display_name"`
	PartialView       bool                   `json:"partial_view,omitempty"`
	Balances          []PartyBalance         `json:"balances"`
	PairwiseSummaries []PairwiseDebt         `json:"pairwise_summaries"`
	Note              string                 `json:"note,omitempty"`
	UnresolvedCaseIDs []string               `json:"unresolved_case_ids"`
	UnresolvedCases   []UnresolvedLedgerCase `json:"unresolved_cases"`
	Repayments        []Repayment            `json:"repayments"`
}

type ContextPayload struct {
	Groups   []Group        `json:"groups"`
	Contacts []Contact      `json:"contacts"`
	Vendors  []Vendor       `json:"vendors"`
	Notes    []ContextNote  `json:"notes"`
	Rules    []StandingRule `json:"rules"`
}
