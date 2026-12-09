package handlers

import (
	"fmt"
	"log/slog"
	"net/http"
	"reflect"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"gorm.io/gorm"
)

func buildAuthContext(r *http.Request) auth.AuthContext {
	if r == nil {
		return auth.AuthContext{}
	}

	authCtx := auth.AuthContext{
		Request: auth.RequestMetadata{
			Method:     r.Method,
			Path:       r.URL.Path,
			Headers:    r.Header.Clone(),
			Query:      r.URL.Query(),
			RemoteAddr: r.RemoteAddr,
		},
	}

	// Extract authentication data from request context if present
	principal, roles, claims, scopes := auth.ExtractFromContext(r.Context())
	authCtx.Principal = principal
	authCtx.Roles = roles
	authCtx.Claims = claims
	authCtx.Scopes = scopes

	return authCtx
}

func authorizeRequest(w http.ResponseWriter, r *http.Request, policy auth.Policy, resource auth.ResourceDescriptor, operation auth.Operation, logger *slog.Logger) bool {
	if policy == nil {
		return true
	}

	decision := policy.Authorize(buildAuthContext(r), resource, operation)
	if decision.Allowed {
		return true
	}

	statusCode := http.StatusForbidden
	message := "Forbidden"
	if r != nil && r.Header.Get("Authorization") == "" {
		statusCode = http.StatusUnauthorized
		message = "Unauthorized"
	}

	if err := response.WriteError(w, r, statusCode, message, decision.Reason); err != nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("Error writing authorization response", "error", err)
	}
	return false
}

func policyQueryFilter(r *http.Request, policy auth.Policy, resource auth.ResourceDescriptor, operation auth.Operation) (*query.FilterExpression, error) {
	if policy == nil {
		return nil, nil
	}
	filterProvider, ok := policy.(auth.QueryFilterProvider)
	if !ok {
		return nil, nil
	}
	return filterProvider.QueryFilter(buildAuthContext(r), resource, operation)
}

func applyPolicyFilter(r *http.Request, policy auth.Policy, resource auth.ResourceDescriptor, queryOptions *query.QueryOptions) error {
	if queryOptions == nil {
		return nil
	}
	return applyPolicyFilterToExpression(r, policy, resource, &queryOptions.Filter)
}

// A transformed request has two distinct predicates: the authorization scope
// on source rows and the client's filter on the result of the transformation.
type collectionPolicyScope = func(*gorm.DB) *gorm.DB

func (h *EntityHandler) prepareCollectionPolicy(r *http.Request, resource auth.ResourceDescriptor, options *query.QueryOptions, meta *metadata.EntityMetadata, overwrite bool) (collectionPolicyScope, error) {
	if !query.ShouldUseMapResults(options) {
		return nil, applyPolicyFilter(r, h.policy, resource, options)
	}
	filter, err := policyQueryFilter(r, h.policy, resource, auth.OperationQuery)
	if err != nil || filter == nil {
		return nil, err
	}
	if overwrite {
		return nil, fmt.Errorf("row-scoped transformations are not supported by this overwrite handler")
	}
	if hasUnscopedApplySource(options.Apply) {
		return nil, fmt.Errorf("transformation reads a source outside the authorization scope")
	}
	return query.SourcePolicyScope(h.db, filter, meta)
}

func hasUnscopedApplySource(pipeline []query.ApplyTransformation) bool {
	for _, tr := range pipeline {
		switch tr.Type {
		case query.ApplyTypeJoin, query.ApplyTypeOuterJoin, query.ApplyTypeAddNested, query.ApplyTypeFrom, query.ApplyTypeFunction:
			return true
		}
		if tr.Concat != nil {
			for _, seq := range tr.Concat.Sequences {
				if hasUnscopedApplySource(seq) {
					return true
				}
			}
		}
		if tr.Nest != nil && hasUnscopedApplySource(tr.Nest.Apply) {
			return true
		}
		if tr.GroupBy != nil && hasUnscopedApplySource(tr.GroupBy.Transform) {
			return true
		}
	}
	return false
}

// Apply scopes now, not at SQL execution time, so that a materialized stage
// wraps a query whose source already has its mandatory predicates.
func applyCollectionScopes(db *gorm.DB, scopes []func(*gorm.DB) *gorm.DB) *gorm.DB {
	for _, scope := range scopes {
		db = scope(db)
	}
	return db
}

func applyPolicyFilterToExpression(r *http.Request, policy auth.Policy, resource auth.ResourceDescriptor, filter **query.FilterExpression) error {
	if filter == nil {
		return nil
	}
	policyFilter, err := policyQueryFilter(r, policy, resource, auth.OperationQuery)
	if err != nil {
		return err
	}
	*filter = query.MergeFilterExpressions(*filter, policyFilter)
	return nil
}

