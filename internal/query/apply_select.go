package query

import (
	"reflect"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm"
)

// CanDeferSelectProjection reports whether $select projection can be deferred to
// the response serializer instead of materializing []map[string]interface{} up
// front via ApplySelect. This is possible only for the flat case: no $expand, and
// every selected token names a plain structural property (not a navigation
// property, stream, computed value, or nested "nav/prop" path). In that case the
// struct results can flow unchanged to the response layer, which projects the
// selected fields directly while serializing — keeping $select on the struct fast
// path (see internal/response entity writer). A wildcard '*' also qualifies: it
// means "all structural properties", which the response layer emits as-is.
//
// Callers must still ensure the database-level column projection ran (it does, via
// ApplyQueryOptions), so unselected columns are simply absent from the fetched
// structs and never emitted.
func CanDeferSelectProjection(selectedProperties []string, expandOptions []ExpandOption, entityMetadata *metadata.EntityMetadata) bool {
	if len(selectedProperties) == 0 || len(expandOptions) > 0 || entityMetadata == nil {
		return false
	}
	for _, propName := range selectedProperties {
		propName = strings.TrimSpace(propName)
		if propName == "" || propName == "*" {
			continue
		}
		if strings.Contains(propName, "/") {
			return false
		}
		prop := entityMetadata.FindProperty(propName)
		if prop == nil || prop.IsNavigationProp || prop.IsStream || prop.IsComputed {
			return false
		}
	}
	return true
}

// selectContainsWildcard returns true if the selected properties list contains the wildcard '*'.
// Per OData v4.01 section 5.1.3, '*' means all declared structural properties.
func selectContainsWildcard(selectedProperties []string) bool {
	for _, p := range selectedProperties {
		if p == "*" {
			return true
		}
	}
	return false
}

// SelectedNamedStreamProperties returns the names of explicitly selected
// named streams (or all named streams for a wildcard). These properties are
// projected as links by the response writer rather than inline Go markers.
func SelectedNamedStreamProperties(selected []string, meta *metadata.EntityMetadata) []string {
	if meta == nil || len(selected) == 0 {
		return nil
	}
	wildcard := selectContainsWildcard(selected)
	var names []string
	for _, prop := range meta.StreamProperties {
		if wildcard {
			names = append(names, prop.JsonName)
			continue
		}
		for _, name := range selected {
			if name == prop.Name || name == prop.JsonName {
				names = append(names, prop.JsonName)
				break
			}
		}
	}
	return names
}

func splitSelectedPaths(selectedProperties []string, entityMetadata *metadata.EntityMetadata) (map[string]bool, map[string][]string, map[string][]string) {
	selectedPropMap := make(map[string]bool)
	navPropSelects := make(map[string][]string)
	complexPropSelects := make(map[string][]string)

	for _, propName := range selectedProperties {
		propName = strings.TrimSpace(propName)
		if _, ok := ParseAnnotationSelectItem(propName); ok {
			continue
		}

		if !strings.Contains(propName, "/") {
			selectedPropMap[propName] = true
			continue
		}

		parts := strings.SplitN(propName, "/", 2)
		rootProp := strings.TrimSpace(parts[0])
		subProp := strings.TrimSpace(parts[1])
		if rootProp == "" || subProp == "" {
			continue
		}

		if entityMetadata != nil {
			if entityMetadata.FindNavigationProperty(rootProp) != nil {
				navPropSelects[rootProp] = append(navPropSelects[rootProp], subProp)
				continue
			}
			if complexProp := entityMetadata.FindComplexTypeProperty(rootProp); complexProp != nil {
				complexPropSelects[rootProp] = append(complexPropSelects[rootProp], subProp)
				continue
			}
		}

		navPropSelects[rootProp] = append(navPropSelects[rootProp], subProp)
	}

	return selectedPropMap, navPropSelects, complexPropSelects
}

