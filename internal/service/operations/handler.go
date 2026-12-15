package operations

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/handlers"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/storage"
)

// Handler orchestrates the execution of OData actions and functions.
type Handler struct {
	actions   map[string][]*actions.ActionDefinition
	functions map[string][]*actions.FunctionDefinition
	handlers  map[string]*handlers.EntityHandler
	entities  map[string]*metadata.EntityMetadata
	namespace string
	logger    Logger
	policy    auth.Policy
	store     storage.Store
}

// Logger captures the subset of slog.Logger functionality required by the handler.
type Logger interface {
	Error(msg string, args ...any)
}

// NewHandler creates a new Handler with the provided dependencies.
func NewHandler(
	actions map[string][]*actions.ActionDefinition,
	functions map[string][]*actions.FunctionDefinition,
	handlers map[string]*handlers.EntityHandler,
	entities map[string]*metadata.EntityMetadata,
	namespace string,
	logger Logger,
) *Handler {
	return &Handler{
		actions:   actions,
		functions: functions,
		handlers:  handlers,
		entities:  entities,
		namespace: namespace,
		logger:    logger,
	}
}

// SetLogger updates the logger used for error reporting.
func (h *Handler) SetLogger(logger Logger) {
	h.logger = logger
}

// SetNamespace updates the namespace used for function context fragments.
func (h *Handler) SetNamespace(namespace string) {
	h.namespace = namespace
}

// SetPolicy sets the authorization policy for the handler.
func (h *Handler) SetPolicy(policy auth.Policy) {
	h.policy = policy
}

// SetTransactionStore supplies the database store for standalone actions.
func (h *Handler) SetTransactionStore(store storage.Store) {
	h.store = store
}

type invocationError struct {
	status  int
	message string
	detail  string
}

type overloadResolver[T any] func(*http.Request, []T, bool, string) (T, map[string]interface{}, error)

