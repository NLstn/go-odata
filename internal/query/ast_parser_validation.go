package query

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// conversionContext holds request-scoped state for AST to FilterExpression conversion.
// This replaces the previous global variable approach to ensure thread-safety
// when multiple requests are processed concurrently.
type conversionContext struct {
	computedAliases map[string]bool
	entityMetadata  *metadata.EntityMetadata
	maxInClauseSize int
	cache           *parserCache // Cache for resolved navigation paths
	caseInsensitive bool
}

// hasComputedAlias checks if an alias is registered as a computed property
func (ctx *conversionContext) hasComputedAlias(alias string) bool {
	if ctx == nil || ctx.computedAliases == nil {
		return false
	}
	return ctx.computedAliases[alias]
}

// propertyExists checks if a property exists, using cache when available
func (ctx *conversionContext) propertyExists(propertyName string) bool {
	if ctx == nil {
		return false
	}
	// If entityMetadata is nil, we can't validate properties
	// This happens for lambda predicates where properties refer to collection element types
	if ctx.entityMetadata == nil {
		return true // Allow properties when metadata is unavailable
	}
	if ctx.cache != nil {
		return ctx.cache.propertyExistsWithCache(propertyName, ctx.entityMetadata)
	}
	return propertyExists(propertyName, ctx.entityMetadata)
}

// ASTToFilterExpressionWithComputed converts an AST to a FilterExpression with computed alias support
func ASTToFilterExpressionWithComputed(node ASTNode, entityMetadata *metadata.EntityMetadata, computedAliases map[string]bool, maxInClauseSize int) (*FilterExpression, error) {
	return ASTToFilterExpressionWithComputedAndMode(node, entityMetadata, computedAliases, maxInClauseSize, true)
}

// ASTToFilterExpressionWithComputedAndMode converts an AST to a FilterExpression with
// computed alias support and explicit expression case-sensitivity mode.
func ASTToFilterExpressionWithComputedAndMode(node ASTNode, entityMetadata *metadata.EntityMetadata, computedAliases map[string]bool, maxInClauseSize int, caseInsensitive bool) (*FilterExpression, error) {
	cache := newParserCache()
	ctx := &conversionContext{
		computedAliases: computedAliases,
		entityMetadata:  entityMetadata,
		maxInClauseSize: maxInClauseSize,
		cache:           cache,
		caseInsensitive: caseInsensitive,
	}
	result, err := astToFilterExpressionWithContext(node, ctx)
	releaseParserCache(cache)
	return result, err
}

// ASTToFilterExpression converts an AST to a FilterExpression
func ASTToFilterExpression(node ASTNode, entityMetadata *metadata.EntityMetadata) (*FilterExpression, error) {
	return ASTToFilterExpressionWithMode(node, entityMetadata, true)
}

// ASTToFilterExpressionWithMode converts an AST to a FilterExpression with explicit
// expression case-sensitivity mode.
func ASTToFilterExpressionWithMode(node ASTNode, entityMetadata *metadata.EntityMetadata, caseInsensitive bool) (*FilterExpression, error) {
	ctx := &conversionContext{
		computedAliases: nil,
		entityMetadata:  entityMetadata,
		caseInsensitive: caseInsensitive,
	}
	return astToFilterExpressionWithContext(node, ctx)
}

