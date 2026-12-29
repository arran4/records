package search

import (
	"fmt"
	"strconv"
	"strings"
)

// CompiledSQL holds a parameterized SQL WHERE fragment for the cases table
// aliased as `c` (and `apr` when NeedsApprovalJoin is true).
type CompiledSQL struct {
	SQL               string
	Args              []any
	NeedsApprovalJoin bool
}

// ParseAndCompile parses input and compiles it into parameterized SQL.
// Blank input returns an empty CompiledSQL and nil error.
func ParseAndCompile(input string) (CompiledSQL, error) {
	expr, err := Parse(input)
	if err != nil {
		return CompiledSQL{}, err
	}
	if expr == nil {
		return CompiledSQL{}, nil
	}
	return CompileSQL(expr)
}

// CompileSQL converts a parsed AST into a parameterized SQL predicate using
// strictly allowlisted columns and placeholders.
func CompileSQL(expr Expr) (CompiledSQL, error) {
	if expr == nil {
		return CompiledSQL{}, nil
	}
	var c compiler
	sqlStr, err := c.compile(expr)
	if err != nil {
		return CompiledSQL{}, err
	}
	return CompiledSQL{
		SQL:               sqlStr,
		Args:              c.args,
		NeedsApprovalJoin: c.needsApprovalJoin,
	}, nil
}

type compiler struct {
	args              []any
	needsApprovalJoin bool
}

