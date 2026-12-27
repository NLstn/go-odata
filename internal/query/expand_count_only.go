package query

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm"
)

// For a count-only expansion, the ordinary related-row query and authorization
// predicates are retained, but a grouped count is sufficient for direct
// relationships. An empty non-nil navigation slice records presence without
// retrieving entity bodies; its count lives only in the current request.
func loadCountOnlyExpand(db *gorm.DB, parents []reflect.Value, nav *metadata.PropertyMetadata, opt *ExpandOption, parentMD *metadata.EntityMetadata) error {
	if nav == nil || !nav.NavigationIsArray {
		return fmt.Errorf("count-only expansion requires a collection navigation")
	}
	target, err := resolveExpandTarget(parentMD, nav, opt.NavigationProperty)
	if err != nil {
		return err
	}
	state := ExpandedCountsFromContext(db.Statement.Context)
	record := func(parent reflect.Value, n int) error {
		if !parent.IsValid() || parent.Kind() != reflect.Struct {
			return fmt.Errorf("invalid count-only expansion parent")
		}
		name := nav.FieldName
		if name == "" {
			name = nav.Name
		}
		field := parent.FieldByName(name)
		if !field.IsValid() || field.Kind() != reflect.Slice || !field.CanSet() {
			return fmt.Errorf("unavailable count-only navigation field %q", name)
		}
		empty := reflect.MakeSlice(field.Type(), 0, 0)
		field.Set(empty)
		state.record(opt, parent, empty, parentMD, target, n)
		return nil
	}
	if nav.IsManyToMany {
		// GORM owns the join-table schema (including custom/self-referencing
		// columns and soft-delete predicates). Count within each actual association.
		for _, p := range parents {
			parent := dereferenceValue(p)
			if !parent.IsValid() || !parent.CanAddr() {
				continue
			}
			tx := db.Session(&gorm.Session{NewDB: true}).Model(parent.Addr().Interface())
			tx = applyFilter(tx, opt.Filter, target)
			assoc := tx.Association(nav.Name)
			var n int64
			if opt.Search != "" {
				// Use the scoped association loader for configured Go matching.
				// Never count rows from outside this relationship.
				children := reflect.New(reflect.SliceOf(target.EntityType))
				if err := assoc.Find(children.Interface()); err != nil {
					return err
				}
				matching, err := filterExpandedSearch(children.Elem(), opt.Search, target)
				if err != nil {
					return err
				}
				n = int64(matching.Len())
			} else {
				n = assoc.Count()
			}
			if assoc.Error != nil {
				return assoc.Error
			}
			if n < 0 || int64(int(n)) != n {
				return fmt.Errorf("expanded count exceeds supported range")
			}
			if err := record(parent, int(n)); err != nil {
				return err
			}
		}
		return nil
	}
	constraints := resolveParentReferenceProperty(nav, parentMD, target)
	if len(constraints) == 0 {
		return fmt.Errorf("cannot resolve relation for count-only expansion %q", opt.NavigationProperty)
	}
	parentMap, keys := collectParentKeyValues(parents, constraints)
	// Preserve model AfterFind behavior by using the existing entity loader for
	// models which require GORM's struct materialization.
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(reflect.New(target.EntityType).Interface()); err != nil {
		return err
	}
	counts := map[string]int{}
	if stmt.Schema.AfterFind || opt.Search != "" {
		rows, e := fetchChildrenByParentKeys(db, *opt, target, constraints, keys)
		if e != nil {
			return e
		}
		for key, children := range groupChildrenByParentKey(rows, constraints) {
			counts[key] = children.Len()
		}
	} else {
		counts, err = fetchGroupedExpandCounts(db, opt, target, stmt.Schema.Table, constraints, keys)
		if err != nil {
			return err
		}
	}
	for key, values := range parentMap {
		for _, p := range values {
			parent := dereferenceValue(p)
			if err := record(parent, counts[key]); err != nil {
				return err
			}
		}
	}
	return nil
}

func fetchGroupedExpandCounts(db *gorm.DB, opt *ExpandOption, target *metadata.EntityMetadata, tableName string, constraints []parentReferenceConstraint, keys []parentKey) (map[string]int, error) {
	result := make(map[string]int, len(keys))
	dialect := getDatabaseDialect(db)
	columns := make([]string, len(constraints))
	types := make([]reflect.Type, len(constraints))
	for i, c := range constraints {
		prop := target.FindProperty(c.dependentProperty)
		if prop == nil || c.dependentColumn == "" {
			return nil, fmt.Errorf("cannot resolve related grouping property")
		}
		columns[i] = quoteTableName(dialect, tableName) + "." + quoteIdent(dialect, c.dependentColumn)
		types[i] = prop.Type
	}
	countExpr := "COUNT(*)"
	if dialect == "sqlserver" || dialect == "mssql" {
		countExpr = "COUNT_BIG(*)"
	}
	batchSize := maxBatchSize(len(constraints))
	for start := 0; start < len(keys); start += batchSize {
		end := min(start+batchSize, len(keys))
		tx := db.Session(&gorm.Session{NewDB: true}).Model(reflect.New(target.EntityType).Interface())
		tx = applyParentKeyFilter(tx, constraints, keys[start:end])
		tx = applyFilter(tx, opt.Filter, target)
		// Group by exact typed dependent keys, not driver-specific string
		// conversions. SQL Server uses COUNT_BIG for the Edm.Int64 count.
		group := strings.Join(columns, ", ")
		rows, err := tx.Select(group + ", " + countExpr).Group(group).Rows()
		if err != nil {
			return nil, err
		}
		err = scanGroupedExpandCounts(rows, types, result)
		if closeErr := rows.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

type groupedCountRows interface {
	Next() bool
	Scan(...interface{}) error
	Err() error
}

func scanGroupedExpandCounts(rows groupedCountRows, types []reflect.Type, result map[string]int) error {
	values := make([]interface{}, len(types))
	ptrs := make([]interface{}, len(types)+1)
	for i, t := range types {
		ptrs[i] = reflect.New(t).Interface()
	}
	var n int64
	ptrs[len(types)] = &n
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		for i := range types {
			values[i] = normalizeKeyValue(reflect.ValueOf(ptrs[i]).Elem().Interface())
			if values[i] == nil {
				return fmt.Errorf("unexpected null related grouping key")
			}
		}
		if n < 0 || int64(int(n)) != n {
			return fmt.Errorf("expanded count exceeds supported range")
		}
		result[buildCompositeKey(values)] = int(n)
	}
	return rows.Err()
}