// astToFilterExpressionWithContext converts an AST to a FilterExpression using the provided context
func astToFilterExpressionWithContext(node ASTNode, ctx *conversionContext) (*FilterExpression, error) {
	var entityMetadata *metadata.EntityMetadata
	if ctx != nil {
		entityMetadata = ctx.entityMetadata
	}

	switch n := node.(type) {
	case *BinaryExpr:
		return convertBinaryExprWithContext(n, ctx)
	case *UnaryExpr:
		return convertUnaryExprWithContext(n, ctx)
	case *ComparisonExpr:
		return convertComparisonExprWithContext(n, ctx)
	case *FunctionCallExpr:
		return convertFunctionCallExprWithContext(n, entityMetadata, ctx)
	case *LambdaExpr:
		return convertLambdaExprWithContext(n, ctx)
	case *IdentifierExpr:
		// Standalone identifier (e.g., for boolean properties)
		expr := acquireFilterExpression()
		expr.Property = n.Name
		expr.Operator = OpEqual
		expr.Value = true
		return expr, nil
	case *LiteralExpr:
		// Standalone literal
		expr := acquireFilterExpression()
		expr.Value = n.Value
		expr.Operator = OpEqual
		return expr, nil
	case *GroupExpr:
		return astToFilterExpressionWithContext(n.Expr, ctx)
	}

	return nil, errUnsupportedASTNodeType
}

func propertyAllowedInFilter(ctx *conversionContext, property string) bool {
	if ctx == nil {
		return true
	}

	if ctx.propertyExists(property) {
		return true
	}

	// Open types allow dynamic (undeclared) properties in filter expressions
	if ctx.entityMetadata != nil && ctx.entityMetadata.IsOpenType {
		return true
	}

	return isCollectionCountPath(property, ctx.entityMetadata)
}

// convertBinaryExprWithContext converts a binary expression to a filter expression
func convertBinaryExprWithContext(n *BinaryExpr, ctx *conversionContext) (*FilterExpression, error) {
	left, err := astToFilterExpressionWithContext(n.Left, ctx)
	if err != nil {
		return nil, err
	}
	right, err := astToFilterExpressionWithContext(n.Right, ctx)
	if err != nil {
		return nil, err
	}

	// Check if this is a logical operator
	if n.Operator == "and" || n.Operator == "or" {
		expr := acquireFilterExpression()
		expr.Left = left
		expr.Right = right
		expr.Logical = LogicalOperator(n.Operator)
		return expr, nil
	}

	// Arithmetic operators - for now, we'll convert them to a simple expression
	// In a full implementation, this would need more sophisticated handling
	expr := acquireFilterExpression()
	expr.Left = left
	expr.Right = right
	expr.Logical = LogicalOperator(n.Operator) // Store arithmetic operators as logical for now
	return expr, nil
}

// convertUnaryExprWithContext converts a unary expression to a filter expression
func convertUnaryExprWithContext(n *UnaryExpr, ctx *conversionContext) (*FilterExpression, error) {
	if n.Operator == "not" {
		operand, err := astToFilterExpressionWithContext(n.Operand, ctx)
		if err != nil {
			return nil, err
		}
		// Represent NOT as a special filter expression
		operand.IsNot = true
		return operand, nil
	}
	return nil, errUnsupportedUnaryOperator
}

