package query

import (
	"fmt"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm"
)

// applyExpand applies expand options to the GORM query.
//
// Navigation values are populated after the parent query by
// ApplyPerParentExpand. Keeping preloads off the parent query lets it use the
// fast scanner and avoids GORM's preload callback path.
func applyExpand(db *gorm.DB, expand []ExpandOption, entityMetadata *metadata.EntityMetadata) *gorm.DB {
	if len(expand) == 0 {
		return db
	}

	for _, expandOpt := range expand {
		navProp := findNavigationProperty(expandOpt.NavigationProperty, entityMetadata)
		if navProp == nil {
			continue
		}

		if needsPerParentExpand(navProp) {
			continue
		}

		var targetMetadata *metadata.EntityMetadata
		if entityMetadata != nil {
			target, err := entityMetadata.ResolveNavigationTarget(expandOpt.NavigationProperty)
			if err == nil {
				targetMetadata = target
			}
		}

		if needsPreloadCallback(expandOpt) {
			db = db.Preload(navProp.Name, func(db *gorm.DB) *gorm.DB {
				return applyExpandCallback(db, expandOpt, targetMetadata)
			})
		} else {
			db = db.Preload(navProp.Name)
		}
	}
	return db
}

func needsPerParentExpand(navProp *metadata.PropertyMetadata) bool {
	return navProp != nil && navProp.IsNavigationProp
}

// needsPreloadCallback checks if an expand option requires a preload callback
func needsPreloadCallback(expandOpt ExpandOption) bool {
	return expandOpt.Select != nil || expandOpt.Filter != nil || expandOpt.OrderBy != nil ||
		expandOpt.Top != nil || expandOpt.Skip != nil || len(expandOpt.Expand) > 0 ||
		expandOpt.Compute != nil || expandOpt.Count || expandOpt.Levels != nil
}

// applyExpandCallback applies the expand options within a GORM preload callback
func applyExpandCallback(db *gorm.DB, expandOpt ExpandOption, targetMetadata *metadata.EntityMetadata) *gorm.DB {
	if expandOpt.Filter != nil {
		db = applyFilter(db, expandOpt.Filter, targetMetadata)
	}

	if len(expandOpt.OrderBy) > 0 {
		dialect := getDatabaseDialect(db)
		for _, item := range expandOpt.OrderBy {
			direction := "ASC"
			if item.Descending {
				direction = "DESC"
			}
			columnName := GetColumnName(item.Property, targetMetadata)
			quotedColumn := quoteColumnReference(dialect, columnName)
			db = db.Order(fmt.Sprintf("%s %s", quotedColumn, direction))
		}
	}

	if expandOpt.Skip != nil {
		db = applyOffsetWithLimit(db, *expandOpt.Skip, expandOpt.Top)
	}
	if expandOpt.Top != nil {
		// A client top is the total limit, not a server page size. Preserve
		// existing count materialization until count-before-pagination is handled separately.
		limit := *expandOpt.Top
		if expandOpt.Count && limit < int(^uint(0)>>1) {
			limit++
		}
		db = db.Limit(limit)
	}

	// Recursively apply nested expand options
	if len(expandOpt.Expand) > 0 {
		db = applyExpand(db, expandOpt.Expand, targetMetadata)
	}

	return db
}

// ApplyExpandOption applies expand options to a query for a specific navigation property.
func ApplyExpandOption(db *gorm.DB, expandOpt ExpandOption, targetMetadata *metadata.EntityMetadata) *gorm.DB {
	return applyExpandCallback(db, expandOpt, targetMetadata)
}

func quoteColumnReference(dialect string, column string) string {
	if column == "" {
		return column
	}
	if strings.Contains(column, ".") {
		parts := strings.Split(column, ".")
		for i, part := range parts {
			parts[i] = quoteIdent(dialect, part)
		}
		return strings.Join(parts, ".")
	}
	return quoteIdent(dialect, column)
}
