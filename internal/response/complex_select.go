package response

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
)

// complexContextProjection describes the requested logical projection, not
// the full source complex value which the evaluator needs.
func complexContextProjection(r *http.Request, selected []string) []string {
	selection, ok := r.Context().Value(propertySelectContextKey{}).(propertySelectContext)
	if !ok {
		return selected
	}
	return complexContextProjectionFor(selected, selection.complex)
}

func complexContextProjectionFor(selected []string, options []query.ComplexSelectOption) []string {
	if len(options) == 0 {
		return selected
	}
	out := make([]string, 0, len(selected))
	for _, name := range selected {
		var narrowed bool
		for _, option := range options {
			if name == option.Property && !option.IncludeValue && len(option.Select) > 0 && !slices.Contains(option.Select, "*") {
				for _, member := range option.Select {
					path := name + "/" + member
					if !slices.Contains(out, path) {
						out = append(out, path)
					}
				}
				narrowed = true
				break
			}
		}
		if !narrowed && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// applyComplexSelect works from the authorized wire shape. UseNumber avoids
// converting large integers to float64, including values supplied by hooks.
// Never mutate or reread a source object; omitted dependencies stay omitted.
func applyComplexSelect(r *http.Request, raw interface{}, option query.ComplexSelectOption) (interface{}, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var values map[string]interface{}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err = d.Decode(&values); err != nil {
		return nil, err
	}
	if values == nil {
		return nil, nil
	}
	all := option.IncludeValue || len(option.Select) == 0 || slices.Contains(option.Select, "*")
	selected := func(name string) bool { return all || slices.Contains(option.Select, name) }
	result := NewOrderedMapWithCapacity(len(values) + len(option.Expressions)*2)
	// Preserve existing property controls immediately before each member.
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if strings.HasPrefix(k, "@") {
			result.Set(k, values[k])
		}
	}
	ieee := GetIEEE754Compatible(r)
	for _, k := range keys {
		if strings.Contains(k, "@") {
			continue
		}
		if !selected(k) {
			continue
		}
		for _, annotation := range keys {
			if strings.HasPrefix(annotation, k+"@") {
				result.Set(annotation, values[annotation])
			}
		}
		value := values[k]
		if option.IsInt64Member(k) && value != nil {
			var n int64
			var err error
			switch v := value.(type) {
			case json.Number:
				n, err = v.Int64()
			case string:
				n, err = strconv.ParseInt(v, 10, 64)
			default:
				err = fmt.Errorf("expected integer")
			}
			if err != nil {
				return nil, fmt.Errorf("invalid declared Int64 member %q: %w", k, err)
			}
			if ieee {
				value = strconv.FormatInt(n, 10)
			} else {
				value = n
			}
		}
		result.Set(k, value)
	}
	metadataLevel := GetODataMetadataLevel(r)
	omitNulls := preference.ParsePrefer(r).OmitsNulls()
	for _, expr := range option.Expressions {
		if _, exists := values[expr.Alias]; exists {
			return nil, fmt.Errorf("complex compute alias conflicts with a returned property")
		}
		if !selected(expr.Alias) {
			continue
		}
		v, present, err := expr.Evaluate(values)
		if err != nil {
			return nil, err
		}
		if !present || v == nil && omitNulls {
			continue
		}
		if expr.Type == metadata.PrimitiveTypeInt64 && v != nil && ieee {
			n, ok := v.(int64)
			if !ok {
				return nil, fmt.Errorf("invalid computed Int64 result")
			}
			v = strconv.FormatInt(n, 10)
		}
		if metadataLevel != "none" && (expr.Type != metadata.PrimitiveTypeDouble && expr.Type != metadata.PrimitiveTypeString || v == nil) {
			result.Set(expr.Alias+"@odata.type", "#"+strings.TrimPrefix(string(expr.Type), "Edm."))
		}
		result.Set(expr.Alias, v)
	}
	return result, nil
}