// convertComparisonExprWithContext converts a comparison expression to a filter expression
func convertComparisonExprWithContext(n *ComparisonExpr, ctx *conversionContext) (*FilterExpression, error) {
	// Parentheses do not change whether the right operand is a literal or
	// an identifier. Keep the original AST owned by the caller intact.
	if _, ok := n.Right.(*GroupExpr); ok {
		comparison := *n
		for {
			group, ok := comparison.Right.(*GroupExpr)
			if !ok {
				break
			}
			comparison.Right = group.Expr
		}
		n = &comparison
	}
	var entityMetadata *metadata.EntityMetadata
	if ctx != nil {
		entityMetadata = ctx.entityMetadata
	}

	// Check if left side is a function call
	if funcCall, ok := n.Left.(*FunctionCallExpr); ok {
		// Handle function calls like tolower(Name) eq 'value'
		funcExpr, err := convertFunctionCallExprWithContext(funcCall, entityMetadata, ctx)
		if err != nil {
			return nil, err
		}

		// Get value from right side
		value, err := extractValueFromComparisonWithContext(n.Right, entityMetadata, ctx)
		if err != nil {
			return nil, err
		}

		// Store the function operator and the comparison operator together
		// The property holds the column, the operator holds the function,
		// and we store the comparison operator and value separately
		filterExpr := acquireFilterExpression()
		filterExpr.Property = funcExpr.Property
		filterExpr.Operator = funcExpr.Operator // The function (tolower, length, etc.)
		filterExpr.Value = value

		// Store comparison info for SQL generation
		// We'll use a special marker in the property name to indicate this is a function comparison
		filterExpr.Property = fmt.Sprintf("_func_%s_%s_%s", funcExpr.Operator, funcExpr.Property, n.Operator)
		filterExpr.Operator = FilterOperator(n.Operator)
		filterExpr.ValueType = comparisonOperandType(n.Right)

		// Store the original function info in Left for SQL generation
		filterExpr.Left = funcExpr

		return filterExpr, nil
	}

	// Check if left side is a binary expression (arithmetic operation)
	if binExpr, ok := n.Left.(*BinaryExpr); ok {
		// Handle arithmetic operations like Price mod 2 eq 1
		arithExpr, err := convertBinaryArithmeticExprWithContext(binExpr, ctx)
		if err != nil {
			return nil, err
		}

		// Get value from right side
		value, err := extractValueFromComparisonWithContext(n.Right, entityMetadata, ctx)
		if err != nil {
			return nil, err
		}

		expr := acquireFilterExpression()
		expr.Property = arithExpr.Property
		expr.Operator = FilterOperator(n.Operator)
		expr.Value = value
		expr.ValueType = comparisonOperandType(n.Right)
		expr.Left = arithExpr
		return expr, nil
	}

	// Check if left side is a grouped expression
	if groupExpr, ok := n.Left.(*GroupExpr); ok {
		// Unwrap and re-process
		unwrappedComparison := &ComparisonExpr{
			Left:     groupExpr.Expr,
			Operator: n.Operator,
			Right:    n.Right,
		}
		return convertComparisonExprWithContext(unwrappedComparison, ctx)
	}

	// Handle 'in' operator with collection
	if n.Operator == "in" {
		property, err := extractPropertyFromComparisonWithContext(n.Left, ctx)
		if err != nil {
			return nil, err
		}

		// Right side must be a collection
		collExpr, ok := n.Right.(*CollectionExpr)
		if !ok {
			return nil, errInOperatorRequiresCollection
		}

		// Reject empty in-list: OData 4.01 ABNF requires at least one item
		if len(collExpr.Values) == 0 {
			return nil, errEmptyInList
		}

		// Extract values from collection
		values := make([]interface{}, len(collExpr.Values))
		for i, valueNode := range collExpr.Values {
			if lit, ok := valueNode.(*LiteralExpr); ok {
				values[i] = lit.Value
			} else {
				return nil, errCollectionValuesMustBeLiterals
			}
		}

		// Validate IN clause size if configured
		if ctx != nil && ctx.maxInClauseSize > 0 && len(values) > ctx.maxInClauseSize {
			return nil, fmt.Errorf("IN clause size (%d) exceeds maximum allowed (%d)", len(values), ctx.maxInClauseSize)
		}

		// Validate that all values in the IN collection match the property type (OData v4 spec compliance)
		if entityMetadata != nil {
			for i, val := range values {
				var literalType string
				if lit, ok := collExpr.Values[i].(*LiteralExpr); ok {
					literalType = lit.Type
				}
				if err := validateValueAgainstPropertyType(property, val, literalType, entityMetadata); err != nil {
					return nil, fmt.Errorf("IN clause value at index %d: %w", i, err)
				}
			}
		}

		expr := acquireFilterExpression()
		expr.Property = property
		expr.Operator = OpIn
		expr.Value = values
		return expr, nil
	}

	property, err := extractPropertyFromComparisonWithContext(n.Left, ctx)
	if err != nil {
		return nil, err
	}

	value, err := extractValueFromComparisonWithContext(n.Right, entityMetadata, ctx)
	if err != nil {
		return nil, err
	}

	// Resolve enum value literals to their numeric value. OData 4.01 supports both
	// qualified (Namespace.Type'Member') and unprefixed ('Member') enum literals.
	if enumLit, ok := n.Right.(*LiteralExpr); ok && (enumLit.Type == "enum" || enumLit.Type == "string") {
		if isEnumProperty(property, entityMetadata) {
			strVal, ok := enumLit.Value.(string)
			if !ok {
				return nil, fmt.Errorf("internal error: enum literal has non-string value %T", enumLit.Value)
			}
			resolved, err := resolveEnumMemberName(strVal, property, entityMetadata)
			if err != nil {
				return nil, err
			}
			value = resolved
		}
	}

	// Validate numeric value against numeric property
	// Check for Int64 overflow
	// Per OData v4 spec, numeric literals that overflow the target integer type should be rejected
	if entityMetadata != nil {
		if ident, ok := n.Right.(*IdentifierExpr); ok {
			if err := validatePropertyComparison(property, ident.Name, entityMetadata); err != nil {
				return nil, err
			}
		} else if err := validateValueAgainstPropertyType(property, value, comparisonOperandType(n.Right), entityMetadata); err != nil {
			return nil, err
		}
	}

	expr := acquireFilterExpression()
	expr.Property = property
	expr.Operator = FilterOperator(n.Operator)
	expr.Value = value
	// Preserve the OData type of the right-hand literal so that apply_filter can
	// generate semantically-correct SQL (e.g. numeric seconds comparison for durations).
	expr.ValueType = comparisonOperandType(n.Right)
	return expr, nil
}