// applySelect applies select clause to fetch only specified columns at database level
func applySelect(db *gorm.DB, selectedProperties []string, expandOptions []ExpandOption, entityMetadata *metadata.EntityMetadata) *gorm.DB {
	if len(selectedProperties) == 0 {
		return db
	}

	// Wildcard '*' selects all structural properties — no column restriction needed at DB level.
	if selectContainsWildcard(selectedProperties) {
		return db
	}

	columns := make([]string, 0, len(selectedProperties))
	columnSet := make(map[string]bool)
	selectedPropMap := make(map[string]bool)
	tableName := entityMetadata.TableName
	dialect := getDatabaseDialect(db)

	addColumn := func(columnName string) {
		if columnName == "" {
			return
		}
		qualifiedColumn := quoteTableName(dialect, tableName) + "." + quoteIdent(dialect, columnName)
		if columnSet[qualifiedColumn] {
			return
		}
		columnSet[qualifiedColumn] = true
		columns = append(columns, qualifiedColumn)
	}

	// Use the actual GORM schema for additional embedded columns. In
	// particular, ignored fields and custom naming strategies must not
	// cause a selected leaf to fetch a nonexistent database column.
	var embeddedStatement *gorm.Statement
	addEmbeddedColumns := func(path []string) bool {
		if embeddedStatement == nil {
			embeddedStatement = &gorm.Statement{DB: db}
			if err := embeddedStatement.Parse(reflect.New(entityMetadata.EntityType).Interface()); err != nil {
				return false
			}
		}
		if embeddedStatement.Schema == nil {
			return false
		}
		added := false
		for _, field := range embeddedStatement.Schema.Fields {
			if !field.Readable || field.DBName == "" || len(field.BindNames) <= len(path) || !slices.Equal(field.BindNames[:len(path)], path) {
				continue
			}
			addColumn(field.DBName)
			added = true
		}
		return added
	}
	complexPath := func(path string) (*metadata.PropertyMetadata, []string) {
		root, rest, found := strings.Cut(path, "/")
		current := entityMetadata.FindProperty(root)
		if current == nil {
			return nil, nil
		}
		names := []string{current.Name}
		for found {
			if !current.IsComplexType {
				return nil, nil
			}
			member, tail, more := strings.Cut(rest, "/")
			current = current.FindComplexField(member)
			if current == nil {
				return nil, nil
			}
			names = append(names, current.Name)
			rest, found = tail, more
		}
		return current, names
	}
	// Retain the former metadata-based fallback only for explicit full
	// complex projection when no schema can be resolved.
	addComplexTypeColumns := func(propName string, complexProp *metadata.PropertyMetadata, basePrefix string) {
		_, path := complexPath(propName)
		if len(path) > 0 && addEmbeddedColumns(path) {
			return
		}
		prefix := basePrefix + complexProp.EmbeddedPrefix
		seen := make(map[string]bool)
		for _, field := range complexProp.ComplexTypeFields {
			if field.IsNavigationProp || field.IsComplexType || field.ColumnName == "" || seen[field.Name] {
				continue
			}
			seen[field.Name] = true
			addColumn(prefix + field.ColumnName)
		}
	}

	for _, propName := range selectedProperties {
		propName = strings.TrimSpace(propName)
		if propName == "" {
			continue
		}

		// A selected leaf can be NULL inside a present complex value.
		// Retain all persisted members of the first nullable ancestor
		// for presence detection, then use normal wire projection.
		if root, rest, ok := strings.Cut(propName, "/"); ok {
			current := entityMetadata.FindComplexTypeProperty(root)
			var path []string
			expanded := false
			for current != nil && current.IsComplexType {
				path = append(path, current.Name)
				if current.Type.Kind() == reflect.Pointer {
					expanded = addEmbeddedColumns(path)
					break
				}
				member, tail, _ := strings.Cut(rest, "/")
				current = current.FindComplexField(member)
				rest = tail
			}
			if expanded {
				continue
			}
		}
		if prop, prefix, err := entityMetadata.ResolvePropertyPath(propName); err == nil && prop != nil && !prop.IsNavigationProp && !prop.IsStream && !prop.IsComputed {
			if prop.IsComplexType {
				addComplexTypeColumns(propName, prop, prefix)
			} else if prop.ColumnName != "" {
				addColumn(prefix + prop.ColumnName)
			}
			continue
		}

		for _, prop := range entityMetadata.Properties {
			if (prop.JsonName == propName || prop.Name == propName) && !prop.IsNavigationProp && !prop.IsStream && !prop.IsComputed {
				if prop.IsComplexType {
					addComplexTypeColumns(propName, &prop, "")
				} else {
					// Use GetColumnName for proper column name resolution (handles GORM tags and metadata)
					columnName := GetColumnName(prop.Name, entityMetadata)
					addColumn(columnName)
				}
				selectedPropMap[prop.Name] = true
				break
			}
		}
	}

	for _, keyProp := range entityMetadata.KeyProperties {
		if !selectedPropMap[keyProp.Name] {
			// Use GetColumnName for proper column name resolution (handles GORM tags and metadata)
			columnName := GetColumnName(keyProp.Name, entityMetadata)
			addColumn(columnName)
		}
	}

	for _, expandOpt := range expandOptions {
		navPropName := strings.TrimSpace(expandOpt.NavigationProperty)
		if navPropName == "" {
			continue
		}

		for _, prop := range entityMetadata.Properties {
			if !prop.IsNavigationProp || prop.NavigationIsArray {
				continue
			}
			if prop.Name != navPropName && prop.JsonName != navPropName {
				continue
			}

			// Only add FK columns that belong to the parent/current entity (belongs-to relationship).
			// For has-one relationships, the FK is on the child entity and must not be added here,
			// as it would produce invalid SQL referencing a column that does not exist on the parent table.
			for _, fkColumn := range strings.Split(prop.ForeignKeyColumnName, ",") {
				fkColumn = strings.TrimSpace(fkColumn)
				if fkColumn != "" && isForeignKeyOnEntity(fkColumn, entityMetadata) {
					addColumn(fkColumn)
				}
			}
			break
		}
	}

	if len(columns) > 0 {
		db = db.Select(columns)
	}

	return db
}

