package query

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/fastscan"
	"github.com/nlstn/go-odata/internal/metadata"
	"gorm.io/gorm"
)

// ApplyPerParentExpand applies $expand options with $top/$skip for collection navigation properties per parent.
func ApplyPerParentExpand(db *gorm.DB, results interface{}, expandOptions []ExpandOption, entityMetadata *metadata.EntityMetadata) error {
	if db == nil || results == nil || len(expandOptions) == 0 || entityMetadata == nil {
		return nil
	}

	parentValues, err := collectParentValues(results)
	if err != nil {
		return err
	}

	for i := range expandOptions {
		expandOpt := &expandOptions[i]
		navProp := findNavigationProperty(expandOpt.NavigationProperty, entityMetadata)
		if expandOpt.CountOnly {
			if err := loadCountOnlyExpand(db, parentValues, navProp, expandOpt, entityMetadata); err != nil {
				return err
			}
			continue
		}
		if navProp != nil && navProp.IsManyToMany {
			if err := loadManyToManyExpand(db, parentValues, navProp, expandOpt, entityMetadata); err != nil {
				return err
			}
			continue
		}
		if !needsPerParentExpand(navProp) {
			// Even if this expand doesn't need per-parent processing itself, recurse into
			// already-loaded children when the nested expands need per-parent processing.
			if len(expandOpt.Expand) > 0 && navProp != nil && navProp.IsNavigationProp {
				targetMetadata, err := resolveExpandTarget(entityMetadata, navProp, expandOpt.NavigationProperty)
				if err == nil {
					if err := applyNestedPerParentExpand(db, parentValues, navProp, expandOpt.Expand, targetMetadata); err != nil {
						return err
					}
				}
			}
			continue
		}

		targetMetadata, err := resolveExpandTarget(entityMetadata, navProp, expandOpt.NavigationProperty)
		if err != nil {
			continue
		}

		constraints := resolveParentReferenceProperty(navProp, entityMetadata, targetMetadata)
		if len(constraints) == 0 {
			continue
		}

		parentKeyMap, parentKeys := collectParentKeyValues(parentValues, constraints)
		if len(parentKeys) == 0 {
			continue
		}

		childResults, err := fetchChildrenByParentKeys(db, *expandOpt, targetMetadata, constraints, parentKeys)
		if err != nil {
			return err
		}

		childGroups := groupChildrenByParentKey(childResults, constraints)
		sliceType := reflect.SliceOf(targetMetadata.EntityType)

		for key, parents := range parentKeyMap {
			parentChildren := childGroups[key]
			if !parentChildren.IsValid() {
				parentChildren = reflect.MakeSlice(sliceType, 0, 0)
			}

			total := parentChildren.Len()
			parentChildren = applyPerParentPagination(parentChildren, expandOpt.Skip, expandOpt.Top)
			childResultsForParent := reflect.New(sliceType)
			childResultsForParent.Elem().Set(parentChildren)

			if len(expandOpt.Expand) > 0 {
				if err := ApplyPerParentExpand(db, childResultsForParent.Interface(), expandOpt.Expand, targetMetadata); err != nil {
					return err
				}
			}

			for _, parentVal := range parents {
				parentStruct := dereferenceValue(parentVal)
				if !parentStruct.IsValid() || parentStruct.Kind() != reflect.Struct {
					continue
				}
				if err := setNavigationValue(parentStruct, navProp, childResultsForParent.Elem()); err != nil {
					return err
				}
				if navProp.NavigationIsArray && expandOpt.Count {
					ExpandedCountsFromContext(db.Statement.Context).record(expandOpt, parentStruct, parentChildren, entityMetadata, targetMetadata, total)
				}
			}
		}
	}

	return nil
}

