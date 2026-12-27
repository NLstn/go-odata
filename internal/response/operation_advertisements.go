package response

import (
	"context"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
)

// OperationAdvertisement describes one available registered bound operation.
// PathSuffix contains an invocation name and, for functions, parameter aliases.
type OperationAdvertisement struct {
	Name       string
	Title      string
	PathSuffix string
}
type operationAdvertisementContextKey struct{}
type operationAdvertisementContext struct {
	metadata *metadata.EntityMetadata
	ads      []OperationAdvertisement
}

func WithOperationAdvertisements(r *http.Request, md *metadata.EntityMetadata, ads []OperationAdvertisement) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), operationAdvertisementContextKey{}, operationAdvertisementContext{md, ads}))
}
func hasOperationAdvertisements(r *http.Request) bool {
	c, ok := r.Context().Value(operationAdvertisementContextKey{}).(operationAdvertisementContext)
	return ok && len(c.ads) > 0
}

// operationContextProjection removes individually requested unbindable or
// unavailable operation selectors, and describes the advertised signatures.
func operationContextProjection(r *http.Request, selected []string) []string {
	c, ok := r.Context().Value(operationAdvertisementContextKey{}).(operationAdvertisementContext)
	if !ok {
		return selected
	}
	out := make([]string, 0, len(selected)+len(c.ads))
	for _, name := range selected {
		if _, isOperation := query.ParseOperationSelectItem(name); !isOperation {
			out = append(out, name)
		}
	}
	if len(out) == 0 && len(c.ads) == 0 && c.metadata != nil {
		for _, key := range c.metadata.KeyProperties {
			out = append(out, key.JsonName)
		}
	}
	for _, ad := range c.ads {
		out = append(out, ad.Name)
	}
	return out
}

// ApplyOperationAdvertisements uses the already represented, authorized
// entity keys exclusively. If a replacement read omits a key, do not
// recover it from the request or the database to build a target.
func ApplyOperationAdvertisements(r *http.Request, object interface{}) {
	c, ok := r.Context().Value(operationAdvertisementContextKey{}).(operationAdvertisementContext)
	if !ok || len(c.ads) == 0 || c.metadata == nil || len(c.metadata.KeyProperties) == 0 {
		return
	}
	var entity map[string]interface{}
	var set func(string, interface{})
	switch obj := object.(type) {
	case *OrderedMap:
		entity, set = obj.ToMap(), obj.Set
	case map[string]interface{}:
		entity = obj
		set = func(k string, v interface{}) { obj[k] = v }
	default:
		return
	}
	for _, key := range c.metadata.KeyProperties {
		val, present := metadata.ReadPropertyValue(entity, key)
		if !present || val == nil {
			return
		}
		v := reflect.ValueOf(val)
		if (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
			return
		}
	}
	id := BuildEntityIDFromEntity(c.metadata.EntitySetName, entity, c.metadata.KeyProperties)
	if id == "" {
		return
	}
	target := strings.TrimRight(BuildBaseURL(r), "/") + "/" + url.PathEscape(id) + "/"
	for _, ad := range c.ads {
		set("#"+ad.Name, map[string]interface{}{"title": ad.Title, "target": target + ad.PathSuffix})
	}
}