// resolveEnumMemberName resolves an OData enum value literal such as
// "Namespace.TypeName'MemberName'" to the int64 value of the named member
// by looking it up in the property's registered enum members.
func resolveEnumMemberName(enumLiteral string, property string, entityMetadata *metadata.EntityMetadata) (int64, error) {
	memberName := enumLiteral
	if start := strings.Index(enumLiteral, "'"); start >= 0 {
		if !strings.HasSuffix(enumLiteral, "'") {
			return 0, fmt.Errorf("invalid enum value literal: %s", enumLiteral)
		}
		memberName = enumLiteral[start+1 : len(enumLiteral)-1]
	}

	if entityMetadata == nil {
		return 0, fmt.Errorf("cannot resolve enum member %q: no entity metadata available", memberName)
	}

	prop := entityMetadata.FindProperty(property)
	if prop == nil {
		return 0, fmt.Errorf("property %q not found in entity metadata", property)
	}

	for _, member := range prop.EnumMembers {
		if strings.EqualFold(member.Name, memberName) {
			return member.Value, nil
		}
	}

	return 0, fmt.Errorf("enum member %q not found for property %q", memberName, property)
}

func isEnumProperty(property string, entityMetadata *metadata.EntityMetadata) bool {
	if entityMetadata == nil {
		return false
	}
	prop := entityMetadata.FindProperty(property)
	return prop != nil && prop.IsEnum
}

// dateTimeLiteralCompatibleEdmTypes maps each OData literal type parsed from a
// dedicated ABNF production (date, time, datetime, duration, guid - as opposed to
// the generic "string"/"number" literal types) to the set of EDM primitive types
// it may be compared against. Unlike the Go-reflect-based checks below, these
// literal types are unambiguous at parse time, so a mismatch here is a genuine
// client error per OData Protocol §11.2.5.1.
var dateTimeLiteralCompatibleEdmTypes = map[string]map[metadata.PrimitiveType]bool{
	"date":     {metadata.PrimitiveTypeDate: true, metadata.PrimitiveTypeDateTimeOffset: true},
	"time":     {metadata.PrimitiveTypeTimeOfDay: true},
	"datetime": {metadata.PrimitiveTypeDateTimeOffset: true},
	"duration": {metadata.PrimitiveTypeDuration: true},
	"guid":     {metadata.PrimitiveTypeGuid: true},
}

