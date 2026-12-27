package query

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// ComplexSelectOption describes a property-local computation on an already
// authorized, materialized single complex value. Select contains the wire
// members; an empty selection means the whole value.
type ComplexSelectOption struct {
	Property     string
	Select       []string
	Expressions  []ComplexSelectExpression
	IncludeValue bool
	int64Members map[string]bool
}

// IsInt64Member identifies declared Int64 properties of the complex value.
func (o ComplexSelectOption) IsInt64Member(name string) bool { return o.int64Members[name] }

// ComplexSelectExpression holds a validated typed expression. Its evaluator
// does not retain parser-pool objects or access the database.
type ComplexSelectExpression struct {
	Alias string
	Type  metadata.PrimitiveType
	eval  func(map[string]interface{}) (interface{}, bool, error)
}

// Evaluate reports present=false for an unavailable operand (e.g. redacted
// by an application hook). A present nil operand propagates a null result.
func (e ComplexSelectExpression) Evaluate(values map[string]interface{}) (interface{}, bool, error) {
	if e.eval == nil {
		return nil, false, fmt.Errorf("uncompiled complex compute expression")
	}
	return e.eval(values)
}

type complexValueExpr struct {
	kind metadata.PrimitiveType
	eval func(map[string]interface{}) (interface{}, bool, error)
}

func parseComplexComputeSelect(part string, prop *metadata.PropertyMetadata, caseInsensitive bool) (ComplexSelectOption, bool, error) {
	result := ComplexSelectOption{Property: prop.JsonName}
	if !caseInsensitive || !strings.Contains(strings.ToLower(part), "compute") {
		return result, false, nil
	}
	open := strings.IndexByte(part, '(')
	parts, err := splitExpandOptionsParts(part[open+1 : len(part)-1])
	if err != nil {
		return result, false, err
	}
	var compute, selection string
	seenCompute, seenSelect := false, false
	// Only own items containing $compute; other complex selections retain
	// the existing parser and its nested-path validation.
	for _, raw := range parts {
		key, _, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok {
			continue
		}
		if normalizeQueryOptionKey(strings.TrimSpace(key)) == "$compute" {
			seenCompute = true
			break
		}
	}
	if !seenCompute {
		return result, false, nil
	}
	result.int64Members = make(map[string]bool)
	for _, field := range prop.ComplexTypeFields {
		if field.JsonName == "-" || field.IsEnum || field.IsNavigationProp || field.IsComplexType {
			continue
		}
		if kind, err := metadata.PrimitiveTypeFromGoType(field.Type); err == nil && kind == metadata.PrimitiveTypeInt64 {
			result.int64Members[field.JsonName] = true
		}
	}
	seenCompute = false
	for _, raw := range parts {
		key, value, ok := strings.Cut(strings.TrimSpace(raw), "=")
		if !ok {
			return result, true, fmt.Errorf("invalid complex select option")
		}
		switch normalizeQueryOptionKey(strings.TrimSpace(key)) {
		case "$compute":
			if seenCompute {
				return result, true, fmt.Errorf("duplicate nested $compute")
			}
			seenCompute = true
			compute = strings.TrimSpace(value)
		case "$select":
			if seenSelect {
				return result, true, fmt.Errorf("duplicate nested $select")
			}
			seenSelect = true
			selection = strings.TrimSpace(value)
		default:
			return result, true, fmt.Errorf("unsupported option for complex compute")
		}
	}
	expressions, err := splitWithDelimiter(compute, ',')
	if err != nil {
		return result, true, err
	}
	aliases := make(map[string]bool)
	for _, raw := range expressions {
		raw = strings.TrimSpace(raw)
		idx := strings.LastIndex(strings.ToLower(raw), " as ")
		if idx < 0 {
			return result, true, fmt.Errorf("compute expression requires an alias")
		}
		alias := strings.TrimSpace(raw[idx+4:])
		if !validComplexComputeAlias(alias) || prop.FindComplexField(alias) != nil || aliases[alias] {
			return result, true, fmt.Errorf("invalid or duplicate complex compute alias %q", alias)
		}
		expr, err := compileComplexCompute(strings.TrimSpace(raw[:idx]), prop)
		if err != nil {
			return result, true, err
		}
		aliases[alias] = true
		result.Expressions = append(result.Expressions, ComplexSelectExpression{alias, expr.kind, expr.eval})
	}
	if len(result.Expressions) == 0 {
		return result, true, fmt.Errorf("empty nested $compute")
	}
	if seenSelect {
		if selection == "" {
			return result, true, fmt.Errorf("empty nested $select")
		}
		for _, name := range strings.Split(selection, ",") {
			name = strings.TrimSpace(name)
			if name != "*" && !aliases[name] {
				field := prop.FindComplexField(name)
				if field == nil || field.JsonName == "-" || field.IsNavigationProp {
					return result, true, fmt.Errorf("unknown or unsupported complex select member %q", name)
				}
				name = field.JsonName
			}
			if !slices.Contains(result.Select, name) {
				result.Select = append(result.Select, name)
			}
		}
	}
	return result, true, nil
}