// ApplySelect converts struct results to map format with only selected properties
// This is called after the query to convert the result to the correct format for OData responses
func ApplySelect(results interface{}, selectedProperties []string, entityMetadata *metadata.EntityMetadata, expandOptions []ExpandOption) interface{} {
	if len(selectedProperties) == 0 {
		return results
	}

	// Wildcard '*' means all structural properties — same as no $select.
	if selectContainsWildcard(selectedProperties) {
		return results
	}

	sliceValue := reflect.ValueOf(results)
	if sliceValue.Kind() != reflect.Slice {
		return results
	}

	filteredResults := make([]map[string]interface{}, sliceValue.Len())

	selectedPropMap, navPropSelects, complexPropSelects := splitSelectedPaths(selectedProperties, entityMetadata)

	expandedPropMap := make(map[string]*ExpandOption)
	for i := range expandOptions {
		expandedPropMap[expandOptions[i].NavigationProperty] = &expandOptions[i]
	}

	keyPropMap := make(map[string]bool)
	for _, keyProp := range entityMetadata.KeyProperties {
		keyPropMap[keyProp.Name] = true
	}

	for i := 0; i < sliceValue.Len(); i++ {
		item := sliceValue.Index(i)
		filteredItem := make(map[string]interface{})

		for _, prop := range entityMetadata.Properties {
			isSelected := selectedPropMap[prop.JsonName] || selectedPropMap[prop.Name]
			isKey := keyPropMap[prop.Name]
			isExpanded := prop.IsNavigationProp && (expandedPropMap[prop.Name] != nil || expandedPropMap[prop.JsonName] != nil)
			hasNavSelect := len(navPropSelects[prop.JsonName]) > 0 || len(navPropSelects[prop.Name]) > 0
			hasComplexSelect := prop.IsComplexType && (len(complexPropSelects[prop.JsonName]) > 0 || len(complexPropSelects[prop.Name]) > 0)

			if prop.IsStream || (prop.IsNavigationProp && !isExpanded && !hasNavSelect) {
				continue
			}
			if isSelected || isKey || isExpanded || hasNavSelect || hasComplexSelect {
				fieldValue := item.FieldByName(prop.Name)
				if fieldValue.IsValid() && fieldValue.CanInterface() {
					fieldVal := fieldValue.Interface()

					if prop.IsEnum && len(prop.EnumMembers) > 0 {
						switch fieldValue.Kind() {
						case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
							fieldVal = metadata.EnumValueToString(fieldValue.Int(), prop.EnumMembers, prop.IsFlags)
						case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
							fieldVal = metadata.EnumValueToString(int64(fieldValue.Uint()), prop.EnumMembers, prop.IsFlags)
						}
					}

					if prop.IsNavigationProp && (isExpanded || hasNavSelect) {
						var expandOpt *ExpandOption
						if expandedPropMap[prop.Name] != nil {
							expandOpt = expandedPropMap[prop.Name]
						} else if expandedPropMap[prop.JsonName] != nil {
							expandOpt = expandedPropMap[prop.JsonName]
						}

						var nestedSelect []string
						if expandOpt != nil && len(expandOpt.Select) > 0 {
							nestedSelect = expandOpt.Select
						} else if len(navPropSelects[prop.JsonName]) > 0 {
							nestedSelect = navPropSelects[prop.JsonName]
						} else if len(navPropSelects[prop.Name]) > 0 {
							nestedSelect = navPropSelects[prop.Name]
						}

						if len(nestedSelect) > 0 && fieldVal != nil {
							var nestedExpand []ExpandOption
							if expandOpt != nil {
								nestedExpand = expandOpt.Expand
							}
							if target, err := entityMetadata.ResolveNavigationTarget(prop.Name); err == nil {
								fieldVal = ProjectExpandedSelection(fieldVal, nestedSelect, nestedExpand, target, nil)
							} else {
								fieldVal = applySelectToExpandedEntity(fieldVal, nestedSelect, nestedExpand)
							}
						}
					} else if prop.IsComplexType && !isSelected && hasComplexSelect {
						nestedSelect := complexPropSelects[prop.JsonName]
						if len(nestedSelect) == 0 {
							nestedSelect = complexPropSelects[prop.Name]
						}
						fieldVal = applySelectToComplexValue(fieldVal, nestedSelect)
					}

					filteredItem[prop.JsonName] = fieldVal
				}
			}
		}

		filteredResults[i] = filteredItem
	}

	return filteredResults
}

