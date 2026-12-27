package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/fastscan"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// HandleNavigationProperty handles GET, HEAD, and OPTIONS requests for navigation properties (e.g., Products(1)/Descriptions)
func (h *EntityHandler) HandleNavigationProperty(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string, isRef bool) {
	propertyPath := []string{navigationProperty}
	if isRef {
		propertyPath = append(propertyPath, "$ref")
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationRead, h.logger) {
			return
		}
		h.handleGetNavigationProperty(w, r, entityKey, navigationProperty, isRef)
	case http.MethodPut:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationUpdate, h.logger) {
			return
		}
		if isRef {
			h.handlePutNavigationPropertyRef(w, r, entityKey, navigationProperty)
		} else {
			WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", ErrMsgMethodNotAllowed,
				fmt.Sprintf("Method %s is not supported for navigation properties without $ref", r.Method))
		}
	case http.MethodPost:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationUpdate, h.logger) {
			return
		}
		if isRef {
			h.handlePostNavigationPropertyRef(w, r, entityKey, navigationProperty)
		} else {
			h.handlePostNavigationProperty(w, r, entityKey, navigationProperty)
		}
	case http.MethodDelete:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationUpdate, h.logger) {
			return
		}
		if isRef {
			h.handleDeleteNavigationPropertyRef(w, r, entityKey, navigationProperty)
		} else {
			WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", ErrMsgMethodNotAllowed,
				fmt.Sprintf("Method %s is not supported for navigation properties without $ref", r.Method))
		}
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, propertyPath), auth.OperationRead, h.logger) {
			return
		}
		if isRef {
			h.handleOptionsNavigationPropertyRef(w)
		} else {
			h.handleOptionsNavigationProperty(w, navigationProperty)
		}
	default:
		if isRef {
			WriteMethodNotAllowed(w, r, "GET, HEAD, PUT, POST, DELETE, OPTIONS", ErrMsgMethodNotAllowed,
				fmt.Sprintf("Method %s is not supported for navigation properties", r.Method))
		} else {
			WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", ErrMsgMethodNotAllowed,
				fmt.Sprintf("Method %s is not supported for navigation properties", r.Method))
		}
	}
}

// HandleNavigationPropertyCount handles GET, HEAD, and OPTIONS requests for navigation property count (e.g., Products(1)/Descriptions/$count)
func (h *EntityHandler) HandleNavigationPropertyCount(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, []string{navigationProperty, "$count"}), auth.OperationQuery, h.logger) {
			return
		}
		h.handleGetNavigationPropertyCount(w, r, entityKey, navigationProperty)
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, []string{navigationProperty, "$count"}), auth.OperationRead, h.logger) {
			return
		}
		h.handleOptionsNavigationPropertyCount(w)
	default:
		WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", ErrMsgMethodNotAllowed,
			fmt.Sprintf("Method %s is not supported for navigation property $count", r.Method))
	}
}

// handleGetNavigationProperty handles GET requests for navigation properties
func (h *EntityHandler) handleGetNavigationProperty(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string, isRef bool) {
	if ctx := query.WithExpandedCounts(r.Context(), r.URL.RawQuery); query.ExpandedCountsFromContext(ctx) != nil {
		r = r.WithContext(ctx)
	}
	// Parse the navigation property to extract any key (e.g., RelatedProducts(2))
	navPropName, targetKey := h.parseNavigationPropertyWithKey(navigationProperty)

	// Find and validate the navigation property
	navProp := h.findNavigationProperty(navPropName)
	if navProp == nil {
		WriteError(w, r, http.StatusNotFound, "Navigation property not found",
			fmt.Sprintf("'%s' is not a valid navigation property for %s", navPropName, h.metadata.EntitySetName))
		return
	}

	// Authorize access to the target entity set
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	operation := auth.OperationRead
	if navProp.NavigationIsArray && targetKey == "" {
		operation = auth.OperationQuery
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(targetMetadata, targetKey, nil), operation, h.logger) {
		return
	}

	// Direct single-entity navigation used to ignore query options entirely.
	// Parse nested select-item syntax against the target model so the new
	// property-local options are never silently dropped.
	if !navProp.NavigationIsArray || targetKey != "" {
		for key, vals := range query.ParseRawQuery(r.URL.RawQuery) {
			option := strings.ToLower(strings.TrimPrefix(key, "$"))
			if option != "select" && option != "expand" {
				continue
			}
			for _, value := range vals {
				if option == "expand" && !strings.Contains(strings.ToLower(value), "select") && !strings.Contains(strings.ToLower(value), "/$count") && !strings.Contains(strings.ToLower(value), "search") && !strings.Contains(strings.ToLower(value), "levels") {
					continue
				}
				if !strings.Contains(value, "(") && len(query.SelectedOperations(strings.Split(value, ","))) == 0 && len(query.SelectedAnnotations(strings.Split(value, ","))) == 0 && (!strings.Contains(value, "/") || !strings.Contains(strings.ToLower(value), "/$count")) {
					continue
				}
				options, err := h.parseQueryOptionsByNegotiatedVersion(r, targetMetadata, nil)
				if err != nil {
					h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
					return
				}
				if len(query.SelectedAnnotations(options.Select)) > 0 {
					h.writeInvalidQueryError(w, r, fmt.Errorf("annotation selection on direct navigation is not supported"))
					return
				}
				if len(query.SelectedOperations(options.Select)) > 0 {
					h.writeInvalidQueryError(w, r, fmt.Errorf("operation selection on direct navigation is not supported"))
					return
				}

				if query.HasCycleReferences(options.Expand) {
					h.writeInvalidQueryError(w, r, fmt.Errorf("recursive max expansion on direct single navigation is not supported"))
					return
				}

				if query.HasExpandedSearch(options.Expand) {
					h.writeInvalidQueryError(w, r, fmt.Errorf("nested search on direct single navigation is not supported"))
					return
				}

				if query.HasCountOnlyExpand(options.Expand) {
					h.writeInvalidQueryError(w, r, fmt.Errorf("count-only expansion on direct single navigation is not supported"))
					return
				}
				if options.HasPropertySelectOptions() {
					if options.Top != nil || options.Skip != nil || options.Filter != nil || options.Count || len(options.OrderBy) > 0 || options.Search != "" || len(options.Expand) > 0 || options.Index || options.SkipToken != nil {
						h.writeInvalidQueryError(w, r, fmt.Errorf("unsupported entity query options with structural collection selection on single navigation"))
						return
					}
					if isRef {
						h.writeInvalidQueryError(w, r, fmt.Errorf("collection select options require an entity representation"))
						return
					}
					r = response.WithPropertySelectOptions(r, options, targetMetadata)
				}
				break
			}
		}
	}

	// If a target key is specified for a collection navigation property (e.g., RelatedProducts(2))
	// this means we're accessing a specific item from the collection
	if targetKey != "" && navProp.NavigationIsArray {
		h.handleNavigationCollectionItem(w, r, entityKey, navProp, targetKey, isRef)
		return
	}

	// Query collections separately so the server page limit also applies to bare URLs.
	if navProp.NavigationIsArray && (hasQueryOptions(r) || h.maxPageSize > 0) {
		h.handleNavigationCollectionWithQueryOptions(w, r, entityKey, navProp, isRef)
		return
	}

	// Fetch the parent entity with the navigation property preloaded
	filter, err := h.navigationPolicyFilter(w, r, targetMetadata)
	if err != nil {
		return
	}
	parent, err := h.fetchParentEntityWithNav(entityKey, navProp.Name, filter)
	if err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return
	}

	// Extract and write the navigation property value
	navFieldValue := h.extractNavigationField(parent, navProp.Name)
	if !navFieldValue.IsValid() {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			"Could not access navigation property")
		return
	}

	if isRef {
		h.writeNavigationRefResponse(w, r, entityKey, navProp, navFieldValue)
	} else {
		h.writeNavigationResponse(w, r, entityKey, navProp, targetMetadata, navFieldValue)
	}
}

