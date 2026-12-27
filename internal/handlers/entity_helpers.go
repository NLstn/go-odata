package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/etag"
	"github.com/nlstn/go-odata/internal/fastscan"
	"github.com/nlstn/go-odata/internal/odataerrors"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"gorm.io/gorm"
)

type requestError struct {
	StatusCode int
	ErrorCode  string
	Message    string
}

func (e *requestError) Error() string {
	return e.Message
}

// writeRequestError writes an error response, honouring the status code embedded in
// *requestError, *odataerrors.ODataError and *hookerrors.HookError. defaultStatus and
// defaultCode are used as fallbacks when the error carries no status information.
func (h *EntityHandler) writeRequestError(w http.ResponseWriter, r *http.Request, err error, defaultStatus int, defaultCode string) { //nolint:unparam // defaultStatus is always 400 today but kept for future callers
	if err == nil {
		return
	}

	// Check for GeospatialNotEnabledError first
	if IsGeospatialNotEnabledError(err) {
		if writeErr := response.WriteError(w, r, http.StatusNotImplemented, "Geospatial features not enabled", err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	var reqErr *requestError
	if errors.As(err, &reqErr) {
		status := reqErr.StatusCode
		if status == 0 {
			status = defaultStatus
		}

		code := reqErr.ErrorCode
		if code == "" {
			code = defaultCode
		}

		message := reqErr.Message
		if message == "" {
			message = err.Error()
		}

		if writeErr := response.WriteError(w, r, status, code, message); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	// Use BuildODataErrorResponse to handle *odataerrors.ODataError and *hookerrors.HookError
	// with their embedded status codes, then fall back to the provided defaults.
	status, odataErr := response.BuildODataErrorResponse(err, defaultStatus, defaultCode)
	if writeErr := response.WriteODataError(w, r, status, odataErr); writeErr != nil {
		h.logger.Error("Error writing error response", "error", writeErr)
	}
}

func (h *EntityHandler) parseSingleEntityQueryOptions(r *http.Request) (*query.QueryOptions, error) {
	queryOptions, err := h.parseQueryOptionsByNegotiatedVersion(r, h.metadata, nil)
	if err != nil {
		// Pass through errors that already carry a specific status code (e.g. 404 for schema version mismatch).
		var odataErr *odataerrors.ODataError
		if errors.As(err, &odataErr) {
			return nil, err
		}
		return nil, &requestError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  ErrMsgInvalidQueryOptions,
			Message:    err.Error(),
		}
	}

	// Check if geospatial operations are used but not enabled
	if queryOptions.Filter != nil && query.ContainsGeospatialOperations(queryOptions.Filter) {
		if !h.IsGeospatialEnabled() {
			return nil, &GeospatialNotEnabledError{}
		}
	}

	if queryOptions.Top != nil {
		return nil, &requestError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  ErrMsgInvalidQueryOptions,
			Message:    "$top query option is not applicable to individual entities",
		}
	}

	if queryOptions.Skip != nil {
		return nil, &requestError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  ErrMsgInvalidQueryOptions,
			Message:    "$skip query option is not applicable to individual entities",
		}
	}

	if queryOptions.Index {
		return nil, &requestError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  ErrMsgInvalidQueryOptions,
			Message:    "$index query option is not applicable to individual entities",
		}
	}

	if err := h.queryRestrictionError(r, queryOptions); err != nil {
		return nil, err
	}

	if err := h.applyPolicyFiltersToExpand(r, h.metadata, queryOptions.Expand); err != nil {
		return nil, &requestError{
			StatusCode: http.StatusForbidden,
			ErrorCode:  "Authorization failed",
			Message:    err.Error(),
		}
	}

	return queryOptions, nil
}

func (h *EntityHandler) parseModificationQueryOptions(r *http.Request) (*query.QueryOptions, error) {
	queryOptions, err := h.parseSingleEntityQueryOptions(r)
	if err != nil {
		return nil, err
	}
	if queryOptions.HasPropertySelectOptions() || queryOptions.Filter != nil || len(queryOptions.OrderBy) > 0 || queryOptions.Count ||
		queryOptions.Search != "" || len(queryOptions.Apply) > 0 || queryOptions.Compute != nil ||
		queryOptions.SkipToken != nil || queryOptions.DeltaToken != nil {
		return nil, &requestError{
			StatusCode: http.StatusBadRequest,
			ErrorCode:  ErrMsgInvalidQueryOptions,
			Message:    "only $select and $expand are applicable to entity modification requests",
		}
	}
	return queryOptions, nil
}