// ApplySelectToEntity applies the $select filter to a single entity
func ApplySelectToEntity(entity interface{}, selectedProperties []string, entityMetadata *metadata.EntityMetadata, expandOptions []ExpandOption) interface{} {
	if len(selectedProperties) == 0 {
		return entity
	}

	// Wildcard '*' means all structural properties — same as no $select.
	if selectContainsWildcard(selectedProperties) {
		return entity
	}

	selectedPropMap, navPropSelects, complexPropSelects := splitSelectedPaths(selectedProperties, entityMetadata)

	expandedPropMap := make(map[string]*ExpandOption)
	for i := range expandOptions {
		expandedPropMap[expandOptions[i].NavigationProperty] = &expandOptions[i]
	}

	entityValue := reflect.ValueOf(entity)
	if entityValue.Kind() == reflect.Ptr {
		entityValue = entityValue.Elem()
	}
	if entityValue.IsValid() && entityValue.Kind() == reflect.Map {
		filteredEntity := make(map[string]interface{})
		for _, prop := range entityMetadata.Properties {
			if prop.IsStream || (prop.IsNavigationProp && expandedPropMap[prop.Name] == nil && expandedPropMap[prop.JsonName] == nil) {
				continue
			}
			isSelected := selectedPropMap[prop.JsonName] || selectedPropMap[prop.Name]
			if !isSelected && !prop.IsKey && !prop.IsNavigationProp {
				continue
			}
			if value, ok := metadata.ReadPropertyValue(entity, prop); ok {
				filteredEntity[prop.JsonName] = value
			}
		}
		return filteredEntity
	}

	filteredEntity := make(map[string]interface{})

	keyPropMap := make(map[string]bool)
	for _, keyProp := range entityMetadata.KeyProperties {
		keyPropMap[keyProp.Name] = true
	}

	for _, prop := range entityMetadata.Properties {
		isSelected := selectedPropMap[prop.JsonName] || selectedPropMap[prop.Name]
		isKey := keyPropMap[prop.Name]
		isExpanded := prop.IsNavigationProp && (expandedPropMap[prop.Name] != nil || expandedPropMap[prop.JsonName] != nil)
		hasNavSelect := len(navPropSelects[prop.JsonName]) > 0 || len(navPropSelects[prop.Name]) > 0
		hasComplexSelect := prop.IsComplexType && (len(complexPropSelects[prop.JsonName]) > 0 || len(complexPropSelects[prop.Name]) > 0)

		if prop.IsStream || (prop.IsNavigationProp && !isExpanded && !hasNavSelect) {
			continue
		}
		if isSelected || isKey || isExpanded || hasNavSelect || hasComplexSelect {
			fieldValue := entityValue.FieldByName(prop.Name)
			if fieldValue.IsValid() && fieldValue.CanInterface() {
				fieldVal := fieldValue.Interface()

				if prop.IsEnum && len(prop.EnumMembers) > 0 {
					switch fieldValue.Kind() {
					case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
						fieldVal = metadata.EnumValueToString(fieldValue.Int(), prop.EnumMembers, prop.IsFlags)
					case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
						fieldVal = metadata.EnumValueToString(int64(fieldValue.Uint()), prop.EnumMembers, prop.IsFlags)
					}
				}

				if prop.IsNavigationProp && (isExpanded || hasNavSelect) {
					var expandOpt *ExpandOption
					if expandedPropMap[prop.Name] != nil {
						expandOpt = expandedPropMap[prop.Name]
					} else if expandedPropMap[prop.JsonName] != nil {
						expandOpt = expandedPropMap[prop.JsonName]
					}

					var nestedSelect []string
					if expandOpt != nil && len(expandOpt.Select) > 0 {
						nestedSelect = expandOpt.Select
					} else if len(navPropSelects[prop.JsonName]) > 0 {
						nestedSelect = navPropSelects[prop.JsonName]
					} else if len(navPropSelects[prop.Name]) > 0 {
						nestedSelect = navPropSelects[prop.Name]
					}

					if len(nestedSelect) > 0 && fieldVal != nil {
						var nestedExpand []ExpandOption
						if expandOpt != nil {
							nestedExpand = expandOpt.Expand
						}
						if target, err := entityMetadata.ResolveNavigationTarget(prop.Name); err == nil {
							fieldVal = ProjectExpandedSelection(fieldVal, nestedSelect, nestedExpand, target, nil)
						} else {
							fieldVal = applySelectToExpandedEntity(fieldVal, nestedSelect, nestedExpand)
						}
					}
				} else if prop.IsComplexType && !isSelected && hasComplexSelect {
					nestedSelect := complexPropSelects[prop.JsonName]
					if len(nestedSelect) == 0 {
						nestedSelect = complexPropSelects[prop.Name]
					}
					fieldVal = applySelectToComplexValue(fieldVal, nestedSelect)
				}

				filteredEntity[prop.JsonName] = fieldVal
			}
		}
	}

	return filteredEntity
}