// loadManyToManyExpand keeps the parent collection on the fast-scan path while
// delegating the join-table-specific lookup to GORM. GORM's relationship parser
// is authoritative for custom and self-referential join columns. This fallback
// is deliberately isolated to the association lookup; direct relationships use
// the batched fast-scan-friendly loader above.
func loadManyToManyExpand(db *gorm.DB, parentValues []reflect.Value, navProp *metadata.PropertyMetadata, expandOpt *ExpandOption, entityMetadata *metadata.EntityMetadata) error {
	targetMetadata, err := resolveExpandTarget(entityMetadata, navProp, expandOpt.NavigationProperty)
	if err != nil {
		return err
	}
	for _, parentValue := range parentValues {
		parent := dereferenceValue(parentValue)
		if !parent.IsValid() || parent.Kind() != reflect.Struct || !parent.CanAddr() {
			continue
		}
		parentPtr := parent.Addr().Interface()
		preloadDB := db.Session(&gorm.Session{NewDB: true}).Preload(navProp.Name, func(childDB *gorm.DB) *gorm.DB {
			opts := stripNestedExpand(*expandOpt)
			if opts.Search != "" || (opts.Count && (opts.Top != nil || opts.Skip != nil)) {
				opts = stripPagination(opts)
			}
			return applyExpandCallback(childDB, opts, targetMetadata)
		})
		if err := preloadDB.First(parentPtr).Error; err != nil {
			return err
		}
		if expandOpt.Search != "" || (expandOpt.Count && (expandOpt.Top != nil || expandOpt.Skip != nil)) {
			children := parent.FieldByName(navProp.Name)
			if children.IsValid() && children.Kind() == reflect.Slice && children.CanSet() {
				matching, err := filterExpandedSearch(children, expandOpt.Search, targetMetadata)
				if err != nil {
					return err
				}
				total := matching.Len()
				children.Set(applyPerParentPagination(matching, expandOpt.Skip, expandOpt.Top))
				ExpandedCountsFromContext(db.Statement.Context).record(expandOpt, parent, children, entityMetadata, targetMetadata, total)
			}
		}
		if len(expandOpt.Expand) > 0 {
			if err := applyNestedPerParentExpand(db, []reflect.Value{parentPtrValue(parentPtr)}, navProp, expandOpt.Expand, targetMetadata); err != nil {
				return err
			}
		}
	}
	return nil
}

func parentPtrValue(parent interface{}) reflect.Value {
	return reflect.ValueOf(parent)
}

func stripNestedExpand(expandOpt ExpandOption) ExpandOption {
	expandOpt.Expand = nil
	return expandOpt
}

// resolveExpandTarget normally uses the service metadata registry. Entity
// handlers may be used standalone, however, in which case the registry only
// contains the root type. The navigation field still gives us enough type
// information to load a direct relationship, so use it as a safe fallback.
func resolveExpandTarget(entityMetadata *metadata.EntityMetadata, navProp *metadata.PropertyMetadata, navigationProperty string) (*metadata.EntityMetadata, error) {
	targetMetadata, err := entityMetadata.ResolveNavigationTarget(navigationProperty)
	if err == nil {
		return targetMetadata, nil
	}
	if navProp == nil {
		return nil, err
	}
	targetType := navProp.Type
	for targetType.Kind() == reflect.Ptr || targetType.Kind() == reflect.Slice || targetType.Kind() == reflect.Array {
		targetType = targetType.Elem()
	}
	if targetType.Kind() != reflect.Struct {
		return nil, err
	}
	return metadata.AnalyzeEntity(reflect.New(targetType).Interface())
}

func collectParentValues(results interface{}) ([]reflect.Value, error) {
	val := reflect.ValueOf(results)
	if !val.IsValid() {
		return nil, errInvalidResults
	}

	for val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return nil, errNilResults
		}
		val = val.Elem()
	}

	switch val.Kind() {
	case reflect.Slice, reflect.Array:
		values := make([]reflect.Value, 0, val.Len())
		for i := 0; i < val.Len(); i++ {
			item := val.Index(i)
			if item.Kind() == reflect.Struct && item.CanAddr() {
				values = append(values, item.Addr())
				continue
			}
			values = append(values, item)
		}
		return values, nil
	case reflect.Struct:
		if val.CanAddr() {
			return []reflect.Value{val.Addr()}, nil
		}
		return []reflect.Value{val}, nil
	default:
		return nil, fmt.Errorf("unsupported result kind %s", val.Kind())
	}
}

func dereferenceValue(val reflect.Value) reflect.Value {
	for val.IsValid() && val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return reflect.Value{}
		}
		val = val.Elem()
	}
	return val
}

type parentReferenceConstraint struct {
	dependentProperty string
	dependentColumn   string
	principalProperty string
}

type parentKey struct {
	key    string
	values []interface{}
}