func validComplexComputeAlias(name string) bool {
	// Keep the initial implementation to simple OData identifiers.
	if len(name) == 0 {
		return false
	}
	for i, c := range name {
		if c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

func compileComplexCompute(raw string, prop *metadata.PropertyMetadata) (complexValueExpr, error) {
	tokenizer := AcquireTokenizerWithMode(raw, true)
	defer ReleaseTokenizer(tokenizer)
	tokens, err := tokenizer.TokenizeAll()
	if err != nil {
		return complexValueExpr{}, err
	}
	ast, err := NewASTParser(tokens).Parse()
	if err != nil {
		return complexValueExpr{}, err
	}
	defer ReleaseASTNode(ast)
	return compileComplexValue(ast, prop)
}

func compileComplexValue(node ASTNode, prop *metadata.PropertyMetadata) (complexValueExpr, error) {
	switch n := node.(type) {
	case *GroupExpr:
		return compileComplexValue(n.Expr, prop)
	case *IdentifierExpr:
		field := prop.FindComplexField(n.Name)
		if field == nil || field.JsonName == "-" || field.IsNavigationProp || field.IsComplexType || field.IsEnum {
			return complexValueExpr{}, fmt.Errorf("unknown or unsupported complex compute member %q", n.Name)
		}
		kind, err := metadata.PrimitiveTypeFromGoType(field.Type)
		if err != nil {
			return complexValueExpr{}, err
		}
		if kind != metadata.PrimitiveTypeDouble && kind != metadata.PrimitiveTypeInt64 && kind != metadata.PrimitiveTypeString {
			return complexValueExpr{}, fmt.Errorf("unsupported complex compute type %s", kind)
		}
		name := field.JsonName
		return complexValueExpr{kind, func(values map[string]interface{}) (interface{}, bool, error) {
			v, found := values[name]
			if !found || v == nil {
				return nil, found, nil
			}
			switch kind {
			case metadata.PrimitiveTypeDouble:
				if number, ok := v.(json.Number); ok {
					f, err := number.Float64()
					if err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
						return f, true, nil
					}
				}
			case metadata.PrimitiveTypeInt64:
				if number, ok := v.(json.Number); ok {
					i, err := number.Int64()
					if err == nil {
						return i, true, nil
					}
				}
				if s, ok := v.(string); ok {
					i, err := strconv.ParseInt(s, 10, 64)
					if err == nil {
						return i, true, nil
					}
				}
			case metadata.PrimitiveTypeString:
				if s, ok := v.(string); ok {
					return s, true, nil
				}
			}
			return nil, false, fmt.Errorf("invalid materialized complex operand %q", name)
		}}, nil
	case *LiteralExpr:
		// Integral literals in the Int32 range can be promoted to the
		// other declared numeric operand's type. Reject ambiguous literal
		// types rather than silently changing Decimal/Single precision.
		if v, ok := n.Value.(int64); n.Type == "number" && ok && v >= math.MinInt32 && v <= math.MaxInt32 {
			return complexValueExpr{metadata.PrimitiveTypeInt32, func(map[string]interface{}) (interface{}, bool, error) { return v, true, nil }}, nil
		}
		if v, ok := n.Value.(string); n.Type == "string" && ok {
			return complexValueExpr{metadata.PrimitiveTypeString, func(map[string]interface{}) (interface{}, bool, error) { return v, true, nil }}, nil
		}
	case *BinaryExpr:
		op := n.Operator
		if op != "add" && op != "sub" && op != "mul" {
			break
		}
		left, err := compileComplexValue(n.Left, prop)
		if err != nil {
			return complexValueExpr{}, err
		}
		right, err := compileComplexValue(n.Right, prop)
		if err != nil {
			return complexValueExpr{}, err
		}
		kind, ok := promoteComplexNumbers(left.kind, right.kind)
		if !ok {
			return complexValueExpr{}, fmt.Errorf("complex arithmetic requires numeric operands")
		}
		return complexValueExpr{kind, func(values map[string]interface{}) (interface{}, bool, error) {
			l, lp, err := left.eval(values)
			if err != nil || !lp {
				return nil, lp, err
			}
			r, rp, err := right.eval(values)
			if err != nil || !rp {
				return nil, rp, err
			}
			if l == nil || r == nil {
				return nil, true, nil
			}
			if kind == metadata.PrimitiveTypeDouble {
				toDouble := func(v interface{}) (float64, bool) {
					switch x := v.(type) {
					case float64:
						return x, true
					case int64:
						return float64(x), true
					default:
						return 0, false
					}
				}
				a, aok := toDouble(l)
				b, bok := toDouble(r)
				if !aok || !bok {
					return nil, false, fmt.Errorf("invalid numeric operand")
				}
				var v float64
				switch op {
				case "add":
					v = a + b
				case "sub":
					v = a - b
				case "mul":
					v = a * b
				}
				if math.IsInf(v, 0) || math.IsNaN(v) {
					return nil, false, fmt.Errorf("non-finite complex compute result")
				}
				return v, true, nil
			}
			li, lok := l.(int64)
			ri, rok := r.(int64)
			if !lok || !rok {
				return nil, false, fmt.Errorf("invalid integer operand")
			}
			var a, b big.Int
			a.SetInt64(li)
			b.SetInt64(ri)
			switch op {
			case "add":
				a.Add(&a, &b)
			case "sub":
				a.Sub(&a, &b)
			case "mul":
				a.Mul(&a, &b)
			}
			if !a.IsInt64() || kind == metadata.PrimitiveTypeInt32 && (a.Int64() < math.MinInt32 || a.Int64() > math.MaxInt32) {
				return nil, false, fmt.Errorf("complex compute integer overflow")
			}
			return a.Int64(), true, nil
		}}, nil
	}
	return complexValueExpr{}, fmt.Errorf("unsupported complex compute expression")
}

func promoteComplexNumbers(a, b metadata.PrimitiveType) (metadata.PrimitiveType, bool) {
	numeric := func(k metadata.PrimitiveType) bool {
		return k == metadata.PrimitiveTypeInt32 || k == metadata.PrimitiveTypeInt64 || k == metadata.PrimitiveTypeDouble
	}
	if !numeric(a) || !numeric(b) {
		return "", false
	}
	if a == metadata.PrimitiveTypeDouble || b == metadata.PrimitiveTypeDouble {
		return metadata.PrimitiveTypeDouble, true
	}
	if a == metadata.PrimitiveTypeInt64 || b == metadata.PrimitiveTypeInt64 {
		return metadata.PrimitiveTypeInt64, true
	}
	return metadata.PrimitiveTypeInt32, true
}