func (c *compiler) compile(expr Expr) (string, error) {
	switch e := expr.(type) {
	case *AndExpr:
		parts := make([]string, 0, len(e.Items))
		for _, item := range e.Items {
			s, err := c.compile(item)
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		if len(parts) == 1 {
			return parts[0], nil
		}
		return "(" + strings.Join(parts, " AND ") + ")", nil
	case *OrExpr:
		parts := make([]string, 0, len(e.Items))
		for _, item := range e.Items {
			s, err := c.compile(item)
			if err != nil {
				return "", err
			}
			parts = append(parts, s)
		}
		if len(parts) == 1 {
			return parts[0], nil
		}
		return "(" + strings.Join(parts, " OR ") + ")", nil
	case *NotExpr:
		s, err := c.compile(e.Item)
		if err != nil {
			return "", err
		}
		return "(NOT " + s + ")", nil
	case *TermExpr:
		return c.compileText(e.Value), nil
	case *PredicateExpr:
		return c.compilePredicate(e.Field, e.Value)
	default:
		return "", &ParseError{Message: "unsupported expression node", Pos: -1}
	}
}

func (c *compiler) compileText(val string) string {
	pat := "%" + escapeLike(strings.ToLower(strings.TrimSpace(val))) + "%"
	c.args = append(c.args, pat, pat, pat, pat, pat, pat)
	return `(LOWER(c.vendor_name) LIKE ? ESCAPE '\' OR LOWER(c.vendor_location_name) LIKE ? ESCAPE '\' OR LOWER(c.reference) LIKE ? ESCAPE '\' OR LOWER(c.labels_json) LIKE ? ESCAPE '\' OR LOWER(c.capture_note) LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM case_revisions cr WHERE cr.id = c.current_revision_id AND LOWER(cr.facts_json) LIKE ? ESCAPE '\'))`
}

func (c *compiler) compilePredicate(field, rawValue string) (string, error) {
	val := strings.TrimSpace(rawValue)
	switch field {
	case "label", "tag":
		lower := strings.ToLower(val)
		if strings.HasPrefix(lower, "sys:") {
			switch lower {
			case "sys:ai-evaluation":
				return `c.in_ai_processing = 1`, nil
			case "sys:human-review":
				return `c.in_human_review = 1`, nil
			case "sys:needs-info":
				return `c.in_needs_info = 1`, nil
			case "sys:approved":
				return `c.approval_state IN ('approved', 'approved_with_discrepancy')`, nil
			case "sys:archived":
				return `c.approval_state = 'archived'`, nil
			case "sys:trashed":
				return `c.dismissed_at IS NOT NULL`, nil
			case "sys:human-only":
				return `c.processing_mode = 'human_only'`, nil
			default:
				return "", &ParseError{Message: fmt.Sprintf("unknown system label %q", val), Pos: -1}
			}
		}
		c.args = append(c.args, lower)
		return `EXISTS (SELECT 1 FROM json_each(c.labels_json) je WHERE LOWER(TRIM(je.value)) = ?)`, nil
	case "merchant", "vendor":
		pat := "%" + escapeLike(strings.ToLower(val)) + "%"
		c.args = append(c.args, pat)
		return `LOWER(c.vendor_name) LIKE ? ESCAPE '\'`, nil
	case "location":
		pat := "%" + escapeLike(strings.ToLower(val)) + "%"
		c.args = append(c.args, pat)
		return `LOWER(c.vendor_location_name) LIKE ? ESCAPE '\'`, nil
	case "kind":
		c.args = append(c.args, strings.ToLower(val))
		return `LOWER(c.document_kind) = ?`, nil
	case "currency":
		c.args = append(c.args, strings.ToUpper(val))
		return `UPPER(c.currency) = ?`, nil
	case "scope":
		lower := strings.ToLower(val)
		if lower == "uncategorized" || lower == "private" {
			return `c.scope_kind = 'uncategorized'`, nil
		}
		if strings.HasPrefix(lower, "group:") {
			gid := strings.TrimSpace(val[len("group:"):])
			if gid == "" {
				return "", &ParseError{Message: "scope(group:<id>) requires a group id", Pos: -1}
			}
			c.args = append(c.args, gid)
			return `(c.scope_kind = 'group' AND c.group_id = ?)`, nil
		}
		return "", &ParseError{Message: fmt.Sprintf("invalid scope %q (use uncategorized or group:<id>)", val), Pos: -1}
	case "state", "lifecycle":
		switch strings.ToLower(val) {
		case "filed":
			return `c.approval_state IN ('approved', 'approved_with_discrepancy')`, nil
		case "draft", "pending_review", "approved", "approved_with_discrepancy", "archived":
			c.args = append(c.args, strings.ToLower(val))
			return `c.approval_state = ?`, nil
		case "human_triage":
			return `c.in_human_triage = 1`, nil
		case "human_review":
			return `c.in_human_review = 1`, nil
		case "ai_processing", "ai_queue":
			return `c.in_ai_processing = 1`, nil
		case "needs_information":
			return `c.in_needs_info = 1`, nil
		default:
			return "", &ParseError{Message: fmt.Sprintf("invalid state %q", val), Pos: -1}
		}
	case "date":
		c.args = append(c.args, val)
		return `c.record_date = ?`, nil
	case "date_from":
		c.args = append(c.args, val)
		return `(c.record_date <> '' AND c.record_date >= ?)`, nil
	case "date_to":
		c.args = append(c.args, val)
		return `(c.record_date <> '' AND c.record_date <= ?)`, nil
	case "uploaded_from":
		c.args = append(c.args, val)
		return `c.created_at >= ?`, nil
	case "uploaded_to":
		c.args = append(c.args, val)
		return `c.created_at <= ?`, nil
	case "approved_from":
		c.needsApprovalJoin = true
		c.args = append(c.args, val)
		return `(COALESCE(apr.created_at, '') <> '' AND COALESCE(apr.created_at, '') >= ?)`, nil
	case "approved_to":
		c.needsApprovalJoin = true
		c.args = append(c.args, val)
		return `(COALESCE(apr.created_at, '') <> '' AND COALESCE(apr.created_at, '') <= ?)`, nil
	case "amount_min":
		minor, err := parseAmountMinor(val)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, minor)
		return `(c.total_minor IS NOT NULL AND c.total_minor >= ?)`, nil
	case "amount_max":
		minor, err := parseAmountMinor(val)
		if err != nil {
			return "", err
		}
		c.args = append(c.args, minor)
		return `(c.total_minor IS NOT NULL AND c.total_minor <= ?)`, nil
	case "has":
		switch strings.ToLower(val) {
		case "evidence":
			return `EXISTS (SELECT 1 FROM attachments a WHERE a.case_id = c.id)`, nil
		case "warranty":
			return `(LOWER(c.labels_json) LIKE '%warranty%' OR EXISTS (SELECT 1 FROM assets a WHERE a.case_id = c.id))`, nil
		case "split":
			return `c.split_enabled = 1`, nil
		case "questions", "info_requests":
			return `EXISTS (SELECT 1 FROM case_information_requests ir WHERE ir.case_id = c.id AND ir.status = 'open')`, nil
		default:
			return "", &ParseError{Message: fmt.Sprintf("invalid has(%s) value (use evidence, warranty, split, or questions)", val), Pos: -1}
		}
	case "attr", "meta":
		k, v, hasEq := strings.Cut(val, "=")
		k = strings.TrimSpace(k)
		if !isSafeAttrKey(k) {
			return "", &ParseError{Message: fmt.Sprintf("invalid metadata attribute key %q (use letters, digits, _, ., -)", k), Pos: -1}
		}
		jsonPath := `$."attributes"."` + k + `"."value"`
		if hasEq {
			c.args = append(c.args, jsonPath, strings.ToLower(strings.TrimSpace(v)))
			return `EXISTS (SELECT 1 FROM case_revisions cr WHERE cr.id = c.current_revision_id AND LOWER(CAST(json_extract(cr.facts_json, ?) AS TEXT)) = ?)`, nil
		}
		c.args = append(c.args, jsonPath)
		return `EXISTS (SELECT 1 FROM case_revisions cr WHERE cr.id = c.current_revision_id AND json_extract(cr.facts_json, ?) IS NOT NULL)`, nil
	case "text":
		return c.compileText(val), nil
	default:
		return "", &ParseError{Message: fmt.Sprintf("unknown search predicate %q", field), Pos: -1}
	}
}

