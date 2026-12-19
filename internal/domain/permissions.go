package domain

import (
	"fmt"
	"slices"
	"strings"
)

// PermissionStory describes a user-facing AI workflow preset mapped to enforceable server-side scopes.
type PermissionStory struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Description  string   `json:"description"`
	Restrictions string   `json:"restrictions"`
	Scopes       []string `json:"scopes"`
	Implemented  bool     `json:"implemented"`
	Default      bool     `json:"default,omitempty"`
}

// PermissionStories returns the single canonical workflow permission registry used by UI, consent, REST, and CLI.
// Existing grants are never silently expanded when a story evolves.
func PermissionStories() []PermissionStory {
	return []PermissionStory{
		{
			ID:           "upload_receipts",
			Label:        "Upload receipts",
			Description:  "Capture receipts, invoices, and supporting documents into authorized scopes.",
			Restrictions: "Cannot read existing records, approve filings, or manage merchants.",
			Scopes:       []string{ScopeContextRead, ScopeCasesCapture},
			Implemented:  true,
		},
		{
			ID:           "process_inbox",
			Label:        "Process receipts in inbox",
			Description:  "Read eligible evidence/context, claim AI tasks, and submit extraction/allocation proposals (including suggested merchant names).",
			Restrictions: "Cannot approve filings, move scopes directly, create standalone vendors, or view human_only records.",
			Scopes:       []string{ScopeContextRead, ScopeCasesRead, ScopeAttachmentsRead, ScopeTasksClaim, ScopeProposalsWrite},
			Implemented:  true,
			Default:      true,
		},
		{
			ID:           "find_records",
			Label:        "Find records and warranties",
			Description:  "Search authorized records, read attachments/previews, and inspect inventory/warranty entries.",
			Restrictions: "Read-only; cannot upload, claim tasks, submit proposals, or approve.",
			Scopes:       []string{ScopeContextRead, ScopeCasesRead, ScopeAttachmentsRead, ScopeAssetsRead},
			Implemented:  true,
		},
		{
			ID:           "manage_merchants",
			Label:        "Manage merchants",
			Description:  "Independently create canonical vendors and store locations inside authorized scopes.",
			Restrictions: "Separate from suggesting vendor names inside proposals; never grants broad write/admin access.",
			Scopes:       []string{ScopeContextRead, ScopeVendorsWrite},
			Implemented:  true,
		},
		{
			ID:           "organise_records",
			Label:        "Organise records",
			Description:  "Future permission family for explicit record organization actions.",
			Restrictions: "Placeholder only — grants no permissions today.",
			Scopes:       []string{},
			Implemented:  false,
		},
	}
}

// ExpandPermissionStories combines selected story presets and optional custom machine scopes.
// Unimplemented placeholder stories grant zero scopes and return a validation error if explicitly requested.
func ExpandPermissionStories(storyIDs []string, customScopes []string) ([]string, error) {
	byID := make(map[string]PermissionStory)
	for _, st := range PermissionStories() {
		byID[st.ID] = st
	}
	seen := map[string]bool{}
	out := make([]string, 0)
	add := func(sc string) {
		sc = strings.TrimSpace(sc)
		if sc == "" || seen[sc] {
			return
		}
		seen[sc] = true
		out = append(out, sc)
	}
	for _, sid := range storyIDs {
		sid = strings.TrimSpace(sid)
		if sid == "" {
			continue
		}
		st, ok := byID[sid]
		if !ok {
			return nil, ValidationError("invalid_permission_story", fmt.Sprintf("unknown permission story %q", sid), nil)
		}
		if !st.Implemented {
			return nil, ValidationError("unimplemented_permission_story", fmt.Sprintf("permission story %q is a future placeholder and grants no permissions", sid), nil)
		}
		for _, sc := range st.Scopes {
			add(sc)
		}
	}
	for _, sc := range customScopes {
		add(sc)
	}
	return out, nil
}

// ValidateGroupAccessMode ensures an explicit "selected" mode never silently widens to all groups when empty.
// Empty mode preserves backwards compatibility with callers that omit group_access_mode.
func ValidateGroupAccessMode(mode string, groupIDs []string) error {
	clean := strings.TrimSpace(strings.ToLower(mode))
	switch clean {
	case "", "all":
		return nil
	case "selected":
		hasAny := slices.ContainsFunc(groupIDs, func(g string) bool { return strings.TrimSpace(g) != "" })
		if !hasAny {
			return ValidationError("invalid_group_selection", "select at least one group when group access is set to selected groups only", nil)
		}
		return nil
	default:
		return ValidationError("invalid_group_access_mode", fmt.Sprintf("unknown group_access_mode %q (use all or selected)", mode), nil)
	}
}
