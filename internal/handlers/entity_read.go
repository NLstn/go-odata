package handlers

import (
	"fmt"
	"net/http"
	"reflect"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/etag"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
)

// HandleEntity handles GET, HEAD, DELETE, PATCH, PUT, and OPTIONS requests for individual entities
func (h *EntityHandler) HandleEntity(w http.ResponseWriter, r *http.Request, entityKey string) {
	// Check if the entity is only accessible via navigation properties
	if h.metadata != nil && h.metadata.IsAccessibleOnlyViaNavigation {
		if err := response.WriteError(w, r, http.StatusNotFound, "Entity set not found",
			fmt.Sprintf("'%s' is not a top-level entity set; it can only be accessed via navigation from its parent entity", h.metadata.EntitySetName)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	// Check if the method is disabled
	// Map HEAD to GET for method checking since HEAD is semantically equivalent to GET
	methodToCheck := r.Method
	if r.Method == http.MethodHead {
		methodToCheck = http.MethodGet
	}
	if h.isMethodDisabled(methodToCheck) {
		if err := response.WriteMethodNotAllowed(w, r, h.allowedMethods([]string{"GET", "HEAD", "DELETE", "PATCH", "PUT"}), ErrMsgMethodNotAllowed,
			fmt.Sprintf("Method %s is not allowed for this entity", r.Method)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, nil), auth.OperationRead, h.logger) {
			return
		}
		h.handleGetEntity(w, r, entityKey)
	case http.MethodDelete:
		h.handleDeleteEntity(w, r, entityKey)
	case http.MethodPatch:
		h.handlePatchEntity(w, r, entityKey)
	case http.MethodPut:
		h.handlePutEntity(w, r, entityKey)
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, nil), auth.OperationRead, h.logger) {
			return
		}
		h.handleOptionsEntity(w)
	default:
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, DELETE, PATCH, PUT, OPTIONS", ErrMsgMethodNotAllowed,
			fmt.Sprintf("Method %s is not supported for individual entities", r.Method)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
	}
}

// handleGetEntity handles GET requests for individual entities
func (h *EntityHandler) handleGetEntity(w http.ResponseWriter, r *http.Request, entityKey string) {
	if ctx := query.WithExpandedCounts(r.Context(), r.URL.RawQuery); query.ExpandedCountsFromContext(ctx) != nil {
		r = r.WithContext(ctx)
	}
	ctx := r.Context()

	// Start tracing span for entity read
	var span trace.Span
	if h.observability != nil {
		tracer := h.observability.Tracer()
		ctx, span = tracer.StartEntityRead(ctx, h.metadata.EntitySetName, entityKey, h.metadata.IsSingleton)
		defer span.End()
		r = r.WithContext(ctx)
	}

	// Check if there's an overwrite handler
	if h.overwrite.hasGetEntity() {
		h.handleGetEntityOverwrite(w, r, entityKey)
		return
	}

	// Check if this is a virtual entity without overwrite handler
	if h.metadata.IsVirtual {
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, DELETE, PATCH, PUT, OPTIONS", ErrMsgMethodNotAllowed,
			"Virtual entities require an overwrite handler for GetEntity operation"); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	queryOptions, err := h.parseSingleEntityQueryOptions(r)
	if err != nil {
		h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
		return
	}

	// Invoke BeforeReadEntity hooks for authorization
	if hookErr := callBeforeReadEntity(h.metadata, r, queryOptions); hookErr != nil {
		h.writeHookError(w, r, hookErr, http.StatusForbidden, "Authorization failed")
		return
	}

	// Fetch the entity
	result, err := h.fetchEntityByKey(ctx, entityKey, queryOptions, nil)
	if err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return
	}

	// Check type cast from context - if specified, verify entity matches
	if typeCast := GetTypeCast(ctx); typeCast != "" {
		if !h.entityMatchesType(result, typeCast) {
			// Entity exists but doesn't match the type cast
			if writeErr := response.WriteError(w, r, http.StatusNotFound, "Entity not found",
				fmt.Sprintf("Entity with key '%s' is not of type '%s'", entityKey, typeCast)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
	}

	// Check If-None-Match header if ETag is configured (before applying select)
	var currentETag string
	if h.metadata.ETagProperty != nil {
		currentETag = etag.Generate(result, h.metadata)
	}

	// Invoke AfterReadEntity hooks to allow mutation or override
	override, hasOverride, afterErr := callAfterReadEntity(h.metadata, r, queryOptions, result)
	if afterErr != nil {
		h.writeHookError(w, r, afterErr, http.StatusForbidden, "Authorization failed")
		return
	}
	if hasOverride {
		query.ExpandedCountsFromContext(r.Context()).MarkReplacement()
		result = override
	}

	if h.metadata.ETagProperty != nil {
		ifNoneMatch := r.Header.Get(HeaderIfNoneMatch)
		if currentETag != "" && !etag.NoneMatch(ifNoneMatch, currentETag) {
			w.Header().Set(HeaderETag, currentETag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	// Apply $select if specified (after ETag generation)
	if len(queryOptions.Select) > 0 && !hasOverride {
		result = query.ApplySelectToEntity(result, queryOptions.Select, h.metadata, queryOptions.Expand)
	}

	// Build and write response
	h.writeEntityResponseWithETag(w, h.withReadProjectionOptions(r, queryOptions), result, currentETag, http.StatusOK, queryOptions.Expand, queryOptions.Select)
}

// handleGetEntityOverwrite handles GET entity requests using the overwrite handler
func (h *EntityHandler) handleGetEntityOverwrite(w http.ResponseWriter, r *http.Request, entityKey string) {
	queryOptions, err := h.parseSingleEntityQueryOptions(r)
	if err != nil {
		h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
		return
	}
	keyValues, err := h.parseOverwriteEntityKeyValues(entityKey)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "Invalid entity key", err.Error())
		return
	}

	// Create overwrite context
	ctx := &OverwriteContext{
		QueryOptions:    queryOptions,
		EntityKey:       entityKey,
		EntityKeyValues: keyValues,
		Request:         r,
	}

	// Call the overwrite handler
	result, err := h.overwrite.getEntity(ctx)
	if err != nil {
		// Check if it's a not found error
		if IsNotFoundError(err) {
			WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
				fmt.Sprintf("Entity with key '%s' not found", entityKey))
			return
		}
		WriteError(w, r, http.StatusInternalServerError, "Error fetching entity", err.Error())
		return
	}

	if result == nil {
		WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
			fmt.Sprintf("Entity with key '%s' not found", entityKey))
		return
	}

	// Build and write response
	h.writeEntityResponseWithETag(w, h.withReadProjectionOptions(r, queryOptions), result, "", http.StatusOK, queryOptions.Expand, queryOptions.Select)
}

