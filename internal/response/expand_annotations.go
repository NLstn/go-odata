package response

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
)

// ApplyExpandOptionToValue applies nested expand annotations and returns updated value and optional count.
func ApplyExpandOptionToValue(value interface{}, expandOpt *query.ExpandOption, targetMetadata *metadata.EntityMetadata) (interface{}, *int) {
	return ApplyExpandedValue(value, expandOpt, targetMetadata, reflect.Value{}, nil, nil)
}

// ApplyExpandedValue retains the pre-pagination count of the actual materialized
// parent/page, before wire projection or conversion to references. A replacement
// page for which the exact count is unknown must not acquire a fabricated count.
func ApplyExpandedValue(value interface{}, expandOpt *query.ExpandOption, targetMetadata *metadata.EntityMetadata, parent reflect.Value, parentMetadata *metadata.EntityMetadata, counts *query.ExpandedCounts) (interface{}, *int) {
	var ancestors []string
	if expandOpt != nil && (expandOpt.CycleReferences || query.HasCycleReferences(expandOpt.Expand)) {
		if id := cycleEntityID(parent, parentMetadata); id != "" {
			ancestors = append(ancestors, id)
		}
	}
	return applyExpandedValue(value, expandOpt, targetMetadata, parent, parentMetadata, counts, ancestors)
}

func applyExpandedValue(value interface{}, expandOpt *query.ExpandOption, targetMetadata *metadata.EntityMetadata, parent reflect.Value, parentMetadata *metadata.EntityMetadata, counts *query.ExpandedCounts, ancestors []string) (interface{}, *int) {
	if expandOpt == nil {
		return value, nil
	}
	var count *int
	if expandOpt.Count {
		if expandOpt.CountOnly || expandOpt.Top != nil || expandOpt.Skip != nil {
			count = counts.Count(expandOpt, parent, reflect.ValueOf(value), parentMetadata, targetMetadata)
		} else {
			count = expandedCollectionCount(value)
		}
	}
	if expandOpt.CountOnly {
		return nil, count
	}
	updatedValue := value
	if expandOpt.Top != nil && value != nil {
		if limited, truncated := TruncateExpandedCollectionToTop(reflect.ValueOf(value), *expandOpt.Top); truncated {
			updatedValue = limited.Interface()
		}
	}
	if expandOpt.IsRef {
		return toEntityReferences(updatedValue, targetMetadata), count
	}
	if len(expandOpt.Select) > 0 && targetMetadata != nil {
		updatedValue = query.ProjectExpandedSelection(updatedValue, expandOpt.Select, expandOpt.Expand, targetMetadata, expandedWireValue)
	}
	if expandOpt.CycleReferences || len(ancestors) > 0 || query.HasCycleReferences(expandOpt.Expand) {
		updatedValue = applyRecursiveValue(updatedValue, expandOpt, targetMetadata, counts, ancestors)
	} else {
		updatedValue = applyNestedExpandAnnotations(updatedValue, expandOpt.Expand, targetMetadata, counts)
	}
	return updatedValue, count
}

// Cycle identity is taken only from complete keys in the actual materialized
// entity (possibly projected or hook-redacted), never from a request path or
// a storage reread. Canonical key literals handle composite and string keys.
func cycleEntityID(v reflect.Value, md *metadata.EntityMetadata) string {
	if md == nil || len(md.KeyProperties) == 0 || md.EntitySetName == "" {
		return ""
	}
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return ""
		}
		v = v.Elem()
	}
	if !v.IsValid() || !v.CanInterface() {
		return ""
	}
	entity := v.Interface()
	parts := make([]string, 0, len(md.KeyProperties))
	for _, p := range md.KeyProperties {
		key, ok := metadata.ReadPropertyValue(entity, p)
		if !ok || key == nil {
			return ""
		}
		k := reflect.ValueOf(key)
		for k.IsValid() && (k.Kind() == reflect.Pointer || k.Kind() == reflect.Interface) {
			if k.IsNil() {
				return ""
			}
			k = k.Elem()
		}
		if !k.IsValid() || !k.CanInterface() {
			return ""
		}
		value := k.Interface()
		if k.Kind() == reflect.String {
			value = k.String()
		}
		literal := formatPropertyKeyLiteral(value, p)
		if len(md.KeyProperties) == 1 {
			return md.EntitySetName + "(" + literal + ")"
		}
		parts = append(parts, p.JsonName+"="+literal)
	}
	return md.EntitySetName + "(" + strings.Join(parts, ",") + ")"
}