// handleOptionsNavigationProperty handles OPTIONS requests for navigation properties (without $ref)
func (h *EntityHandler) handleOptionsNavigationProperty(w http.ResponseWriter, navigationProperty string) {
	allow := "GET, HEAD, OPTIONS"
	if prop := h.findNavigationProperty(navigationProperty); prop != nil && prop.NavigationIsArray {
		allow = "GET, HEAD, POST, OPTIONS"
	}
	w.Header().Set("Allow", allow)
	w.WriteHeader(http.StatusOK)
}

// handleOptionsNavigationPropertyRef handles OPTIONS requests for navigation properties with $ref
func (h *EntityHandler) handleOptionsNavigationPropertyRef(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET, HEAD, PUT, POST, DELETE, OPTIONS")
	w.WriteHeader(http.StatusOK)
}

// handleNavigationCollectionWithQueryOptions handles collection navigation properties with query options
// This method queries the related collection directly to properly apply filters, orderby, etc.
func (h *EntityHandler) handleNavigationCollectionWithQueryOptions(w http.ResponseWriter, r *http.Request, entityKey string, navProp *metadata.PropertyMetadata, isRef bool) {
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	parent, err := h.verifyAndFetchParentEntity(w, r, entityKey)
	if err != nil {
		return
	}

	relatedDB, err := h.buildNavigationRelatedQuery(r, parent, navProp, targetMetadata)
	if err != nil {
		h.logger.Error("Cannot build navigation query", "error", err)
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "")
		return
	}
	navigationPath := h.navigationContextPath(entityKey, navProp, targetMetadata)
	var source collectionPolicyScope

	h.executeCollectionQuery(w, r, &collectionExecutionContext{
		Metadata:          targetMetadata,
		ParseQueryOptions: h.createNavParseQueryOptions(r, targetMetadata, &source),
		BeforeRead:        h.createNavBeforeRead(r, targetMetadata, &source),
		CountFunc:         h.createNavCountFunc(relatedDB, targetMetadata),
		FetchFunc:         h.createNavFetchFunc(relatedDB, targetMetadata),
		NextLinkFunc:      h.collectionNextLinkFunc(r, targetMetadata),
		AfterRead:         h.createNavAfterRead(r, targetMetadata),
		WriteResponse:     h.createNavWriteResponse(w, r, navigationPath, targetMetadata, isRef),
	})
}

// verifyAndFetchParentEntity verifies that the parent entity exists and is authorized
func (h *EntityHandler) verifyAndFetchParentEntity(w http.ResponseWriter, r *http.Request, entityKey string) (interface{}, error) {
	parentOptions := &query.QueryOptions{}
	if parentHookErr := callBeforeReadEntity(h.metadata, r, parentOptions); parentHookErr != nil {
		h.writeHookError(w, r, parentHookErr, http.StatusForbidden, "Authorization failed")
		return nil, parentHookErr
	}

	parent := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db.WithContext(r.Context()), entityKey)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error())
		return nil, err
	}
	if err := db.First(parent).Error; err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return nil, err
	}

	if _, _, parentAfterErr := callAfterReadEntity(h.metadata, r, parentOptions, parent); parentAfterErr != nil {
		h.writeHookError(w, r, parentAfterErr, http.StatusForbidden, "Authorization failed")
		return nil, parentAfterErr
	}

	return parent, nil
}

// buildNavigationRelatedQuery builds a GORM query for the related collection with foreign key constraints.
// It honours explicit GORM foreignKey/references tags on the navigation property before falling back
// to the convention-based <EntityName><KeyName> approach.
func (h *EntityHandler) buildNavigationRelatedQuery(r *http.Request, parent interface{}, navProp *metadata.PropertyMetadata, targetMetadata *metadata.EntityMetadata) (*gorm.DB, error) {
	db := h.db.WithContext(r.Context())
	relatedDB := db.Model(reflect.New(targetMetadata.EntityType).Interface())
	parentValue := reflect.ValueOf(parent).Elem()

	// Use GORM's relationship mapping for both sides of the join. Keep
	// paging, policy filters and counts on the related rows only.
	if navProp.IsManyToMany {
		association := db.Model(parent).Association(navProp.FieldName)
		if association.Error != nil {
			return nil, association.Error
		}
		rel := association.Relationship
		if rel.JoinTable == nil {
			return nil, fmt.Errorf("missing join table for %s", navProp.FieldName)
		}
		links := db.Model(reflect.New(rel.JoinTable.ModelType).Interface()).
			Table(rel.JoinTable.Table).Select("1").
			Clauses(clause.Where{Exprs: rel.ToQueryConditions(r.Context(), parentValue)})
		return relatedDB.Where("EXISTS (?)", links), nil
	}

	// Prefer explicit referential constraints from GORM foreignKey/references tags.
	if len(navProp.ReferentialConstraints) > 0 {
		for dependentProp, principalProp := range navProp.ReferentialConstraints {
			principalField := parentValue.FieldByName(principalProp)
			if !principalField.IsValid() {
				continue
			}
			// Resolve column name from the dependent property on the target entity.
			var dependentColumn string
			if prop := targetMetadata.FindProperty(dependentProp); prop != nil && prop.ColumnName != "" {
				dependentColumn = prop.ColumnName
			} else {
				dependentColumn = toSnakeCase(dependentProp)
			}
			relatedDB = relatedDB.Where(fmt.Sprintf("%s = ?", dependentColumn), principalField.Interface())
		}
		return relatedDB, nil
	}

	// Fall back to the pre-computed ForeignKeyColumnName (set from the GORM foreignKey tag).
	if navProp.ForeignKeyColumnName != "" {
		fkColumns := strings.Split(navProp.ForeignKeyColumnName, ",")
		for i, keyProp := range h.metadata.KeyProperties {
			if i >= len(fkColumns) {
				break
			}
			keyFieldValue := parentValue.FieldByName(keyProp.Name)
			if keyFieldValue.IsValid() {
				relatedDB = relatedDB.Where(fmt.Sprintf("%s = ?", strings.TrimSpace(fkColumns[i])), keyFieldValue.Interface())
			}
		}
		return relatedDB, nil
	}

	// Last resort: derive FK column from entity name + key property name (convention).
	for _, keyProp := range h.metadata.KeyProperties {
		keyFieldValue := parentValue.FieldByName(keyProp.Name)
		if keyFieldValue.IsValid() {
			foreignKeyFieldName := fmt.Sprintf("%s%s", h.metadata.EntityName, keyProp.Name)
			foreignKeyColumnName := toSnakeCase(foreignKeyFieldName)
			relatedDB = relatedDB.Where(fmt.Sprintf("%s = ?", foreignKeyColumnName), keyFieldValue.Interface())
		}
	}

	return relatedDB, nil
}

// createNavParseQueryOptions creates the ParseQueryOptions callback for navigation collections
func (h *EntityHandler) createNavParseQueryOptions(r *http.Request, targetMetadata *metadata.EntityMetadata, source *collectionPolicyScope) func() (*query.QueryOptions, error) {
	return func() (*query.QueryOptions, error) {
		queryOptions, err := h.parseQueryOptionsByNegotiatedVersion(r, targetMetadata, nil)
		if err != nil {
			return nil, err
		}
		if len(query.SelectedAnnotations(queryOptions.Select)) > 0 {
			return nil, fmt.Errorf("annotation selection on direct navigation is not supported")
		}

		if len(query.SelectedOperations(queryOptions.Select)) > 0 {
			return nil, fmt.Errorf("operation selection on direct navigation is not supported")
		}

		if pref := preference.ParsePrefer(r); pref.MaxPageSize != nil {
			h.applyMaxPageSize(queryOptions, *pref.MaxPageSize)
		}
		*source, err = h.prepareCollectionPolicy(r, buildEntityResourceDescriptor(targetMetadata, "", nil), queryOptions, targetMetadata, false)
		if err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusForbidden,
				ErrorCode:  "Authorization failed",
				Message:    err.Error(),
			}
		}
		if err := h.applyPolicyFiltersToExpand(r, targetMetadata, queryOptions.Expand); err != nil {
			return nil, &collectionRequestError{
				StatusCode: http.StatusForbidden,
				ErrorCode:  "Authorization failed",
				Message:    err.Error(),
			}
		}
		return queryOptions, nil
	}
}

