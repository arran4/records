// Package search provides a shared, bounded recursive-descent parser and
// parameterized SQL compiler for structured record filter expressions across
// SSR, REST, and MCP.
package search

import (
	"fmt"
	"strings"
	"unicode"
)

const (
	MaxExpressionLength = 1024
	MaxDepth            = 8
	MaxNodes            = 64
)

// ParseError reports a user-correctable syntax, bound, or validation error in
// a search expression.
type ParseError struct {
	Message string
	Pos     int
}

func (e *ParseError) Error() string {
	if e.Pos >= 0 {
		return fmt.Sprintf("invalid search expression at position %d: %s", e.Pos, e.Message)
	}
	return fmt.Sprintf("invalid search expression: %s", e.Message)
}

// Expr is a typed AST node for a structured search expression.
type Expr interface {
	exprNode()
}

type AndExpr struct {
	Items []Expr
}

type OrExpr struct {
	Items []Expr
}

type NotExpr struct {
	Item Expr
}

type TermExpr struct {
	Value string
}

type PredicateExpr struct {
	Field string
	Value string
}

func (*AndExpr) exprNode()       {}
func (*OrExpr) exprNode()        {}
func (*NotExpr) exprNode()       {}
func (*TermExpr) exprNode()      {}
func (*PredicateExpr) exprNode() {}

// Parse parses a structured filter expression into a typed AST.
// Returns (nil, nil) for blank input.
func Parse(input string) (Expr, error) {
	if len(input) > MaxExpressionLength {
		return nil, &ParseError{
			Message: fmt.Sprintf("expression exceeds maximum length of %d bytes", MaxExpressionLength),
			Pos:     -1,
		}
	}
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, nil
	}
	p := &parser{src: trimmed}
	items, err := p.parseList(0, false)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return &AndExpr{Items: items}, nil
}

type parser struct {
	src   string
	pos   int
	nodes int
}

func (p *parser) addNode() error {
	p.nodes++
	if p.nodes > MaxNodes {
		return &ParseError{
			Message: fmt.Sprintf("expression exceeds maximum complexity of %d nodes", MaxNodes),
			Pos:     p.pos,
		}
	}
	return nil
}

func (p *parser) checkDepth(depth int) error {
	if depth > MaxDepth {
		return &ParseError{
			Message: fmt.Sprintf("expression exceeds maximum nesting depth of %d", MaxDepth),
			Pos:     p.pos,
		}
	}
	return nil
}

func (p *parser) skipWSAndCommas(allowCommas bool) {
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || (allowCommas && ch == ',') {
			p.pos++
			continue
		}
		break
	}
}

func (p *parser) parseList(depth int, insideParens bool) ([]Expr, error) {
	if err := p.checkDepth(depth); err != nil {
		return nil, err
	}
	var items []Expr
	for {
		p.skipWSAndCommas(insideParens)
		if p.pos >= len(p.src) {
			if insideParens {
				return nil, &ParseError{Message: "unclosed '('", Pos: p.pos}
			}
			break
		}
		if insideParens && p.src[p.pos] == ')' {
			p.pos++
			return items, nil
		}
		if p.src[p.pos] == ')' {
			return nil, &ParseError{Message: "unexpected ')'", Pos: p.pos}
		}

		expr, err := p.parsePrimary(depth)
		if err != nil {
			return nil, err
		}
		// Check for infix boolean keywords (AND / OR) only at list level.
		p.skipWSAndCommas(false)
		if p.peekInfixOp("OR") {
			if err := p.addNode(); err != nil {
				return nil, err
			}
			orItems := []Expr{expr}
			for p.peekInfixOp("OR") {
				p.consumeInfixOp("OR")
				p.skipWSAndCommas(false)
				if p.pos >= len(p.src) || p.src[p.pos] == ')' {
					return nil, &ParseError{Message: "expected expression after OR", Pos: p.pos}
				}
				rhs, err := p.parsePrimary(depth)
				if err != nil {
					return nil, err
				}
				orItems = append(orItems, rhs)
				p.skipWSAndCommas(false)
			}
			expr = &OrExpr{Items: orItems}
		} else if p.peekInfixOp("AND") {
			p.consumeInfixOp("AND")
			p.skipWSAndCommas(false)
			if p.pos >= len(p.src) || p.src[p.pos] == ')' {
				return nil, &ParseError{Message: "expected expression after AND", Pos: p.pos}
			}
		}
		items = append(items, expr)
	}
	return items, nil
}