// HandleActionOrFunction executes the requested action or function.
func (h *Handler) HandleActionOrFunction(w http.ResponseWriter, r *http.Request, name, key string, isBound bool, entitySet string) {
	// Parse OData query options from the URL and inject them into the request
	// context so that action and function handlers can access them via
	// actions.QueryOptionsFromRequest (exported as odata.GetQueryOptionsFromRequest).
	//
	// Only $-prefixed system query options are extracted to avoid conflicts with
	// function parameters (e.g. a function with a parameter named "count" must
	// not be confused with the $count system query option).
	// ParseRawQuery is used instead of r.URL.Query() to preserve semicolons
	// inside nested query options such as $expand=Nav($select=A;$filter=B gt 1).
	systemQueryParams := extractSystemQueryParams(query.ParseRawQuery(r.URL.RawQuery))
	queryOpts, parseErr := query.ParseQueryOptions(systemQueryParams, nil)
	if parseErr != nil {
		h.writeError(w, r, &invocationError{
			status:  http.StatusBadRequest,
			message: "Invalid query options",
			detail:  parseErr.Error(),
		})
		return
	}
	r = actions.WithQueryOptions(r, queryOpts)

	// Actions are never composable per OData v4.0 Part 1 §12.1: a $count (or
	// any other) segment can never legally follow an action invocation.
	if actions.CountRequested(r) && r.Method == http.MethodPost {
		h.writeError(w, r, &invocationError{
			status:  http.StatusBadRequest,
			message: "Invalid request",
			detail:  fmt.Sprintf("$count is not supported after invoking action '%s'; actions are not composable", name),
		})
		return
	}

	switch r.Method {
	case http.MethodPost:
		actionDef, params, invErr := resolveInvocation(r, name, "Action", h.actions, actions.ResolveActionOverload, isBound, entitySet)
		if invErr != nil {
			h.writeError(w, r, invErr)
			return
		}

		// Check authorization before executing action
		resource := h.buildResourceDescriptor(entitySet, name, isBound)
		if !h.authorizeRequest(w, r, resource, auth.OperationAction) {
			return
		}

		if actionDef.TransactionalHandler != nil {
			h.handleTransactionalAction(w, r, actionDef, key, entitySet, params)
			return
		}
		if _, inChangeset := handlers.TransactionFromContext(r.Context()); inChangeset {
			h.writeError(w, r, &invocationError{status: http.StatusBadRequest, message: "Action does not support changesets"})
			return
		}

		var ctx interface{}
		if isBound {
			var ctxErr *invocationError
			ctx, ctxErr = h.loadBoundContext(entitySet, key)
			if ctxErr != nil {
				h.writeError(w, r, ctxErr)
				return
			}
		}

		if err := actionDef.Handler(w, r, ctx, params); err != nil {
			h.writeHandlerError(w, r, err, "Action failed")
			return
		}
	case http.MethodGet, http.MethodHead:
		functionDef, params, invErr := resolveInvocation(r, name, "Function", h.functions, actions.ResolveFunctionOverload, isBound, entitySet)
		if invErr != nil {
			h.writeError(w, r, invErr)
			return
		}

		countRequested := actions.CountRequested(r)
		if countRequested && !isCollectionReturnType(functionDef.ReturnType) {
			h.writeError(w, r, &invocationError{
				status:  http.StatusBadRequest,
				message: "Invalid request",
				detail:  fmt.Sprintf("$count is not supported after function '%s' because it does not return a collection", name),
			})
			return
		}

		// Check authorization before executing function
		resource := h.buildResourceDescriptor(entitySet, name, isBound)
		if !h.authorizeRequest(w, r, resource, auth.OperationFunction) {
			return
		}

		var ctx interface{}
		if isBound {
			var ctxErr *invocationError
			ctx, ctxErr = h.loadBoundContext(entitySet, key)
			if ctxErr != nil {
				h.writeError(w, r, ctxErr)
				return
			}
		}

		result, err := functionDef.Handler(w, r, ctx, params)
		if err != nil {
			h.writeHandlerError(w, r, err, "Function failed")
			return
		}

		// A $count segment appended after a composable function-call segment
		// (e.g. Products(1)/GetRelatedProducts()/$count) resolves against the
		// function's result collection per OData v4.0 Part 1 §12.1, returning
		// a plain-text integer rather than the full collection payload.
		if countRequested {
			h.writeCollectionCount(w, r, result)
			return
		}

		if !response.IsAcceptableFormat(r) {
			if writeErr := response.WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable",
				"The requested format is not supported. Only application/json is supported for data responses."); writeErr != nil {
				h.logError("Error writing error response", writeErr)
			}
			return
		}

		metadataLevel := response.GetODataMetadataLevel(r)
		w.Header().Set("Content-Type", fmt.Sprintf("application/json;odata.metadata=%s", metadataLevel))

		contextFragment := metadata.FunctionContextFragment(functionDef.ReturnType, h.entities, h.namespace)
		if contextFragment == "" {
			contextFragment = "Edm.String"
		}

		contextURL := ""
		if metadataLevel != "none" && contextFragment != "" {
			contextURL = fmt.Sprintf("%s/$metadata#%s", response.BuildBaseURL(r), contextFragment)
		}

		odataResponse := response.ODataResponse{
			Context: contextURL,
			Value:   result,
		}

		if metadataLevel == "none" {
			odataResponse.Context = ""
		}

		w.WriteHeader(http.StatusOK)

		if r.Method == http.MethodHead {
			return
		}

		encoder := json.NewEncoder(w)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(odataResponse); err != nil {
			h.logError("Error encoding response", err)
		}
	default:
		if writeErr := response.WriteMethodNotAllowed(w, r, "GET, HEAD, POST, OPTIONS", "Method not allowed",
			fmt.Sprintf("Method %s is not allowed for actions or functions", r.Method)); writeErr != nil {
			h.logError("Error writing error response", writeErr)
		}
	}
}

// isCollectionReturnType reports whether t represents a function return type
// that produces a collection (a slice or array, excluding byte slices/arrays
// which map to Edm.Binary rather than a composable collection).
func isCollectionReturnType(t reflect.Type) bool {
	if t == nil {
		return false
	}
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		return t.Elem().Kind() != reflect.Uint8
	default:
		return false
	}
}