// createNavBeforeRead creates the BeforeRead callback for navigation collections
func (h *EntityHandler) createNavBeforeRead(r *http.Request, targetMetadata *metadata.EntityMetadata, source *collectionPolicyScope) func(*query.QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
	return func(queryOptions *query.QueryOptions) ([]func(*gorm.DB) *gorm.DB, error) {
		err := callBeforeReadCollection(targetMetadata, r, queryOptions)
		if *source != nil {
			return []collectionPolicyScope{*source}, err
		}
		return nil, err
	}
}

// createNavCountFunc creates the CountFunc callback for navigation collections
func (h *EntityHandler) createNavCountFunc(relatedDB *gorm.DB, targetMetadata *metadata.EntityMetadata) func(*query.QueryOptions, []func(*gorm.DB) *gorm.DB) (*int64, error) {
	return func(queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (*int64, error) {
		if queryOptions == nil || !queryOptions.Count {
			return nil, nil
		}

		countDB := applyCollectionScopes(relatedDB.Session(&gorm.Session{}), scopes)
		if len(queryOptions.Apply) > 0 {
			count, err := h.countTransformedEntities(countDB.Statement.Context, queryOptions, countDB, targetMetadata)
			return &count, err
		}

		filter := queryOptions.Filter
		search := queryOptions.Search

		if search != "" && h.ftsManager != nil {
			countOptions := &query.QueryOptions{Filter: filter, Search: search}
			ftsDB := query.ApplyQueryOptionsWithFTS(countDB, countOptions, targetMetadata, h.ftsManager, targetMetadata.TableName, h.logger)
			if searchAppliedAtDB(ftsDB) {
				var count int64
				if err := ftsDB.Count(&count).Error; err != nil {
					return nil, err
				}

				return &count, nil
			}
		}

		if filter != nil {
			countDB = query.ApplyFilterOnly(countDB, filter, targetMetadata, h.logger)
		}

		if search == "" {
			var count int64
			if err := countDB.Count(&count).Error; err != nil {
				return nil, err
			}

			return &count, nil
		}

		selectColumns := searchableCountColumns(targetMetadata)
		if len(selectColumns) > 0 {
			countDB = countDB.Select(selectColumns)
		}

		results := reflect.New(reflect.SliceOf(targetMetadata.EntityType)).Interface()
		if err := countDB.Find(results).Error; err != nil {
			return nil, err
		}

		sliceValue := reflect.ValueOf(results).Elem().Interface()
		filtered := query.ApplySearch(sliceValue, search, targetMetadata)
		count := int64(reflect.ValueOf(filtered).Len())

		return &count, nil
	}
}

// createNavFetchFunc creates the FetchFunc callback for navigation collections
func (h *EntityHandler) createNavFetchFunc(relatedDB *gorm.DB, targetMetadata *metadata.EntityMetadata) func(*query.QueryOptions, []func(*gorm.DB) *gorm.DB) (interface{}, error) {
	return func(queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (interface{}, error) {
		modifiedOptions := *queryOptions
		if queryOptions.Top != nil {
			topPlusOne := *queryOptions.Top + 1
			modifiedOptions.Top = &topPlusOne
		}

		db := applyCollectionScopes(relatedDB.Session(&gorm.Session{}), scopes)

		if containsHierarchy(modifiedOptions.Apply) {
			return nil, &collectionRequestError{StatusCode: http.StatusBadRequest, ErrorCode: ErrMsgInvalidQueryOptions, Message: "hierarchy transformations require a top-level collection"}
		}
		if idx := findFirstStructuralTransformation(modifiedOptions.Apply); idx > 0 && modifiedOptions.Apply[idx].Type == query.ApplyTypeConcat {
			modifiedOptions.Apply = promoteConcatToLeading(idx, modifiedOptions.Apply)
		}

		if hasLeadingStructuralApplyTransformation(modifiedOptions.Apply) {
			var (
				results []map[string]interface{}
				err     error
			)
			switch modifiedOptions.Apply[0].Type {
			case query.ApplyTypeConcat:
				results, err = h.executeConcatApplyPipelineForMetadata(db, &modifiedOptions, nil, "", targetMetadata)
			case query.ApplyTypeJoin, query.ApplyTypeOuterJoin:
				results, err = h.executeJoinApplyPipelineForMetadata(db, &modifiedOptions, targetMetadata)
			case query.ApplyTypeNest:
				results, err = h.executeNestApplyPipeline(db, &modifiedOptions, nil, "", targetMetadata)
			case query.ApplyTypeAddNested:
				results, err = h.executeAddNestedApplyPipeline(db, &modifiedOptions, targetMetadata)
			default:
				err = fmt.Errorf("unsupported structural apply transformation: %s", modifiedOptions.Apply[0].Type)
			}
			if err != nil {
				if strings.Contains(err.Error(), "unsupported structural apply transformation") || strings.Contains(err.Error(), "unsupported transformation after structural apply execution") {
					return nil, &collectionRequestError{
						StatusCode: http.StatusBadRequest,
						ErrorCode:  ErrMsgInvalidQueryOptions,
						Message:    err.Error(),
					}
				}
				return nil, err
			}
			return results, nil
		}

		if !query.ShouldUseMapResults(queryOptions) {
			modifiedOptions.OrderBy = collectionCursorOrder(targetMetadata, queryOptions.OrderBy)
			if queryOptions.SkipToken != nil {
				var err error
				db, err = applyCollectionCursor(db, targetMetadata, queryOptions)
				if err != nil {
					return nil, &collectionRequestError{StatusCode: http.StatusBadRequest, ErrorCode: ErrMsgInvalidQueryOptions, Message: err.Error()}
				}
			}
		}
		db = query.ApplyQueryOptions(db, &modifiedOptions, targetMetadata, h.logger)

		if query.ShouldUseMapResults(queryOptions) {
			var mapResults []map[string]interface{}
			if err := fastscan.FindMap(db, &mapResults); err != nil {
				return nil, err
			}
			return mapResults, nil
		}

		resultsSlice := reflect.New(reflect.SliceOf(targetMetadata.EntityType)).Interface()
		if err := fastscan.Find(db, resultsSlice); err != nil {
			return nil, err
		}

		if (queryOptions.HasPropertySelectOptions() || query.HasExpandedCount(queryOptions.Expand)) && len(queryOptions.Expand) > 0 {
			// Nested policy filters were applied during option parsing. Use the
			// same per-parent loader as ordinary collections, rather than
			// presenting an unloaded relationship as an empty expansion.
			if err := query.ApplyPerParentExpand(relatedDB, resultsSlice, queryOptions.Expand, targetMetadata); err != nil {
				return nil, err
			}
		}

		results := reflect.ValueOf(resultsSlice).Elem().Interface()

		if queryOptions.Search != "" {
			results = query.ApplySearch(results, queryOptions.Search, targetMetadata)
		}

		if len(queryOptions.Select) > 0 {
			results = query.ApplySelect(results, queryOptions.Select, targetMetadata, queryOptions.Expand)
		}

		return results, nil
	}
}

// createNavAfterRead creates the AfterRead callback for navigation collections
func (h *EntityHandler) createNavAfterRead(r *http.Request, targetMetadata *metadata.EntityMetadata) func(*query.QueryOptions, interface{}) (interface{}, bool, error) {
	return func(queryOptions *query.QueryOptions, results interface{}) (interface{}, bool, error) {
		return callAfterReadCollection(targetMetadata, r, queryOptions, results)
	}
}

// createNavWriteResponse creates the WriteResponse callback for navigation collections
func (h *EntityHandler) createNavWriteResponse(w http.ResponseWriter, r *http.Request, navigationPath string, targetMetadata *metadata.EntityMetadata, isRef bool) func(*query.QueryOptions, interface{}, *int64, *string) error {
	return func(queryOptions *query.QueryOptions, results interface{}, totalCount *int64, nextLink *string) error {
		if isRef {
			h.writeNavigationCollectionRefFromData(w, r, targetMetadata, results, totalCount, nextLink)
			return nil
		}

		results = h.postgresWireTimes(results, targetMetadata)
		if queryOptions.HasPropertySelectOptions() || query.HasExpandedCount(queryOptions.Expand) {
			// Use the target-aware writer for property-local options. The
			// canonical context path is already resolved for the relationship.
			adapter := newMetadataAdapter(targetMetadata, h.namespaceOrDefault())
			skip := 0
			if queryOptions.Skip != nil {
				skip = *queryOptions.Skip
			}
			return response.WriteODataCollectionWithNavigationAndSelect(w, response.WithPropertySelectOptions(r, queryOptions, targetMetadata), navigationPath, results, totalCount, nextLink, nil, adapter, queryOptions.Expand, selectedNavigationProps(queryOptions.Select, targetMetadata), targetMetadata, queryOptions.Select, skip)
		}
		if err := response.WriteODataCollectionWithSelect(w, r, navigationPath, results, totalCount, nextLink, response.ContextProjection(r, queryOptions.Select, queryOptions.Expand)); err != nil {
			h.logger.Error("Error writing navigation property collection", "error", err)
		}

		return nil
	}
}

// handleNavigationCollectionItem handles accessing a specific item from a collection navigation property
// Example: GET Products(1)/RelatedProducts(2) or GET Products(1)/RelatedProducts(2)/$ref
func (h *EntityHandler) handleNavigationCollectionItem(w http.ResponseWriter, r *http.Request, entityKey string, navProp *metadata.PropertyMetadata, targetKey string, isRef bool) {
	// Get the target entity metadata
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	// First verify that the parent entity exists
	parent := reflect.New(h.metadata.EntityType).Interface()
	parentDB, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error())
		return
	}

	// Preload the policy-visible navigation rows to verify the relationship.
	filter, err := h.navigationPolicyFilter(w, r, targetMetadata)
	if err != nil {
		return
	}
	parentDB = parentDB.Preload(navProp.Name, filter)
	if err := parentDB.First(parent).Error; err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return
	}

	// Extract the navigation property value to verify the relationship exists
	parentValue := reflect.ValueOf(parent).Elem()
	navFieldValue := parentValue.FieldByName(navProp.Name)
	if !navFieldValue.IsValid() {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			"Could not access navigation property")
		return
	}

	// Check if the target key exists in the collection
	found := false
	var targetEntity interface{}

	if navFieldValue.Kind() == reflect.Slice {
		for i := 0; i < navFieldValue.Len(); i++ {
			item := navFieldValue.Index(i)
			// Extract the key from this item
			if len(targetMetadata.KeyProperties) == 1 {
				// Single key property
				keyProp := targetMetadata.KeyProperties[0]
				itemKeyValue := item.FieldByName(keyProp.Name)
				if itemKeyValue.IsValid() {
					// Convert key value to string for comparison
					itemKeyStr := fmt.Sprintf("%v", itemKeyValue.Interface())
					if itemKeyStr == targetKey {
						found = true
						targetEntity = item.Interface()
						break
					}
				}
			} else {
				// Composite key: parse the target key string and compare all key values
				// Format: key1=value1,key2=value2
				targetKeyMap, err := h.parseCompositeKeyString(targetKey)
				if err != nil {
					// If parsing fails, the key format is invalid
					continue
				}

				// Check if all key values match
				allMatch := true
				for _, keyProp := range targetMetadata.KeyProperties {
					itemKeyValue := item.FieldByName(keyProp.Name)
					if !itemKeyValue.IsValid() {
						allMatch = false
						break
					}

					// Get the expected value from the target key map
					expectedValue, ok := targetKeyMap[keyProp.JsonName]
					if !ok {
						// Try with the field name if JsonName not found
						expectedValue, ok = targetKeyMap[keyProp.Name]
						if !ok {
							allMatch = false
							break
						}
					}

					// Convert item key value to string for comparison
					itemKeyStr := fmt.Sprintf("%v", itemKeyValue.Interface())
					if itemKeyStr != expectedValue {
						allMatch = false
						break
					}
				}

				if allMatch {
					found = true
					targetEntity = item.Interface()
					break
				}
			}
		}
	}

	if !found {
		WriteError(w, r, http.StatusNotFound, "Entity not found",
			fmt.Sprintf("Entity with key '%s' is not related to the parent entity via '%s'", targetKey, navProp.JsonName))
		return
	}

	// Write the response
	if isRef {
		// Write a single entity reference
		// WriteEntityReference expects just the entity path (e.g., "Products(2)"), not the full URL
		entityPath := fmt.Sprintf("%s(%s)", targetMetadata.EntitySetName, targetKey)
		if err := response.WriteEntityReference(w, r, entityPath); err != nil {
			h.logger.Error("Error writing entity reference", "error", err)
		}
		return
	}

	// A key predicate applied to a collection-valued navigation property addresses a single entity
	// within that collection (OData v4.0 Part 2 §4.11), so the response must be a single-entity
	// object rather than a collection wrapped in "value": [...].
	navigationPath := h.navigationContextPath(entityKey, navProp, targetMetadata)
	targetEntity = h.postgresWireTimes(targetEntity, targetMetadata)
	targetAdapter := newMetadataAdapter(targetMetadata, h.namespaceOrDefault())
	if err := response.WriteODataEntityFromNavigationPath(w, r, navigationPath, targetMetadata.EntitySetName, targetEntity, targetAdapter, targetMetadata); err != nil {
		h.logger.Error("Error writing navigation property entity", "error", err)
	}
}

