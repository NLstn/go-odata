package response

import (
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/query"
)

type propertySelectContextKey struct{}
type propertySelectContext struct {
	options  []query.CollectionSelectOption
	complex  []query.ComplexSelectOption
	selected []string
}

// WithPropertySelectOptions passes validated property-local options to the
// response writers. Never reparse them in the serialization phase.
func WithPropertySelectOptions(r *http.Request, options *query.QueryOptions) *http.Request {
	if !options.HasPropertySelectOptions() {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), propertySelectContextKey{}, propertySelectContext{options.SelectCollections, options.SelectComplex, options.Select}))
}
func collectionSelectOptions(r *http.Request) []query.CollectionSelectOption {
	if selection, ok := r.Context().Value(propertySelectContextKey{}).(propertySelectContext); ok {
		return selection.options
	}
	return nil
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
	return ok && (len(selection.options) > 0 || len(selection.complex) > 0)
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
	options := collectionSelectOptions(r)
	if !HasPropertySelectOptions(r) {
		return nil
	}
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
	if selection, ok := r.Context().Value(propertySelectContextKey{}).(propertySelectContext); ok {
		for _, option := range selection.complex {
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
	}
	return nil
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