// ApplySelectToMapResults filters map results to only include selected properties
// This is used when $compute is present and results are returned as []map[string]interface{}
// The computedAliases parameter specifies which properties are computed
func ApplySelectToMapResults(results []map[string]interface{}, selectedProperties []string, entityMetadata *metadata.EntityMetadata, computedAliases map[string]bool) []map[string]interface{} {
	if len(selectedProperties) == 0 {
		return results
	}

	// Wildcard '*' means all structural properties — same as no $select.
	if selectContainsWildcard(selectedProperties) {
		return results
	}

	// Build a map of selected properties (including navigation paths)
	selectedPropMap := make(map[string]bool)
	for _, propName := range selectedProperties {
		propName = strings.TrimSpace(propName)
		selectedPropMap[propName] = true
	}

	// Build a map of key properties that must always be included
	keyPropMap := make(map[string]bool)
	for _, keyProp := range entityMetadata.KeyProperties {
		keyPropMap[keyProp.JsonName] = true
	}

	filteredResults := make([]map[string]interface{}, len(results))

	for i, result := range results {
		filteredItem := make(map[string]interface{})

		for key, value := range result {
			isSelected := selectedPropMap[key]
			isKey := keyPropMap[key]

			// Include the property if:
			// 1. It's explicitly selected, OR
			// 2. It's a key property (always included)
			if isSelected || isKey {
				filteredItem[key] = value
			}
		}

		filteredResults[i] = filteredItem
	}

	return filteredResults
}