func applyRecursiveValue(value interface{}, opt *query.ExpandOption, md *metadata.EntityMetadata, counts *query.ExpandedCounts, ancestors []string) interface{} {
	v := reflect.ValueOf(value)
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return nil
		}
		v = v.Elem()
	}
	if !v.IsValid() {
		return value
	}
	if v.Kind() == reflect.Slice || v.Kind() == reflect.Array {
		if v.Kind() == reflect.Slice && v.IsNil() {
			return value
		}
		out := make([]interface{}, v.Len())
		for i := range out {
			out[i] = applyRecursiveValue(v.Index(i).Interface(), opt, md, counts, ancestors)
		}
		return out
	}
	if id := cycleEntityID(v, md); id != "" {
		if opt.CycleReferences && slices.Contains(ancestors, id) {
			return map[string]interface{}{"@odata.id": id}
		}
		// The slice capacity is clipped so sibling branches cannot overwrite
		// another branch's ancestry while recursive serialization proceeds.
		ancestors = append(ancestors[:len(ancestors):len(ancestors)], id)
	}
	return applyNestedExpandAnnotationsWithPath(value, opt.Expand, md, counts, ancestors)
}

// toEntityReferences converts an entity or slice of entities to the minimal entity-reference
// representation required by OData spec §5.1.3 when $expand uses the /$ref suffix.
// Each reference is a map containing only @odata.id built from the entity set name and key.
func toEntityReferences(value interface{}, md *metadata.EntityMetadata) interface{} {
	if value == nil || md == nil {
		return nil
	}

	val := reflect.ValueOf(value)
	for val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return nil
		}
		val = val.Elem()
	}

	switch val.Kind() {
	case reflect.Slice, reflect.Array:
		refs := make([]interface{}, val.Len())
		for i := 0; i < val.Len(); i++ {
			refs[i] = entityToReference(val.Index(i), md)
		}
		return refs
	default:
		return entityToReference(val, md)
	}
}

// entityToReference builds a single {"@odata.id": "EntitySet(key)"} map for one entity.
func entityToReference(val reflect.Value, md *metadata.EntityMetadata) map[string]interface{} {
	for val.Kind() == reflect.Ptr {
		if val.IsNil() {
			return nil
		}
		val = val.Elem()
	}

	keySegment := buildKeySegmentForRef(val, md)
	if keySegment == "" || md.EntitySetName == "" {
		return map[string]interface{}{}
	}
	return map[string]interface{}{
		"@odata.id": md.EntitySetName + "(" + keySegment + ")",
	}
}

// buildKeySegmentForRef extracts the key segment string from an entity value using metadata.
func buildKeySegmentForRef(val reflect.Value, md *metadata.EntityMetadata) string {
	if len(md.KeyProperties) == 0 {
		return ""
	}

	if val.Kind() == reflect.Map {
		return buildKeySegmentForRefFromMap(val, md)
	}

	if val.Kind() != reflect.Struct {
		return ""
	}

	if len(md.KeyProperties) == 1 {
		kp := md.KeyProperties[0]
		fv := findFieldByName(val, kp.FieldName, kp.Name)
		if !fv.IsValid() {
			return ""
		}
		return formatRefKeyValue(fv)
	}

	var b strings.Builder
	for i, kp := range md.KeyProperties {
		fv := findFieldByName(val, kp.FieldName, kp.Name)
		if !fv.IsValid() {
			continue
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(kp.JsonName)
		b.WriteByte('=')
		if fv.Kind() == reflect.String {
			b.WriteByte('\'')
			b.WriteString(fv.String())
			b.WriteByte('\'')
		} else {
			b.WriteString(formatRefKeyValue(fv))
		}
	}
	return b.String()
}

func buildKeySegmentForRefFromMap(val reflect.Value, md *metadata.EntityMetadata) string {
	if len(md.KeyProperties) == 1 {
		kp := md.KeyProperties[0]
		v := val.MapIndex(reflect.ValueOf(kp.JsonName))
		if !v.IsValid() {
			v = val.MapIndex(reflect.ValueOf(kp.Name))
		}
		if !v.IsValid() {
			return ""
		}
		elem := v.Elem()
		if elem.Kind() == reflect.String {
			return "'" + elem.String() + "'"
		}
		return fmt.Sprintf("%v", elem.Interface())
	}

	var b strings.Builder
	for i, kp := range md.KeyProperties {
		v := val.MapIndex(reflect.ValueOf(kp.JsonName))
		if !v.IsValid() {
			v = val.MapIndex(reflect.ValueOf(kp.Name))
		}
		if !v.IsValid() {
			continue
		}
		if i > 0 {
			b.WriteByte(',')
		}
		elem := v.Elem()
		b.WriteString(kp.JsonName)
		b.WriteByte('=')
		if elem.Kind() == reflect.String {
			b.WriteByte('\'')
			b.WriteString(elem.String())
			b.WriteByte('\'')
		} else {
			b.WriteString(fmt.Sprintf("%v", elem.Interface()))
		}
	}
	return b.String()
}

// findFieldByName locates a struct field by its Go field name or JSON name.
func findFieldByName(val reflect.Value, fieldName, fallbackName string) reflect.Value {
	t := val.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Name == fieldName || f.Name == fallbackName {
			return val.Field(i)
		}
		if tag := f.Tag.Get("json"); tag != "" {
			parts := strings.SplitN(tag, ",", 2)
			if parts[0] == fieldName || parts[0] == fallbackName {
				return val.Field(i)
			}
		}
	}
	return reflect.Value{}
}

