package response

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
)

type propertySelectContextKey struct{}
type propertySelectContext struct {
	options  []query.CollectionSelectOption
	complex  []query.ComplexSelectOption
	selected []string
	expanded []query.ExpandOption
	metadata *metadata.EntityMetadata
}

// WithPropertySelectOptions passes validated property-local options to the
// response writers. Never reparse them in the serialization phase.
func WithPropertySelectOptions(r *http.Request, options *query.QueryOptions, md *metadata.EntityMetadata) *http.Request {
	if !options.HasPropertySelectOptions() {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), propertySelectContextKey{}, propertySelectContext{options: options.SelectCollections, complex: options.SelectComplex, selected: options.Select, expanded: options.Expand, metadata: md}))
}
func propertySelectProjection(r *http.Request) []string {
	if selection, ok := r.Context().Value(propertySelectContextKey{}).(propertySelectContext); ok {
		return selection.selected
	}
	return nil
}

// HasPropertySelectOptions reports whether the validated response-local options are present.
func HasPropertySelectOptions(r *http.Request) bool {
	selection, ok := r.Context().Value(propertySelectContextKey{}).(propertySelectContext)
	return ok && (len(selection.options) > 0 || len(selection.complex) > 0 || hasNestedPropertySelect(selection.expanded))
}

func hasNestedPropertySelect(expanded []query.ExpandOption) bool {
	for _, opt := range expanded {
		if opt.HasPropertySelectOptions() {
			return true
		}
	}
	return false
}

// collectionStrings uses the JSON representation of a declared string
// collection, preserving custom collection marshalers and never taking
// ownership of a data source's or hook's slice.
func collectionStrings(value interface{}) ([]string, error) {
	if value == nil {
		return []string{}, nil
	}
	v := reflect.ValueOf(value)
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return []string{}, nil
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Slice && v.Kind() != reflect.Array {
		return nil, fmt.Errorf("expected a collection of strings")
	}
	result := make([]string, 0, v.Len())
	// Honor JSON marshalers instead of reading their underlying unredacted fields.
	_, customJSON := value.(json.Marshaler)
	_, customText := value.(encoding.TextMarshaler)
	// Only the plain string element representation is safe to read
	// directly. Hook-provided custom values use their JSON wire shape.
	if customJSON || customText || v.Type().Elem() != reflect.TypeFor[string]() {
		b, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		var wire []interface{}
		if err = json.Unmarshal(b, &wire); err != nil {
			return nil, err
		}
		for _, item := range wire {
			display, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected a non-null string collection member")
			}
			result = append(result, display)
		}
		return result, nil
	}
	for i := 0; i < v.Len(); i++ {
		result = append(result, v.Index(i).String())
	}
	return result, nil
}

// ApplyPropertySelectOptions operates only on the already materialized
// response representation. An absent (e.g. redacted) property stays absent.
// Count uses the collection size before local top/skip.
func ApplyPropertySelectOptions(r *http.Request, object interface{}) error {
	selection, ok := r.Context().Value(propertySelectContextKey{}).(propertySelectContext)
	if !ok || !HasPropertySelectOptions(r) || object == nil {
		return nil
	}
	return applyPropertySelectAt(r, object, selection.options, selection.complex, selection.expanded, selection.metadata)
}