// handleGetNavigationPropertyCount handles GET requests for navigation property count
func (h *EntityHandler) handleGetNavigationPropertyCount(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string) {
	// Find and validate the navigation property
	navProp := h.findNavigationProperty(navigationProperty)
	if navProp == nil {
		WriteError(w, r, http.StatusNotFound, "Navigation property not found",
			fmt.Sprintf("'%s' is not a valid navigation property for %s", navigationProperty, h.metadata.EntitySetName))
		return
	}

	// Authorize access to the target entity set
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(targetMetadata, "", nil), auth.OperationQuery, h.logger) {
		return
	}

	// $count is only valid for collection navigation properties
	if !navProp.NavigationIsArray {
		WriteError(w, r, http.StatusBadRequest, "Invalid request",
			fmt.Sprintf("$count is only supported on collection navigation properties. '%s' is a single-valued navigation property.", navigationProperty))
		return
	}

	// Fetch the parent entity with the navigation property preloaded
	filter, err := h.navigationPolicyFilter(w, r, targetMetadata)
	if err != nil {
		return
	}
	parent, err := h.fetchParentEntityWithNav(entityKey, navProp.Name, filter)
	if err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return
	}

	// Extract the navigation property value
	navFieldValue := h.extractNavigationField(parent, navProp.Name)
	if !navFieldValue.IsValid() {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			"Could not access navigation property")
		return
	}

	// Get the count of the navigation collection
	var count int64
	if navFieldValue.Kind() == reflect.Slice {
		count = int64(navFieldValue.Len())
	}

	// Write the count as plain text according to OData v4 spec
	w.Header().Set(HeaderContentType, "text/plain")
	w.WriteHeader(http.StatusOK)

	// For HEAD requests, don't write the body
	if r.Method == http.MethodHead {
		return
	}

	if _, err := fmt.Fprintf(w, "%d", count); err != nil {
		h.logger.Error("Error writing count response", "error", err)
	}
}

// handleOptionsNavigationPropertyCount handles OPTIONS requests for navigation property count
func (h *EntityHandler) handleOptionsNavigationPropertyCount(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET, HEAD, OPTIONS")
	w.WriteHeader(http.StatusOK)
}

// navigationPolicyFilter builds a preload scope for reads that do not use the
// collection query pipeline.
func (h *EntityHandler) navigationPolicyFilter(w http.ResponseWriter, r *http.Request, target *metadata.EntityMetadata) (func(*gorm.DB) *gorm.DB, error) {
	filter, err := policyQueryFilter(r, h.policy, buildEntityResourceDescriptor(target, "", nil))
	if err != nil {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", err.Error())
		return nil, err
	}
	filter, err = query.PrepareSourcePolicyFilter(h.db, filter, target)
	if err != nil {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", err.Error())
		return nil, err
	}
	return func(db *gorm.DB) *gorm.DB {
		return query.ApplyFilterOnly(db, filter, target, h.logger)
	}, nil
}