func (p *parser) peekInfixOp(op string) bool {
	if !strings.HasPrefix(strings.ToUpper(p.src[p.pos:]), op) {
		return false
	}
	after := p.pos + len(op)
	if after >= len(p.src) {
		return true
	}
	ch := p.src[after]
	// Functional form AND(...) / OR(...) is NOT an infix operator.
	if ch == '(' {
		return false
	}
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func (p *parser) consumeInfixOp(op string) {
	p.pos += len(op)
}

func (p *parser) parsePrimary(depth int) (Expr, error) {
	if err := p.checkDepth(depth); err != nil {
		return nil, err
	}
	p.skipWSAndCommas(false)
	if p.pos >= len(p.src) {
		return nil, &ParseError{Message: "unexpected end of expression", Pos: p.pos}
	}

	ch := p.src[p.pos]
	// Parenthesized group: (expr ...)
	if ch == '(' {
		p.pos++
		items, err := p.parseList(depth+1, true)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, &ParseError{Message: "empty group '()'", Pos: p.pos}
		}
		if len(items) == 1 {
			return items[0], nil
		}
		if err := p.addNode(); err != nil {
			return nil, err
		}
		return &AndExpr{Items: items}, nil
	}

	// Tag shorthand: #tag or #(multi word)
	if ch == '#' {
		start := p.pos
		p.pos++
		if p.pos >= len(p.src) {
			return nil, &ParseError{Message: "expected label name after '#'", Pos: start}
		}
		var val string
		var err error
		if p.src[p.pos] == '(' {
			val, err = p.readParenRaw()
			if err != nil {
				return nil, err
			}
		} else if p.src[p.pos] == '"' {
			val, err = p.readQuoted()
			if err != nil {
				return nil, err
			}
		} else {
			val = p.readTagToken()
		}
		val = strings.TrimSpace(val)
		if val == "" {
			return nil, &ParseError{Message: "empty label after '#'", Pos: start}
		}
		if err := p.addNode(); err != nil {
			return nil, err
		}
		return &PredicateExpr{Field: "label", Value: val}, nil
	}

	// Quoted phrase term
	if ch == '"' {
		val, err := p.readQuoted()
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(val) == "" {
			return nil, &ParseError{Message: "empty quoted search term", Pos: p.pos}
		}
		if err := p.addNode(); err != nil {
			return nil, err
		}
		return &TermExpr{Value: val}, nil
	}

	// Read identifier/token up to whitespace, '(', ')', ',', ':'
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '(' || c == ')' || c == ',' || c == ':' {
			break
		}
		p.pos++
	}
	tok := p.src[start:p.pos]
	if tok == "" {
		return nil, &ParseError{Message: fmt.Sprintf("unexpected character %q", ch), Pos: start}
	}

	// Functional form: AND(...), OR(...), NOT(...), field(...)
	if p.pos < len(p.src) && p.src[p.pos] == '(' {
		upper := strings.ToUpper(tok)
		lower := strings.ToLower(tok)
		switch upper {
		case "AND":
			p.pos++
			items, err := p.parseList(depth+1, true)
			if err != nil {
				return nil, err
			}
			if len(items) == 0 {
				return nil, &ParseError{Message: "AND() requires at least one expression", Pos: start}
			}
			if err := p.addNode(); err != nil {
				return nil, err
			}
			return &AndExpr{Items: items}, nil
		case "OR":
			p.pos++
			items, err := p.parseList(depth+1, true)
			if err != nil {
				return nil, err
			}
			if len(items) == 0 {
				return nil, &ParseError{Message: "OR() requires at least one expression", Pos: start}
			}
			if err := p.addNode(); err != nil {
				return nil, err
			}
			return &OrExpr{Items: items}, nil
		case "NOT":
			p.pos++
			items, err := p.parseList(depth+1, true)
			if err != nil {
				return nil, err
			}
			if len(items) != 1 {
				return nil, &ParseError{Message: "NOT() requires exactly one expression", Pos: start}
			}
			if err := p.addNode(); err != nil {
				return nil, err
			}
			return &NotExpr{Item: items[0]}, nil
		default:
			val, err := p.readParenRaw()
			if err != nil {
				return nil, err
			}
			val = strings.TrimSpace(val)
			if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
				val = strings.TrimSpace(val[1 : len(val)-1])
			}
			if val == "" {
				return nil, &ParseError{Message: fmt.Sprintf("predicate %s() requires a value", lower), Pos: start}
			}
			if err := p.addNode(); err != nil {
				return nil, err
			}
			return &PredicateExpr{Field: lower, Value: val}, nil
		}
	}

	// Colon predicate form: field:value or field:"quoted value"
	if p.pos < len(p.src) && p.src[p.pos] == ':' {
		lower := strings.ToLower(tok)
		p.pos++
		if p.pos >= len(p.src) {
			return nil, &ParseError{Message: fmt.Sprintf("predicate %s: requires a value", lower), Pos: start}
		}
		var val string
		var err error
		if p.src[p.pos] == '"' {
			val, err = p.readQuoted()
			if err != nil {
				return nil, err
			}
		} else {
			val = p.readColonValue()
		}
		val = strings.TrimSpace(val)
		if val == "" {
			return nil, &ParseError{Message: fmt.Sprintf("predicate %s: requires a value", lower), Pos: start}
		}
		if err := p.addNode(); err != nil {
			return nil, err
		}
		return &PredicateExpr{Field: lower, Value: val}, nil
	}

	// Prefix NOT without parens: e.g. NOT #groceries
	if strings.ToUpper(tok) == "NOT" {
		if err := p.addNode(); err != nil {
			return nil, err
		}
		item, err := p.parsePrimary(depth + 1)
		if err != nil {
			return nil, err
		}
		return &NotExpr{Item: item}, nil
	}

	if err := p.addNode(); err != nil {
		return nil, err
	}
	return &TermExpr{Value: tok}, nil
}