// writeCollectionCount writes the size of a function's result collection as a
// plain-text integer, per the OData v4 $count response format (§11.2.9 /
// §11.5.3).
func (h *Handler) writeCollectionCount(w http.ResponseWriter, r *http.Request, result interface{}) {
	count := 0
	if result != nil {
		v := reflect.ValueOf(result)
		if v.Kind() == reflect.Ptr {
			v = v.Elem()
		}
		if v.IsValid() && (v.Kind() == reflect.Slice || v.Kind() == reflect.Array) {
			count = v.Len()
		}
	}

	w.Header().Set(handlers.HeaderContentType, "text/plain")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		return
	}

	if _, err := fmt.Fprintf(w, "%d", count); err != nil {
		h.logError("Error writing count response", err)
	}
}

func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, invErr *invocationError) {
	if invErr == nil {
		return
	}
	if writeErr := response.WriteError(w, r, invErr.status, invErr.message, invErr.detail); writeErr != nil {
		h.logError("Error writing error response", writeErr)
	}
}

// writeHandlerError writes an appropriate OData error response for errors returned
// from action or function handlers.
func (h *Handler) writeHandlerError(w http.ResponseWriter, r *http.Request, err error, fallbackMessage string) {
	statusCode, respErr := response.BuildODataErrorResponse(err, http.StatusInternalServerError, fallbackMessage)
	if writeErr := response.WriteODataError(w, r, statusCode, respErr); writeErr != nil {
		h.logError("Error writing error response", writeErr)
	}
}

func (h *Handler) logError(msg string, err error) {
	if h.logger == nil {
		return
	}
	h.logger.Error(msg, "error", err)
}

func (h *Handler) buildAuthContext(r *http.Request) auth.AuthContext {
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

func (h *Handler) authorizeRequest(w http.ResponseWriter, r *http.Request, resource auth.ResourceDescriptor, operation auth.Operation) bool {
	if h.policy == nil {
		return true
	}

	decision := h.policy.Authorize(h.buildAuthContext(r), resource, operation)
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
		h.logError("Error writing authorization response", err)
	}
	return false
}

func (h *Handler) buildResourceDescriptor(entitySet string, name string, isBound bool) auth.ResourceDescriptor {
	resource := auth.ResourceDescriptor{}

	if isBound && entitySet != "" {
		if entityMetadata, exists := h.entities[entitySet]; exists {
			resource.EntitySetName = entityMetadata.EntitySetName
			resource.EntityType = entityMetadata.EntityName
		}
	}

	// Store the action/function name in PropertyPath for clarity
	resource.PropertyPath = []string{name}

	return resource
}

func (h *Handler) handleTransactionalAction(w http.ResponseWriter, r *http.Request, action *actions.ActionDefinition, key, entitySet string, params map[string]any) {
	var owned storage.Tx
	db, shared := handlers.TransactionFromContext(r.Context())
	if !shared {
		if h.store == nil {
			h.writeError(w, r, &invocationError{status: http.StatusInternalServerError, message: "Failed to start action transaction"})
			return
		}
		tx, err := h.store.Begin(r.Context())
		if err != nil {
			h.logError("Error starting action transaction", err)
			h.writeError(w, r, &invocationError{status: http.StatusInternalServerError, message: "Failed to start action transaction"})
			return
		}
		owned = tx
		db = owned.DB()
		r = handlers.WithActionTransaction(r, db)
	}
	rollback := func() {
		if owned != nil {
			if err := owned.Rollback(); err != nil {
				h.logError("Error rolling back action transaction", err)
			}
			owned = nil
		}
	}
	defer rollback()

	var binding any
	if action.IsBound && key != "" {
		handler := h.handlers[entitySet]
		if handler == nil {
			h.writeError(w, r, &invocationError{status: http.StatusNotFound, message: "Entity set not found"})
			return
		}
		entity, err := handler.FetchTransactionalActionBinding(r, key)
		if handlers.IsNotFoundError(err) {
			h.writeError(w, r, &invocationError{status: http.StatusNotFound, message: "Entity not found"})
			return
		}
		if err != nil {
			h.writeHandlerError(w, r, err, "Action binding failed")
			return
		}
		resource := h.buildResourceDescriptor(entitySet, action.Name, true)
		resource.Entity = entity
		if !h.authorizeRequest(w, r, resource, auth.OperationAction) {
			return
		}
		binding = entity
	}

	// Do not let an early successful response hide a later handler error
	// from the changeset executor and incorrectly commit the transaction.
	recorder := httptest.NewRecorder()
	if err := action.TransactionalHandler(recorder, r, binding, params, db.WithContext(r.Context())); err != nil {
		h.writeHandlerError(w, r, err, "Action failed")
		return
	}
	result := recorder.Result()
	defer func() {
		if err := result.Body.Close(); err != nil {
			h.logError("Error closing buffered action response", err)
		}
	}()
	// Only the owner commits or rolls back. A changeset will finalize its
	// own transaction after every subrequest has finished.
	if owned != nil {
		if result.StatusCode < http.StatusOK || result.StatusCode >= http.StatusMultipleChoices {
			rollback()
		} else if err := owned.Commit(); err != nil {
			h.logError("Error committing action transaction", err)
			h.writeError(w, r, &invocationError{status: http.StatusInternalServerError, message: "Failed to commit action transaction"})
			return
		} else {
			owned = nil
		}
	}
	for name, values := range result.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(result.StatusCode)
	if recorder.Body.Len() > 0 {
		if _, err := w.Write(recorder.Body.Bytes()); err != nil {
			h.logError("Error writing action response", err)
		}
	}
}