// fetchParentEntityWithNav fetches the parent entity and preloads the specified navigation property.
func (h *EntityHandler) fetchParentEntityWithNav(entityKey, navPropertyName string, preloadArgs ...interface{}) (interface{}, error) {
	parent := reflect.New(h.metadata.EntityType).Interface()

	var db *gorm.DB
	var err error

	// Handle singleton case where entityKey is empty
	if h.metadata.IsSingleton && entityKey == "" {
		// For singletons, we don't use a key query, just fetch the first (and only) record
		db = h.db
	} else {
		// For regular entities, build the key query
		db, err = h.buildKeyQuery(h.db, entityKey)
		if err != nil {
			return nil, err
		}
	}

	db = db.Preload(navPropertyName, preloadArgs...)
	return parent, db.First(parent).Error
}

// FetchNavEntityKey fetches the key string of the entity pointed to by a single-valued
// navigation property. Used by the router to resolve chained navigation paths like
// Products(1)/Category/Products.
func (h *EntityHandler) FetchNavEntityKey(entityKey, navPropName string) (string, error) {
	navProp := h.findNavigationProperty(navPropName)
	if navProp == nil {
		return "", fmt.Errorf("navigation property '%s' not found", navPropName)
	}
	if navProp.NavigationIsArray {
		return "", fmt.Errorf("navigation property '%s' is a collection; chained navigation requires a single-valued property", navPropName)
	}
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		return "", fmt.Errorf("failed to get target metadata: %w", err)
	}
	parent, err := h.fetchParentEntityWithNav(entityKey, navProp.Name)
	if err != nil {
		return "", err
	}
	navFieldValue := h.extractNavigationField(parent, navProp.Name)
	if !navFieldValue.IsValid() {
		return "", fmt.Errorf("could not access navigation property '%s'", navPropName)
	}
	navEntity := navFieldValue
	if navEntity.Kind() == reflect.Ptr {
		if navEntity.IsNil() {
			return "", gorm.ErrRecordNotFound
		}
		navEntity = navEntity.Elem()
	}
	keyValues := response.ExtractEntityKeys(navEntity.Interface(), targetMetadata.KeyProperties)
	if len(keyValues) == 0 {
		return "", fmt.Errorf("could not extract key from navigation entity '%s'", navPropName)
	}
	if len(targetMetadata.KeyProperties) == 1 {
		return fmt.Sprint(keyValues[targetMetadata.KeyProperties[0].JsonName]), nil
	}
	// Composite key: build "key1=val1,key2='val2'" format (numeric values unquoted, strings quoted)
	parts := make([]string, 0, len(targetMetadata.KeyProperties))
	for _, keyProp := range targetMetadata.KeyProperties {
		v := keyValues[keyProp.JsonName]
		s := fmt.Sprint(v)
		isNumeric := true
		for _, ch := range s {
			if ch < '0' || ch > '9' {
				isNumeric = false
				break
			}
		}
		if isNumeric {
			parts = append(parts, fmt.Sprintf("%s=%s", keyProp.JsonName, s))
		} else {
			parts = append(parts, fmt.Sprintf("%s='%s'", keyProp.JsonName, strings.ReplaceAll(s, "'", "''")))
		}
	}
	return strings.Join(parts, ","), nil
}

// extractNavigationField extracts the navigation property field value from the parent entity
func (h *EntityHandler) extractNavigationField(parent interface{}, navPropertyName string) reflect.Value {
	parentValue := reflect.ValueOf(parent).Elem()
	return parentValue.FieldByName(navPropertyName)
}

// A bound navigation points at its target entity set, not at the request path
// (Protocol §10.2–10.3). Only containment uses the containing entity path.
func (h *EntityHandler) navigationContextPath(entityKey string, navProp *metadata.PropertyMetadata, target *metadata.EntityMetadata) string {
	if !navProp.NavigationContainsTarget {
		return target.EntitySetName
	}
	return fmt.Sprintf("%s(%s)/%s", h.metadata.EntitySetName, entityKey, navProp.JsonName)
}

// writeNavigationResponse writes the navigation property response (collection or single entity)
func (h *EntityHandler) writeNavigationResponse(w http.ResponseWriter, r *http.Request, entityKey string, navProp *metadata.PropertyMetadata, targetMetadata *metadata.EntityMetadata, navFieldValue reflect.Value) {
	if navProp.NavigationIsArray {
		h.writeNavigationCollection(w, r, entityKey, navProp, targetMetadata, navFieldValue)
	} else {
		h.writeSingleNavigationEntity(w, r, entityKey, navProp, targetMetadata, navFieldValue)
	}
}

// writeNavigationCollection writes a collection navigation property response
func (h *EntityHandler) writeNavigationCollection(w http.ResponseWriter, r *http.Request, entityKey string, navProp *metadata.PropertyMetadata, targetMetadata *metadata.EntityMetadata, navFieldValue reflect.Value) {
	navData := h.postgresNavigationWireTimes(navFieldValue.Interface(), navProp)
	navigationPath := h.navigationContextPath(entityKey, navProp, targetMetadata)
	if err := response.WriteODataCollection(w, r, navigationPath, navData, nil, nil); err != nil {
		h.logger.Error("Error writing navigation property collection", "error", err)
	}
}

