package router

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/async"
	"github.com/nlstn/go-odata/internal/handlers"
	"github.com/nlstn/go-odata/internal/preference"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/version"
)

// EntityHandler defines the behavior required from entity handlers by the router.
type EntityHandler interface {
	IsSingleton() bool
	HandleCollection(http.ResponseWriter, *http.Request)
	HandleEntity(http.ResponseWriter, *http.Request, string)
	HandleSingleton(http.ResponseWriter, *http.Request)
	HandleCount(http.ResponseWriter, *http.Request)
	HandleNavigationPropertyCount(http.ResponseWriter, *http.Request, string, string)
	HandleEntityRef(http.ResponseWriter, *http.Request, string)
	HandleCollectionRef(http.ResponseWriter, *http.Request)
	HandleNavigationProperty(http.ResponseWriter, *http.Request, string, string, bool)
	HandleStreamProperty(http.ResponseWriter, *http.Request, string, string, bool)
	HandleStructuralProperty(http.ResponseWriter, *http.Request, string, string, bool)
	HandleComplexTypeProperty(http.ResponseWriter, *http.Request, string, []string, bool)
	HandleMediaEntityValue(http.ResponseWriter, *http.Request, string)
	HandleNavigationMediaValue(http.ResponseWriter, *http.Request, string, string)
	IsNavigationProperty(string) bool
	IsCollectionNavigationProperty(string) bool
	IsStreamProperty(string) bool
	IsStructuralProperty(string) bool
	IsComplexTypeProperty(string) bool
	NavigationTargetSet(string) (string, bool)
	FetchEntity(string) (interface{}, error)
	FetchNavEntityKey(entityKey, navPropName string) (string, error)
}

// HandlerResolver resolves an entity handler for the given entity set.
type HandlerResolver func(string) (EntityHandler, bool)

// ActionInvoker invokes bound or unbound actions and functions.
type ActionInvoker func(http.ResponseWriter, *http.Request, string, string, bool, string)

// Router routes incoming HTTP requests to the appropriate handlers.
type Router struct {
	resolveHandler        HandlerResolver
	entitySetNames        func() []string
	handleServiceDocument func(http.ResponseWriter, *http.Request)
	handleMetadata        func(http.ResponseWriter, *http.Request)
	handleBatch           func(http.ResponseWriter, *http.Request)
	actions               map[string][]*actions.ActionDefinition
	functions             map[string][]*actions.FunctionDefinition
	actionInvoker         ActionInvoker
	logger                *slog.Logger

	// Protects async monitor configuration to avoid races between
	// SetAsyncMonitor and concurrent request handling.
	asyncMu            sync.RWMutex
	asyncManager       *async.Manager
	asyncMonitorPrefix string

	// namespace is the schema namespace advertised in $metadata. It is used to
	// resolve namespace-qualified action/function path segments (e.g.
	// "ComplianceService.GetTotalPrice") to the unqualified name under which
	// the operation is registered. Protected by namespaceMu since it can be
	// updated concurrently with request handling via Service.SetNamespace.
	namespaceMu sync.RWMutex
	namespace   string
}

// NewRouter creates a new Router instance.
func NewRouter(
	resolver HandlerResolver,
	serviceDocumentHandler func(http.ResponseWriter, *http.Request),
	metadataHandler func(http.ResponseWriter, *http.Request),
	batchHandler func(http.ResponseWriter, *http.Request),
	actions map[string][]*actions.ActionDefinition,
	functions map[string][]*actions.FunctionDefinition,
	actionInvoker ActionInvoker,
	logger *slog.Logger,
) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	return &Router{
		resolveHandler:        resolver,
		handleServiceDocument: serviceDocumentHandler,
		handleMetadata:        metadataHandler,
		handleBatch:           batchHandler,
		actions:               actions,
		functions:             functions,
		actionInvoker:         actionInvoker,
		logger:                logger,
	}
}

// SetLogger sets the logger for the router.
// SetEntitySetNames configures the entity-set enumeration used by service-root
// resources such as $all.
func (r *Router) SetEntitySetNames(names func() []string) {
	r.entitySetNames = names
}

func (r *Router) SetLogger(logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	r.logger = logger
}

// SetNamespace updates the schema namespace used to resolve namespace-qualified
// action/function invocations (OData v4 Part 2 §4.5).
func (r *Router) SetNamespace(namespace string) {
	r.namespaceMu.Lock()
	r.namespace = namespace
	r.namespaceMu.Unlock()
}

