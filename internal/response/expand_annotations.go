package response

import (
	"fmt"
	"maps"
	"reflect"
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
	updatedValue = applyNestedExpandAnnotations(updatedValue, expandOpt.Expand, targetMetadata, counts)
	return updatedValue, count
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
	if counts != nil || hasNestedPropertySelect(expandOptions) || query.HasCountOnlyExpand(expandOptions) {
		entityMap = maps.Clone(entityMap)
	}
	return applyNestedExpandAnnotationsToMap(entityMap, expandOptions, metadata, counts)
}

func applyNestedExpandAnnotations(value interface{}, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts) interface{} {
	if value == nil || len(expandOptions) == 0 || metadata == nil {
		return value
	}

	val := reflect.ValueOf(value)
	switch val.Kind() {
	case reflect.Ptr:
		if val.IsNil() {
			return value
		}
		return applyNestedExpandAnnotations(val.Elem().Interface(), expandOptions, metadata, counts)
	case reflect.Slice, reflect.Array:
		result := make([]interface{}, val.Len())
		for i := 0; i < val.Len(); i++ {
			result[i] = applyNestedExpandAnnotations(val.Index(i).Interface(), expandOptions, metadata, counts)
		}
		return result
	case reflect.Struct:
		return applyNestedExpandAnnotationsToStruct(val, expandOptions, metadata, counts)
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
		if counts != nil || hasNestedPropertySelect(expandOptions) || query.HasCountOnlyExpand(expandOptions) {
			entityMap = maps.Clone(entityMap)
		}
		return applyNestedExpandAnnotationsToMap(entityMap, expandOptions, metadata, counts)
	default:
		return value
	}
}

func applyNestedExpandAnnotationsToStruct(entityVal reflect.Value, expandOptions []query.ExpandOption, metadata *metadata.EntityMetadata, counts *query.ExpandedCounts) map[string]interface{} {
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
					updatedValue, count := ApplyExpandedValue(fieldVal.Interface(), expandOpt, targetMetadata, entityVal, metadata, counts)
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

		updatedValue, count := ApplyExpandedValue(value, opt, targetMetadata, reflect.ValueOf(entityMap), metadata, counts)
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