func resolveParentReferenceProperty(navProp *metadata.PropertyMetadata, entityMetadata *metadata.EntityMetadata, targetMetadata *metadata.EntityMetadata) []parentReferenceConstraint {
	if navProp == nil || entityMetadata == nil || targetMetadata == nil {
		return nil
	}

	if len(navProp.ReferentialConstraints) > 0 {
		return expandCompositeConstraints(navProp.ReferentialConstraints, entityMetadata, targetMetadata)
	}

	// GormReferenceConstraints is resolved once, at metadata-analysis time,
	// from GORM's own relationship schema for the case where the gorm tag
	// doesn't fully describe the constraint (see
	// metadata.resolveGormReferenceConstraints). Using it here means $expand
	// never needs to parse the GORM schema itself.
	if len(navProp.GormReferenceConstraints) > 0 {
		constraints := make([]parentReferenceConstraint, 0, len(navProp.GormReferenceConstraints))
		for _, c := range navProp.GormReferenceConstraints {
			constraints = append(constraints, parentReferenceConstraint{
				dependentProperty: c.DependentProperty,
				dependentColumn:   c.DependentColumn,
				principalProperty: c.PrincipalProperty,
			})
		}
		return constraints
	}

	return fallbackReferenceConstraints(navProp, entityMetadata, targetMetadata)
}

