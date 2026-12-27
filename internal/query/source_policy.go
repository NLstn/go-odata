package query

import (
	"fmt"
	"slices"

	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm"
)

// SourcePolicyScope binds a mandatory predicate to source columns, before any
// computed alias, grouping, or paging is introduced. Only expressions that can
// be compiled unambiguously here are accepted.
func SourcePolicyScope(db *gorm.DB, filter *FilterExpression, meta *metadata.EntityMetadata) (func(*gorm.DB) *gorm.DB, error) {
	if filter == nil {
		return nil, nil
	}
	sql, args, err := sourcePredicate(getDatabaseDialect(db), filter, meta, "")
	if err != nil {
		return nil, err
	}
	return func(db *gorm.DB) *gorm.DB {
		return db.Where("("+sql+")", args...)
	}, nil
}

type compiledSourcePolicy struct {
	sql  string
	args []interface{}
}

// PrepareSourcePolicyFilter validates the policy against the source model and
// binds its values as literals. Keep the original expression for read hooks,
// but use the compiled predicate when querying the source.
func PrepareSourcePolicyFilter(db *gorm.DB, filter *FilterExpression, meta *metadata.EntityMetadata) (*FilterExpression, error) {
	if filter == nil {
		return nil, nil
	}
	if db == nil || meta == nil {
		return nil, fmt.Errorf("authorization source requires a database and entity metadata")
	}
	dialect := getDatabaseDialect(db)
	table := queryRootTable(db.Session(&gorm.Session{NewDB: true}), meta)
	sql, args, err := sourcePredicate(dialect, filter, meta, table)
	if err != nil {
		return nil, err
	}
	result := *filter
	result.sourcePolicy = &compiledSourcePolicy{sql: "(" + sql + ")", args: slices.Clone(args)}
	return &result, nil
}

// HasCompiledSourcePolicy reports whether this node has database-specific
// policy semantics that an in-memory evaluator must not reinterpret.
func (f *FilterExpression) HasCompiledSourcePolicy() bool {
	return f != nil && f.sourcePolicy != nil
}

func sourcePredicate(dialect string, f *FilterExpression, meta *metadata.EntityMetadata, table string) (string, []interface{}, error) {
	if f == nil {
		return "", nil, fmt.Errorf("incomplete authorization source predicate")
	}
	if f.IsNot {
		expr := *f
		expr.IsNot = false
		sql, args, err := sourcePredicate(dialect, &expr, meta, table)
		return "NOT (" + sql + ")", args, err
	}
	if f.Logical != "" {
		if f.Logical != LogicalAnd && f.Logical != LogicalOr {
			return "", nil, fmt.Errorf("unsupported logical authorization predicate")
		}
		left, lhs, err := sourcePredicate(dialect, f.Left, meta, table)
		if err != nil {
			return "", nil, err
		}
		right, rhs, err := sourcePredicate(dialect, f.Right, meta, table)
		if err != nil {
			return "", nil, err
		}
		op := " AND "
		if f.Logical == LogicalOr {
			op = " OR "
		}
		return "(" + left + ")" + op + "(" + right + ")", slices.Concat(lhs, rhs), nil
	}
	if f.Left != nil || f.Right != nil || f.ValueType == "duration" || f.ValueType == FilterValueProperty {
		return "", nil, fmt.Errorf("unsupported authorization source expression")
	}
	if f.Property == "" && f.Operator == "" {
		if b, ok := f.Value.(bool); ok {
			if b {
				return "1 = 1", nil, nil
			}
			return "1 = 0", nil, nil
		}
	}
	prop := meta.FindStructuralProperty(f.Property)
	if prop == nil || prop.IsComputed || prop.IsStream || prop.ColumnName == "" {
		return "", nil, fmt.Errorf("authorization source filter requires a stored property")
	}
	switch f.Operator {
	case OpEqual, OpNotEqual, OpGreaterThan, OpGreaterThanOrEqual, OpLessThan, OpLessThanOrEqual, OpIn, OpContains, OpStartsWith, OpEndsWith, OpHas:
	default:
		return "", nil, fmt.Errorf("unsupported authorization source operator")
	}
	// The application supplies literal values, not identifiers or computed aliases.
	column := getQuotedColumnName(dialect, f.Property, meta)
	if table != "" {
		column = quoteTableName(dialect, table) + "." + quoteIdent(dialect, prop.ColumnName)
	}
	sql, args := buildStandardComparison(dialect, f.Operator, column, f.Value, nil)
	if sql == "" {
		return "", nil, fmt.Errorf("could not compile authorization source predicate")
	}
	return sql, args, nil
}