// writeSingleNavigationEntity writes a single navigation property entity response
func (h *EntityHandler) writeSingleNavigationEntity(w http.ResponseWriter, r *http.Request, entityKey string, navProp *metadata.PropertyMetadata, targetMetadata *metadata.EntityMetadata, navFieldValue reflect.Value) {
	navData := h.postgresNavigationWireTimes(navFieldValue.Interface(), navProp)
	navValue := reflect.ValueOf(navData)

	// Handle pointer and check for nil
	if navValue.Kind() == reflect.Ptr {
		if navValue.IsNil() {
			// Set Content-Type with dynamic metadata level even for 204 responses
			metadataLevel := response.GetODataMetadataLevel(r)
			w.Header().Set(HeaderContentType, fmt.Sprintf("application/json;odata.metadata=%s", metadataLevel))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		navValue = navValue.Elem()
	}

	if response.HasPropertySelectOptions(r) {
		path := h.navigationContextPath(entityKey, navProp, targetMetadata)
		adapter := newMetadataAdapter(targetMetadata, h.namespaceOrDefault())
		if err := response.WriteODataEntityFromNavigationPath(w, r, path, targetMetadata.EntitySetName, navData, adapter, targetMetadata); err != nil {
			h.logger.Error("Error writing navigation property response", "error", err)
		}
		return
	}

	// Get metadata level
	metadataLevel := response.GetODataMetadataLevel(r)

	navigationPath := h.navigationContextPath(entityKey, navProp, targetMetadata)
	contextURL := response.BuildEntityContextURL(r, navigationPath, nil)
	odataResponse := h.buildEntityResponseWithMetadata(navValue, contextURL, metadataLevel)

	// Set Content-Type with dynamic metadata level
	w.Header().Set(HeaderContentType, fmt.Sprintf("application/json;odata.metadata=%s", metadataLevel))
	w.WriteHeader(http.StatusOK)

	// For HEAD requests, don't write the body
	if r.Method == http.MethodHead {
		return
	}

	if err := json.NewEncoder(w).Encode(odataResponse); err != nil {
		h.logger.Error("Error writing navigation property response", "error", err)
	}
}

// writeNavigationRefResponse writes entity reference(s) for navigation properties
func (h *EntityHandler) writeNavigationRefResponse(w http.ResponseWriter, r *http.Request, entityKey string, navProp *metadata.PropertyMetadata, navFieldValue reflect.Value) {
	if navProp.NavigationIsArray {
		h.writeNavigationCollectionRef(w, r, navProp, navFieldValue)
	} else {
		h.writeSingleNavigationRef(w, r, entityKey, navProp, navFieldValue)
	}
}

// writeNavigationCollectionRef writes entity references for a collection navigation property
func (h *EntityHandler) writeNavigationCollectionRef(w http.ResponseWriter, r *http.Request, navProp *metadata.PropertyMetadata, navFieldValue reflect.Value) {
	// Get the target entity metadata to extract keys
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	// Build entity IDs for each entity in the collection
	var entityIDs []string
	if navFieldValue.Kind() == reflect.Slice {
		for i := 0; i < navFieldValue.Len(); i++ {
			entity := navFieldValue.Index(i).Interface()
			keyValues := response.ExtractEntityKeys(entity, targetMetadata.KeyProperties)
			entityID := response.BuildEntityID(targetMetadata.EntitySetName, keyValues)
			entityIDs = append(entityIDs, entityID)
		}
	}

	if err := response.WriteEntityReferenceCollection(w, r, entityIDs, nil, nil); err != nil {
		h.logger.Error("Error writing entity reference collection", "error", err)
	}
}

// writeSingleNavigationRef writes an entity reference for a single navigation property
func (h *EntityHandler) writeSingleNavigationRef(w http.ResponseWriter, r *http.Request, _ string, navProp *metadata.PropertyMetadata, navFieldValue reflect.Value) {
	navData := navFieldValue.Interface()
	navValue := reflect.ValueOf(navData)

	// Handle pointer and check for nil
	if navValue.Kind() == reflect.Ptr {
		if navValue.IsNil() {
			// Set Content-Type with dynamic metadata level even for 204 responses
			metadataLevel := response.GetODataMetadataLevel(r)
			w.Header().Set(HeaderContentType, fmt.Sprintf("application/json;odata.metadata=%s", metadataLevel))
			response.SetODataVersionHeaderFromRequest(w, r)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		navValue = navValue.Elem()
	}

	// Get the target entity metadata to extract keys
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	// Extract key values and build entity ID
	keyValues := response.ExtractEntityKeys(navValue.Interface(), targetMetadata.KeyProperties)
	entityID := response.BuildEntityID(targetMetadata.EntitySetName, keyValues)

	if err := response.WriteEntityReference(w, r, entityID); err != nil {
		h.logger.Error("Error writing entity reference", "error", err)
	}
}

// getTargetMetadata retrieves metadata for a navigation target entity type
func (h *EntityHandler) getTargetMetadata(targetName string) (*metadata.EntityMetadata, error) {
	if h.entitiesMetadata == nil {
		return nil, fmt.Errorf("entities metadata not available")
	}

	// Try with the target name as-is (entity set name)
	if meta, ok := h.entitiesMetadata[targetName]; ok {
		return meta, nil
	}

	// Try to find by entity name
	for _, meta := range h.entitiesMetadata {
		if meta.EntityName == targetName {
			return meta, nil
		}
	}

	return nil, fmt.Errorf("metadata for target '%s' not found", targetName)
}

// hasQueryOptions checks if the request has any OData query options
func hasQueryOptions(r *http.Request) bool {
	q := query.ParseRawQuery(r.URL.RawQuery)
	odataOptions := []string{"$filter", "$select", "$orderby", "$top", "$skip", "$count", "$expand", "$search", "$skiptoken", "$apply"}
	for _, option := range odataOptions {
		if q.Has(option) {
			return true
		}
	}
	return false
}

// writeNavigationCollectionRefFromData writes entity references for a navigation collection from data
func (h *EntityHandler) writeNavigationCollectionRefFromData(w http.ResponseWriter, r *http.Request, targetMetadata *metadata.EntityMetadata, data interface{}, count *int64, nextLink *string) {
	// Build entity IDs for each entity in the collection
	var entityIDs []string

	sliceValue := reflect.ValueOf(data)
	if sliceValue.Kind() == reflect.Slice {
		for i := 0; i < sliceValue.Len(); i++ {
			entity := sliceValue.Index(i).Interface()
			keyValues := response.ExtractEntityKeys(entity, targetMetadata.KeyProperties)
			entityID := response.BuildEntityID(targetMetadata.EntitySetName, keyValues)
			entityIDs = append(entityIDs, entityID)
		}
	}

	if err := response.WriteEntityReferenceCollection(w, r, entityIDs, count, nextLink); err != nil {
		h.logger.Error("Error writing entity reference collection", "error", err)
	}
}

// handlePutNavigationPropertyRef handles PUT requests to update a single-valued navigation property reference
// Example: PUT Products(1)/Category/$ref with body {"@odata.id":"http://localhost:8080/Categories(2)"}
func (h *EntityHandler) handlePutNavigationPropertyRef(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string) {
	// Parse the navigation property to extract any key (though PUT shouldn't have a key in the navigation property)
	navPropName, targetKey := h.parseNavigationPropertyWithKey(navigationProperty)

	// If a key was provided in the navigation property name for PUT, that's an error
	if targetKey != "" {
		WriteError(w, r, http.StatusBadRequest, "Invalid request",
			"PUT $ref does not support specifying a key in the navigation property. Use PUT /EntitySet(key)/NavigationProperty/$ref")
		return
	}

	// Find and validate the navigation property
	navProp := h.findNavigationProperty(navPropName)
	if navProp == nil {
		WriteError(w, r, http.StatusNotFound, "Navigation property not found",
			fmt.Sprintf("'%s' is not a valid navigation property for %s", navPropName, h.metadata.EntitySetName))
		return
	}

	// PUT is only valid for single-valued navigation properties
	if navProp.NavigationIsArray {
		WriteError(w, r, http.StatusBadRequest, "Invalid request",
			"PUT $ref is only supported on single-valued navigation properties. Use POST to add to collection navigation properties.")
		return
	}

	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(targetMetadata, "", nil), auth.OperationUpdate, h.logger) {
		return
	}

	// Parse the request body to extract @odata.id
	var requestBody map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid request body",
			"Failed to parse JSON request body")
		return
	}

	odataID, ok := requestBody["@odata.id"]
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "Invalid request body",
			"Request body must contain '@odata.id' property")
		return
	}

	odataIDStr, ok := odataID.(string)
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "Invalid request body",
			"'@odata.id' must be a string")
		return
	}

	// Validate and extract the target entity key from @odata.id
	targetKey, err = h.validateAndExtractEntityKey(odataIDStr, navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid @odata.id",
			err.Error())
		return
	}

	// Update the navigation property reference
	if err := h.updateNavigationPropertyReference(entityKey, navProp, targetKey); err != nil {
		h.logger.Error("Failed to update navigation property reference", "error", err, "entityKey", entityKey, "navProp", navProp.Name, "targetKey", targetKey)
		WriteError(w, r, http.StatusInternalServerError, ErrMsgDatabaseError,
			fmt.Sprintf("Failed to update navigation property: %v", err))
		return
	}

	// Success - return 204 No Content
	w.WriteHeader(http.StatusNoContent)
}