func isSafeAttrKey(k string) bool {
	if k == "" || len(k) > 128 {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

func parseAmountMinor(raw string) (int64, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return 0, &ParseError{Message: "empty amount value", Pos: -1}
	}
	neg := false
	if strings.HasPrefix(cleaned, "-") {
		neg = true
		cleaned = cleaned[1:]
	} else if strings.HasPrefix(cleaned, "+") {
		cleaned = cleaned[1:]
	}
	if cleaned == "" {
		return 0, &ParseError{Message: fmt.Sprintf("invalid amount %q", raw), Pos: -1}
	}
	wholeStr, fracStr := cleaned, ""
	if dot := strings.IndexByte(cleaned, '.'); dot >= 0 {
		if strings.IndexByte(cleaned[dot+1:], '.') >= 0 {
			return 0, &ParseError{Message: fmt.Sprintf("invalid amount %q", raw), Pos: -1}
		}
		wholeStr = cleaned[:dot]
		fracStr = cleaned[dot+1:]
	}
	if len(fracStr) > 2 {
		return 0, &ParseError{Message: fmt.Sprintf("amount %q supports at most 2 decimal places", raw), Pos: -1}
	}
	if wholeStr == "" && fracStr == "" {
		return 0, &ParseError{Message: fmt.Sprintf("invalid amount %q", raw), Pos: -1}
	}
	for _, r := range wholeStr + fracStr {
		if r < '0' || r > '9' {
			return 0, &ParseError{Message: fmt.Sprintf("invalid amount %q", raw), Pos: -1}
		}
	}
	var whole int64
	if wholeStr != "" {
		v, err := strconv.ParseInt(wholeStr, 10, 64)
		if err != nil {
			return 0, &ParseError{Message: fmt.Sprintf("invalid amount %q", raw), Pos: -1}
		}
		whole = v
	}
	for len(fracStr) < 2 {
		fracStr += "0"
	}
	frac, err := strconv.ParseInt(fracStr, 10, 64)
	if err != nil {
		return 0, &ParseError{Message: fmt.Sprintf("invalid amount %q", raw), Pos: -1}
	}
	const maxWhole = (1<<63 - 1) / 100
	if whole > maxWhole || (whole == maxWhole && frac > 7) {
		return 0, &ParseError{Message: fmt.Sprintf("amount %q is out of range", raw), Pos: -1}
	}
	minor := whole*100 + frac
	if neg {
		minor = -minor
	}
	return minor, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