func applyPropertySelectAt(r *http.Request, object interface{}, options []query.CollectionSelectOption, complex []query.ComplexSelectOption, expanded []query.ExpandOption, md *metadata.EntityMetadata) error {
	var values map[string]interface{}
	var set func(string, interface{})
	var remove func(string)
	switch obj := object.(type) {
	case *OrderedMap:
		values, set, remove = obj.ToMap(), obj.Set, obj.Delete
	case map[string]interface{}:
		values = obj
		set = func(k string, v interface{}) { obj[k] = v }
		remove = func(k string) { delete(obj, k) }
	default:
		return fmt.Errorf("cannot apply collection select options to %T", object)
	}
	for _, option := range options {
		if option.CountOnly && (option.OrderBy != nil || option.Top != nil || option.Skip != nil) {
			return fmt.Errorf("invalid count-only collection options")
		}
		raw, exists := values[option.Property]
		if !exists {
			continue
		}
		values, err := collectionStrings(raw)
		if err != nil {
			return fmt.Errorf("collection %q: %w", option.Property, err)
		}
		// A count-only path filters the count, not a separately requested
		// full collection. Keep the unfiltered owned copy for that union.
		original := values
		if option.Filter != nil || option.Search != nil {
			if option.CountOnly && option.IncludeValue {
				values = slices.Clone(values)
			}
			values = slices.DeleteFunc(values, func(item string) bool {
				return !option.Filter.Matches(item) || !option.Search.Matches(item)
			})
		}
		count := int64(len(values))
		if option.OrderBy != nil {
			slices.SortFunc(values, func(a, b string) int {
				if option.OrderBy.Descending {
					return strings.Compare(b, a)
				}
				return strings.Compare(a, b)
			})
		}
		if option.Skip != nil {
			if *option.Skip < 0 {
				return fmt.Errorf("invalid collection skip")
			}
			values = values[min(*option.Skip, len(values)):]
		}
		if option.Top != nil {
			if *option.Top < 0 {
				return fmt.Errorf("invalid collection top")
			}
			values = values[:min(*option.Top, len(values))]
		}
		if option.Count || option.CountOnly {
			key := option.Property + "@odata.count"
			// OrderedMap is serialized in insertion order. Put count before value
			// where the property already exists.
			if obj, ok := object.(*OrderedMap); ok {
				obj.InsertAfter("", key, countValue(r, count))
				obj.Delete(option.Property)
			} else {
				set(key, countValue(r, count))
			}
		}
		if option.CountOnly {
			if !option.IncludeValue {
				remove(option.Property)
				continue
			}
			values = original
		}
		set(option.Property, values)
	}
	for _, option := range complex {
		raw, exists := values[option.Property]
		if !exists {
			continue
		}
		computed, err := applyComplexSelect(r, raw, option)
		if err != nil {
			return err
		}
		set(option.Property, computed)
	}
	for _, opt := range expanded {
		if !opt.HasPropertySelectOptions() {
			continue
		}
		prop := md.FindNavigationProperty(opt.NavigationProperty)
		if prop == nil {
			return fmt.Errorf("missing expanded property metadata for %q", opt.NavigationProperty)
		}
		name := prop.JsonName
		raw, exists := values[name]
		if !exists && prop.Name != name {
			name = prop.Name
			raw, exists = values[name]
		}
		if !exists {
			continue
		}
		target, err := md.ResolveNavigationTarget(prop.Name)
		if err != nil {
			return err
		}
		projected, err := applyExpandedPropertySelect(r, raw, opt, target)
		if err != nil {
			return err
		}
		set(name, projected)
	}
	return nil
}

// applyExpandedPropertySelect walks only already prepared child entities.
// Copy maps and collections before rewriting them; hooks may own them.
func applyExpandedPropertySelect(r *http.Request, raw interface{}, opt query.ExpandOption, md *metadata.EntityMetadata) (interface{}, error) {
	if raw == nil {
		return nil, nil
	}
	v := reflect.ValueOf(raw)
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil, nil
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		out := make([]interface{}, v.Len())
		for i := range out {
			child, err := applyExpandedPropertySelect(r, v.Index(i).Interface(), opt, md)
			if err != nil {
				return nil, err
			}
			out[i] = child
		}
		return out, nil
	case reflect.Map:
		if v.IsNil() {
			return nil, nil
		}
		entity, ok := v.Interface().(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("unexpected expanded entity map type %T", raw)
		}
		out := maps.Clone(entity)
		if err := applyPropertySelectAt(r, out, opt.SelectCollections, opt.SelectComplex, opt.Expand, md); err != nil {
			return nil, err
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unexpected expanded selection value %T", raw)
	}
}

// applyPropertySelectToItems rewrites only the response maps prepared by
// addNavigationLinks; that writer copies any maps supplied by data sources or hooks.
func applyPropertySelectToItems(r *http.Request, items []interface{}) error {
	if !HasPropertySelectOptions(r) {
		return nil
	}
	for _, obj := range items {
		if err := ApplyPropertySelectOptions(r, obj); err != nil {
			return err
		}
	}
	return nil
}