// handlePostNavigationPropertyRef handles POST requests to add a reference to a collection navigation property
// Example: POST Products(1)/RelatedProducts/$ref with body {"@odata.id":"http://localhost:8080/Products(2)"}
func (h *EntityHandler) handlePostNavigationPropertyRef(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string) {
	// Parse the navigation property to extract any key (though POST shouldn't have a key in the navigation property)
	navPropName, targetKey := h.parseNavigationPropertyWithKey(navigationProperty)

	// If a key was provided in the navigation property name for POST, that's an error
	if targetKey != "" {
		WriteError(w, r, http.StatusBadRequest, "Invalid request",
			"POST $ref does not support specifying a key in the navigation property. Use POST /EntitySet(key)/NavigationProperty/$ref")
		return
	}

	// Find and validate the navigation property
	navProp := h.findNavigationProperty(navPropName)
	if navProp == nil {
		WriteError(w, r, http.StatusNotFound, "Navigation property not found",
			fmt.Sprintf("'%s' is not a valid navigation property for %s", navPropName, h.metadata.EntitySetName))
		return
	}

	// POST is only valid for collection navigation properties
	if !navProp.NavigationIsArray {
		WriteError(w, r, http.StatusBadRequest, "Invalid request",
			"POST $ref is only supported on collection navigation properties. Use PUT for single-valued navigation properties.")
		return
	}

	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
			fmt.Sprintf("Failed to get target metadata: %v", err))
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(targetMetadata, "", nil), auth.OperationUpdate, h.logger) {
		return
	}

	// Parse the request body to extract @odata.id
	var requestBody map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid request body",
			"Failed to parse JSON request body")
		return
	}

	odataID, ok := requestBody["@odata.id"]
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "Invalid request body",
			"Request body must contain '@odata.id' property")
		return
	}

	odataIDStr, ok := odataID.(string)
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "Invalid request body",
			"'@odata.id' must be a string")
		return
	}

	// Validate and extract the target entity key from @odata.id
	targetKey, err = h.validateAndExtractEntityKey(odataIDStr, navProp.NavigationTarget)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid @odata.id",
			err.Error())
		return
	}

	// Add the reference to the collection navigation property
	if err := h.addNavigationPropertyReference(entityKey, navProp, targetKey); err != nil {
		h.logger.Error("Failed to add navigation property reference", "error", err, "entityKey", entityKey, "navProp", navProp.Name, "targetKey", targetKey)
		WriteError(w, r, http.StatusInternalServerError, ErrMsgDatabaseError,
			fmt.Sprintf("Failed to add navigation property reference: %v", err))
		return
	}

	// Success - return 204 No Content
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteNavigationPropertyRef handles DELETE requests to remove a navigation property reference
// Example: DELETE Products(1)/Category/$ref (single-valued)
// Example: DELETE Products(1)/RelatedProducts(2)/$ref (collection - handled here by extracting key from navigation property)
func (h *EntityHandler) handleDeleteNavigationPropertyRef(w http.ResponseWriter, r *http.Request, entityKey string, navigationProperty string) {
	// Check if the navigation property contains a key (e.g., RelatedProducts(2))
	navPropName, targetKey := h.parseNavigationPropertyWithKey(navigationProperty)

	// Find and validate the navigation property
	navProp := h.findNavigationProperty(navPropName)
	if navProp == nil {
		WriteError(w, r, http.StatusNotFound, "Navigation property not found",
			fmt.Sprintf("'%s' is not a valid navigation property for %s", navPropName, h.metadata.EntitySetName))
		return
	}

	// If this is a collection navigation property with a target key specified
	if navProp.NavigationIsArray && targetKey != "" {
		targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
		if err != nil {
			WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
				fmt.Sprintf("Failed to get target metadata: %v", err))
			return
		}
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(targetMetadata, targetKey, nil), auth.OperationUpdate, h.logger) {
			return
		}
		// DELETE specific reference from collection: EntitySet(key)/NavProp(targetKey)/$ref
		if err := h.deleteCollectionNavigationPropertyReference(entityKey, navProp, targetKey); err != nil {
			h.logger.Error("Failed to delete collection navigation property reference", "error", err, "entityKey", entityKey, "navProp", navProp.Name, "targetKey", targetKey)
			WriteError(w, r, http.StatusInternalServerError, ErrMsgDatabaseError,
				fmt.Sprintf("Failed to delete navigation property reference: %v", err))
			return
		}
	} else if navProp.NavigationIsArray && targetKey == "" {
		// Collection navigation property without target key specified
		WriteError(w, r, http.StatusBadRequest, "Invalid request",
			"DELETE $ref on collection navigation properties requires specifying the target entity key. Use EntitySet(key)/NavigationProperty(targetKey)/$ref")
		return
	} else {
		targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
		if err != nil {
			WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError,
				fmt.Sprintf("Failed to get target metadata: %v", err))
			return
		}
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(targetMetadata, "", nil), auth.OperationUpdate, h.logger) {
			return
		}
		// Single-valued navigation property
		// Remove the reference by setting the navigation property to null
		if err := h.deleteNavigationPropertyReference(entityKey, navProp); err != nil {
			h.logger.Error("Failed to delete single navigation property reference", "error", err, "entityKey", entityKey, "navProp", navProp.Name)
			WriteError(w, r, http.StatusInternalServerError, ErrMsgDatabaseError,
				fmt.Sprintf("Failed to delete navigation property reference: %v", err))
			return
		}
	}

	// Success - return 204 No Content
	w.WriteHeader(http.StatusNoContent)
}

// parseNavigationPropertyWithKey parses a navigation property that may contain a key
// Example: "RelatedProducts(2)" returns ("RelatedProducts", "2")
// Example: "Category" returns ("Category", "")
func (h *EntityHandler) parseNavigationPropertyWithKey(navigationProperty string) (string, string) {
	if idx := strings.Index(navigationProperty, "("); idx != -1 {
		if strings.HasSuffix(navigationProperty, ")") {
			navPropName := navigationProperty[:idx]
			targetKey := navigationProperty[idx+1 : len(navigationProperty)-1]
			return navPropName, targetKey
		}
	}
	return navigationProperty, ""
}

// validateAndExtractEntityKey validates an @odata.id URL and extracts the entity key
// Example: http://localhost:8080/Products(1) -> "1"
// The targetEntityType is the entity type name (e.g., "Product"), but we need to find the entity set name
func (h *EntityHandler) validateAndExtractEntityKey(odataID string, targetEntityType string) (string, error) {
	// Get the target entity metadata to find the correct entity set name
	targetMetadata, err := h.getTargetMetadata(targetEntityType)
	if err != nil {
		return "", fmt.Errorf("invalid target entity type '%s': %w", targetEntityType, err)
	}

	targetEntitySet := targetMetadata.EntitySetName

	// Parse the @odata.id URL to extract entity set and key
	// The URL format should be: http://server/EntitySet(key) or http://server/EntitySet(key1=value1,key2=value2)

	// Find the entity set name in the URL
	entitySetIndex := strings.LastIndex(odataID, "/"+targetEntitySet+"(")
	if entitySetIndex == -1 {
		return "", fmt.Errorf("invalid @odata.id: expected entity set '%s' (for entity type '%s')", targetEntitySet, targetEntityType)
	}

	// Extract the key portion after EntitySet(
	keyStart := entitySetIndex + len("/"+targetEntitySet+"(")
	keyEnd := strings.Index(odataID[keyStart:], ")")
	if keyEnd == -1 {
		return "", fmt.Errorf("invalid @odata.id: missing closing parenthesis")
	}

	key := odataID[keyStart : keyStart+keyEnd]
	if key == "" {
		return "", fmt.Errorf("invalid @odata.id: empty key")
	}

	return key, nil
}

// updateNavigationPropertyReference updates a single-valued navigation property reference
func (h *EntityHandler) updateNavigationPropertyReference(entityKey string, navProp *metadata.PropertyMetadata, targetKey string) error {
	// Get the target entity metadata to find the foreign key fields
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		return fmt.Errorf("failed to get target metadata: %w", err)
	}

	// Fetch the parent entity
	parent := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		return fmt.Errorf("invalid entity key: %w", err)
	}
	if err := db.First(parent).Error; err != nil {
		return fmt.Errorf("parent entity not found: %w", err)
	}

	// Fetch the target entity to verify it exists and get its key value
	target := reflect.New(targetMetadata.EntityType).Interface()
	targetDB, err := h.buildTargetKeyQuery(targetKey, targetMetadata)
	if err != nil {
		return fmt.Errorf("invalid target key: %w", err)
	}
	if err := targetDB.First(target).Error; err != nil {
		return fmt.Errorf("target entity not found: %w", err)
	}

	// Extract the target entity's key value(s)
	targetValue := reflect.ValueOf(target).Elem()

	// Update the foreign key field(s) in the parent entity
	// This assumes GORM convention: NavigationPropertyID field in parent references ID in target
	parentValue := reflect.ValueOf(parent).Elem()

	// For each key property in the target, find the corresponding foreign key field in the parent
	for _, keyProp := range targetMetadata.KeyProperties {
		targetKeyValue := targetValue.FieldByName(keyProp.Name)
		if !targetKeyValue.IsValid() {
			continue
		}

		// Build foreign key field name: NavigationPropertyName + KeyPropertyName
		foreignKeyFieldName := navProp.Name + keyProp.Name
		foreignKeyField := parentValue.FieldByName(foreignKeyFieldName)

		if foreignKeyField.IsValid() && foreignKeyField.CanSet() {
			// Handle type conversion if the foreign key field is a pointer
			if foreignKeyField.Kind() == reflect.Ptr {
				// Create a new pointer of the correct type and set it
				if targetKeyValue.CanAddr() {
					foreignKeyField.Set(targetKeyValue.Addr())
				} else {
					// Create a new value and copy the data
					newValue := reflect.New(foreignKeyField.Type().Elem())
					newValue.Elem().Set(targetKeyValue)
					foreignKeyField.Set(newValue)
				}
			} else {
				// Direct assignment for non-pointer fields
				foreignKeyField.Set(targetKeyValue)
			}
		}
	}

	// Save the updated parent entity
	if err := h.db.Save(parent).Error; err != nil {
		return fmt.Errorf("failed to save entity: %w", err)
	}

	return nil
}

