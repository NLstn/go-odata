package handlers

import (
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
)

// SetOperationDefinitions shares the service's setup-time operation registry.
// Definitions are inspected only when an operation is explicitly selected.
func (h *EntityHandler) SetOperationDefinitions(actions map[string][]*actions.ActionDefinition, functions map[string][]*actions.FunctionDefinition) {
	h.actions, h.functions = actions, functions
}

func (h *EntityHandler) withReadProjectionOptions(r *http.Request, opts *query.QueryOptions) *http.Request {
	r = response.WithPropertySelectOptions(r, opts, h.metadata)
	r = response.WithSelectedAnnotations(r, opts.Select, h.metadata)
	selectors := query.SelectedOperations(opts.Select)
	if len(selectors) == 0 {
		return r
	}
	return response.WithOperationAdvertisements(r, h.metadata, h.selectedOperationAdvertisements(r, selectors))
}

func (h *EntityHandler) selectedOperationAdvertisements(r *http.Request, selectors []query.OperationSelectItem) []response.OperationAdvertisement {
	md := h.metadata
	if md == nil || md.IsVirtual || md.IsSingleton || md.IsAccessibleOnlyViaNavigation {
		return nil
	}
	namespace := h.namespaceOrDefault()
	requested := func(name string, params []string, function bool) bool {
		for _, sel := range selectors {
			if sel.Namespace != namespace || (sel.Name != "*" && sel.Name != name) {
				continue
			}
			if !sel.Specific {
				return true
			}
			if function && len(sel.Parameters) == len(params) {
				all := true
				for _, p := range params {
					if !slices.Contains(sel.Parameters, p) {
						all = false
						break
					}
				}
				if all {
					return true
				}
			}
		}
		return false
	}
	// This is availability information for the authorized read, not a grant
	// to invoke the operation. Runtime authorization still applies per call.
	ctx := buildAuthContext(r)
	allowed := func(name string, op auth.Operation) bool {
		if h.policy == nil {
			return true
		}
		resource := auth.ResourceDescriptor{EntitySetName: md.EntitySetName, EntityType: md.EntityName, PropertyPath: []string{name}}
		return h.policy.Authorize(ctx, resource, op).Allowed
	}
	out := make([]response.OperationAdvertisement, 0)
	seen := make(map[string]bool)
	add := func(key, title, suffix string) {
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, response.OperationAdvertisement{Name: key, Title: title, PathSuffix: suffix})
	}
	for name, defs := range h.actions {
		qualified := namespace + "." + name
		if parsed, ok := query.ParseOperationSelectItem(qualified); !ok || parsed.Specific || parsed.Name != name || name == "*" || !requested(name, nil, false) {
			continue
		}
		for _, def := range defs {
			if !def.IsBound || def.EntitySet != md.EntitySetName {
				continue
			}
			if allowed(name, auth.OperationAction) {
				add(qualified, name, qualified)
			}
			break
		}
	}
	for name, defs := range h.functions {
		qualified := namespace + "." + name
		if parsed, ok := query.ParseOperationSelectItem(qualified); !ok || parsed.Specific || parsed.Name != name || name == "*" {
			continue
		}
		for _, def := range defs {
			if !def.IsBound || def.EntitySet != md.EntitySetName {
				continue
			}
			params := make([]string, 0, len(def.Parameters))
			pairs := make([]string, 0, len(def.Parameters))
			for _, param := range def.Parameters {
				params = append(params, param.Name)
				pairs = append(pairs, param.Name+"=@"+param.Name)
			}
			if !requested(name, params, true) {
				continue
			}
			key := qualified
			if len(params) > 0 {
				// Signature-qualified names work for a specific overload regardless
				// of other overloads bound to this or another entity type.
				key += "(" + strings.Join(params, ",") + ")"
				if _, ok := query.ParseOperationSelectItem(key); !ok {
					continue
				}
			}
			if allowed(name, auth.OperationFunction) {
				add(key, name, qualified+"("+strings.Join(pairs, ",")+")")
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
