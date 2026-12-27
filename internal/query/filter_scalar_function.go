package query

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm"
)

// FilterPropertyOperand distinguishes a parsed property reference from a
// string literal inside a canonical function's arguments.
type FilterPropertyOperand string

type scalarFilterOperand struct {
	sql         string
	args        []interface{}
	nullable    bool
	boolean     bool
	literalNull bool
	literal     bool
}

func scalarLiteral(value interface{}, boolean bool) scalarFilterOperand {
	if value == nil {
		return scalarFilterOperand{sql: "NULL", nullable: true, literalNull: true, literal: true}
	}
	if boolean {
		if v, ok := value.(bool); ok {
			if v {
				value = 1
			} else {
				value = 0
			}
		}
	}
	return scalarFilterOperand{sql: "?", args: []interface{}{value}, literal: true}
}

// compareFilterScalars preserves argument order even when null guards need
// to evaluate an expression more than once.
func compareFilterScalars(op FilterOperator, left, right scalarFilterOperand) (string, []interface{}) {
	if left.sql == "" || right.sql == "" {
		return "1 = 0", nil
	}
	if right.literalNull || left.literalNull {
		other := left
		if left.literalNull {
			other = right
		}
		if other.literal {
			matches := false
			switch op {
			case OpEqual, OpGreaterThanOrEqual, OpLessThanOrEqual:
				matches = other.literalNull
			case OpNotEqual:
				matches = !other.literalNull
			}
			if matches {
				return "1 = 1", nil
			}
			return "1 = 0", nil
		}
		switch op {
		case OpEqual, OpGreaterThanOrEqual, OpLessThanOrEqual:
			return other.sql + " IS NULL", other.args
		case OpNotEqual:
			return other.sql + " IS NOT NULL", other.args
		case OpGreaterThan, OpLessThan:
			return "1 = 0", nil
		}
		return "1 = 0", nil
	}
	if op == OpNotEqual && (left.nullable || right.nullable) {
		sql, args := compareFilterScalars(OpEqual, left, right)
		return "NOT (" + sql + ")", args
	}
	comparison := buildTwoOperandComparisonSQL(op, left.sql, right.sql)
	if comparison == "" {
		return "1 = 0", nil
	}
	if !left.nullable && !right.nullable {
		return comparison, slices.Concat(left.args, right.args)
	}
	var guards []string
	var args []interface{}
	if left.nullable {
		guards = append(guards, left.sql+" IS NOT NULL")
		args = append(args, left.args...)
	}
	if right.nullable {
		guards = append(guards, right.sql+" IS NOT NULL")
		args = append(args, right.args...)
	}
	sql := "(" + strings.Join(guards, " AND ") + " AND " + comparison + ")"
	args = append(args, left.args...)
	args = append(args, right.args...)
	if left.nullable && right.nullable && (op == OpEqual || op == OpGreaterThanOrEqual || op == OpLessThanOrEqual) {
		sql = fmt.Sprintf("(%s OR (%s IS NULL AND %s IS NULL))", sql, left.sql, right.sql)
		args = append(args, left.args...)
		args = append(args, right.args...)
	}
	return sql, args
}

func scalarFunctionColumn(db *gorm.DB, dialect, property string, meta *metadata.EntityMetadata, qualifier string) string {
	if qualifier != "" {
		return quoteIdent(dialect, qualifier) + "." + quoteIdent(dialect, GetColumnName(property, meta))
	}
	return getFilterColumnName(db, dialect, property, meta)
}