// addNavigationPropertyReference adds a reference to a collection navigation property
func (h *EntityHandler) addNavigationPropertyReference(entityKey string, navProp *metadata.PropertyMetadata, targetKey string) error {
	// Get the target entity metadata
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		return fmt.Errorf("failed to get target metadata: %w", err)
	}

	// Fetch the parent entity
	parent := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		return fmt.Errorf("invalid entity key: %w", err)
	}
	if err := db.First(parent).Error; err != nil {
		return fmt.Errorf("parent entity not found: %w", err)
	}

	// Fetch the target entity to verify it exists
	target := reflect.New(targetMetadata.EntityType).Interface()
	targetDB, err := h.buildTargetKeyQuery(targetKey, targetMetadata)
	if err != nil {
		return fmt.Errorf("invalid target key: %w", err)
	}
	if err := targetDB.First(target).Error; err != nil {
		return fmt.Errorf("target entity not found: %w", err)
	}

	// Use GORM's association API to add the relationship
	parentValue := reflect.ValueOf(parent).Elem()
	navField := parentValue.FieldByName(navProp.Name)

	if !navField.IsValid() {
		return fmt.Errorf("navigation property field not found")
	}

	// Use GORM Model().Association() to append the target entity
	if err := h.db.Model(parent).Association(navProp.Name).Append(target); err != nil {
		return fmt.Errorf("failed to add association: %w", err)
	}

	return nil
}

// deleteNavigationPropertyReference removes a single-valued navigation property reference
func (h *EntityHandler) deleteNavigationPropertyReference(entityKey string, navProp *metadata.PropertyMetadata) error {
	// Fetch the parent entity
	parent := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		return fmt.Errorf("invalid entity key: %w", err)
	}
	if err := db.First(parent).Error; err != nil {
		return fmt.Errorf("parent entity not found: %w", err)
	}

	// Get the target entity metadata to find the foreign key fields
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		return fmt.Errorf("failed to get target metadata: %w", err)
	}

	// Set the foreign key field(s) to null/zero value
	parentValue := reflect.ValueOf(parent).Elem()

	for _, keyProp := range targetMetadata.KeyProperties {
		// Build foreign key field name: NavigationPropertyName + KeyPropertyName
		foreignKeyFieldName := navProp.Name + keyProp.Name
		foreignKeyField := parentValue.FieldByName(foreignKeyFieldName)

		if foreignKeyField.IsValid() && foreignKeyField.CanSet() {
			// Set to zero value (null for nullable types, 0 for numeric types)
			foreignKeyField.Set(reflect.Zero(foreignKeyField.Type()))
		}
	}

	// Save the updated parent entity
	if err := h.db.Save(parent).Error; err != nil {
		return fmt.Errorf("failed to save entity: %w", err)
	}

	return nil
}

// deleteCollectionNavigationPropertyReference removes a specific reference from a collection navigation property
func (h *EntityHandler) deleteCollectionNavigationPropertyReference(entityKey string, navProp *metadata.PropertyMetadata, targetKey string) error {
	// Get the target entity metadata
	targetMetadata, err := h.getTargetMetadata(navProp.NavigationTarget)
	if err != nil {
		return fmt.Errorf("failed to get target metadata: %w", err)
	}

	// Fetch the parent entity
	parent := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db, entityKey)
	if err != nil {
		return fmt.Errorf("invalid entity key: %w", err)
	}
	if err := db.First(parent).Error; err != nil {
		return fmt.Errorf("parent entity not found: %w", err)
	}

	// Fetch the target entity to verify it exists
	target := reflect.New(targetMetadata.EntityType).Interface()
	targetDB, err := h.buildTargetKeyQuery(targetKey, targetMetadata)
	if err != nil {
		return fmt.Errorf("invalid target key: %w", err)
	}
	if err := targetDB.First(target).Error; err != nil {
		return fmt.Errorf("target entity not found: %w", err)
	}

	// Use GORM's association API to delete the relationship
	if err := h.db.Model(parent).Association(navProp.Name).Delete(target); err != nil {
		return fmt.Errorf("failed to delete association: %w", err)
	}

	return nil
}

// buildTargetKeyQuery builds a database query to find an entity by key in a different entity set
func (h *EntityHandler) buildTargetKeyQuery(keyString string, targetMetadata *metadata.EntityMetadata) (*gorm.DB, error) {
	// Parse the key string and build query conditions
	// This reuses the logic from buildKeyQuery but with target metadata

	db := h.db.Model(reflect.New(targetMetadata.EntityType).Interface())

	// Check if this is a composite key (contains '=' or ',')
	if strings.Contains(keyString, "=") || strings.Contains(keyString, ",") {
		// Composite key: ProductID=1,LanguageKey='EN'
		keyPairs := strings.Split(keyString, ",")
		for _, pair := range keyPairs {
			parts := strings.SplitN(pair, "=", 2)
			if len(parts) != 2 {
				return nil, fmt.Errorf("invalid composite key format: %s", keyString)
			}

			keyName := strings.TrimSpace(parts[0])
			keyValue := strings.TrimSpace(parts[1])

			// Remove quotes if present
			keyValue = strings.Trim(keyValue, "'\"")

			// Find the key property in metadata
			var keyProp *metadata.PropertyMetadata
			for i := range targetMetadata.KeyProperties {
				if targetMetadata.KeyProperties[i].Name == keyName || targetMetadata.KeyProperties[i].JsonName == keyName {
					keyProp = &targetMetadata.KeyProperties[i]
					break
				}
			}

			if keyProp == nil {
				return nil, fmt.Errorf("key property '%s' not found", keyName)
			}

			// Add where condition using GORM column name
			db = db.Where(fmt.Sprintf("%s = ?", keyProp.Name), keyValue)
		}
	} else {
		// Single key
		if len(targetMetadata.KeyProperties) != 1 {
			return nil, fmt.Errorf("entity requires composite key, but single key provided")
		}

		keyProp := targetMetadata.KeyProperties[0]
		keyValue := strings.Trim(keyString, "'\"")
		db = db.Where(fmt.Sprintf("%s = ?", keyProp.Name), keyValue)
	}

	return db, nil
}

// parseCompositeKeyString parses a composite key string into a map of key names to values
// Example: "ProductID=1,LanguageKey='EN'" -> map[string]string{"ProductID": "1", "LanguageKey": "EN"}
func (h *EntityHandler) parseCompositeKeyString(keyString string) (map[string]string, error) {
	keyMap := make(map[string]string)

	// Check if this looks like a composite key
	if !strings.Contains(keyString, "=") {
		return nil, fmt.Errorf("not a composite key format")
	}

	// Parse composite key format: key1=value1,key2=value2
	keyPairs := strings.Split(keyString, ",")
	for _, pair := range keyPairs {
		parts := strings.SplitN(pair, "=", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("invalid composite key format: %s", keyString)
		}

		keyName := strings.TrimSpace(parts[0])
		keyValue := strings.TrimSpace(parts[1])

		// Remove quotes if present
		keyValue = strings.Trim(keyValue, "'\"")

		keyMap[keyName] = keyValue
	}

	return keyMap, nil
}
