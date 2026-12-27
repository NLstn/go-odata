package query

import (
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
)

// ExpandedCounts carries counts calculated before pagination for a single read.
// Keys are the actual expand option instance and the materialized parent's key,
// never a shared cache entry or a request-supplied key alone.
type ExpandedCounts struct {
	byOption map[*ExpandOption]map[string]expandedCount
	replaced bool
}

type expandedCount struct {
	total int
	page  []string
}

type expandedCountsContextKey struct{}

// WithExpandedCounts avoids creating request state for ordinary queries. Decode
// escaped option names as well as the usual $expand/$count spelling.
func WithExpandedCounts(ctx context.Context, rawQuery string) context.Context {
	// Inspect only the outer query-option names. Ordinary filters, even
	// long encoded expressions, need no decoding or request-state allocation.
	for rawQuery != "" {
		var part string
		part, rawQuery, _ = strings.Cut(rawQuery, "&")
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key = strings.TrimPrefix(key, "%24")
		if strings.Contains(key, "%") {
			decoded, err := url.QueryUnescape(key)
			if err != nil {
				continue
			}
			key = decoded
		}
		if !strings.EqualFold(strings.TrimPrefix(key, "$"), "expand") {
			continue
		}
		if !strings.Contains(strings.ToLower(value), "count") {
			if !strings.Contains(value, "%") {
				continue
			}
			decoded, err := url.QueryUnescape(value)
			if err != nil || !strings.Contains(strings.ToLower(decoded), "count") {
				continue
			}
		}
		return context.WithValue(ctx, expandedCountsContextKey{}, &ExpandedCounts{})
	}
	return ctx
}

// HasExpandedCount reports whether an expansion needs a count annotation.
func HasExpandedCount(options []ExpandOption) bool {
	for i := range options {
		if options[i].Count || HasExpandedCount(options[i].Expand) {
			return true
		}
	}
	return false
}

// HasCountOnlyExpand reports whether an expansion requests only its count.
func HasCountOnlyExpand(options []ExpandOption) bool {
	for _, opt := range options {
		if opt.CountOnly || HasCountOnlyExpand(opt.Expand) {
			return true
		}
	}
	return false
}

func ExpandedCountsFromContext(ctx context.Context) *ExpandedCounts {
	if ctx == nil {
		return nil
	}
	state, ok := ctx.Value(expandedCountsContextKey{}).(*ExpandedCounts)
	if !ok {
		return nil
	}
	return state
}

// MarkReplacement prevents a replacement empty page from being treated as
// proof that the original count is safe to expose. The application can include
// its own count annotation if it intentionally provides an authoritative count.
func (c *ExpandedCounts) MarkReplacement() {
	if c != nil {
		c.replaced = true
	}
}

func (c *ExpandedCounts) record(opt *ExpandOption, parent, children reflect.Value, parentMD, childMD *metadata.EntityMetadata, total int) {
	if c == nil || opt == nil || !opt.Count || (!opt.CountOnly && opt.Top == nil && opt.Skip == nil) {
		return
	}
	key, ok := expandedEntityKey(parent, parentMD)
	if !ok {
		return
	}
	page, ok := expandedPageKeys(children, childMD)
	if !ok {
		return
	}
	if c.byOption == nil {
		c.byOption = make(map[*ExpandOption]map[string]expandedCount)
	}
	if c.byOption[opt] == nil {
		c.byOption[opt] = make(map[string]expandedCount)
	}
	c.byOption[opt][key] = expandedCount{total: total, page: page}
}

// Count returns only a count belonging to the actual authorized page. In
// particular, if a read hook removed/replaced a relationship or its members,
// do not attach the pre-hook count to the replacement.
func (c *ExpandedCounts) Count(opt *ExpandOption, parent, children reflect.Value, parentMD, childMD *metadata.EntityMetadata) *int {
	if c == nil || opt == nil {
		return nil
	}
	entries := c.byOption[opt]
	if entries == nil {
		return nil
	}
	key, ok := expandedEntityKey(parent, parentMD)
	if !ok {
		return nil
	}
	entry, ok := entries[key]
	if !ok {
		return nil
	}
	page, ok := expandedPageKeys(children, childMD)
	if !ok || !slices.Equal(page, entry.page) || (c.replaced && len(page) == 0) {
		return nil
	}
	total := entry.total
	return &total
}

func expandedPageKeys(v reflect.Value, md *metadata.EntityMetadata) ([]string, bool) {
	v = unwrapExpandedCountValue(v)
	if !v.IsValid() || (v.Kind() != reflect.Slice && v.Kind() != reflect.Array) || (v.Kind() == reflect.Slice && v.IsNil()) {
		return nil, false
	}
	keys := make([]string, 0, v.Len())
	for i := 0; i < v.Len(); i++ {
		key, ok := expandedEntityKey(v.Index(i), md)
		if !ok {
			return nil, false
		}
		keys = append(keys, key)
	}
	return keys, true
}

// A JSON array of actual typed key values is unambiguous for composite keys.
// No key is recovered from storage or from absent projection fields.
func expandedEntityKey(v reflect.Value, md *metadata.EntityMetadata) (string, bool) {
	v = unwrapExpandedCountValue(v)
	if !v.IsValid() || md == nil || len(md.KeyProperties) == 0 {
		return "", false
	}
	keys := make([]interface{}, 0, len(md.KeyProperties))
	for _, prop := range md.KeyProperties {
		var key reflect.Value
		switch v.Kind() {
		case reflect.Struct:
			key = v.FieldByName(prop.FieldName)
			if !key.IsValid() {
				key = v.FieldByName(prop.Name)
			}
		case reflect.Map:
			if v.Type().Key().Kind() != reflect.String {
				return "", false
			}
			key = v.MapIndex(reflect.ValueOf(prop.JsonName).Convert(v.Type().Key()))
			if !key.IsValid() {
				key = v.MapIndex(reflect.ValueOf(prop.Name).Convert(v.Type().Key()))
			}
		default:
			return "", false
		}
		key = unwrapExpandedCountValue(key)
		if !key.IsValid() || !key.CanInterface() {
			return "", false
		}
		keys = append(keys, key.Interface())
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return "", false
	}
	return string(data), true
}

func unwrapExpandedCountValue(v reflect.Value) reflect.Value {
	for v.IsValid() && (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}
