package response

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
)

type selectedAnnotationKey struct{}
type selectedAnnotationContext struct {
	items    []query.AnnotationSelectItem
	metadata *metadata.EntityMetadata
}

func WithSelectedAnnotations(r *http.Request, selected []string, md *metadata.EntityMetadata) *http.Request {
	items := query.SelectedAnnotations(selected)
	if len(items) == 0 {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), selectedAnnotationKey{}, selectedAnnotationContext{items, md}))
}
func hasSelectedAnnotations(r *http.Request) bool {
	c, ok := r.Context().Value(selectedAnnotationKey{}).(selectedAnnotationContext)
	return ok && len(c.items) > 0
}

// Primitive annotation selections do not belong in the structural
// select-list fragment of a context URL.
func annotationContextProjection(r *http.Request, selected []string) []string {
	c, ok := r.Context().Value(selectedAnnotationKey{}).(selectedAnnotationContext)
	if !ok {
		return selected
	}
	out := make([]string, 0, len(selected))
	for _, name := range selected {
		if _, ok := query.ParseAnnotationSelectItem(name); !ok {
			out = append(out, name)
		}
	}
	if len(out) == 0 && c.metadata != nil {
		for _, key := range c.metadata.KeyProperties {
			out = append(out, key.JsonName)
		}
	}
	return out
}

func canonicalAnnotationTerm(term string) string {
	prefix, rest, found := strings.Cut(term, ".")
	if !found {
		return term
	}
	for namespace, alias := range metadata.VocabularyAliasMap() {
		if prefix == alias {
			return namespace + "." + rest
		}
	}
	return term
}

// ApplySelectedAnnotations emits explicitly selected declared model annotations
// independently of the optional include-annotations preference. Actual values
// already supplied by an authorized response take precedence. An unavailable
// dynamic annotation is never reconstructed from storage or synthesized.
func ApplySelectedAnnotations(r *http.Request, object interface{}) {
	c, ok := r.Context().Value(selectedAnnotationKey{}).(selectedAnnotationContext)
	if !ok || c.metadata == nil || object == nil {
		return
	}
	var values map[string]interface{}
	var set func(property, key string, value interface{})
	switch obj := object.(type) {
	case *OrderedMap:
		values = obj.ToMap()
		set = func(property, key string, v interface{}) {
			// Put a selected property annotation before its property if the
			// payload has ordered fields and the corresponding property exists.
			if property != "" && slices.Contains(obj.keys, property) {
				obj.Delete(key)
				idx := slices.Index(obj.keys, property)
				obj.keys = slices.Insert(obj.keys, idx, key)
				obj.values[key] = v
			} else {
				obj.Set(key, v)
			}
		}
	case map[string]interface{}:
		values = obj
		set = func(_, key string, v interface{}) { obj[key] = v }
	default:
		return
	}
	for _, item := range c.items {
		property := ""
		annotations := c.metadata.Annotations
		if item.Property != "" {
			prop := c.metadata.FindProperty(item.Property)
			if prop == nil || prop.IsNavigationProp {
				continue
			}
			property = prop.JsonName
			annotations = prop.Annotations
		}
		term := canonicalAnnotationTerm(item.Term)
		key := property + "@" + term
		if actual, present := values[key]; present {
			set(property, key, actual)
			continue
		}
		if actual, present := values[property+"@"+item.Term]; present {
			set(property, property+"@"+item.Term, actual)
			continue
		}
		// A hook may already use a declared vocabulary alias. Preserve
		// its wire name instead of duplicating the same instance annotation.
		foundAlias := false
		for namespace, alias := range metadata.VocabularyAliasMap() {
			if suffix, found := strings.CutPrefix(term, namespace+"."); found {
				aliasKey := property + "@" + alias + "." + suffix
				if actual, present := values[aliasKey]; present {
					set(property, aliasKey, actual)
					foundAlias = true
					break
				}
			}
		}
		if foundAlias {
			continue
		}
		for _, ann := range annotations.Get() {
			if canonicalAnnotationTerm(ann.QualifiedTerm()) == term {
				set(property, key, ann.Value)
				break
			}
		}
	}
}
