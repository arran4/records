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
			Default:      true,
		},
		{
			ID:           "process_inbox",
			Label:        "Process receipts in inbox",
			Description:  "Read eligible evidence/context, claim AI tasks, and submit extraction/allocation proposals. Add missing merchant/location names needed for a proposal and suggest a destination.",
			Restrictions: "Cannot approve filings, move scopes directly, independently manage merchants, or view human-only records.",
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

// GroupAccess is the group portion of a credential boundary. Private Uncategorized
// access is an independent flag on the credential.
type GroupAccess struct {
	Mode string
	IDs  []string
}

const (
	GroupAccessAll      = "all"
	GroupAccessSelected = "selected"
	GroupAccessNone     = "none"
	// Group identifiers are UUIDs. Retain a nonempty, impossible group ID in the
	// persisted allow-list for private-only credentials so older binaries also
	// deny group access if an installation rolls back after creating one.
	noGroupAccessID = "no-group-access"
)

func ResolveGroupAccess(mode string, ids []string) (GroupAccess, error) {
	clean := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(clean, id) {
			clean = append(clean, id)
		}
	}
	mode = strings.TrimSpace(strings.ToLower(mode))
	if mode == "" {
		mode = GroupAccessAll
		if len(clean) > 0 {
			mode = GroupAccessSelected
		}
	}
	switch mode {
	case GroupAccessAll, GroupAccessNone:
		if len(clean) != 0 {
			return GroupAccess{}, ValidationError("invalid_group_selection", "group IDs are only permitted with selected group access", nil)
		}
	case GroupAccessSelected:
		if len(clean) == 0 {
			return GroupAccess{}, ValidationError("invalid_group_selection", "select at least one group or choose no groups", nil)
		}
	default:
		return GroupAccess{}, ValidationError("invalid_group_access_mode", "group access must be all, selected, or none", nil)
	}
	return GroupAccess{Mode: mode, IDs: clean}, nil
}

// GroupAccessFromStored reads both existing allow-lists and explicit no-group access.
func GroupAccessFromStored(ids []string) GroupAccess {
	if slices.Equal(ids, []string{noGroupAccessID}) {
		return GroupAccess{Mode: GroupAccessNone, IDs: []string{}}
	}
	if len(ids) == 0 {
		return GroupAccess{Mode: GroupAccessAll, IDs: []string{}}
	}
	return GroupAccess{Mode: GroupAccessSelected, IDs: ids}
}

func (g GroupAccess) StoredIDs() []string {
	if g.Mode == GroupAccessNone {
		return []string{noGroupAccessID}
	}
	return g.IDs
}

// Allows checks this credential's group ceiling. Membership is checked separately by the service.
func (g GroupAccess) Allows(groupID string) bool {
	return g.Mode == GroupAccessAll || (g.Mode == GroupAccessSelected && slices.Contains(g.IDs, groupID))
}

// ResolvePermissionScopes preserves legacy omitted defaults and rejects explicitly empty selections.
func ResolvePermissionScopes(storyIDs, scopes, defaults []string) ([]string, error) {
	if storyIDs == nil && scopes == nil {
		return defaults, nil
	}
	if storyIDs != nil && slices.Contains(scopes, ScopeHumanApprove) {
		return nil, ValidationError("invalid_scope", "human approval cannot be part of AI workflow permissions", nil)
	}
	expanded, err := ExpandPermissionStories(storyIDs, scopes)
	if err != nil {
		return nil, err
	}
	if len(expanded) == 0 {
		return nil, ValidationError("invalid_scope", "select at least one permission or custom scope", nil)
	}
	return expanded, nil
}
