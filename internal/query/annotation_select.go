package query

import "strings"

// AnnotationSelectItem identifies a requested qualified instance annotation.
// A single structural property prefix is used for 4.02 property annotations.
type AnnotationSelectItem struct {
	Property string
	Term     string
}

func ParseAnnotationSelectItem(value string) (AnnotationSelectItem, bool) {
	var result AnnotationSelectItem
	value = strings.TrimSpace(value)
	term := value
	if prop, rest, found := strings.Cut(value, "/"); found {
		if !operationIdentifier(prop) {
			return result, false
		}
		result.Property = prop
		term = rest
	}
	if !strings.HasPrefix(term, "@") {
		return result, false
	}
	qualified := term[1:]
	name, qualifier, hasQualifier := strings.Cut(qualified, "#")
	parts := strings.Split(name, ".")
	if len(parts) < 2 || strings.EqualFold(parts[0], "odata") {
		return result, false
	}
	for _, part := range parts {
		if !operationIdentifier(part) {
			return result, false
		}
	}
	if hasQualifier && !operationIdentifier(qualifier) {
		return result, false
	}
	result.Term = qualified
	return result, true
}

func SelectedAnnotations(selected []string) []AnnotationSelectItem {
	var result []AnnotationSelectItem
	for _, item := range selected {
		if item, ok := ParseAnnotationSelectItem(item); ok {
			result = append(result, item)
		}
	}
	return result
}