func (p *parser) readQuoted() (string, error) {
	start := p.pos
	if p.src[p.pos] != '"' {
		return "", &ParseError{Message: "expected '\"'", Pos: start}
	}
	p.pos++
	var b strings.Builder
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		p.pos++
		if ch == '\\' && p.pos < len(p.src) {
			b.WriteByte(p.src[p.pos])
			p.pos++
			continue
		}
		if ch == '"' {
			return b.String(), nil
		}
		b.WriteByte(ch)
	}
	return "", &ParseError{Message: "unclosed quoted string", Pos: start}
}

func (p *parser) readParenRaw() (string, error) {
	start := p.pos
	if p.src[p.pos] != '(' {
		return "", &ParseError{Message: "expected '('", Pos: start}
	}
	p.pos++
	depth := 1
	inQuote := false
	var b strings.Builder
	for p.pos < len(p.src) {
		ch := p.src[p.pos]
		p.pos++
		if inQuote {
			b.WriteByte(ch)
			if ch == '\\' && p.pos < len(p.src) {
				b.WriteByte(p.src[p.pos])
				p.pos++
			} else if ch == '"' {
				inQuote = false
			}
			continue
		}
		if ch == '"' {
			inQuote = true
			b.WriteByte(ch)
			continue
		}
		if ch == '(' {
			depth++
			b.WriteByte(ch)
			continue
		}
		if ch == ')' {
			depth--
			if depth == 0 {
				return b.String(), nil
			}
			b.WriteByte(ch)
			continue
		}
		b.WriteByte(ch)
	}
	return "", &ParseError{Message: "unclosed '('", Pos: start}
}

func (p *parser) readTagToken() string {
	start := p.pos
	for p.pos < len(p.src) {
		r := rune(p.src[p.pos])
		if unicode.IsSpace(r) || r == ')' || r == '(' || r == ',' {
			break
		}
		p.pos++
	}
	return p.src[start:p.pos]
}

func (p *parser) readColonValue() string {
	start := p.pos
	for p.pos < len(p.src) {
		c := p.src[p.pos]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ')' || c == ',' {
			break
		}
		p.pos++
	}
	return p.src[start:p.pos]
}