// HandleEntityRef handles GET requests for entity references (e.g., Products(1)/$ref)
func (h *EntityHandler) HandleEntityRef(w http.ResponseWriter, r *http.Request, entityKey string) {
	// Check if the entity is only accessible via navigation properties
	if h.metadata != nil && h.metadata.IsAccessibleOnlyViaNavigation {
		if err := response.WriteError(w, r, http.StatusNotFound, "Entity set not found",
			fmt.Sprintf("'%s' is not a top-level entity set; it can only be accessed via navigation from its parent entity", h.metadata.EntitySetName)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	ctx := r.Context()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", ErrMsgMethodNotAllowed,
			fmt.Sprintf("Method %s is not supported for entity references", r.Method)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, []string{"$ref"}), auth.OperationRead, h.logger) {
		return
	}

	// Validate that $expand and $select are not used with $ref
	// According to OData v4 spec, $ref does not support $expand or $select
	queryParams := query.ParseRawQuery(r.URL.RawQuery)
	if queryParams.Get("$expand") != "" {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions,
			"$expand is not supported with $ref"); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}
	if queryParams.Get("$select") != "" {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions,
			"$select is not supported with $ref"); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	// Invoke BeforeReadEntity hooks for authorization
	refQueryOptions := &query.QueryOptions{}
	if hookErr := callBeforeReadEntity(h.metadata, r, refQueryOptions); hookErr != nil {
		h.writeHookError(w, r, hookErr, http.StatusForbidden, "Authorization failed")
		return
	}

	// Fetch the entity to ensure it exists
	entity := reflect.New(h.metadata.EntityType).Interface()
	db, err := h.buildKeyQuery(h.db.WithContext(ctx), entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}
	if err := db.First(entity).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			if writeErr := response.WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound,
				fmt.Sprintf("Entity with key '%s' not found", entityKey)); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
		} else {
			h.writeDatabaseError(w, r, err)
		}
		return
	}

	if _, _, afterErr := callAfterReadEntity(h.metadata, r, refQueryOptions, entity); afterErr != nil {
		h.writeHookError(w, r, afterErr, http.StatusForbidden, "Authorization failed")
		return
	}

	// Extract key values and build entity ID
	keyValues := response.ExtractEntityKeys(entity, h.metadata.KeyProperties)
	entityID := response.BuildEntityID(h.metadata.EntitySetName, keyValues)

	if err := response.WriteEntityReference(w, r, entityID); err != nil {
		h.logger.Error("Error writing entity reference", "error", err)
	}
}

