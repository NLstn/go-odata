package query

import (
	"fmt"
	"strings"
)

// CollectionSelectSearch is a validated property-local search expression.
// Matching uses the library's ordinary case-insensitive substring semantics.
type CollectionSelectSearch struct {
	expression string
	match      func(string) bool
}

func (s *CollectionSelectSearch) String() string {
	if s == nil {
		return ""
	}
	return s.expression
}
func (s *CollectionSelectSearch) Matches(item string) bool {
	return s == nil || (s.match != nil && s.match(strings.ToLower(item)))
}
func parseCollectionSelectSearch(raw string) (*CollectionSelectSearch, error) {
	// 4.01 permits incomplete search expressions as OData string literals.
	// Treat that text literally, rather than evaluating an unfinished Boolean
	// expression or interpreting it as syntax.
	if strings.HasPrefix(raw, "'") {
		tokenizer := AcquireTokenizerWithMode(raw, true)
		defer ReleaseTokenizer(tokenizer)
		tokens, err := tokenizer.TokenizeAll()
		if err != nil {
			return nil, err
		}
		if len(tokens) != 2 || tokens[0].Type != TokenString || tokens[1].Type != TokenEOF {
			return nil, fmt.Errorf("invalid search string literal")
		}
		term := strings.ToLower(tokens[0].Value)
		return &CollectionSelectSearch{raw, func(item string) bool { return strings.Contains(item, term) }}, nil
	}
	tokens, err := tokenizeSearch(raw, true)
	if err != nil {
		return nil, err
	}
	parser := &searchParser{tokens: tokens, strict: true}
	node := parser.parseOr()
	if node == nil || parser.invalid || parser.peek().typ != sTokEOF {
		return nil, fmt.Errorf("invalid collection search expression")
	}
	return &CollectionSelectSearch{raw, compileStringSearch(node)}, nil
}
func compileStringSearch(node *SearchExprNode) func(string) bool {
	switch node.op {
	case searchOpTerm, searchOpPhrase:
		term := strings.ToLower(node.term)
		return func(item string) bool { return strings.Contains(item, term) }
	case searchOpAnd:
		left, right := compileStringSearch(node.left), compileStringSearch(node.right)
		return func(item string) bool { return left(item) && right(item) }
	case searchOpOr:
		left, right := compileStringSearch(node.left), compileStringSearch(node.right)
		return func(item string) bool { return left(item) || right(item) }
	case searchOpNot:
		inner := compileStringSearch(node.left)
		return func(item string) bool { return !inner(item) }
	default:
		return func(string) bool { return false }
	}
}