func (r *Router) getNamespace() string {
	r.namespaceMu.RLock()
	defer r.namespaceMu.RUnlock()
	return r.namespace
}

func addVaryHeader(header http.Header, fieldName string) {
	for name, values := range header {
		if !strings.EqualFold(name, "Vary") {
			continue
		}
		for _, value := range values {
			for member := range strings.SplitSeq(value, ",") {
				member = strings.TrimSpace(member)
				if member == "*" || strings.EqualFold(member, fieldName) {
					return
				}
			}
		}
	}

	header.Add("Vary", fieldName)
}

func shouldVaryOnPrefer(req *http.Request) bool {
	if req.Header.Get("Prefer") == "" {
		return false
	}

	pref := preference.ParsePrefer(req)
	if pref.ReturnMinimal {
		return true
	}
	if pref.ReturnRepresentation {
		return true
	}
	return pref.MaxPageSize != nil ||
		pref.TrackChangesRequested ||
		pref.IncludeAnnotations != nil ||
		pref.OmitValues != nil
}

// ServeHTTP implements http.Handler interface.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// Check if client's OData-MaxVersion is below 4.0 (reject old versions)
	// Per OData spec 8.2.9, invalid version formats should be ignored (treated as if no header was sent)
	clientMaxVersion := req.Header.Get(handlers.HeaderODataMaxVersion)
	if clientMaxVersion != "" {
		clientVersion := version.ParseVersionString(clientMaxVersion)
		// Invalid version strings are parsed as 0.0 and should be ignored per spec
		// Only reject versions that are validly parsed but below 4.0
		if clientVersion.Major > 0 && clientVersion.Major < 4 {
			if err := response.WriteError(w, req, http.StatusNotAcceptable,
				handlers.ErrMsgVersionNotSupported,
				handlers.ErrDetailVersionNotSupported); err != nil {
				r.logger.Error("Error writing error response", "error", err)
			}
			return
		}
		// Log invalid formats but don't reject (treat as no header per OData spec)
		if clientVersion.Major == 0 && clientVersion.Minor == 0 {
			r.logger.Debug("Invalid OData-MaxVersion header ignored, using default", "version", clientMaxVersion)
		}
	}

	// Negotiate OData version based on client's OData-MaxVersion header
	negotiatedVersion := version.NegotiateVersion(clientMaxVersion)

	// Store the negotiated version in the request context
	ctx := version.WithVersion(req.Context(), negotiatedVersion)
	req = req.WithContext(ctx)

	// Responses vary by the version selected from OData-MaxVersion.
	addVaryHeader(w.Header(), handlers.HeaderODataMaxVersion)
	// These request fields can change the selected representation or produce 406.
	addVaryHeader(w.Header(), "Accept")
	addVaryHeader(w.Header(), "Accept-Charset")
	// A return preference changes write responses even when this request omits
	// Prefer, so both representations must carry the same cache key.
	if req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch || shouldVaryOnPrefer(req) {
		addVaryHeader(w.Header(), "Prefer")
	}

	// Set the OData-Version header based on the negotiated version
	// Use direct assignment to preserve exact casing per OData spec
	w.Header()[response.HeaderODataVersion] = []string{negotiatedVersion.String()}

	if r.tryServeAsyncMonitor(w, req) {
		return
	}

	path := strings.TrimPrefix(req.URL.Path, "/")

	if req.Method == methodQuery || strings.HasSuffix(path, "/$query") {
		req = r.handleQueryBody(w, req)
		if req == nil {
			return
		}
		req = req.WithContext(response.WithNegotiation(req.Context(), req))
		if err := response.ValidateODataMetadata(req); err != nil {
			r.writeQueryBodyError(w, req, http.StatusBadRequest, err.Error())
			return
		}
		path = strings.TrimPrefix(req.URL.Path, "/")
	}

	if path == "$all" {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			if err := response.WriteMethodNotAllowed(w, req, "GET, HEAD, OPTIONS", "Method not allowed",
				"$all supports only GET and HEAD, OPTIONS requests"); err != nil {
				r.logger.Error("Error writing error response", "error", err)
			}
			return
		}
		r.handleAllResource(w, req)
		return
	}

	if strings.HasPrefix(path, "$crossjoin(") {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			if err := response.WriteMethodNotAllowed(w, req, "GET, HEAD, OPTIONS", "Method not allowed",
				"$crossjoin supports only GET and HEAD, OPTIONS requests"); err != nil {
				r.logger.Error("Error writing error response", "error", err)
			}
			return
		}
		r.handleCrossJoin(w, req, path)
		return
	}

	if path == "" {
		r.handleServiceDocument(w, req)
		return
	}

	if path == "$metadata" {
		r.handleMetadata(w, req)
		return
	}

	if path == "$batch" {
		r.handleBatch(w, req)
		return
	}

	if path == "$entity" {
		r.handleEntityDereference(w, req)
		return
	}

	switch req.Method {
	case http.MethodGet, http.MethodHead:
		if !strings.Contains(path, "(") && !strings.Contains(path, ")") {
			if resolved, ok := r.resolveBoundName(path); ok {
				if _, exists := r.functions[resolved]; exists {
					if r.hasUnboundParameterlessFunction(resolved) && !hasNonSystemQueryParams(req.URL.Query()) {
						r.actionInvoker(w, req, resolved, "", false, "")
						return
					}
				}
			}
		}

		if strings.Contains(path, "(") && strings.Contains(path, ")") {
			pathWithoutParams := path
			if idx := strings.Index(path, "("); idx != -1 {
				pathWithoutParams = path[:idx]
			}

			// A trailing $count segment can follow an unbound function-call
			// segment at the service root, e.g. GetProductStats()/$count. Per
			// OData v4.0 Part 1 §12.1, functions returning a collection are
			// composable, so $count must resolve against the function's
			// result collection instead of the function-call segment being
			// invoked and its full result returned unmodified. Only treat the
			// suffix as a composed $count when what precedes it is actually
			// the closing of the function-call segment (i.e. ends in ")"),
			// so that unrelated trailing segments are left for the generic
			// URL parsing below.
			countRequested := false
			if trimmed := strings.TrimSuffix(path, "/$count"); trimmed != path && strings.HasSuffix(trimmed, ")") {
				countRequested = true
			}

			if resolved, ok := r.resolveBoundName(pathWithoutParams); ok && r.isActionOrFunction(resolved) {
				if countRequested {
					req = actions.WithCountRequested(req)
				}
				r.actionInvoker(w, req, resolved, "", false, "")
				return
			}
		}
	case http.MethodPost:
		if resolved, ok := r.resolveBoundName(path); ok && r.isActionOrFunction(resolved) {
			r.actionInvoker(w, req, resolved, "", false, "")
			return
		}
	case http.MethodPut, http.MethodPatch, http.MethodDelete:
		pathWithoutParams := path
		if idx := strings.Index(path, "("); idx != -1 {
			pathWithoutParams = path[:idx]
		}
		if r.isBoundOperationSegment(pathWithoutParams) {
			if writeErr := response.WriteMethodNotAllowed(w, req, "GET, HEAD, POST, OPTIONS", "Method not allowed",
				fmt.Sprintf("Method %s is not allowed for actions or functions", req.Method)); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
		if r.isBoundOperationSegment(path) {
			if writeErr := response.WriteMethodNotAllowed(w, req, "GET, HEAD, POST, OPTIONS", "Method not allowed",
				fmt.Sprintf("Method %s is not allowed for actions or functions", req.Method)); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
	}

	components, err := response.ParseODataURLComponents(path)
	if err != nil {
		if writeErr := response.WriteError(w, req, http.StatusBadRequest, "Invalid URL", err.Error()); writeErr != nil {
			r.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	handler, exists := r.resolveHandler(components.EntitySet)
	if !exists {
		if writeErr := response.WriteError(w, req, http.StatusNotFound, "Entity set not found",
			fmt.Sprintf("Entity set '%s' is not registered", components.EntitySet)); writeErr != nil {
			r.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	// A namespace-qualified action/function segment without parentheses (e.g.
	// "ComplianceService.ApplyDiscount") is syntactically indistinguishable
	// from a derived-type cast segment (e.g. "ComplianceService.Manager") and
	// so gets parsed as components.TypeCast above. Reinterpret it as an
	// operation invocation when it actually resolves to a registered bound or
	// unbound action/function; otherwise leave the type-cast parsing as-is.
	if components.TypeCast != "" && components.NavigationProperty == "" {
		if resolved, ok := r.resolveBoundName(components.TypeCast); ok && r.isActionOrFunction(resolved) {
			components.NavigationProperty = resolved
			components.PropertySegments = []string{resolved}
			components.PropertyPath = resolved
			components.TypeCast = ""
		} else if r.isUnresolvableQualifiedOperation(components.TypeCast) {
			if writeErr := response.WriteError(w, req, http.StatusNotFound, "Action or function not found",
				fmt.Sprintf("'%s' does not match the service namespace", components.TypeCast)); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
	}

	if components.TypeCast != "" {
		parts := strings.Split(components.TypeCast, ".")
		if len(parts) < 2 {
			if writeErr := response.WriteError(w, req, http.StatusBadRequest, "Invalid type cast",
				fmt.Sprintf("Type cast '%s' is not in the correct format (Namespace.TypeName)", components.TypeCast)); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}

		typeName := parts[len(parts)-1]
		ctx := req.Context()
		ctx = handlers.WithTypeCast(ctx, typeName)
		req = req.WithContext(ctx)
	}

	r.routeRequest(w, req, handler, components)
}

func (r *Router) hasUnboundParameterlessFunction(name string) bool {
	defs, ok := r.functions[name]
	if !ok {
		return false
	}

	for _, def := range defs {
		if def == nil {
			continue
		}
		if !def.IsBound && len(def.Parameters) == 0 {
			return true
		}
	}

	return false
}

func hasNonSystemQueryParams(values map[string][]string) bool {
	for key := range responseQueryParams(values) {
		if !strings.HasPrefix(key, "$") {
			return true
		}
	}
	return false
}

// handleEntityDereference resolves the OData service-root $entity resource.
// The required $id query option identifies a canonical URL in this service.
func (r *Router) handleEntityDereference(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		if err := response.WriteMethodNotAllowed(w, req, "GET, HEAD, OPTIONS", "Method not allowed",
			"$entity supports only GET and HEAD requests"); err != nil {
			r.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	id := req.URL.Query().Get("$id")
	if id == "" {
		if err := response.WriteError(w, req, http.StatusBadRequest, "Invalid $entity request",
			"The $entity resource requires the $id query option."); err != nil {
			r.logger.Error("Error writing error response", "error", err)
		}
		return
	}

	target, err := url.Parse(id)
	if err != nil || target.Path == "" {
		details := "The $id query option must contain a valid canonical entity URL."
		if err != nil {
			details = err.Error()
		}
		if writeErr := response.WriteError(w, req, http.StatusBadRequest, "Invalid $entity request", details); writeErr != nil {
			r.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}

	targetPath := target.Path
	if !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}
	if basePath, ok := req.Context().Value(response.BasePathContextKey).(string); ok && basePath != "" {
		if targetPath == basePath {
			targetPath = "/"
		} else if strings.HasPrefix(targetPath, basePath+"/") {
			targetPath = strings.TrimPrefix(targetPath, basePath)
		}
	}

	targetReq := req.Clone(req.Context())
	targetURL := *req.URL
	targetURL.Path = targetPath
	targetURL.RawPath = ""
	targetURL.RawQuery = target.RawQuery
	targetReq.URL = &targetURL
	r.ServeHTTP(w, targetReq)
}

func responseQueryParams(values map[string][]string) map[string][]string {
	return query.NormalizeQueryParams(values)
}

// SetAsyncMonitor configures the router to delegate monitor requests to the async manager.
func (r *Router) SetAsyncMonitor(prefix string, manager *async.Manager) {
	if prefix != "" {
		if !strings.HasPrefix(prefix, "/") {
			prefix = "/" + prefix
		}
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
	}

	r.asyncMu.Lock()
	r.asyncMonitorPrefix = prefix
	r.asyncManager = manager
	r.asyncMu.Unlock()
}

func (r *Router) tryServeAsyncMonitor(w http.ResponseWriter, req *http.Request) bool {
	r.asyncMu.RLock()
	manager := r.asyncManager
	prefix := r.asyncMonitorPrefix
	r.asyncMu.RUnlock()

	if manager == nil || prefix == "" || req == nil || req.URL == nil {
		return false
	}

	path := req.URL.Path
	if !strings.HasPrefix(path, prefix) {
		return false
	}

	suffix := strings.TrimPrefix(path, prefix)
	if suffix == "" {
		http.NotFound(w, req)
		return true
	}
	if strings.Contains(suffix, "/") {
		http.NotFound(w, req)
		return true
	}
	if !isValidAsyncJobID(suffix) {
		http.Error(w, "invalid async job identifier", http.StatusBadRequest)
		return true
	}

	manager.ServeMonitor(w, req)
	return true
}

func isValidAsyncJobID(id string) bool {
	if id == "" {
		return false
	}
	for _, ch := range id {
		switch {
		case ch >= '0' && ch <= '9':
			continue
		case ch >= 'a' && ch <= 'z':
			continue
		case ch >= 'A' && ch <= 'Z':
			continue
		case ch == '-' || ch == '_':
			continue
		default:
			if ch > 127 {
				return false
			}
			return false
		}
	}
	return true
}

func (r *Router) routeRequest(w http.ResponseWriter, req *http.Request, handler EntityHandler, components *response.ODataURLComponents) {
	hasKey := components.EntityKey != "" || len(components.EntityKeyMap) > 0
	isSingleton := handler.IsSingleton()

	// Key-as-segments convention: if no parenthetical key was parsed
	// but there is a segment after the entity set that is not a known property,
	// treat it as the entity key (e.g., /Products/1 → key "1").
	if !hasKey && !isSingleton && components.NavigationProperty != "" {
		{
			potentialKey := components.NavigationProperty
			operationName := potentialKey
			if idx := strings.Index(operationName, "("); idx != -1 {
				operationName = operationName[:idx]
			}
			if !handler.IsNavigationProperty(potentialKey) &&
				!handler.IsStructuralProperty(potentialKey) &&
				!handler.IsStreamProperty(potentialKey) &&
				!handler.IsComplexTypeProperty(potentialKey) &&
				!r.isBoundOperationSegment(operationName) {
				components = resolveKeyAsSegment(components)
				hasKey = true
			}
		}
	}

	if components.IsCount {
		if hasKey && components.NavigationProperty != "" {
			keyString := r.getKeyString(components)

			// A trailing $count segment can also follow a bound function-call
			// segment, e.g. Products(1)/GetRelatedProducts()/$count. Per OData
			// v4.0 Part 1 §12.1, functions returning a collection are
			// composable, so $count must resolve against the function's
			// result collection rather than being treated as an (invalid)
			// navigation property named "GetRelatedProducts()".
			operationName := components.NavigationProperty
			if idx := strings.Index(operationName, "("); idx != -1 {
				operationName = operationName[:idx]
			}
			if r.isActionOrFunction(operationName) {
				req = actions.WithCountRequested(req)
				r.actionInvoker(w, req, operationName, keyString, true, components.EntitySet)
				return
			}

			handler.HandleNavigationPropertyCount(w, req, keyString, components.NavigationProperty)
		} else if !hasKey && !isSingleton && components.NavigationProperty == "" {
			handler.HandleCount(w, req)
		} else {
			if writeErr := response.WriteError(w, req, http.StatusBadRequest, "Invalid request",
				"$count is not supported on individual entities. Use $count on collections or navigation properties."); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
		}
	} else if components.IsRef {
		if hasKey && components.NavigationProperty == "" {
			keyString := r.getKeyString(components)
			handler.HandleEntityRef(w, req, keyString)
		} else if !hasKey && components.NavigationProperty == "" {
			handler.HandleCollectionRef(w, req)
		} else {
			r.handlePropertyRequest(w, req, handler, components)
		}
	} else if isSingleton {
		if components.NavigationProperty != "" {
			r.handlePropertyRequest(w, req, handler, components)
		} else {
			handler.HandleSingleton(w, req)
		}
	} else if !hasKey {
		if components.IsValue {
			if writeErr := response.WriteError(w, req, http.StatusBadRequest, "Invalid request",
				"$value is not supported on entity collections. Use $value on individual properties: EntitySet(key)/PropertyName/$value"); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
		if components.NavigationProperty != "" {
			operationName := components.NavigationProperty
			if idx := strings.Index(operationName, "("); idx != -1 {
				operationName = operationName[:idx]
			}
			if resolved, ok := r.resolveBoundName(operationName); ok && r.isActionOrFunction(resolved) {
				r.actionInvoker(w, req, resolved, "", true, components.EntitySet)
				return
			}
		}
		if components.NavigationProperty != "" {
			if writeErr := response.WriteError(w, req, http.StatusNotFound, "Property or operation not found",
				fmt.Sprintf("'%s' is not a valid property, action, or function for %s", components.NavigationProperty, components.EntitySet)); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
		} else {
			handler.HandleCollection(w, req)
		}
	} else if components.NavigationProperty != "" {
		r.handlePropertyRequest(w, req, handler, components)
	} else {
		keyString := r.getKeyString(components)
		if components.IsValue {
			handler.HandleMediaEntityValue(w, req, keyString)
		} else {
			handler.HandleEntity(w, req, keyString)
		}
	}
}

func (r *Router) handlePropertyRequest(w http.ResponseWriter, req *http.Request, handler EntityHandler, components *response.ODataURLComponents) {
	keyString := r.getKeyString(components)
	propertyOrAction := components.NavigationProperty

	operationName := propertyOrAction
	if idx := strings.Index(operationName, "("); idx != -1 {
		operationName = operationName[:idx]
	}

	if resolved, ok := r.resolveBoundName(operationName); ok && r.isActionOrFunction(resolved) {
		r.actionInvoker(w, req, resolved, keyString, true, components.EntitySet)
		return
	}

	propertySegments := components.PropertySegments
	if len(propertySegments) == 0 && components.NavigationProperty != "" {
		propertySegments = []string{components.NavigationProperty}
	}

	// Check for function composition after navigation property
	// e.g., Categories(1)/Products/GetAveragePrice()
	if len(propertySegments) > 1 {
		firstSegment := propertySegments[0]
		lastSegment := propertySegments[len(propertySegments)-1]

		// OData 4.01 key-as-segments: a raw key segment immediately following a collection-valued
		// navigation property addresses a single entity within that collection (e.g.
		// Categories/1/Products/2 addresses Products(2) within Categories(1)'s Products collection,
		// per OData v4.0 Part 2 §4.11). This must resolve the same way as the equivalent parenthetical
		// form Categories(1)/Products(2), not as chained navigation into another navigation property.
		if len(propertySegments) == 2 && handler.IsNavigationProperty(firstSegment) && handler.IsCollectionNavigationProperty(firstSegment) {
			{
				candidateOperationName := lastSegment
				if idx := strings.Index(candidateOperationName, "("); idx != -1 {
					candidateOperationName = candidateOperationName[:idx]
				}
				if !handler.IsNavigationProperty(lastSegment) &&
					!handler.IsStructuralProperty(lastSegment) &&
					!handler.IsStreamProperty(lastSegment) &&
					!handler.IsComplexTypeProperty(lastSegment) &&
					!r.isActionOrFunction(candidateOperationName) {
					if components.IsValue {
						if writeErr := response.WriteError(w, req, http.StatusBadRequest, "Invalid request",
							"$value is not supported on navigation properties"); writeErr != nil {
							r.logger.Error("Error writing error response", "error", writeErr)
						}
						return
					}
					navPropWithKey := firstSegment + "(" + lastSegment + ")"
					handler.HandleNavigationProperty(w, req, keyString, navPropWithKey, components.IsRef)
					return
				}
			}
		}

		// Extract operation name from last segment (remove parameters)
		lastOperationName := lastSegment
		if idx := strings.Index(lastSegment, "("); idx != -1 {
			lastOperationName = lastSegment[:idx]
		}
		if resolved, ok := r.resolveBoundName(lastOperationName); ok {
			lastOperationName = resolved
		}

		// Check if first segment is a navigation property and last segment is an operation
		if handler.IsNavigationProperty(firstSegment) && r.isActionOrFunction(lastOperationName) {
			// This is function composition: navigate first, then invoke operation
			// We need to get the target entity set for the navigation property
			targetEntitySet := r.getNavigationTargetEntitySet(handler, firstSegment)
			if targetEntitySet == "" {
				if writeErr := response.WriteError(w, req, http.StatusInternalServerError, "Internal error",
					fmt.Sprintf("Could not determine target entity set for navigation property '%s'", firstSegment)); writeErr != nil {
					r.logger.Error("Error writing error response", "error", writeErr)
				}
				return
			}

			// Inject parent binding context so that action/function handlers can
			// access the parent entity set, key, and navigation property that were
			// used to reach the bound target (e.g. Categories(1)/Products/...).
			req = actions.WithNavigationBindingContext(req, &actions.NavigationBindingContext{
				ParentEntitySet:    components.EntitySet,
				ParentKey:          keyString,
				NavigationProperty: firstSegment,
			})

			r.actionInvoker(w, req, lastOperationName, "", true, targetEntitySet)
			return
		}

		// Handle chained navigation properties (e.g. Products(1)/Category/Products).
		// OData §11.2.4.2: each navigation segment is resolved in turn against its parent entity.
		if handler.IsNavigationProperty(firstSegment) {
			targetEntitySet := r.getNavigationTargetEntitySet(handler, firstSegment)
			targetHandler, targetExists := r.resolveHandler(targetEntitySet)
			if targetExists {
				intermediateKey, err := handler.FetchNavEntityKey(keyString, firstSegment)
				if err != nil {
					statusCode := http.StatusInternalServerError
					if handlers.IsNotFoundError(err) {
						statusCode = http.StatusNotFound
					}
					if writeErr := response.WriteError(w, req, statusCode, "Navigation path error",
						fmt.Sprintf("Could not resolve navigation path: %v", err)); writeErr != nil {
						r.logger.Error("Error writing error response", "error", writeErr)
					}
					return
				}
				newComponents := &response.ODataURLComponents{
					EntitySet:          targetEntitySet,
					EntityKey:          intermediateKey,
					EntityKeyMap:       make(map[string]string),
					NavigationProperty: propertySegments[1],
					PropertySegments:   propertySegments[1:],
					PropertyPath:       strings.Join(propertySegments[1:], "/"),
					IsRef:              components.IsRef,
					IsValue:            components.IsValue,
					IsCount:            components.IsCount,
				}
				r.handlePropertyRequest(w, req, targetHandler, newComponents)
				return
			}
		}
	}

	if len(propertySegments) > 1 && (handler.IsStructuralProperty(components.NavigationProperty) || handler.IsStreamProperty(components.NavigationProperty)) {
		if writeErr := response.WriteError(w, req, http.StatusNotFound, "Property not found", "The requested property path does not identify a resource"); writeErr != nil {
			r.logger.Error("Error writing error response", "error", writeErr)
		}
		return
	}
	if handler.IsNavigationProperty(components.NavigationProperty) {
		if components.IsValue {
			handler.HandleNavigationMediaValue(w, req, keyString, components.NavigationProperty)
			return
		}
		handler.HandleNavigationProperty(w, req, keyString, components.NavigationProperty, components.IsRef)
	} else if handler.IsStreamProperty(components.NavigationProperty) {
		if components.IsRef {
			if writeErr := response.WriteError(w, req, http.StatusNotFound, "Resource not found",
				"$ref requires an entity or a collection of entities"); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
		handler.HandleStreamProperty(w, req, keyString, components.NavigationProperty, components.IsValue)
	} else if handler.IsStructuralProperty(components.NavigationProperty) {
		if components.IsRef {
			if writeErr := response.WriteError(w, req, http.StatusNotFound, "Resource not found",
				"$ref requires an entity or a collection of entities"); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
		handler.HandleStructuralProperty(w, req, keyString, components.NavigationProperty, components.IsValue)
	} else if handler.IsComplexTypeProperty(components.NavigationProperty) {
		if components.IsRef {
			if writeErr := response.WriteError(w, req, http.StatusNotFound, "Resource not found",
				"$ref requires an entity or a collection of entities"); writeErr != nil {
				r.logger.Error("Error writing error response", "error", writeErr)
			}
			return
		}
		handler.HandleComplexTypeProperty(w, req, keyString, propertySegments, components.IsValue)
	} else {
		if writeErr := response.WriteError(w, req, http.StatusNotFound, "Property not found",
			fmt.Sprintf("'%s' is not a valid property for %s", components.NavigationProperty, components.EntitySet)); writeErr != nil {
			r.logger.Error("Error writing error response", "error", writeErr)
		}
	}
}

func (r *Router) getKeyString(components *response.ODataURLComponents) string {
	if components.EntityKey != "" {
		return components.EntityKey
	}
	return r.serializeKeyMap(components.EntityKeyMap)
}

func (r *Router) serializeKeyMap(keyMap map[string]string) string {
	if len(keyMap) == 0 {
		return ""
	}

	// Sort keys to ensure deterministic ordering
	keys := make([]string, 0, len(keyMap))
	for key := range keyMap {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var parts []string
	for _, key := range keys {
		value := keyMap[key]
		isNumeric := true
		for _, ch := range value {
			if ch < '0' || ch > '9' {
				isNumeric = false
				break
			}
		}

		if isNumeric {
			parts = append(parts, fmt.Sprintf("%s=%s", key, value))
		} else {
			parts = append(parts, fmt.Sprintf("%s='%s'", key, value))
		}
	}

	return strings.Join(parts, ",")
}

// TryChangesetAction dispatches a registered POST action without routing other
// changeset requests through the regular (non-transactional) entity handlers.
func (r *Router) TryChangesetAction(w http.ResponseWriter, req *http.Request) bool {
	if req.Method != http.MethodPost {
		return false
	}
	path := strings.TrimPrefix(req.URL.Path, "/")
	var binding string
	segment := path
	slash := strings.LastIndexByte(path, '/')
	bound := slash >= 0
	if bound {
		binding, segment = path[:slash], path[slash+1:]
	}
	name, ok := r.resolveBoundName(segment)
	if !ok || len(r.actions[name]) == 0 {
		return false
	}
	var set, key string
	if bound {
		components, err := response.ParseODataURLComponents(binding)
		if err != nil || components.EntitySet == "" || components.NavigationProperty != "" ||
			components.TypeCast != "" || components.IsRef || components.IsCount || components.IsValue {
			return false
		}
		set, key = components.EntitySet, r.getKeyString(components)
	}
	for _, def := range r.actions[name] {
		if def.IsBound == bound && (!bound || def.EntitySet == set) {
			r.actionInvoker(w, req, name, key, bound, set)
			return true
		}
	}
	return false
}

func (r *Router) isActionOrFunction(name string) bool {
	if name == "" {
		return false
	}
	if _, ok := r.actions[name]; ok {
		return true
	}
	if _, ok := r.functions[name]; ok {
		return true
	}
	return false
}

// splitLastDot splits name at its last '.' character, returning the portion
// before ("prefix") and after ("suffix") the dot. ok is false when name
// contains no dot, in which case suffix equals name unchanged.
func splitLastDot(name string) (prefix, suffix string, ok bool) {
	idx := strings.LastIndex(name, ".")
	if idx == -1 {
		return "", name, false
	}
	return name[:idx], name[idx+1:], true
}

// resolveBoundName resolves a possibly namespace- or alias-qualified action or
// function segment to its unqualified registered name.
//
// Per OData v4.0 Part 2 §4.5 ("Invoking Actions") and the equivalent function
// invocation rules, a bound (or unbound) action or function MUST be invocable
// using its namespace-qualified name (e.g. "ComplianceService.GetTotalPrice"),
// in addition to the short/unqualified name where that is unambiguous.
//
// If name contains no '.', it is not qualified and is returned unchanged. If
// it is qualified, the namespace portion must exactly match the service's
// configured schema namespace; otherwise resolution fails so that operations
// cannot be invoked under an arbitrary or incorrect namespace.
func (r *Router) resolveBoundName(name string) (string, bool) {
	ns, local, hasNamespace := splitLastDot(name)
	if !hasNamespace {
		return name, true
	}
	if local == "" {
		return "", false
	}
	serviceNamespace := r.getNamespace()
	if serviceNamespace == "" || ns != serviceNamespace {
		return "", false
	}
	return local, true
}

// isBoundOperationSegment reports whether name (which may be namespace-
// qualified) resolves to a registered action or function.
func (r *Router) isBoundOperationSegment(name string) bool {
	resolved, ok := r.resolveBoundName(name)
	return ok && r.isActionOrFunction(resolved)
}

// isUnresolvableQualifiedOperation reports whether name looks like an attempt
// to invoke a registered action or function using a namespace qualifier that
// does not match the service's schema namespace (e.g.
// "WrongNamespace.ApplyDiscount" when the real action is "ApplyDiscount").
// This lets callers distinguish "unknown namespace for a real operation"
// (which should 404) from an unrelated segment such as a genuine derived-type
// cast (e.g. "ComplianceService.SpecialProduct").
func (r *Router) isUnresolvableQualifiedOperation(name string) bool {
	_, local, hasNamespace := splitLastDot(name)
	if !hasNamespace {
		return false
	}
	if _, ok := r.resolveBoundName(name); ok {
		return false
	}
	return r.isActionOrFunction(local)
}

// getNavigationTargetEntitySet returns the target entity set name for a navigation property
func (r *Router) getNavigationTargetEntitySet(handler EntityHandler, navigationProperty string) string {
	if handler == nil {
		return ""
	}

	if target, ok := handler.NavigationTargetSet(navigationProperty); ok {
		return target
	}

	return ""
}

// resolveKeyAsSegment reinterprets the first property segment as an entity key,
// implementing the OData 4.01 key-as-segments URL convention.
// For example, /Products/1 → EntitySet="Products", EntityKey="1".
// If additional property segments remain after the key, they are preserved.
func resolveKeyAsSegment(components *response.ODataURLComponents) *response.ODataURLComponents {
	newComponents := *components
	newComponents.EntityKey = components.NavigationProperty
	newComponents.EntityKeyMap = make(map[string]string)

	if len(components.PropertySegments) > 1 {
		remainingSegments := components.PropertySegments[1:]
		newComponents.NavigationProperty = remainingSegments[0]
		newComponents.PropertySegments = remainingSegments
		newComponents.PropertyPath = strings.Join(remainingSegments, "/")
	} else {
		newComponents.NavigationProperty = ""
		newComponents.PropertySegments = nil
		newComponents.PropertyPath = ""
	}

	return &newComponents
}