func expandCompositeConstraints(constraints map[string]string, entityMetadata *metadata.EntityMetadata, targetMetadata *metadata.EntityMetadata) []parentReferenceConstraint {
	keys := make([]string, 0, len(constraints))
	for key := range constraints {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	resolved := make([]parentReferenceConstraint, 0)
	for _, dependentKey := range keys {
		principalKey := constraints[dependentKey]
		dependents := splitCSV(dependentKey)
		principals := splitCSV(principalKey)
		count := min(len(dependents), len(principals))
		for i := 0; i < count; i++ {
			dependent := resolvePropertyName(dependents[i], targetMetadata)
			principal := resolvePropertyName(principals[i], entityMetadata)
			if targetMetadata.FindProperty(dependent) == nil &&
				entityMetadata.FindProperty(dependents[i]) != nil &&
				targetMetadata.FindProperty(principals[i]) != nil {
				// belongs-to: the tag's foreign key is on the parent and the
				// referenced key is on the target.
				dependent = resolvePropertyName(principals[i], targetMetadata)
				principal = resolvePropertyName(dependents[i], entityMetadata)
			}
			resolved = append(resolved, parentReferenceConstraint{
				dependentProperty: dependent,
				dependentColumn:   GetColumnName(dependent, targetMetadata),
				principalProperty: principal,
			})
		}
	}
	return resolved
}

func fallbackReferenceConstraints(navProp *metadata.PropertyMetadata, entityMetadata *metadata.EntityMetadata, targetMetadata *metadata.EntityMetadata) []parentReferenceConstraint {
	if navProp.ForeignKeyColumnName == "" {
		return nil
	}

	principalProps := make([]string, 0, len(entityMetadata.KeyProperties))
	for _, keyProp := range entityMetadata.KeyProperties {
		principalProps = append(principalProps, keyProp.Name)
	}
	if len(principalProps) == 0 && entityMetadata.KeyProperty != nil {
		principalProps = append(principalProps, entityMetadata.KeyProperty.Name)
	}
	if len(principalProps) == 0 {
		return nil
	}

	dependentColumns := splitCSV(navProp.ForeignKeyColumnName)
	count := min(len(principalProps), len(dependentColumns))
	resolved := make([]parentReferenceConstraint, 0, count)
	for i := 0; i < count; i++ {
		column := dependentColumns[i]
		dependentProp := resolvePropertyByColumn(column, targetMetadata)
		resolved = append(resolved, parentReferenceConstraint{
			dependentProperty: dependentProp,
			dependentColumn:   column,
			principalProperty: principalProps[i],
		})
	}
	return resolved
}

// resolvePropertyName resolves a property name or JSON name to the canonical property name.
// Uses EntityMetadata.FindProperty which provides O(n) lookup but encapsulates the logic
// for matching both Name and JsonName fields.
func resolvePropertyName(name string, metadata *metadata.EntityMetadata) string {
	if metadata == nil {
		return name
	}
	trimmed := strings.TrimSpace(name)
	prop := metadata.FindProperty(trimmed)
	if prop != nil {
		return prop.Name
	}
	return trimmed
}

// resolvePropertyByColumn resolves a database column name to the property name.
// Note: This uses linear search as metadata API doesn't provide indexed column lookup.
func resolvePropertyByColumn(column string, metadata *metadata.EntityMetadata) string {
	if metadata == nil {
		return ""
	}
	trimmed := strings.TrimSpace(column)
	for _, prop := range metadata.Properties {
		if prop.ColumnName == trimmed {
			return prop.Name
		}
	}
	return ""
}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func collectParentKeyValues(parentValues []reflect.Value, constraints []parentReferenceConstraint) (map[string][]reflect.Value, []parentKey) {
	parentKeyMap := make(map[string][]reflect.Value)
	parentKeys := make([]parentKey, 0)
	values := make([]interface{}, 0, len(constraints))

	for _, parentVal := range parentValues {
		parentStruct := dereferenceValue(parentVal)
		if !parentStruct.IsValid() || parentStruct.Kind() != reflect.Struct {
			continue
		}

		values = values[:0]
		valid := true
		for _, constraint := range constraints {
			if constraint.principalProperty == "" {
				valid = false
				break
			}
			parentKeyValue, ok := getStructFieldValue(parentStruct, constraint.principalProperty)
			if !ok {
				valid = false
				break
			}
			parentKeyValue = normalizeKeyValue(parentKeyValue)
			if parentKeyValue == nil {
				valid = false
				break
			}
			values = append(values, parentKeyValue)
		}

		if !valid {
			continue
		}

		key := buildCompositeKey(values)
		if _, exists := parentKeyMap[key]; !exists {
			// Only unique keys outlive this iteration; duplicate rows can reuse
			// the scratch slice without allocating another set of SQL arguments.
			keyValues := make([]interface{}, len(values))
			copy(keyValues, values)
			parentKeys = append(parentKeys, parentKey{key: key, values: keyValues})
		}
		parentKeyMap[key] = append(parentKeyMap[key], parentVal)
	}

	return parentKeyMap, parentKeys
}

func fetchChildrenByParentKeys(db *gorm.DB, expandOpt ExpandOption, targetMetadata *metadata.EntityMetadata, constraints []parentReferenceConstraint, parentKeys []parentKey) (reflect.Value, error) {
	sliceType := reflect.SliceOf(targetMetadata.EntityType)
	allResults := reflect.MakeSlice(sliceType, 0, 0)
	if len(parentKeys) == 0 {
		return allResults, nil
	}

	batchSize := maxBatchSize(len(constraints))
	expandOpt = stripPagination(expandOpt)

	for start := 0; start < len(parentKeys); start += batchSize {
		end := start + batchSize
		if end > len(parentKeys) {
			end = len(parentKeys)
		}
		batch := parentKeys[start:end]

		childResults := reflect.New(sliceType)
		childDB := db.Session(&gorm.Session{NewDB: true})
		childDB = childDB.Model(reflect.New(targetMetadata.EntityType).Interface())
		childDB = applyParentKeyFilter(childDB, constraints, batch)
		childDB = ApplyExpandOption(childDB, expandOpt, targetMetadata)

		if err := fastscan.Find(childDB, childResults.Interface()); err != nil {
			return reflect.Value{}, err
		}

		allResults = reflect.AppendSlice(allResults, childResults.Elem())
	}

	return filterExpandedSearch(allResults, expandOpt.Search, targetMetadata)
}

func applyParentKeyFilter(db *gorm.DB, constraints []parentReferenceConstraint, parentKeys []parentKey) *gorm.DB {
	if len(constraints) == 1 {
		column := constraints[0].dependentColumn
		values := make([]interface{}, 0, len(parentKeys))
		for _, key := range parentKeys {
			values = append(values, key.values[0])
		}
		return db.Where(fmt.Sprintf("%s IN ?", column), values)
	}

	conditions := make([]string, 0, len(parentKeys))
	args := make([]interface{}, 0, len(parentKeys)*len(constraints))
	for _, key := range parentKeys {
		parts := make([]string, 0, len(constraints))
		for index, constraint := range constraints {
			parts = append(parts, fmt.Sprintf("%s = ?", constraint.dependentColumn))
			args = append(args, key.values[index])
		}
		conditions = append(conditions, "("+strings.Join(parts, " AND ")+")")
	}

	return db.Where(strings.Join(conditions, " OR "), args...)
}

func groupChildrenByParentKey(children reflect.Value, constraints []parentReferenceConstraint) map[string]reflect.Value {
	children = dereferenceValue(children)
	if !children.IsValid() || (children.Kind() != reflect.Slice && children.Kind() != reflect.Array) {
		return make(map[string]reflect.Value)
	}

	values := make([]interface{}, 0, len(constraints))
	// Accumulate row indices rather than repeatedly growing reflected entity
	// slices. Each output bucket is allocated once at its exact final size.
	indices := make(map[string][]int)
	for i := 0; i < children.Len(); i++ {
		child := children.Index(i)
		childStruct := dereferenceValue(child)
		if !childStruct.IsValid() || childStruct.Kind() != reflect.Struct {
			continue
		}

		values = values[:0]
		valid := true
		for _, constraint := range constraints {
			if constraint.dependentProperty == "" {
				valid = false
				break
			}
			childValue, ok := getStructFieldValue(childStruct, constraint.dependentProperty)
			if !ok {
				valid = false
				break
			}
			childValue = normalizeKeyValue(childValue)
			if childValue == nil {
				valid = false
				break
			}
			values = append(values, childValue)
		}
		if !valid {
			continue
		}

		key := buildCompositeKey(values)
		indices[key] = append(indices[key], i)
	}

	grouped := make(map[string]reflect.Value, len(indices))
	for key, rows := range indices {
		current := reflect.MakeSlice(children.Type(), len(rows), len(rows))
		for i, row := range rows {
			current.Index(i).Set(children.Index(row))
		}
		grouped[key] = current
	}

	return grouped
}

func applyPerParentPagination(values reflect.Value, skip *int, top *int) reflect.Value {
	if !values.IsValid() || values.Kind() != reflect.Slice {
		return values
	}

	start := 0
	if skip != nil && *skip > 0 {
		start = *skip
	}
	if start > values.Len() {
		start = values.Len()
	}

	end := values.Len()
	if top != nil && *top >= 0 {
		// Compare against remaining length to avoid overflow.
		if *top < end-start {
			end = start + *top
		}
	}

	return values.Slice(start, end)
}

func stripPagination(expandOpt ExpandOption) ExpandOption {
	expandOpt.Top = nil
	expandOpt.Skip = nil
	return expandOpt
}

func buildCompositeKey(values []interface{}) string {
	if len(values) == 1 {
		// Concrete types only: named types and custom formatters must retain
		// fmt's exact %T:%v representation.
		switch value := normalizeKeyValue(values[0]).(type) {
		case int:
			return signedScalarKey("int:", int64(value))
		case int8:
			return signedScalarKey("int8:", int64(value))
		case int16:
			return signedScalarKey("int16:", int64(value))
		case int32:
			return signedScalarKey("int32:", int64(value))
		case int64:
			return signedScalarKey("int64:", value)
		case uint:
			return unsignedScalarKey("uint:", uint64(value))
		case uint8:
			return unsignedScalarKey("uint8:", uint64(value))
		case uint16:
			return unsignedScalarKey("uint16:", uint64(value))
		case uint32:
			return unsignedScalarKey("uint32:", uint64(value))
		case uint64:
			return unsignedScalarKey("uint64:", value)
		case uintptr:
			return unsignedScalarKey("uintptr:", uint64(value))
		case string:
			return "string:" + value + "|"
		case bool:
			if value {
				return "bool:true|"
			}
			return "bool:false|"
		}
	}
	var builder strings.Builder
	for _, value := range values {
		normalized := normalizeKeyValue(value)
		component := fmt.Sprintf("%T:%v", normalized, normalized)
		// Frame composite key components by length, not an ambiguous
		// separator which may be part of a legitimate string key.
		if len(values) > 1 {
			builder.WriteString(strconv.Itoa(len(component)))
			builder.WriteByte(':')
		}
		builder.WriteString(component)
		builder.WriteByte('|')
	}
	return builder.String()
}

func signedScalarKey(prefix string, value int64) string {
	var scratch [32]byte
	key := append(scratch[:0], prefix...)
	key = strconv.AppendInt(key, value, 10)
	return string(append(key, '|'))
}

func unsignedScalarKey(prefix string, value uint64) string {
	var scratch [32]byte
	key := append(scratch[:0], prefix...)
	key = strconv.AppendUint(key, value, 10)
	return string(append(key, '|'))
}

func normalizeKeyValue(value interface{}) interface{} {
	if value == nil {
		return nil
	}
	rv := reflect.ValueOf(value)
	for rv.IsValid() && rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	if rv.IsValid() {
		return rv.Interface()
	}
	return nil
}

func maxBatchSize(constraintCount int) int {
	if constraintCount <= 0 {
		return 1
	}
	// maxArgs is a safety limit to avoid exceeding database parameter limits
	// (e.g., SQLite has a default limit of 999 parameters, so 900 provides a margin).
	const maxArgs = 900
	batch := maxArgs / constraintCount
	if batch < 1 {
		return 1
	}
	return batch
}

func getStructFieldValue(parentStruct reflect.Value, propName string) (interface{}, bool) {
	if !parentStruct.IsValid() || parentStruct.Kind() != reflect.Struct {
		return nil, false
	}

	field := parentStruct.FieldByName(propName)
	if field.IsValid() && field.CanInterface() {
		return field.Interface(), true
	}

	return nil, false
}

// applyNestedPerParentExpand recurses into already-loaded navigation property children
// to apply nested per-parent expand options (e.g. $expand=A($expand=B($top=1))).
// When A itself has no $top/$skip, it was loaded via GORM preload, but its children (B)
// may still need per-parent processing. This function collects all loaded A items across
// all parents and calls ApplyPerParentExpand on them so that B's $top is honoured.
func applyNestedPerParentExpand(db *gorm.DB, parentValues []reflect.Value, navProp *metadata.PropertyMetadata, nestedExpand []ExpandOption, targetMetadata *metadata.EntityMetadata) error {
	fieldName := navProp.FieldName
	if fieldName == "" {
		fieldName = navProp.Name
	}

	// Collect already-loaded child values as *TargetEntity pointers so that mutations
	// performed by ApplyPerParentExpand are reflected in the original parent structs.
	childPtrType := reflect.PointerTo(targetMetadata.EntityType)
	allChildren := reflect.MakeSlice(reflect.SliceOf(childPtrType), 0, 0)

	for _, parentVal := range parentValues {
		parentStruct := dereferenceValue(parentVal)
		if !parentStruct.IsValid() || parentStruct.Kind() != reflect.Struct {
			continue
		}

		field := parentStruct.FieldByName(fieldName)
		if !field.IsValid() {
			continue
		}

		switch field.Kind() {
		case reflect.Slice, reflect.Array:
			for i := 0; i < field.Len(); i++ {
				item := field.Index(i)
				switch item.Kind() {
				case reflect.Struct:
					if item.CanAddr() {
						allChildren = reflect.Append(allChildren, item.Addr())
					}
				case reflect.Ptr:
					if !item.IsNil() {
						allChildren = reflect.Append(allChildren, item)
					}
				}
			}
		case reflect.Struct:
			if field.CanAddr() {
				allChildren = reflect.Append(allChildren, field.Addr())
			}
		case reflect.Ptr:
			if !field.IsNil() {
				allChildren = reflect.Append(allChildren, field)
			}
		}
	}

	if allChildren.Len() == 0 {
		return nil
	}

	// ApplyPerParentExpand accepts an interface{} for results, so we wrap the collected
	// slice of child pointers in a reflect.New pointer so the function can dereference
	// it via reflect and iterate over the addressable child values.
	ptr := reflect.New(allChildren.Type())
	ptr.Elem().Set(allChildren)
	return ApplyPerParentExpand(db, ptr.Interface(), nestedExpand, targetMetadata)
}

func setNavigationValue(parentStruct reflect.Value, navProp *metadata.PropertyMetadata, value reflect.Value) error {
	if navProp == nil {
		return nil
	}

	if parentStruct.IsValid() && parentStruct.Kind() == reflect.Struct && !parentStruct.CanSet() && parentStruct.CanAddr() {
		parentStruct = parentStruct.Addr().Elem()
	}

	fieldName := navProp.FieldName
	if fieldName == "" {
		fieldName = navProp.Name
	}

	field := parentStruct.FieldByName(fieldName)
	if !field.IsValid() || !field.CanSet() {
		return nil
	}

	if field.Kind() == reflect.Slice {
		if value.Type().AssignableTo(field.Type()) {
			field.Set(value)
			return nil
		}
		if value.Type().ConvertibleTo(field.Type()) {
			field.Set(value.Convert(field.Type()))
		}
		return nil
	}

	// A single-valued relationship uses the first matching target row. The
	// zero value (or nil pointer) faithfully represents a missing relationship.
	if value.Len() == 0 {
		field.Set(reflect.Zero(field.Type()))
		return nil
	}
	child := value.Index(0)
	if child.Type().AssignableTo(field.Type()) {
		field.Set(child)
		return nil
	}
	if field.Kind() == reflect.Ptr && child.Type().AssignableTo(field.Type().Elem()) && child.CanAddr() {
		field.Set(child.Addr())
		return nil
	}
	if child.Type().ConvertibleTo(field.Type()) {
		field.Set(child.Convert(field.Type()))
	}

	return nil
}