func (h *Handler) loadBoundContext(entitySet, key string) (interface{}, *invocationError) {
	if key == "" {
		return nil, nil
	}
	handler := h.handlers[entitySet]
	if handler == nil {
		return nil, &invocationError{
			status:  http.StatusNotFound,
			message: "Entity not found",
			detail:  fmt.Sprintf("Entity set '%s' is not registered", entitySet),
		}
	}

	entity, err := handler.FetchEntity(key)
	if err != nil {
		if handlers.IsNotFoundError(err) {
			return nil, &invocationError{
				status:  http.StatusNotFound,
				message: "Entity not found",
				detail:  fmt.Sprintf("Entity with key '%s' not found", key),
			}
		}

		return nil, &invocationError{
			status:  http.StatusInternalServerError,
			message: "Database error",
			detail:  err.Error(),
		}
	}

	return entity, nil
}

func resolveInvocation[T any](
	r *http.Request,
	name string,
	ctxType string,
	definitions map[string][]T,
	resolver overloadResolver[T],
	isBound bool,
	entitySet string,
) (T, map[string]interface{}, *invocationError) {
	var zero T

	defs, exists := definitions[name]
	if !exists {
		return zero, nil, &invocationError{
			status:  http.StatusNotFound,
			message: fmt.Sprintf("%s not found", ctxType),
			detail:  fmt.Sprintf("%s '%s' is not registered", ctxType, name),
		}
	}

	def, params, err := resolver(r, defs, isBound, entitySet)
	if err != nil {
		errStr := err.Error()
		lowerCtx := strings.ToLower(ctxType)
		errorMsg := fmt.Sprintf("Invalid %s invocation", lowerCtx)
		if containsAny(errStr, "parameter", "required", "type", "missing") {
			errorMsg = "Invalid parameters"
		}

		return zero, nil, &invocationError{
			status:  http.StatusBadRequest,
			message: errorMsg,
			detail:  errStr,
		}
	}

	return def, params, nil
}

// containsAny checks if a string contains any of the given substrings.
func containsAny(s string, substrings ...string) bool {
	for _, substr := range substrings {
		if strings.Contains(s, substr) {
			return true
		}
	}
	return false
}

// extractSystemQueryParams returns a new url.Values containing only the OData
// system query options (those whose key starts with '$') from src. Non-system
// parameters – such as function call parameters – are excluded to prevent them
// from being misinterpreted as system query options (e.g. a function parameter
// named "count" must not be confused with $count).
func extractSystemQueryParams(src url.Values) url.Values {
	out := make(url.Values, len(src))
	for k, v := range src {
		if strings.HasPrefix(k, "$") {
			out[k] = v
		}
	}
	return out
}
