package query

import (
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
	node, err := parseStrictSearchExpression(raw, true)
	if err != nil {
		return nil, err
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
