package query

import (
	"fmt"
	"net/url"
	"strings"
)

// parseCollectionSelectItem parses the property-local options supported for
// primitive string collections. These are deliberately separate from parent
// paging and navigation expansion. Other select options fail explicitly.
func parseCollectionSelectItem(raw, property string, maxIn int) (CollectionSelectOption, error) {
	result := CollectionSelectOption{Property: property}
	parts, err := splitExpandOptionsParts(raw)
	if err != nil {
		return result, err
	}
	params := make(url.Values, len(parts))
	for _, part := range parts {
		key, value, ok := strings.Cut(part, "=")
		key = normalizeQueryOptionKey(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if !ok || value == "" {
			return result, fmt.Errorf("invalid select option for %q", property)
		}
		if params.Has(key) {
			return result, fmt.Errorf("duplicate select option %q for %q", key, property)
		}
		switch key {
		case "$top", "$skip", "$count":
		case "$filter":
			result.Filter, err = parseCollectionSelectFilter(value, maxIn)
			if err != nil {
				return result, err
			}
		case "$search":
			result.Search, err = parseCollectionSelectSearch(value)
			if err != nil {
				return result, err
			}
		case "$orderby":
			fields := strings.Fields(value)
			if len(fields) < 1 || len(fields) > 2 || !strings.EqualFold(fields[0], "$it") {
				return result, fmt.Errorf("string collection orderby must use $it")
			}
			item := OrderByItem{Property: "$it"}
			if len(fields) == 2 {
				switch strings.ToLower(fields[1]) {
				case "asc":
				case "desc":
					item.Descending = true
				default:
					return result, fmt.Errorf("invalid string collection order direction")
				}
			}
			result.OrderBy = &item
		default:
			return result, fmt.Errorf("unsupported select option %q for string collection %q", key, property)
		}
		params.Set(key, value)
	}
	if len(params) == 0 {
		return result, fmt.Errorf("empty select options for %q", property)
	}
	options := &QueryOptions{}
	if err := parseTopOption(params, options); err != nil {
		return result, err
	}
	if err := parseSkipOption(params, options); err != nil {
		return result, err
	}
	if err := parseCountOption(params, options); err != nil {
		return result, err
	}
	result.Top, result.Skip, result.Count = options.Top, options.Skip, options.Count
	return result, nil
}