func (h *EntityHandler) applyPolicyFiltersToExpand(r *http.Request, entityMetadata *metadata.EntityMetadata, expand []query.ExpandOption) error {
	policy := h.policy
	if policy == nil || entityMetadata == nil || len(expand) == 0 {
		return nil
	}

	for i := range expand {
		expandOpt := &expand[i]
		targetMetadata, err := entityMetadata.ResolveNavigationTarget(expandOpt.NavigationProperty)
		if err != nil {
			return fmt.Errorf("cannot authorize expansion %q: %w", expandOpt.NavigationProperty, err)
		}

		resource := buildEntityResourceDescriptor(targetMetadata, "", nil)
		operation := auth.OperationRead
		if entityMetadata.FindNavigationProperty(expandOpt.NavigationProperty).NavigationIsArray {
			operation = auth.OperationQuery
		}
		if decision := policy.Authorize(buildAuthContext(r), resource, operation); !decision.Allowed {
			if decision.Reason != "" {
				return fmt.Errorf("expansion %q denied: %s", expandOpt.NavigationProperty, decision.Reason)
			}
			return fmt.Errorf("expansion %q denied", expandOpt.NavigationProperty)
		}
		policyFilter, err := policyQueryFilter(r, policy, resource, auth.OperationQuery)
		if err != nil {
			return err
		}
		sourceFilter, err := query.PrepareExpandSourceFilter(h.db, policyFilter, targetMetadata)
		if err != nil {
			return fmt.Errorf("cannot authorize expansion %q: %w", expandOpt.NavigationProperty, err)
		}
		expandOpt.Filter = query.MergeFilterExpressions(expandOpt.Filter, sourceFilter)

		if len(expandOpt.Expand) > 0 {
			if err := h.applyPolicyFiltersToExpand(r, targetMetadata, expandOpt.Expand); err != nil {
				return err
			}
		}
	}

	return nil
}

func buildEntityResourceDescriptor(entityMetadata *metadata.EntityMetadata, entityKey string, propertyPath []string) auth.ResourceDescriptor {
	resource := auth.ResourceDescriptor{
		PropertyPath: append([]string(nil), propertyPath...),
	}
	if entityMetadata == nil {
		return resource
	}
	resource.EntitySetName = entityMetadata.EntitySetName
	resource.EntityType = entityMetadata.EntityName
	if entityKey == "" {
		return resource
	}
	resource.KeyValues = buildKeyValues(entityMetadata, entityKey)
	return resource
}

func buildEntityResourceDescriptorWithEntity(entityMetadata *metadata.EntityMetadata, entityKey string, entity interface{}, propertyPath []string) auth.ResourceDescriptor {
	resource := buildEntityResourceDescriptor(entityMetadata, entityKey, propertyPath)
	resource.Entity = entity
	if resource.EntitySetName == "" || entityMetadata == nil || entity == nil {
		return resource
	}
	if keyValues := buildKeyValuesFromEntity(entityMetadata, entity); len(keyValues) > 0 {
		resource.KeyValues = keyValues
	}
	return resource
}

func buildKeyValues(entityMetadata *metadata.EntityMetadata, entityKey string) map[string]interface{} {
	if entityMetadata == nil || entityKey == "" {
		return nil
	}

	components := &response.ODataURLComponents{
		EntityKeyMap: make(map[string]string),
	}
	if err := parseCompositeKey(entityKey, components); err != nil {
		if len(entityMetadata.KeyProperties) != 1 {
			return nil
		}
		keyProp := entityMetadata.KeyProperties[0]
		return map[string]interface{}{keyProp.JsonName: entityKey}
	}

	if len(components.EntityKeyMap) == 0 {
		return nil
	}

	keyValues := make(map[string]interface{}, len(components.EntityKeyMap))
	for _, keyProp := range entityMetadata.KeyProperties {
		if value, ok := components.EntityKeyMap[keyProp.JsonName]; ok {
			keyValues[keyProp.JsonName] = value
			continue
		}
		if value, ok := components.EntityKeyMap[keyProp.Name]; ok {
			keyValues[keyProp.JsonName] = value
		}
	}
	if len(keyValues) > 0 {
		return keyValues
	}
	for key, value := range components.EntityKeyMap {
		keyValues[key] = value
	}
	return keyValues
}

func buildKeyValuesFromEntity(entityMetadata *metadata.EntityMetadata, entity interface{}) map[string]interface{} {
	if entityMetadata == nil || entity == nil {
		return nil
	}

	value := reflect.ValueOf(entity)
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return nil
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return nil
	}

	keyValues := make(map[string]interface{}, len(entityMetadata.KeyProperties))
	for _, keyProp := range entityMetadata.KeyProperties {
		field := value.FieldByName(keyProp.Name)
		if !field.IsValid() {
			continue
		}
		if field.Kind() == reflect.Pointer && field.IsNil() {
			keyValues[keyProp.JsonName] = nil
			continue
		}
		keyValues[keyProp.JsonName] = field.Interface()
	}

	if len(keyValues) == 0 {
		return nil
	}
	return keyValues
}