// fetchEntityByKey fetches an entity by its key with optional expand
func (h *EntityHandler) fetchEntityByKey(ctx context.Context, entityKey string, queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (interface{}, error) {
	// Fast path: serve the key read from the in-memory snapshot cache. When the
	// snapshot is authoritative (no custom scopes) a miss is a genuine 404 rather
	// than a reason to fall back to the primary database.
	if resultIface, _, served, err := h.fetchEntityByKeyFromSnapshot(ctx, entityKey, queryOptions, scopes); served {
		if err != nil {
			return nil, err
		}
		if resultIface == nil {
			return nil, gorm.ErrRecordNotFound
		}
		return resultIface, nil
	}

	return h.fetchEntityByKeyDB(ctx, h.db, entityKey, queryOptions, scopes)
}

func (h *EntityHandler) fetchEntityByKeyDB(ctx context.Context, db *gorm.DB, entityKey string, queryOptions *query.QueryOptions, scopes []func(*gorm.DB) *gorm.DB) (interface{}, error) {
	result := reflect.New(h.metadata.EntityType).Interface()

	db = db.WithContext(ctx)

	if len(scopes) > 0 {
		db = db.Scopes(scopes...)
	}
	// Keep a pristine session for the post-read expand queries. GORM mutates the
	// statement used by First (including its key predicate), so sharing it would
	// incorrectly apply the parent key filter to child lookups.
	baseDB := db.Session(&gorm.Session{NewDB: true})

	db, err := h.buildKeyQuery(db, entityKey)
	if err != nil {
		return nil, err
	}

	// Apply expand (preload navigation properties) if specified
	if len(queryOptions.Expand) > 0 {
		db = query.ApplyExpandOnly(db, queryOptions.Expand, h.metadata, h.logger)
	}

	// fastscan.First scans the row with a compiled per-schema plan, falling back
	// to db.First for anything it cannot faithfully reproduce (preloads,
	// association joins, hooks). It preserves gorm.ErrRecordNotFound semantics.
	if err := fastscan.First(db, result); err != nil {
		return nil, err
	}

	if len(queryOptions.Expand) > 0 {
		if err := query.ApplyPerParentExpand(baseDB, result, queryOptions.Expand, h.metadata); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// writeEntityResponseWithETag writes an entity response with an optional pre-computed ETag
// and customizable success status codes while handling common response requirements.
func (h *EntityHandler) writeEntityResponseWithETag(w http.ResponseWriter, r *http.Request, result interface{}, precomputedETag string, status int, expandOptions []query.ExpandOption, selectedProps []string) {
	// Check if the requested format is supported
	if !response.IsAcceptableFormat(r) {
		if err := response.WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable",
			"The requested format is not supported. Only application/json and application/atom+xml are supported for data responses."); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	// Honor odata.include-annotations and odata.allow-entityreferences preferences on entity reads.
	pref := preference.ParsePrefer(r)
	if pref.IncludeAnnotations != nil {
		pref.ApplyIncludeAnnotations()
	}
	if pref.AllowEntityReferences {
		pref.ApplyAllowEntityReferences()
	}
	if pref.OmitValues != nil {
		pref.ApplyOmitValues(true)
	}
	if applied := pref.GetPreferenceApplied(); applied != "" {
		w.Header().Set(HeaderPreferenceApplied, applied)
	}

	// Use pre-computed ETag if provided, otherwise generate it
	etagValue := precomputedETag
	if etagValue == "" && h.metadata.ETagProperty != nil {
		etagValue = etag.Generate(result, h.metadata)
	}

	result = h.postgresWireTimes(result, h.metadata)

	// Handle Atom format
	if response.IsAtomFormat(r) {
		entityID := h.buildEntityIDFromResult(result, r)
		if err := response.WriteAtomEntity(w, r, h.metadata.EntitySetName, entityID, result, etagValue, status); err != nil {
			h.logger.Error("Error writing Atom entity response", "error", err)
		}
		return
	}

	// Get metadata level
	metadataLevel := response.GetODataMetadataLevel(r)
	contextProps := response.ContextProjection(r, selectedProps, expandOptions)
	contextURL := response.BuildEntityContextURL(r, h.metadata.EntitySetName, contextProps)
	if h.metadata.SingletonName != "" {
		contextURL = response.BuildSingletonContextURL(r, h.metadata.SingletonName, contextProps)
	}

	odataResponse := h.buildOrderedEntityResponseWithMetadata(result, contextURL, metadataLevel, r, etagValue, expandOptions, selectedProps)
	if len(expandOptions) > 0 {
		response.ApplyIEEE754CountAnnotations(r, odataResponse)
	}
	if err := response.ApplyPropertySelectOptions(r, odataResponse); err != nil {
		h.logger.Error("Error applying property select", "error", err)
		if writeErr := response.WriteError(w, r, http.StatusInternalServerError, "Internal Server Error", "Invalid property select response"); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	response.ApplyOperationAdvertisements(r, odataResponse)
	response.ApplySelectedAnnotations(r, odataResponse)

	if pref.OmitsNulls() {
		response.OmitNullValues(odataResponse)
	}

	if etagValue != "" {
		w.Header().Set(HeaderETag, etagValue)
	}
	if status == 0 {
		status = http.StatusOK
	}

	if r.Method == http.MethodHead {
		jsonBytes, err := json.Marshal(odataResponse)
		if err != nil {
			h.logger.Error("Error marshaling entity response for HEAD request", "error", err)
			if writeErr := response.WriteError(w, r, http.StatusInternalServerError, "Internal Server Error", "Failed to marshal response for HEAD request."); writeErr != nil {
				h.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
		w.Header().Set(HeaderContentType, response.BuildJSONContentType(r))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(jsonBytes)))
		w.WriteHeader(status)
		return
	}

	w.Header().Set(HeaderContentType, response.BuildJSONContentType(r))
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(odataResponse); err != nil {
		h.logger.Error("Error writing entity response", "error", err)
	}
}

// writeInvalidQueryError writes an invalid query error response
func (h *EntityHandler) writeInvalidQueryError(w http.ResponseWriter, r *http.Request, err error) {
	if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidQueryOptions, err.Error()); writeErr != nil {
		h.logger.Error("Error writing error response", "error", writeErr)
	}
}

// fetchAndVerifyEntity fetches an entity by key and handles errors
func (h *EntityHandler) fetchAndVerifyEntity(db *gorm.DB, entityKey string, w http.ResponseWriter, r *http.Request) (interface{}, error) {
	entity := reflect.New(h.metadata.EntityType).Interface()

	query, err := h.buildKeyQuery(db, entityKey)
	if err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, ErrMsgInvalidKey, err.Error()); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return nil, err
	}

	if err := query.First(entity).Error; err != nil {
		h.handleFetchError(w, r, err, entityKey)
		return nil, err
	}

	return entity, nil
}

// writeDatabaseError writes a database error response
func (h *EntityHandler) writeDatabaseError(w http.ResponseWriter, r *http.Request, err error) {
	if writeErr := response.WriteError(w, r, http.StatusInternalServerError, ErrMsgDatabaseError, err.Error()); writeErr != nil {
		h.logger.Error("Error writing error response", "error", writeErr)
	}
}

// isUniqueConstraintViolation reports whether err represents a unique or primary
// key constraint violation raised by the underlying database driver. GORM only
// translates these into the driver-agnostic gorm.ErrDuplicatedKey when the
// consuming application opens its *gorm.DB with Config.TranslateError enabled,
// which this library does not control, so raw driver error text is matched too.
func isUniqueConstraintViolation(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unique constraint"): // SQLite, PostgreSQL
		return true
	case strings.Contains(msg, "duplicate entry"): // MySQL, MariaDB
		return true
	case strings.Contains(msg, "duplicate key"): // PostgreSQL (alternate wording)
		return true
	case strings.Contains(msg, "violation of unique key constraint"),
		strings.Contains(msg, "violation of primary key constraint"): // SQL Server
		return true
	}
	return false
}

