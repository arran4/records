package scenario

import (
	"encoding/json"

	"github.com/arran4/records/internal/domain"
)

// Spec defines a declarative txtar scenario executed against real SQLite + blob storage.
type Spec struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Users       []UserSpec      `json:"users"`
	Tokens      []TokenSpec     `json:"tokens,omitempty"`
	Contacts    []ContactSpec   `json:"contacts,omitempty"`
	Groups      []GroupSpec     `json:"groups,omitempty"`
	Vendors     []VendorSpec    `json:"vendors,omitempty"`
	Notes       []NoteSpec      `json:"notes,omitempty"`
	Rules       []RuleSpec      `json:"rules,omitempty"`
	Cases       []CaseSpec      `json:"cases,omitempty"`
	Actions     []ActionSpec    `json:"actions,omitempty"`
	Assertions  []AssertionSpec `json:"assertions,omitempty"`
}

type UserSpec struct {
	Ref         string `json:"ref"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
	IsAdmin     bool   `json:"is_admin,omitempty"`
}

type TokenSpec struct {
	Ref                string   `json:"ref"`
	UserRef            string   `json:"user_ref"`
	Name               string   `json:"name"`
	Scopes             []string `json:"scopes,omitempty"`
	AllowedGroupRefs   []string `json:"allowed_group_refs,omitempty"`
	AllowUncategorized *bool    `json:"allow_uncategorized,omitempty"`
}

type ContactSpec struct {
	Ref           string `json:"ref"`
	UserRef       string `json:"user_ref"`
	DisplayName   string `json:"display_name"`
	Email         string `json:"email,omitempty"`
	Notes         string `json:"notes,omitempty"`
	LinkedUserRef string `json:"linked_user_ref,omitempty"`
}

type GroupMemberSpec struct {
	PartyKind   domain.PartyKind `json:"party_kind"` // member | contact
	Ref         string           `json:"ref"`        // user ref or contact ref
	DisplayName string           `json:"display_name,omitempty"`
	Role        string           `json:"role,omitempty"`
}

type GroupSpec struct {
	Ref             string            `json:"ref"`
	OwnerRef        string            `json:"owner_ref"`
	Name            *string           `json:"name,omitempty"`
	ParentRef       string            `json:"parent_ref,omitempty"`
	DefaultCurrency string            `json:"default_currency,omitempty"`
	Members         []GroupMemberSpec `json:"members,omitempty"`
}

type VendorLocationSpec struct {
	Ref         string `json:"ref,omitempty"`
	DisplayName string `json:"display_name"`
	Address     string `json:"address,omitempty"`
	Locality    string `json:"locality,omitempty"`
	Country     string `json:"country,omitempty"`
	StoreNumber string `json:"store_number,omitempty"`
}

type VendorSpec struct {
	Ref           string               `json:"ref"`
	OwnerRef      string               `json:"owner_ref"`
	GroupRef      string               `json:"group_ref,omitempty"`
	CanonicalName string               `json:"canonical_name"`
	Aliases       []string             `json:"aliases,omitempty"`
	Locations     []VendorLocationSpec `json:"locations,omitempty"`
}

type NoteSpec struct {
	OwnerRef string `json:"owner_ref"`
	GroupRef string `json:"group_ref,omitempty"`
	Title    string `json:"title"`
	Body     string `json:"body"`
}

type RuleSpec struct {
	OwnerRef string `json:"owner_ref"`
	GroupRef string `json:"group_ref,omitempty"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Enabled  *bool  `json:"enabled,omitempty"`
}

type FileSpec struct {
	ArchiveName string `json:"archive_name"`
	Filename    string `json:"filename,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	Role        string `json:"role,omitempty"` // original | preview
	DerivedFrom string `json:"derived_from,omitempty"`
	Base64      bool   `json:"base64,omitempty"`
}

type CaseSpec struct {
	Ref            string                `json:"ref"`
	ActorRef       string                `json:"actor_ref"`
	ScopeKind      string                `json:"scope_kind,omitempty"` // uncategorized | group
	GroupRef       string                `json:"group_ref,omitempty"`  // group ref or "personal:<user_ref>"
	ProcessingMode domain.ProcessingMode `json:"processing_mode,omitempty"`
	CaptureNote    string                `json:"capture_note,omitempty"`
	Files          []FileSpec            `json:"files,omitempty"`
	Facts          json.RawMessage       `json:"facts,omitempty"`
	Model          string                `json:"model,omitempty"`
}

type ActionSpec struct {
	Kind                  string          `json:"kind"`
	ActorRef              string          `json:"actor_ref"`
	CaseRef               string          `json:"case_ref,omitempty"`
	GroupRef              string          `json:"group_ref,omitempty"`
	Comment               string          `json:"comment,omitempty"`
	ScopeKind             string          `json:"scope_kind,omitempty"`
	ProcessingMode        string          `json:"processing_mode,omitempty"`
	Model                 string          `json:"model,omitempty"`
	Questions             []string        `json:"questions,omitempty"`
	SuggestedScopeKind    string          `json:"suggested_scope_kind,omitempty"`
	SuggestedGroupRef     string          `json:"suggested_group_ref,omitempty"`
	OverrideDiscrepancies bool            `json:"override_discrepancies,omitempty"`
	SkipAI                bool            `json:"skip_ai,omitempty"`
	Reason                string          `json:"reason,omitempty"`
	Action                string          `json:"action,omitempty"` // archive | reject_proposal
	Facts                 json.RawMessage `json:"facts,omitempty"`
	From                  json.RawMessage `json:"from,omitempty"`
	To                    json.RawMessage `json:"to,omitempty"`
	Currency              string          `json:"currency,omitempty"`
	AmountMinor           int64           `json:"amount_minor,omitempty"`
	Reference             string          `json:"reference,omitempty"`
}

type AssertionSpec struct {
	Kind                string `json:"kind"`
	ActorRef            string `json:"actor_ref,omitempty"`
	CaseRef             string `json:"case_ref,omitempty"`
	GroupRef            string `json:"group_ref,omitempty"`
	ExpectedState       string `json:"expected_state,omitempty"`
	ExpectedName        string `json:"expected_name,omitempty"`
	ExpectedCount       int    `json:"expected_count,omitempty"`
	ExpectedCurrency    string `json:"expected_currency,omitempty"`
	ExpectedDebtorRef   string `json:"expected_debtor_ref,omitempty"`
	ExpectedCreditorRef string `json:"expected_creditor_ref,omitempty"`
	ExpectedAmountMinor int64  `json:"expected_amount_minor,omitempty"`
}