// validateValueAgainstPropertyType validates that a filter value is appropriate for the target property type.
// Returns an error if the value would overflow or is incompatible with the property type.
// Property references have a separate type-compatibility check.
func validateValueAgainstPropertyType(property string, value interface{}, literalType string, entityMetadata *metadata.EntityMetadata) error {
	// Get property metadata
	prop := entityMetadata.FindProperty(property)
	if prop == nil {
		// Property might be a navigation path or computed property - skip validation
		return nil
	}

	if compatible, ok := dateTimeLiteralCompatibleEdmTypes[literalType]; ok && prop.EdmType != "" {
		if !compatible[prop.EdmType] {
			return fmt.Errorf("type mismatch: %s literal cannot be compared to property '%s' of type %s", literalType, property, prop.EdmType)
		}
	}

	// Reflection remains a secondary hint for exact Go-width overflow checks.
	propType := prop.Type
	if propType != nil && propType.Kind() == reflect.Ptr {
		propType = propType.Elem()
	}

	// Determine if value is numeric (could be float64 or int64 from parser)
	isNumeric := false
	switch value.(type) {
	case float64, int64, int, int32, uint, uint32, uint64:
		isNumeric = true
	}

	// Validate type compatibility
	if isNumeric {
		// Validate numeric value against numeric property
		// Check for Int64 overflow (only relevant for float64 values)
		if floatVal, isFloat := value.(float64); isFloat && propType != nil {
			if propType.Kind() == reflect.Int64 || propType.Kind() == reflect.Uint64 {
				const maxInt64Plus1 = 9223372036854775808.0 // 2^63
				const minInt64 = -9223372036854775808.0     // -2^63
				if floatVal >= maxInt64Plus1 || floatVal < minInt64 {
					return errNumericLiteralOutOfRange
				}
			}
		}

		// Verify property is numeric (compatible with numeric value)
		switch prop.EdmType {
		case metadata.PrimitiveTypeByte, metadata.PrimitiveTypeSByte,
			metadata.PrimitiveTypeInt16, metadata.PrimitiveTypeInt32, metadata.PrimitiveTypeInt64,
			metadata.PrimitiveTypeSingle, metadata.PrimitiveTypeDouble, metadata.PrimitiveTypeDecimal:
			// All good - numeric value for numeric property
			return nil
		case metadata.PrimitiveTypeString:
			// Type mismatch: numeric value for string property
			return fmt.Errorf("type mismatch: cannot compare numeric value %v to string property '%s'", value, property)
		default:
			// For other types, allow comparison (might be custom comparable types)
			return nil
		}
	} else if strVal, isString := value.(string); isString {

		// Validate string value against string property
		switch prop.EdmType {
		case metadata.PrimitiveTypeString:
			// All good - string value for string property
			return nil
		case metadata.PrimitiveTypeByte, metadata.PrimitiveTypeSByte,
			metadata.PrimitiveTypeInt16, metadata.PrimitiveTypeInt32, metadata.PrimitiveTypeInt64,
			metadata.PrimitiveTypeSingle, metadata.PrimitiveTypeDouble, metadata.PrimitiveTypeDecimal:
			// Type mismatch: string value for numeric property
			return fmt.Errorf("type mismatch: cannot compare string value %q to numeric property '%s'", strVal, property)
		default:
			// For other types, allow comparison (might be custom comparable types)
			return nil
		}
	}

	// For bool, filter expressions, and other types, allow comparison
	return nil
}

// extractPropertyFromComparisonWithContext extracts property name from the left side of a comparison
func extractPropertyFromComparisonWithContext(node ASTNode, ctx *conversionContext) (string, error) {
	if ident, ok := node.(*IdentifierExpr); ok {
		property := ident.Name
		// Validate property exists (either in entity metadata or as a computed alias)
		hasComputedAlias := ctx != nil && ctx.hasComputedAlias(property)
		if ctx != nil && !propertyAllowedInFilter(ctx, property) && !hasComputedAlias {
			return "", fmt.Errorf("property '%s' does not exist", property)
		}
		return property, nil
	}

	if binExpr, ok := node.(*BinaryExpr); ok {
		return extractPropertyFromArithmeticExprWithContext(binExpr, ctx)
	}

	if groupExpr, ok := node.(*GroupExpr); ok {
		// Unwrap grouped expression and try again
		return extractPropertyFromComparisonWithContext(groupExpr.Expr, ctx)
	}

	return "", errLeftSideOfCompMustBeProp
}