// writeCreateDatabaseError writes an error response for a failed entity creation,
// mapping unique/primary key constraint violations to 409 Conflict (OData JSON
// Format §5.1.2 requires a Conflict response when the entity already exists)
// instead of the generic 500 used for other database errors.
func (h *EntityHandler) writeCreateDatabaseError(w http.ResponseWriter, r *http.Request, err error) {
	if isUniqueConstraintViolation(err) {
		if writeErr := response.WriteError(w, r, http.StatusConflict, ErrMsgConflict, ErrDetailDuplicateKey); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}
	h.writeDatabaseError(w, r, err)
}

// isForeignKeyConstraintViolation reports whether err represents a foreign key
// constraint violation raised by the underlying database driver. As with
// isUniqueConstraintViolation, gorm.ErrForeignKeyViolated is only produced when
// the *gorm.DB was opened with Config.TranslateError enabled, which this library
// does not control, so raw driver error text is matched too.
func isForeignKeyConstraintViolation(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrForeignKeyViolated) {
		return true
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "foreign key constraint"): // SQLite, PostgreSQL, MySQL, MariaDB
		return true
	case strings.Contains(msg, "violates foreign key"): // PostgreSQL (alternate wording)
		return true
	case strings.Contains(msg, "conflicted with the reference constraint"), // SQL Server
		strings.Contains(msg, "reference constraint"):
		return true
	}
	return false
}

// writeDeleteDatabaseError writes an error response for a failed entity deletion,
// mapping foreign key constraint violations to 409 Conflict (the entity is still
// referenced by related entities) instead of the generic 500 used for other
// database errors.
func (h *EntityHandler) writeDeleteDatabaseError(w http.ResponseWriter, r *http.Request, err error) {
	if isForeignKeyConstraintViolation(err) {
		if writeErr := response.WriteError(w, r, http.StatusConflict, ErrMsgConflict, ErrDetailForeignKeyViolation); writeErr != nil {
			h.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}
	h.writeDatabaseError(w, r, err)
}