// isForeignKeyOnEntity checks whether fkColumn is a column that belongs to the given entity.
// This is used to distinguish belongs-to relationships (FK on parent entity) from has-one
// relationships (FK on child entity). Returns true only when the column is found among the
// non-navigation, non-complex properties of the entity.
func isForeignKeyOnEntity(fkColumn string, entityMeta *metadata.EntityMetadata) bool {
	for _, prop := range entityMeta.Properties {
		if prop.IsNavigationProp || prop.IsComplexType {
			continue
		}
		if prop.ColumnName == fkColumn {
			return true
		}
	}
	return false
}

func applySelectToComplexValue(value interface{}, selectedProperties []string) interface{} {
	if len(selectedProperties) == 0 || value == nil {
		return value
	}

	selectedPropMap := make(map[string]bool)
	nestedPropSelects := make(map[string][]string)
	for _, propName := range selectedProperties {
		propName = strings.TrimSpace(propName)
		if propName == "" {
			continue
		}
		if strings.Contains(propName, "/") {
			parts := strings.SplitN(propName, "/", 2)
			rootProp := strings.TrimSpace(parts[0])
			subProp := strings.TrimSpace(parts[1])
			if rootProp != "" && subProp != "" {
				nestedPropSelects[rootProp] = append(nestedPropSelects[rootProp], subProp)
			}
			continue
		}
		selectedPropMap[propName] = true
	}

	val := reflect.ValueOf(value)
	for val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return nil
		}
		val = val.Elem()
	}

	switch val.Kind() {
	case reflect.Struct:
		filtered := make(map[string]interface{})
		entityType := val.Type()
		for i := 0; i < val.NumField(); i++ {
			field := entityType.Field(i)
			fieldVal := val.Field(i)
			if !fieldVal.IsValid() || !fieldVal.CanInterface() {
				continue
			}

			jsonName := field.Name
			if jsonTag := field.Tag.Get("json"); jsonTag != "" {
				parts := strings.Split(jsonTag, ",")
				if parts[0] != "" && parts[0] != "-" {
					jsonName = parts[0]
				}
			}

			isSelected := selectedPropMap[field.Name] || selectedPropMap[jsonName]
			nestedSelect := nestedPropSelects[field.Name]
			if len(nestedSelect) == 0 {
				nestedSelect = nestedPropSelects[jsonName]
			}

			if !isSelected && len(nestedSelect) == 0 {
				continue
			}

			fieldValue := fieldVal.Interface()
			if !isSelected && len(nestedSelect) > 0 {
				fieldValue = applySelectToComplexValue(fieldValue, nestedSelect)
			}
			filtered[jsonName] = fieldValue
		}
		return filtered
	case reflect.Map:
		filtered := make(map[string]interface{})
		for _, key := range val.MapKeys() {
			keyStr := key.String()
			isSelected := selectedPropMap[keyStr]
			nestedSelect := nestedPropSelects[keyStr]
			if !isSelected && len(nestedSelect) == 0 {
				continue
			}

			fieldValue := val.MapIndex(key).Interface()
			if !isSelected && len(nestedSelect) > 0 {
				fieldValue = applySelectToComplexValue(fieldValue, nestedSelect)
			}
			filtered[keyStr] = fieldValue
		}
		return filtered
	default:
		return value
	}
}