// HandleCollectionRef handles GET requests for collection references (e.g., Products/$ref)
func (h *EntityHandler) HandleCollectionRef(w http.ResponseWriter, r *http.Request) {
	// Check if the entity is only accessible via navigation properties
	if h.metadata != nil && h.metadata.IsAccessibleOnlyViaNavigation {
		if err := response.WriteError(w, r, http.StatusNotFound, "Entity set not found",
			fmt.Sprintf("'%s' is not a top-level entity set; it can only be accessed via navigation from its parent entity", h.metadata.EntitySetName)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	ctx := r.Context()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", ErrMsgMethodNotAllowed,
			fmt.Sprintf("Method %s is not supported for collection references", r.Method)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	if !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, "", []string{"$ref"}), auth.OperationQuery, h.logger) {
		return
	}
	// Preserve the established query policy and hooks for singleton references,
	// and also respect a denial of the singleton's read operation.
	if h.metadata.IsSingleton && !authorizeRequest(w, r, h.policy, buildEntityResourceDescriptor(h.metadata, "", []string{"$ref"}), auth.OperationRead, h.logger) {
		return
	}

	// Validate that $expand and $select are not used with $ref
	// According to OData v4 spec, $ref only supports $filter, $top, $skip, $orderby, and $count
	queryParams := query.ParseRawQuery(r.URL.RawQuery)
	if queryParams.Get("$expand") != "" {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions,
			"$expand is not supported with $ref"); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}
	if queryParams.Get("$select") != "" {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions,
			"$select is not supported with $ref"); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	// Parse query options (support filtering, ordering, pagination for references)
	queryOptions, err := h.parseQueryOptionsByNegotiatedVersion(r, h.metadata, nil)
	if err != nil {
		h.writeRequestError(w, r, err, http.StatusBadRequest, ErrMsgInvalidQueryOptions)
		return
	}

	source, err := h.prepareCollectionPolicy(r, buildEntityResourceDescriptor(h.metadata, "", []string{"$ref"}), queryOptions, h.metadata, false)
	if err != nil {
		WriteError(w, r, http.StatusForbidden, "Authorization failed", err.Error())
		return
	}

	// Invoke BeforeReadCollection hooks for authorization
	if hookErr := callBeforeReadCollection(h.metadata, r, queryOptions); hookErr != nil {
		h.writeHookError(w, r, hookErr, http.StatusForbidden, "Authorization failed")
		return
	}

	if pref := preference.ParsePrefer(r); pref.MaxPageSize != nil {
		h.applyMaxPageSize(queryOptions, *pref.MaxPageSize)
	}
	h.capPageSize(queryOptions)
	// Get the total count if $count=true is specified
	var scopes []collectionPolicyScope
	if source != nil {
		scopes = append(scopes, source)
	}
	totalCount := h.getTotalCount(ctx, queryOptions, w, r, scopes)
	if totalCount == nil && queryOptions.Count {
		return // Error already written
	}

	// Fetch the results
	results, err := h.fetchResults(ctx, queryOptions, scopes)
	if err != nil {
		h.writeDatabaseError(w, r, err)
		return
	}

	// Calculate next link if pagination is active and trim results if needed
	nextLink, needsTrimming := calculateNextLink(h.metadata, queryOptions, results, r)
	if needsTrimming && queryOptions.Top != nil {
		// Trim the results to $top (we fetched $top + 1 to check for more pages)
		results = h.trimResults(results, *queryOptions.Top)
	}

	pageLimit := h.afterReadPageLimit(queryOptions)
	if override, hasOverride, afterErr := callAfterReadCollection(h.metadata, r, queryOptions, results); afterErr != nil {
		h.writeHookError(w, r, afterErr, http.StatusForbidden, "Authorization failed")
		return
	} else if hasOverride {
		if !h.validateAfterReadPage(w, r, override, pageLimit) {
			return
		}
		results = override
	}

	// Build entity IDs for each entity
	var entityIDs []string
	sliceValue := reflect.ValueOf(results)
	if sliceValue.Kind() == reflect.Slice {
		for i := 0; i < sliceValue.Len(); i++ {
			entity := sliceValue.Index(i).Interface()
			keyValues := response.ExtractEntityKeys(entity, h.metadata.KeyProperties)
			entityID := response.BuildEntityID(h.metadata.EntitySetName, keyValues)
			entityIDs = append(entityIDs, entityID)
		}
	}

	if h.metadata.IsSingleton {
		if len(entityIDs) == 0 {
			WriteError(w, r, http.StatusNotFound, ErrMsgEntityNotFound, "Singleton not found")
			return
		}
		if len(entityIDs) != 1 {
			WriteError(w, r, http.StatusInternalServerError, ErrMsgInternalError, "Singleton query returned multiple entities")
			return
		}
		if err := response.WriteEntityReference(w, r, h.metadata.SingletonName); err != nil {
			h.logger.Error("Error writing singleton reference", "error", err)
		}
		return
	}
	if err := response.WriteEntityReferenceCollection(w, r, entityIDs, totalCount, nextLink); err != nil {
		h.logger.Error("Error writing entity reference collection", "error", err)
	}
}
