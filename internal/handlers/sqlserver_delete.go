package handlers

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// sqlServerDeleteWhere rewrites GORM's generated composite-key IN predicates
// on this delete statement only. SQL Server supports conjunctions of scalar
// comparisons, but not row-value IN. Keeping the model destination intact
// preserves GORM's callbacks, soft-delete behavior and existing conditions.
type sqlServerDeleteWhere struct{}

func (sqlServerDeleteWhere) Build(clause.Builder) {}

func (sqlServerDeleteWhere) ModifyStatement(stmt *gorm.Statement) {
	c := stmt.Clauses["WHERE"]
	previous := c.Builder
	c.Builder = func(c clause.Clause, builder clause.Builder) {
		if where, ok := c.Expression.(clause.Where); ok {
			exprs := append([]clause.Expression(nil), where.Exprs...)
			for i, expr := range exprs {
				in, ok := expr.(clause.IN)
				if !ok {
					continue
				}
				columns, ok := in.Column.([]clause.Column)
				if !ok {
					continue
				}
				if len(columns) == 0 || len(in.Values) == 0 {
					builder.AddError(fmt.Errorf("empty composite delete predicate")) //nolint:errcheck // GORM records the error on the statement.
					return
				}
				rows := make([]clause.Expression, 0, len(in.Values))
				for _, value := range in.Values {
					values, ok := value.([]interface{})
					if !ok || len(values) != len(columns) {
						builder.AddError(fmt.Errorf("invalid composite delete predicate")) //nolint:errcheck // GORM records the error on the statement.
						return
					}
					conditions := make([]clause.Expression, len(columns))
					for j, column := range columns {
						conditions[j] = clause.Eq{Column: column, Value: values[j]}
					}
					rows = append(rows, clause.And(conditions...))
				}
				if len(rows) == 1 {
					exprs[i] = rows[0]
				} else {
					exprs[i] = clause.Or(rows...)
				}
			}
			c.Expression = clause.Where{Exprs: exprs}
		}
		c.Builder = previous
		c.Build(builder)
	}
	stmt.Clauses["WHERE"] = c
}
