package query

import (
	"cmp"
	"fmt"
	"strings"
	"unicode/utf8"
)

// CollectionSelectFilter is a validated, property-local string predicate.
// It is compiled from the normal OData AST before any data is read.
type CollectionSelectFilter struct {
	expression string
	compiled   collectionValueExpr
}

func (f *CollectionSelectFilter) String() string {
	if f == nil {
		return ""
	}
	return f.expression
}

// Matches returns true only for items whose predicate evaluates to true.
// A null boolean result, like a false result, is excluded.
func (f *CollectionSelectFilter) Matches(item string) bool {
	return f == nil || (f.compiled.eval != nil && f.compiled.eval(item) == true)
}

type collectionValueKind uint8

const (
	collectionNull collectionValueKind = iota
	collectionString
	collectionBool
	collectionInt
)

// The evaluator deliberately supports a small, statically typed subset of
// the common-expression AST. No expression is delegated to a storage engine
// or resolved against parent properties. Compiled closures own their scalar
// literals and never retain pooled AST nodes.
type collectionValueExpr struct {
	kind collectionValueKind
	eval func(string) interface{}
}

func collectionLiteral(kind collectionValueKind, value interface{}) collectionValueExpr {
	return collectionValueExpr{kind, func(string) interface{} { return value }}
}
func collectionKindsCompatible(a, b collectionValueKind) bool {
	return a == b || a == collectionNull || b == collectionNull
}

func parseCollectionSelectFilter(raw string, maxIn int) (*CollectionSelectFilter, error) {
	tokenizer := AcquireTokenizerWithMode(raw, true)
	defer ReleaseTokenizer(tokenizer)
	tokens, err := tokenizer.TokenizeAll()
	if err != nil {
		return nil, err
	}
	ast, err := NewASTParser(tokens).Parse()
	if err != nil {
		return nil, err
	}
	defer ReleaseASTNode(ast)
	compiled, err := compileCollectionValue(ast, maxIn)
	if err != nil {
		return nil, err
	}
	if !collectionKindsCompatible(compiled.kind, collectionBool) {
		return nil, fmt.Errorf("collection filter must be a Boolean expression")
	}
	return &CollectionSelectFilter{expression: raw, compiled: compiled}, nil
}

func compileCollectionValue(node ASTNode, maxIn int) (collectionValueExpr, error) {
	switch n := node.(type) {
	case *GroupExpr:
		return compileCollectionValue(n.Expr, maxIn)
	case *IdentifierExpr:
		if strings.EqualFold(n.Name, "$it") {
			return collectionValueExpr{collectionString, func(item string) interface{} { return item }}, nil
		}
		return collectionValueExpr{}, fmt.Errorf("only $it identifies a string collection member")
	case *LiteralExpr:
		switch n.Type {
		case "null":
			return collectionLiteral(collectionNull, nil), nil
		case "string":
			return collectionLiteral(collectionString, n.Value), nil
		case "boolean":
			return collectionLiteral(collectionBool, n.Value), nil
		case "number":
			if value, ok := n.Value.(int64); ok {
				return collectionLiteral(collectionInt, value), nil
			}
		}
		return collectionValueExpr{}, fmt.Errorf("unsupported collection filter literal type %q", n.Type)
	case *ComparisonExpr:
		return compileCollectionComparison(n, maxIn)
	case *BinaryExpr:
		op := n.Operator
		if op != "and" && op != "or" {
			return collectionValueExpr{}, fmt.Errorf("unsupported collection filter operator %q", op)
		}
		left, err := compileCollectionValue(n.Left, maxIn)
		if err != nil {
			return collectionValueExpr{}, err
		}
		right, err := compileCollectionValue(n.Right, maxIn)
		if err != nil {
			return collectionValueExpr{}, err
		}
		if !collectionKindsCompatible(left.kind, collectionBool) || !collectionKindsCompatible(right.kind, collectionBool) {
			return collectionValueExpr{}, fmt.Errorf("%s requires Boolean operands", op)
		}
		return collectionValueExpr{collectionBool, func(item string) interface{} {
			l := left.eval(item)
			if op == "and" && l == false {
				return false
			}
			if op == "or" && l == true {
				return true
			}
			r := right.eval(item)
			if op == "and" {
				if l == false || r == false {
					return false
				}
				if l == nil || r == nil {
					return nil
				}
				return true
			}
			if l == true || r == true {
				return true
			}
			if l == nil || r == nil {
				return nil
			}
			return false
		}}, nil
	case *UnaryExpr:
		if n.Operator != "not" {
			return collectionValueExpr{}, fmt.Errorf("unsupported unary collection filter operator")
		}
		operand, err := compileCollectionValue(n.Operand, maxIn)
		if err != nil {
			return collectionValueExpr{}, err
		}
		if !collectionKindsCompatible(operand.kind, collectionBool) {
			return collectionValueExpr{}, fmt.Errorf("not requires a Boolean operand")
		}
		return collectionValueExpr{collectionBool, func(item string) interface{} {
			v := operand.eval(item)
			if v == nil {
				return nil
			}
			return v == false
		}}, nil
	case *FunctionCallExpr:
		return compileCollectionStringFunction(n, maxIn)
	default:
		return collectionValueExpr{}, fmt.Errorf("unsupported collection filter expression")
	}
}

