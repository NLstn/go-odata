package query

import (
	"fmt"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// comparisonMayBeNull follows declared nullability, including nullable complex
// ancestors and outer-joined navigation paths. Computed operands have unknown
// nullability. An ordinary non-null property keeps its simple indexed predicate.
func comparisonMayBeNull(meta *metadata.EntityMetadata, path string) bool {
	if meta == nil {
		return false
	}
	segments := strings.Split(path, "/")
	prop := meta.FindProperty(segments[0])
	for i, segment := range segments {
		if i > 0 {
			prop = prop.FindComplexField(segment)
		}
		if prop == nil || prop.IsNavigationProp || prop.IsComputed {
			return true
		}
		if !prop.IsKey && (prop.Nullable == nil || *prop.Nullable) {
			return true
		}
	}
	return false
}

// buildClientLiteralComparison implements the OData comparison rules, rather
// than SQL's UNKNOWN result when a comparison operand is NULL. Do not use
// this for the separately compiled application authorization source predicate:
// its existing database semantics are intentionally unchanged.
func buildClientLiteralComparison(dialect string, op FilterOperator, column string, value interface{}, meta *metadata.EntityMetadata, nullable bool) (string, []interface{}) {
	if op == OpIn {
		if values, ok := value.([]interface{}); ok {
			return buildClientInComparison(dialect, column, values, meta, nullable)
		}
	}
	if value == nil {
		switch op {
		case OpGreaterThan, OpLessThan:
			return "1 = 0", nil
		case OpGreaterThanOrEqual, OpLessThanOrEqual:
			return column + " IS NULL", nil
		}
	}
	if (dialect == "sqlserver" || dialect == "mssql") && isNonFiniteNumber(value) && op == OpNotEqual && nullable {
		// A finite SQL Server value or null is unequal to a non-finite number.
		return "1 = 1", nil
	}
	sql, args := buildStandardComparison(dialect, op, column, value, meta)
	if !nullable || value == nil || sql == "" || len(args) == 0 {
		return sql, args
	}
	switch op {
	case OpEqual, OpGreaterThan, OpGreaterThanOrEqual, OpLessThan, OpLessThanOrEqual:
		return fmt.Sprintf("(%s IS NOT NULL AND %s)", column, sql), args
	case OpNotEqual:
		return fmt.Sprintf("(%s IS NULL OR %s)", column, sql), args
	default:
		return sql, args
	}
}

func buildClientInComparison(dialect, column string, values []interface{}, meta *metadata.EntityMetadata, nullable bool) (string, []interface{}) {
	nonNull := make([]interface{}, 0, len(values))
	hasNull := false
	for _, value := range values {
		if value == nil {
			hasNull = true
		} else {
			nonNull = append(nonNull, value)
		}
	}
	if len(nonNull) == 0 {
		if hasNull {
			return column + " IS NULL", nil
		}
		return "1 = 0", nil
	}
	sql, args := buildStandardComparison(dialect, OpIn, column, nonNull, meta)
	if hasNull {
		return fmt.Sprintf("(%s IS NULL OR %s)", column, sql), args
	}
	if nullable {
		return fmt.Sprintf("(%s IS NOT NULL AND %s)", column, sql), args
	}
	return sql, args
}

// buildNullAwareReferenceComparison compares two scalar column expressions.
// Non-strict ordering includes the both-null case; strict ordering does not.
// All six comparisons return a Boolean even when either operand is null.
func buildNullAwareReferenceComparison(op FilterOperator, left, right string, leftNullable, rightNullable bool) string {
	sql := buildTwoOperandComparisonSQL(op, left, right)
	if sql == "" || (!leftNullable && !rightNullable) {
		return sql
	}
	if op == OpNotEqual {
		return "NOT (" + buildNullAwareReferenceComparison(OpEqual, left, right, leftNullable, rightNullable) + ")"
	}
	guards := make([]string, 0, 2)
	if leftNullable {
		guards = append(guards, left+" IS NOT NULL")
	}
	if rightNullable {
		guards = append(guards, right+" IS NOT NULL")
	}
	sql = "(" + strings.Join(guards, " AND ") + " AND " + sql + ")"
	if leftNullable && rightNullable && (op == OpEqual || op == OpGreaterThanOrEqual || op == OpLessThanOrEqual) {
		sql = fmt.Sprintf("(%s OR (%s IS NULL AND %s IS NULL))", sql, left, right)
	}
	return sql
}
