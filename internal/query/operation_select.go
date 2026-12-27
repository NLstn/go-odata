package query

import (
	"strings"
	"unicode"
)

// OperationSelectItem is the syntactic selection of a qualified operation,
// a particular function overload, or all operations in a schema.
type OperationSelectItem struct {
	Namespace  string
	Name       string
	Parameters []string
	Specific   bool
}

// ParseOperationSelectItem recognizes only complete qualified operation
// selectors. Matching an operation against a registered binding is a service
// responsibility, not a property or SQL identifier lookup.
func ParseOperationSelectItem(value string) (OperationSelectItem, bool) {
	var out OperationSelectItem
	value = strings.TrimSpace(value)
	name := value
	if open := strings.IndexByte(value, '('); open >= 0 {
		if !strings.HasSuffix(value, ")") {
			return out, false
		}
		name = strings.TrimSpace(value[:open])
		raw := strings.TrimSpace(value[open+1 : len(value)-1])
		if raw == "" {
			return out, false
		}
		out.Specific = true
		seen := make(map[string]bool)
		for _, part := range strings.Split(raw, ",") {
			param := strings.TrimSpace(part)
			if !operationIdentifier(param) || seen[param] {
				return out, false
			}
			out.Parameters = append(out.Parameters, param)
			seen[param] = true
		}
	}
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return out, false
	}
	out.Namespace, out.Name = name[:i], name[i+1:]
	for _, part := range strings.Split(out.Namespace, ".") {
		if !operationIdentifier(part) {
			return out, false
		}
	}
	if out.Name == "*" {
		return out, !out.Specific
	}
	return out, operationIdentifier(out.Name)
}

func operationIdentifier(s string) bool {
	if s == "" || len([]rune(s)) > 128 {
		return false
	}
	for i, ch := range s {
		if ch == '_' || unicode.IsLetter(ch) || unicode.In(ch, unicode.Nl) {
			continue
		}
		if i > 0 && (unicode.IsDigit(ch) || unicode.IsMark(ch) || unicode.In(ch, unicode.Pc, unicode.Cf)) {
			continue
		}
		return false
	}
	return true
}

func SelectedOperations(selected []string) []OperationSelectItem {
	var result []OperationSelectItem
	for _, item := range selected {
		if item, ok := ParseOperationSelectItem(item); ok {
			result = append(result, item)
		}
	}
	return result
}