// convertBinaryArithmeticExprWithContext converts a binary arithmetic expression to a filter expression
func convertBinaryArithmeticExprWithContext(binExpr *BinaryExpr, ctx *conversionContext) (*FilterExpression, error) {
	// Map operator to FilterOperator
	var op FilterOperator
	switch binExpr.Operator {
	case "add", "+":
		op = OpAdd
	case "sub", "-":
		op = OpSub
	case "mul", "*":
		op = OpMul
	case "div", "/":
		op = OpDiv
	case "divby":
		op = OpDivBy
	case "mod":
		op = OpMod
	default:
		return nil, fmt.Errorf("unsupported arithmetic operator: %s", binExpr.Operator)
	}

	// Unwrap a parenthesized sub-expression on either side, e.g. "(Price div 3) mul 3",
	// so nested arithmetic isn't silently dropped just because it was grouped.
	leftNode := binExpr.Left
	if leftGroup, ok := leftNode.(*GroupExpr); ok {
		leftNode = leftGroup.Expr
	}
	rightNode := binExpr.Right
	if rightGroup, ok := rightNode.(*GroupExpr); ok {
		rightNode = rightGroup.Expr
	}

	// Extract property from left side
	var property string
	var leftExpr *FilterExpression
	if leftIdent, ok := leftNode.(*IdentifierExpr); ok {
		property = leftIdent.Name
		// Validate property exists (either in entity metadata or as a computed alias)
		hasComputedAlias := ctx != nil && ctx.hasComputedAlias(property)
		if ctx != nil && !propertyAllowedInFilter(ctx, property) && !hasComputedAlias {
			return nil, fmt.Errorf("property '%s' does not exist", property)
		}
	} else if leftBinExpr, ok := leftNode.(*BinaryExpr); ok {
		// Nested arithmetic expression - recursively convert it
		leftFilterExpr, err := convertBinaryArithmeticExprWithContext(leftBinExpr, ctx)
		if err != nil {
			return nil, err
		}
		property = ""
		leftExpr = leftFilterExpr
	} else {
		// For other complex cases, use a placeholder
		property = ""
	}

	// Extract value from right side
	var value interface{}
	var rightExpr *FilterExpression
	if rightLit, ok := rightNode.(*LiteralExpr); ok {
		value = rightLit.Value
	} else if rightIdent, ok := rightNode.(*IdentifierExpr); ok {
		value = rightIdent.Name
	} else if rightBinExpr, ok := rightNode.(*BinaryExpr); ok {
		// Nested arithmetic expression on right side - recursively convert it
		// This handles cases like "Price add (10 mul 2)"
		rightFilterExpr, err := convertBinaryArithmeticExprWithContext(rightBinExpr, ctx)
		if err != nil {
			return nil, err
		}
		rightExpr = rightFilterExpr
	} else {
		return nil, errRightSideOfArithMustBeLitPropArith
	}

	expr := acquireFilterExpression()
	expr.Property = property
	expr.Operator = op
	expr.Value = value
	expr.Left = leftExpr
	expr.Right = rightExpr
	return expr, nil
}

// extractPropertyFromArithmeticExprWithContext extracts property from arithmetic expression
func extractPropertyFromArithmeticExprWithContext(binExpr *BinaryExpr, ctx *conversionContext) (string, error) {
	if leftIdent, ok := binExpr.Left.(*IdentifierExpr); ok {
		property := leftIdent.Name
		// Validate property exists (either in entity metadata or as a computed alias)
		hasComputedAlias := ctx != nil && ctx.hasComputedAlias(property)
		if ctx != nil && !propertyAllowedInFilter(ctx, property) && !hasComputedAlias {
			return "", fmt.Errorf("property '%s' does not exist", property)
		}
		return property, nil
	}
	// Complex arithmetic expression - for now, just use a placeholder
	return "arithmetic_expr", nil
}