func buildScalarFunction(db *gorm.DB, dialect string, expr *FilterExpression, meta *metadata.EntityMetadata, qualifier string) scalarFilterOperand {
	if expr == nil {
		return scalarFilterOperand{}
	}
	column := scalarFunctionColumn(db, dialect, expr.Property, meta, qualifier)
	nullable := comparisonMayBeNull(meta, expr.Property)
	if expr.Operator == OpConcat {
		return buildScalarConcat(db, dialect, expr, meta, qualifier)
	}
	if isLikeMatchFunction(string(expr.Operator)) {
		if expr.Value == nil {
			return scalarFilterOperand{sql: "NULL", nullable: true, boolean: true, literalNull: true, literal: true}
		}
		input := scalarFilterOperand{sql: column, nullable: nullable}
		if expr.Left != nil {
			input = buildScalarFunction(db, dialect, expr.Left, meta, qualifier)
		}
		if input.sql == "" {
			return scalarFilterOperand{}
		}
		pred, pa := buildLikeComparison(dialect, input.sql, expr.Value, expr.Operator != OpStartsWith, expr.Operator != OpEndsWith)
		args := slices.Concat(input.args, pa)
		if !input.nullable {
			return scalarFilterOperand{sql: "CASE WHEN " + pred + " THEN 1 ELSE 0 END", args: args, boolean: true}
		}
		return scalarFilterOperand{sql: "CASE WHEN " + pred + " THEN 1 WHEN NOT (" + pred + ") THEN 0 ELSE NULL END", args: slices.Concat(args, args), nullable: true, boolean: true}
	}
	if isArithmeticFilterOperator(expr.Operator) {
		sql, args := buildComputeExpressionSQLWithArgs(dialect, expr, meta)
		// Division can yield null even when its operands are non-null.
		if (expr.Operator == OpDiv || expr.Operator == OpDivBy || expr.Operator == OpMod) && !knownNonzeroDivisor(expr) {
			nullable = true
		}
		return scalarFilterOperand{sql: sql, args: args, nullable: nullable}
	}
	if expr.Operator == OpCast && expr.Property == "" {
		value, ok := expr.Value.(castLiteralValue)
		if !ok {
			return scalarFilterOperand{}
		}
		sql, args := buildCastLiteralSQL(dialect, value)
		return scalarFilterOperand{sql: sql, args: args}
	}
	sql, args := buildFunctionSQL(dialect, expr.Operator, column, expr.Value)
	if expr.Operator == OpIsOf {
		nullable = false
	}
	return scalarFilterOperand{sql: sql, args: args, nullable: nullable, boolean: expr.Operator == OpIsOf}
}

func buildScalarConcat(db *gorm.DB, dialect string, expr *FilterExpression, meta *metadata.EntityMetadata, qualifier string) scalarFilterOperand {
	values, ok := expr.Value.([]interface{})
	if !ok || len(values) != 2 {
		values = []interface{}{FilterPropertyOperand(expr.Property), expr.Value}
	}
	compile := func(value interface{}) scalarFilterOperand {
		switch arg := value.(type) {
		case FilterPropertyOperand:
			name := string(arg)
			if meta != nil && !propertyExists(name, meta) {
				return scalarFilterOperand{}
			}
			return scalarFilterOperand{sql: scalarFunctionColumn(db, dialect, name, meta, qualifier), nullable: comparisonMayBeNull(meta, name)}
		case *FilterExpression:
			return buildScalarFunction(db, dialect, arg, meta, qualifier)
		default:
			return scalarLiteral(arg, false)
		}
	}
	left, right := compile(values[0]), compile(values[1])
	if left.sql == "" || right.sql == "" {
		return scalarFilterOperand{}
	}
	if left.literalNull || right.literalNull {
		return scalarFilterOperand{sql: "NULL", nullable: true, literalNull: true, literal: true}
	}
	args := slices.Concat(left.args, right.args)
	nullable := left.nullable || right.nullable
	if dialect == "postgres" {
		return scalarFilterOperand{sql: fmt.Sprintf("(%s || %s)", left.sql, right.sql), args: args, nullable: nullable}
	}
	sql := fmt.Sprintf("CONCAT(%s, %s)", left.sql, right.sql)
	// SQL Server and SQLite CONCAT turn null into an empty string. OData
	// requires null propagation; preserve ordinary CONCAT for non-null inputs.
	if nullable && (dialect == "sqlserver" || dialect == "mssql" || dialect == "sqlite") {
		guards := []string{}
		var guardArgs []interface{}
		if left.nullable {
			guards = append(guards, left.sql+" IS NULL")
			guardArgs = append(guardArgs, left.args...)
		}
		if right.nullable {
			guards = append(guards, right.sql+" IS NULL")
			guardArgs = append(guardArgs, right.args...)
		}
		sql = "CASE WHEN " + strings.Join(guards, " OR ") + " THEN NULL ELSE " + sql + " END"
		args = slices.Concat(guardArgs, args)
	}
	return scalarFilterOperand{sql: sql, args: args, nullable: nullable}
}

func knownNonzeroDivisor(expr *FilterExpression) bool {
	if expr.Right != nil {
		return false
	}
	switch n := expr.Value.(type) {
	case int:
		return n != 0
	case int32:
		return n != 0
	case int64:
		return n != 0
	case float32:
		return n != 0
	case float64:
		return n != 0
	default:
		return false
	}
}
