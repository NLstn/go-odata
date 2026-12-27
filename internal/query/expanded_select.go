package query

import (
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// ProjectExpandedSelection projects only values already present in an expanded
// entity or collection. It preserves keys and explicitly expanded relationships,
// and never reads a missing member from storage. Both the parent projection and
// the response writer use the same path/union semantics. The optional converter
// is used by the response writer to normalize wire values.
func ProjectExpandedSelection(value interface{}, selected []string, expanded []ExpandOption, md *metadata.EntityMetadata, convert func(*metadata.PropertyMetadata, interface{}) interface{}) interface{} {
	if value == nil || len(selected) == 0 || md == nil {
		return value
	}
	fields, _, complexFields := splitSelectedPaths(selected, md)
	wildcard := fields["*"]
	keys := make(map[string]bool, len(md.KeyProperties)*2)
	for _, key := range md.KeyProperties {
		keys[key.Name] = true
		keys[key.JsonName] = true
	}
	properties := make(map[string]*metadata.PropertyMetadata, len(md.Properties)*2)
	for i := range md.Properties {
		prop := &md.Properties[i]
		properties[prop.Name] = prop
		properties[prop.JsonName] = prop
	}
	project := func(item reflect.Value) map[string]interface{} {
		for item.IsValid() && (item.Kind() == reflect.Pointer || item.Kind() == reflect.Interface) {
			if item.IsNil() {
				return nil
			}
			item = item.Elem()
		}
		if !item.IsValid() {
			return nil
		}
		result := make(map[string]interface{})
		add := func(name, jsonName string, fieldValue reflect.Value) {
			if jsonName == "-" {
				return
			}
			prop := properties[name]
			if prop == nil {
				prop = properties[jsonName]
			}
			whole := fields[name] || fields[jsonName] || keys[name] || keys[jsonName]
			members := complexFields[name]
			if len(members) == 0 {
				members = complexFields[jsonName]
			}
			var expand *ExpandOption
			if prop != nil {
				whole = whole || keys[prop.Name] || keys[prop.JsonName] || fields[prop.Name] || fields[prop.JsonName]
				if len(members) == 0 {
					members = complexFields[prop.Name]
					if len(members) == 0 {
						members = complexFields[prop.JsonName]
					}
				}
				if wildcard && !prop.IsNavigationProp && !prop.IsStream {
					whole = true
				}
				if prop.IsNavigationProp {
					expand = FindExpandOption(expanded, prop.Name, prop.JsonName)
				}
			} else if wildcard && md.IsOpenType && item.Kind() == reflect.Map {
				whole = true
			}
			whole = whole || expand != nil
			if !whole && len(members) == 0 && !strings.HasPrefix(jsonName, "@") {
				return
			}
			v := fieldValue.Interface()
			// Early parent projection retains the same nested select behavior;
			// the response separately handles nested annotations and pagination.
			if expand != nil && convert == nil && len(expand.Select) > 0 {
				if target, err := md.ResolveNavigationTarget(prop.Name); err == nil {
					v = ProjectExpandedSelection(v, expand.Select, expand.Expand, target, nil)
				}
			}
			if !whole && len(members) > 0 {
				v = applySelectToComplexValue(v, members)
			}
			if convert != nil {
				v = convert(prop, v)
			}
			result[jsonName] = v
		}
		switch item.Kind() {
		case reflect.Struct:
			for i := 0; i < item.NumField(); i++ {
				field := item.Type().Field(i)
				fv := item.Field(i)
				if !fv.CanInterface() {
					continue
				}
				name := field.Name
				if tag := strings.SplitN(field.Tag.Get("json"), ",", 2)[0]; tag != "" {
					name = tag
				}
				add(field.Name, name, fv)
			}
		case reflect.Map:
			if item.Type().Key().Kind() != reflect.String {
				return result
			}
			iter := item.MapRange()
			for iter.Next() {
				name := iter.Key().String()
				add(name, name, iter.Value())
			}
		}
		return result
	}
	val := reflect.ValueOf(value)
	for val.Kind() == reflect.Pointer || val.Kind() == reflect.Interface {
		if val.IsNil() {
			return value
		}
		val = val.Elem()
	}
	if val.Kind() == reflect.Slice || val.Kind() == reflect.Array {
		out := make([]map[string]interface{}, val.Len())
		for i := range out {
			out[i] = project(val.Index(i))
		}
		return out
	}
	return project(val)
}