func comparisonOperandType(node ASTNode) string {
	switch operand := node.(type) {
	case *LiteralExpr:
		return operand.Type
	case *IdentifierExpr:
		return FilterValueProperty
	default:
		return ""
	}
}

func numericComparisonType(t metadata.PrimitiveType) bool {
	switch t {
	case metadata.PrimitiveTypeByte, metadata.PrimitiveTypeSByte, metadata.PrimitiveTypeInt16, metadata.PrimitiveTypeInt32, metadata.PrimitiveTypeInt64, metadata.PrimitiveTypeSingle, metadata.PrimitiveTypeDouble, metadata.PrimitiveTypeDecimal:
		return true
	default:
		return false
	}
}

func validatePropertyComparison(left, right string, meta *metadata.EntityMetadata) error {
	l, _, err := meta.ResolvePropertyPath(left)
	if err != nil && meta.IsSingleEntityNavigationPath(left) {
		_, _, l, _, err = resolveNavigationPropertyPath(left, meta)
	}
	r, _, rightErr := meta.ResolvePropertyPath(right)
	// Computed aliases and collection-count expressions have no source
	// property metadata. Their existing result-expression validation applies.
	if err != nil || rightErr != nil || l == nil || r == nil {
		return nil
	}
	lt, lok := l.EffectivePrimitiveType()
	rt, rok := r.EffectivePrimitiveType()
	if l.IsEnum || r.IsEnum {
		if !l.IsEnum || !r.IsEnum || l.EnumTypeName != r.EnumTypeName {
			return fmt.Errorf("incompatible property comparison: %q and %q", left, right)
		}
		return nil
	}
	if lok && rok && lt != rt && (!numericComparisonType(lt) || !numericComparisonType(rt)) {
		return fmt.Errorf("type mismatch: cannot compare properties %q (%s) and %q (%s)", left, lt, right, rt)
	}
	return nil
}

// extractValueFromComparisonWithContext extracts value from the right side of a comparison with context
func extractValueFromComparisonWithContext(node ASTNode, entityMetadata *metadata.EntityMetadata, ctx *conversionContext) (interface{}, error) {
	if lit, ok := node.(*LiteralExpr); ok {
		return lit.Value, nil
	}
	if ident, ok := node.(*IdentifierExpr); ok {
		if ctx != nil && ctx.hasComputedAlias(ident.Name) {
			return ident.Name, nil
		}
		if entityMetadata != nil {
			// A right-hand path through another entity requires its own
			// authorized join. Do not silently interpret or fetch it.
			if entityMetadata.IsSingleEntityNavigationPath(ident.Name) {
				return nil, fmt.Errorf("right-hand navigation property paths are not supported")
			}
			prop, _, err := entityMetadata.ResolvePropertyPath(ident.Name)
			if err != nil || prop == nil {
				return nil, fmt.Errorf("property '%s' does not exist", ident.Name)
			}
			if prop.IsNavigationProp || prop.IsComplexType || prop.IsStringCollection || prop.IsStream || prop.ColumnName == "" {
				return nil, fmt.Errorf("right-hand property '%s' is not a scalar structural property", ident.Name)
			}
		}
		return ident.Name, nil
	}
	// Support function calls on the right side (e.g., tolower(Name) eq tolower(Name))
	if funcCall, ok := node.(*FunctionCallExpr); ok {
		// Convert the FunctionCallExpr to FilterExpression to avoid storing AST nodes
		funcExpr, err := convertFunctionCallExprWithContext(funcCall, entityMetadata, ctx)
		if err != nil {
			return nil, err
		}
		// Return the FilterExpression instead of the AST node
		return funcExpr, nil
	}
	return nil, errRightSideOfCompMustBeLitPropFunc
}
