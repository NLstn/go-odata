package query

import (
	"fmt"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// parseOrderBy parses the $orderby query option
func parseOrderBy(orderByStr string, entityMetadata *metadata.EntityMetadata, computedAliases map[string]bool) ([]OrderByItem, error) {
	parts := strings.Split(orderByStr, ",")
	result := make([]OrderByItem, 0, len(parts))

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}

		// Check for "desc" or "asc" suffix
		tokens := strings.Fields(trimmed)
		if len(tokens) == 0 {
			continue
		}
		if len(tokens) > 2 {
			return nil, fmt.Errorf("invalid $orderby clause for property '%s': unexpected token '%s'", tokens[0], tokens[2])
		}
		item := OrderByItem{
			Property:   tokens[0],
			Descending: false,
		}

		if len(tokens) > 1 {
			direction := strings.ToLower(tokens[1])
			if direction == "desc" {
				item.Descending = true
			} else if direction != "asc" {
				return nil, fmt.Errorf("invalid direction '%s' for property '%s', expected 'asc' or 'desc'", tokens[1], tokens[0])
			}
		}

		// Validate property exists (either in entity metadata or as a computed alias).
		// When entityMetadata is nil property validation is skipped – the caller has
		// no schema to validate against.
		if !computedAliases[item.Property] && entityMetadata != nil {
			var prop *metadata.PropertyMetadata
			var err error
			if entityMetadata.IsSingleEntityNavigationPath(item.Property) {
				_, _, prop, _, err = resolveNavigationPropertyPath(item.Property, entityMetadata)
			} else {
				prop, _, err = entityMetadata.ResolvePropertyPath(item.Property)
			}
			if err != nil || prop == nil || prop.IsComputed {
				return nil, fmt.Errorf("property '%s' does not exist", item.Property)
			}
			primitive, _ := prop.EffectivePrimitiveType()
			if prop.IsNavigationProp || prop.IsComplexType || prop.IsStringCollection || prop.IsStream ||
				primitive == metadata.PrimitiveTypeStream ||
				strings.HasPrefix(string(primitive), "Edm.Geography") || strings.HasPrefix(string(primitive), "Edm.Geometry") {
				return nil, fmt.Errorf("property '%s' is not a sortable primitive value", item.Property)
			}
		}

		result = append(result, item)
	}

	return result, nil
}

// parseOrderByWithoutMetadata parses orderby without metadata validation
func parseOrderByWithoutMetadata(orderByStr string) ([]OrderByItem, error) {
	parts := strings.Split(orderByStr, ",")
	result := make([]OrderByItem, 0, len(parts))

	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}

		// Check for "desc" or "asc" suffix
		tokens := strings.Fields(trimmed)
		if len(tokens) == 0 {
			continue
		}
		if len(tokens) > 2 {
			return nil, fmt.Errorf("invalid $orderby clause for property '%s': unexpected token '%s'", tokens[0], tokens[2])
		}
		item := OrderByItem{
			Property:   tokens[0],
			Descending: false,
		}

		if len(tokens) > 1 {
			direction := strings.ToLower(tokens[1])
			if direction == "desc" {
				item.Descending = true
			} else if direction != "asc" {
				return nil, fmt.Errorf("invalid direction '%s' for property '%s', expected 'asc' or 'desc'", tokens[1], tokens[0])
			}
		}

		result = append(result, item)
	}

	return result, nil
}
