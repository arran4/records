package search

import (
	"strings"
	"testing"
)

func TestParseAndCompile_Basics(t *testing.T) {
	tests := []struct {
		name         string
		expr         string
		wantContains []string
		wantArgs     int
		wantAprJoin  bool
	}{
		{
			name:         "blank expression",
			expr:         "   ",
			wantContains: nil,
			wantArgs:     0,
		},
		{
			name:         "tag shorthand",
			expr:         "#groceries",
			wantContains: []string{"json_each(c.labels_json)"},
			wantArgs:     1,
		},
		{
			name:         "multi word tag",
			expr:         "#(home office)",
			wantContains: []string{"json_each(c.labels_json)"},
			wantArgs:     1,
		},
		{
			name:         "implicit AND with predicates",
			expr:         "#groceries amount_min(20.50) NOT(has(split))",
			wantContains: []string{" AND ", "c.total_minor >= ?", "NOT c.split_enabled = 1"},
			wantArgs:     2,
		},
		{
			name:         "functional OR and AND",
			expr:         "OR(vendor(Aldi), merchant:Coles) AND(has(evidence), currency:aud)",
			wantContains: []string{" OR ", " AND ", "attachments", "UPPER(c.currency) = ?"},
			wantArgs:     3,
		},
		{
			name:         "infix OR and colon quoted",
			expr:         `vendor:"Example Grocer" OR location:"North Branch"`,
			wantContains: []string{" OR ", "c.vendor_name", "c.vendor_location_name"},
			wantArgs:     2,
		},
		{
			name:         "approved_from requests approval join",
			expr:         "approved_from(2026-01-01) has(questions)",
			wantContains: []string{"apr.created_at", "case_information_requests"},
			wantArgs:     1,
			wantAprJoin:  true,
		},
		{
			name:         "scope uncategorized and group",
			expr:         "OR(scope(uncategorized), scope(group:grp-123))",
			wantContains: []string{"c.scope_kind = 'uncategorized'", "c.group_id = ?"},
			wantArgs:     1,
		},
		{
			name:         "quoted phrase text",
			expr:         `"coffee beans"`,
			wantContains: []string{"case_revisions"},
			wantArgs:     6,
		},
		{
			name:         "SQL injection stays parameterized",
			expr:         `merchant("'; DROP TABLE cases; --")`,
			wantContains: []string{"LIKE ? ESCAPE"},
			wantArgs:     1,
		},
		{
			name:         "metadata attribute key=value and existence",
			expr:         `meta(utility.nmi=NMI998877) AND attr(service.address)`,
			wantContains: []string{"json_extract(cr.facts_json, ?)"},
			wantArgs:     3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAndCompile(tc.expr)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(got.SQL, sub) {
					t.Errorf("SQL %q does not contain %q", got.SQL, sub)
				}
			}
			if len(got.Args) != tc.wantArgs {
				t.Errorf("got %d args (%v), want %d", len(got.Args), got.Args, tc.wantArgs)
			}
			if got.NeedsApprovalJoin != tc.wantAprJoin {
				t.Errorf("NeedsApprovalJoin = %v, want %v", got.NeedsApprovalJoin, tc.wantAprJoin)
			}
			if strings.Contains(got.SQL, "DROP TABLE") {
				t.Fatalf("injection text leaked into SQL: %s", got.SQL)
			}
		})
	}
}

func TestParseAndCompile_Errors(t *testing.T) {
	bad := []struct {
		name string
		expr string
	}{
		{"too long", strings.Repeat("a", MaxExpressionLength+1)},
		{"too deep", strings.Repeat("NOT(", MaxDepth+2) + "#a" + strings.Repeat(")", MaxDepth+2)},
		{"too many nodes", strings.Repeat("#tag ", MaxNodes+2)},
		{"unclosed paren", "AND(#a, #b"},
		{"unexpected close paren", "#a)"},
		{"unclosed quote", `vendor:"abc`},
		{"unknown predicate", "foobar(123)"},
		{"invalid has", "has(unicorn)"},
		{"invalid state", "state(exploded)"},
		{"invalid scope", "scope(everywhere)"},
		{"invalid amount", "amount_min(abc)"},
		{"too many decimals", "amount_max(12.345)"},
		{"empty NOT", "NOT()"},
		{"multi arg NOT", "NOT(#a, #b)"},
		{"empty AND", "AND()"},
		{"empty hash", "#"},
		{"trailing OR", "#a OR"},
	}

	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseAndCompile(tc.expr); err == nil {
				t.Fatalf("expected error for %q, got nil", tc.expr)
			}
		})
	}
}