func formatRefKeyValue(v reflect.Value) string {
	switch v.Kind() {
	case reflect.String:
		return "'" + v.String() + "'"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fmt.Sprintf("%d", v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return fmt.Sprintf("%d", v.Uint())
	default:
		return fmt.Sprintf("%v", v.Interface())
	}
}

// ApplyExpandAnnotationsToMap applies expand annotations to a map-based entity representation.
func ApplyExpandAnnotationsToMap(entityMap map[string]interface{}, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts) map[string]interface{} {
	if counts != nil || hasNestedPropertySelect(expandOptions) || query.HasCountOnlyExpand(expandOptions) || query.HasCycleReferences(expandOptions) {
		entityMap = maps.Clone(entityMap)
	}
	return applyNestedExpandAnnotationsToMap(entityMap, expandOptions, metadata, counts)
}

func applyNestedExpandAnnotations(value interface{}, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts) interface{} {
	return applyNestedExpandAnnotationsWithPath(value, expandOptions, metadata, counts, nil)
}
func applyNestedExpandAnnotationsWithPath(value interface{}, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts, ancestors []string) interface{} {
	if value == nil || len(expandOptions) == 0 || metadata == nil {
		return value
	}

	val := reflect.ValueOf(value)
	switch val.Kind() {
	case reflect.Ptr:
		if val.IsNil() {
			return value
		}
		return applyNestedExpandAnnotationsWithPath(val.Elem().Interface(), expandOptions, metadata, counts, ancestors)
	case reflect.Slice, reflect.Array:
		result := make([]interface{}, val.Len())
		for i := 0; i < val.Len(); i++ {
			result[i] = applyNestedExpandAnnotationsWithPath(val.Index(i).Interface(), expandOptions, metadata, counts, ancestors)
		}
		return result
	case reflect.Struct:
		return applyNestedExpandAnnotationsToStructWithPath(val, expandOptions, metadata, counts, ancestors)
	case reflect.Map:
		if val.Type().Key().Kind() != reflect.String {
			return value
		}
		entityMap, ok := value.(map[string]interface{})
		if !ok {
			converted := make(map[string]interface{}, val.Len())
			iter := val.MapRange()
			for iter.Next() {
				converted[iter.Key().String()] = iter.Value().Interface()
			}
			entityMap = converted
		}
		if counts != nil || hasNestedPropertySelect(expandOptions) || query.HasCountOnlyExpand(expandOptions) || len(ancestors) > 0 || query.HasCycleReferences(expandOptions) {
			entityMap = maps.Clone(entityMap)
		}
		return applyNestedExpandAnnotationsToMapWithPath(entityMap, expandOptions, metadata, counts, ancestors)
	default:
		return value
	}
}

func applyNestedExpandAnnotationsToStructWithPath(entityVal reflect.Value, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts, ancestors []string) map[string]interface{} {
	result := make(map[string]interface{})

	if !entityVal.IsValid() {
		return result
	}

	if entityVal.Kind() == reflect.Ptr {
		if entityVal.IsNil() {
			return result
		}
		entityVal = entityVal.Elem()
	}

	if entityVal.Kind() != reflect.Struct {
		return result
	}

	entityType := entityVal.Type()
	fieldInfos := getFieldInfos(entityType)

	for i := 0; i < entityVal.NumField(); i++ {
		info := fieldInfos[i]
		if !info.IsExported {
			continue
		}
		if info.JsonName == "" {
			continue
		}

		field := entityType.Field(i)
		fieldVal := entityVal.Field(i)
		jsonName := info.JsonName

		propMeta := metadata.FindProperty(field.Name)
		if propMeta != nil && propMeta.IsNavigationProp {
			expandOpt := query.FindExpandOption(expandOptions, propMeta.Name, propMeta.JsonName)
			if expandOpt != nil {
				targetMetadata, err := metadata.ResolveNavigationTarget(propMeta.Name)
				if err == nil {
					updatedValue, count := applyExpandedValue(fieldVal.Interface(), expandOpt, targetMetadata, entityVal, metadata, counts, ancestors)
					if !expandOpt.CountOnly {
						result[jsonName] = updatedValue
					}
					if count != nil {
						result[jsonName+"@odata.count"] = *count
					}
					continue
				}
			}
		}

		if propMeta != nil && propMeta.IsStringCollection {
			result[jsonName] = StringCollectionJSONValue(fieldVal)
		} else {
			result[jsonName] = EncodeEdmBinary(fieldVal.Interface())
		}
	}

	return result
}

func applyNestedExpandAnnotationsToMap(entityMap map[string]interface{}, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts) map[string]interface{} {
	var ancestors []string
	if query.HasCycleReferences(expandOptions) {
		if id := cycleEntityID(reflect.ValueOf(entityMap), metadata); id != "" {
			ancestors = append(ancestors, id)
		}
	}
	return applyNestedExpandAnnotationsToMapWithPath(entityMap, expandOptions, metadata, counts, ancestors)
}
func applyNestedExpandAnnotationsToMapWithPath(entityMap map[string]interface{}, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts, ancestors []string) map[string]interface{} {
	for i := range expandOptions {
		opt := &expandOptions[i]
		propMeta := metadata.FindNavigationProperty(opt.NavigationProperty)
		if propMeta == nil {
			continue
		}

		value, key := findMapValue(entityMap, propMeta)
		if key == "" {
			continue
		}

		targetMetadata, err := metadata.ResolveNavigationTarget(propMeta.Name)
		if err != nil {
			continue
		}

		updatedValue, count := applyExpandedValue(value, opt, targetMetadata, reflect.ValueOf(entityMap), metadata, counts, ancestors)
		if opt.CountOnly {
			delete(entityMap, key)
		} else {
			entityMap[key] = updatedValue
		}
		if count != nil {
			entityMap[propMeta.JsonName+"@odata.count"] = *count
		}
	}

	return entityMap
}

func findMapValue(entityMap map[string]interface{}, propMeta *metadata.PropertyMetadata) (interface{}, string) {
	if propMeta == nil {
		return nil, ""
	}
	if val, ok := entityMap[propMeta.JsonName]; ok {
		return val, propMeta.JsonName
	}
	if val, ok := entityMap[propMeta.Name]; ok {
		return val, propMeta.Name
	}
	return nil, ""
}

func expandedCollectionCount(value interface{}) *int {
	if value == nil {
		return nil
	}

	val := reflect.ValueOf(value)
	switch val.Kind() {
	case reflect.Slice, reflect.Array:
		count := val.Len()
		return &count
	case reflect.Ptr:
		if val.IsNil() {
			count := 0
			return &count
		}
		return expandedCollectionCount(val.Elem().Interface())
	default:
		return nil
	}
}

// expandedWireValue converts ordinary selected values to their existing
// expanded JSON representation, including an empty structural string collection.
func expandedWireValue(prop *metadata.PropertyMetadata, value interface{}) interface{} {
	if prop != nil && prop.IsStringCollection {
		if value == nil {
			return []string{}
		}
		return StringCollectionJSONValue(reflect.ValueOf(value))
	}
	return EncodeEdmBinary(value)
}