func compileCollectionComparison(n *ComparisonExpr, maxIn int) (collectionValueExpr, error) {
	left, err := compileCollectionValue(n.Left, maxIn)
	if err != nil {
		return collectionValueExpr{}, err
	}
	op := n.Operator
	if op == "in" {
		list, ok := n.Right.(*CollectionExpr)
		if !ok || len(list.Values) == 0 {
			return collectionValueExpr{}, fmt.Errorf("in requires a non-empty list")
		}
		if maxIn > 0 && len(list.Values) > maxIn {
			return collectionValueExpr{}, fmt.Errorf("in list exceeds configured limit")
		}
		right := make([]collectionValueExpr, 0, len(list.Values))
		for _, value := range list.Values {
			if _, ok := value.(*LiteralExpr); !ok {
				return collectionValueExpr{}, fmt.Errorf("in list must contain primitive literals")
			}
			expr, err := compileCollectionValue(value, maxIn)
			if err != nil {
				return collectionValueExpr{}, err
			}
			if !collectionKindsCompatible(left.kind, expr.kind) {
				return collectionValueExpr{}, fmt.Errorf("in operands have incompatible types")
			}
			right = append(right, expr)
		}
		return collectionValueExpr{collectionBool, func(item string) interface{} {
			l := left.eval(item)
			for _, r := range right {
				if l == r.eval(item) {
					return true
				}
			}
			return false
		}}, nil
	}
	switch op {
	case "eq", "ne", "gt", "ge", "lt", "le":
	default:
		return collectionValueExpr{}, fmt.Errorf("unsupported comparison %q", op)
	}
	right, err := compileCollectionValue(n.Right, maxIn)
	if err != nil {
		return collectionValueExpr{}, err
	}
	if !collectionKindsCompatible(left.kind, right.kind) {
		return collectionValueExpr{}, fmt.Errorf("comparison operands have incompatible types")
	}
	return collectionValueExpr{collectionBool, func(item string) interface{} {
		return compareCollectionValues(left.eval(item), right.eval(item), op)
	}}, nil
}

func compareCollectionValues(left, right interface{}, op string) bool {
	if op == "eq" {
		return left == right
	}
	if op == "ne" {
		return left != right
	}
	if left == nil || right == nil {
		return left == right && (op == "ge" || op == "le")
	}
	var order int
	switch l := left.(type) {
	case string:
		if r, ok := right.(string); ok {
			order = strings.Compare(l, r)
		} else {
			return false
		}
	case int64:
		if r, ok := right.(int64); ok {
			order = cmp.Compare(l, r)
		} else {
			return false
		}
	case bool:
		if r, ok := right.(bool); ok {
			if l != r {
				if l {
					order = 1
				} else {
					order = -1
				}
			}
		} else {
			return false
		}
	default:
		return false
	}
	switch op {
	case "gt":
		return order > 0
	case "ge":
		return order >= 0
	case "lt":
		return order < 0
	case "le":
		return order <= 0
	default:
		return false
	}
}

func compileCollectionStringFunction(n *FunctionCallExpr, maxIn int) (collectionValueExpr, error) {
	name := strings.ToLower(n.Function)
	arity := 1
	kind := collectionString
	switch name {
	case "tolower", "toupper", "trim":
	case "length":
		kind = collectionInt
	case "concat":
		arity = 2
	case "indexof":
		arity = 2
		kind = collectionInt
	case "contains", "startswith", "endswith":
		arity = 2
		kind = collectionBool
	default:
		return collectionValueExpr{}, fmt.Errorf("unsupported collection filter function %q", name)
	}
	if len(n.Args) != arity {
		return collectionValueExpr{}, fmt.Errorf("%s requires %d arguments", name, arity)
	}
	args := make([]collectionValueExpr, 0, arity)
	for _, arg := range n.Args {
		expr, err := compileCollectionValue(arg, maxIn)
		if err != nil {
			return collectionValueExpr{}, err
		}
		if !collectionKindsCompatible(expr.kind, collectionString) {
			return collectionValueExpr{}, fmt.Errorf("%s requires string arguments", name)
		}
		args = append(args, expr)
	}
	return collectionValueExpr{kind, func(item string) interface{} {
		a := args[0].eval(item)
		if a == nil {
			return nil
		}
		first, ok := a.(string)
		if !ok {
			return nil
		}
		if arity == 1 {
			switch name {
			case "tolower":
				return strings.ToLower(first)
			case "toupper":
				return strings.ToUpper(first)
			case "trim":
				return strings.TrimSpace(first)
			case "length":
				return int64(utf8.RuneCountInString(first))
			}
			return nil
		}
		b := args[1].eval(item)
		if b == nil {
			return nil
		}
		second, ok := b.(string)
		if !ok {
			return nil
		}
		switch name {
		case "concat":
			return first + second
		case "contains":
			return strings.Contains(first, second)
		case "startswith":
			return strings.HasPrefix(first, second)
		case "endswith":
			return strings.HasSuffix(first, second)
		case "indexof":
			i := strings.Index(first, second)
			if i < 0 {
				return int64(-1)
			}
			return int64(utf8.RuneCountInString(first[:i]))
		}
		return nil
	}}, nil
}
