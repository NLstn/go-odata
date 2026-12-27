package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/cache"
	"github.com/nlstn/go-odata/internal/hookerrors"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/observability"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/storage"
	"github.com/nlstn/go-odata/internal/storage/gormstore"
	"github.com/nlstn/go-odata/internal/trackchanges"
	"gorm.io/gorm"
)

// EntityHandler handles HTTP requests for entity collections
type EntityHandler struct {
	db                   *gorm.DB
	store                storage.Store
	metadata             *metadata.EntityMetadata
	entitiesMetadata     map[string]*metadata.EntityMetadata
	entityHandlers       map[string]*EntityHandler
	actions              map[string][]*actions.ActionDefinition
	functions            map[string][]*actions.FunctionDefinition
	namespace            string
	tracker              *trackchanges.Tracker
	logger               *slog.Logger
	policy               auth.Policy
	ftsManager           *query.FTSManager
	keyGeneratorResolver func(string) (func(context.Context) (interface{}, error), bool)
	overwrite            *entityOverwriteHandlers
	defaultMaxTop        *int
	maxPageSize          int
	// propertyMap provides O(1) property lookup by field name instead of O(n) iteration
	propertyMap map[string]*metadata.PropertyMetadata
	// cachedAdapter is created once (after all setup calls) and reused on every request
	// to avoid reallocating property slices and maps per response.
	cachedAdapterOnce sync.Once
	cachedAdapter     *metadataAdapter
	// observability holds the OpenTelemetry configuration for tracing and metrics
	observability *observability.Config
	// geospatialEnabled indicates if geospatial features are enabled.
	// This is accessed atomically to prevent data races.
	// Use 0 for disabled, 1 for enabled.
	geospatialEnabled int32
	// maxInClauseSize limits the number of values in an IN clause
	maxInClauseSize int
	// maxExpandDepth limits the depth of nested $expand operations
	maxExpandDepth int
	// schemaVersion is the advertised schema version for $schemaversion binding validation.
	// When empty, schema version binding is not enforced.
	schemaVersion string
	// entityCache is the optional in-memory snapshot cache for the full entity dataset.
	// When non-nil and warm, reads within the supported query subset are served
	// from the snapshot instead of querying the primary database.
	entityCache *cache.EntityCache
}

// NewEntityHandler creates a new entity handler
func NewEntityHandler(db *gorm.DB, entityMetadata *metadata.EntityMetadata, logger *slog.Logger) *EntityHandler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &EntityHandler{
		db:        db,
		store:     gormstore.New(db),
		metadata:  entityMetadata,
		namespace: defaultNamespace,
		logger:    logger,
	}
	// Initialize property map for O(1) lookups
	h.initPropertyMap()
	return h
}

// NewEntityHandlerWithStore creates a new entity handler with a storage backend.
func NewEntityHandlerWithStore(store storage.Store, entityMetadata *metadata.EntityMetadata, logger *slog.Logger) *EntityHandler {
	if store == nil {
		store = gormstore.New(nil)
	}
	if logger == nil {
		logger = slog.Default()
	}
	h := &EntityHandler{
		db:        store.DB(context.Background()),
		store:     store,
		metadata:  entityMetadata,
		namespace: defaultNamespace,
		logger:    logger,
	}
	h.initPropertyMap()
	return h
}

// initPropertyMap initializes the property lookup map for O(1) property lookups
func (h *EntityHandler) initPropertyMap() {
	if h.metadata == nil || len(h.metadata.Properties) == 0 {
		return
	}
	// Create map with capacity for all properties.
	// Each property can be looked up by Name, FieldName, and JsonName (when different),
	// so we allocate 3x capacity to avoid map resizing.
	h.propertyMap = make(map[string]*metadata.PropertyMetadata, len(h.metadata.Properties)*3)
	for i := range h.metadata.Properties {
		prop := &h.metadata.Properties[i]
		h.propertyMap[prop.Name] = prop
		if prop.FieldName != "" && prop.FieldName != prop.Name {
			h.propertyMap[prop.FieldName] = prop
		}
		if prop.JsonName != "" && prop.JsonName != prop.Name && prop.JsonName != prop.FieldName {
			h.propertyMap[prop.JsonName] = prop
		}
	}
}

// SetFTSManager sets the FTS manager for the handler
func (h *EntityHandler) SetFTSManager(ftsManager *query.FTSManager) {
	h.ftsManager = ftsManager
}

// SetLogger sets the logger for the handler.
func (h *EntityHandler) SetLogger(logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	h.logger = logger
}

// SetPolicy sets the authorization policy for the handler.
func (h *EntityHandler) SetPolicy(policy auth.Policy) {
	h.policy = policy
}

// SetSchemaVersion configures the advertised schema version for $schemaversion binding validation.
// When set, requests that include $schemaversion must match this value (or use the wildcard "*").
// An empty string disables schema version binding.
func (h *EntityHandler) SetSchemaVersion(v string) {
	h.schemaVersion = v
}

// SetEntitiesMetadata sets the entities metadata registry for navigation property handling
func (h *EntityHandler) SetEntitiesMetadata(entitiesMetadata map[string]*metadata.EntityMetadata) {
	h.entitiesMetadata = entitiesMetadata
	if h.metadata != nil {
		h.metadata.SetEntitiesRegistry(entitiesMetadata)
	}
}

// SetKeyGeneratorResolver injects a resolver used to look up key generator functions by name.
func (h *EntityHandler) SetKeyGeneratorResolver(resolver func(string) (func(context.Context) (interface{}, error), bool)) {
	h.keyGeneratorResolver = resolver
}

// SetNamespace updates the namespace used for generated metadata annotations.
func (h *EntityHandler) SetNamespace(namespace string) {
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" {
		trimmed = defaultNamespace
	}
	h.namespace = trimmed
}

// getMetadataAdapter returns a cached metadataAdapter for this handler.
// The adapter is created once on first call (after all setup is complete) and
// reused on every subsequent request, avoiding per-request property slice/map allocations.
func (h *EntityHandler) getMetadataAdapter() *metadataAdapter {
	h.cachedAdapterOnce.Do(func() {
		h.cachedAdapter = newMetadataAdapter(h.metadata, h.namespace)
	})
	return h.cachedAdapter
}

func (h *EntityHandler) namespaceOrDefault() string {
	if strings.TrimSpace(h.namespace) == "" {
		return defaultNamespace
	}
	return h.namespace
}

func (h *EntityHandler) qualifiedTypeName(typeName string) string {
	return fmt.Sprintf("%s.%s", h.namespaceOrDefault(), typeName)
}

// SetDeltaTracker configures the change tracker used for odata.track-changes support.
func (h *EntityHandler) SetDeltaTracker(tracker *trackchanges.Tracker) {
	h.tracker = tracker
}

// SetMaxPageSize configures the service-wide ceiling on collection pages.
func (h *EntityHandler) SetMaxPageSize(limit int) {
	h.maxPageSize = limit
}

// SetDefaultMaxTop sets the default maximum number of results for this entity handler.
func (h *EntityHandler) SetDefaultMaxTop(maxTop *int) {
	h.defaultMaxTop = maxTop
}

// SetObservability configures observability (tracing and metrics) for this handler.
func (h *EntityHandler) SetObservability(cfg *observability.Config) {
	h.observability = cfg
}

// SetGeospatialEnabled sets whether geospatial features are enabled for this handler.
func (h *EntityHandler) SetGeospatialEnabled(enabled bool) {
	var val int32
	if enabled {
		val = 1
	}
	atomic.StoreInt32(&h.geospatialEnabled, val)
}

// SetMaxInClauseSize sets the maximum number of values allowed in an IN clause.
func (h *EntityHandler) SetMaxInClauseSize(limit int) {
	h.maxInClauseSize = limit
}

// SetMaxExpandDepth sets the maximum depth for nested $expand operations.
func (h *EntityHandler) SetMaxExpandDepth(depth int) {
	h.maxExpandDepth = depth
}

// SetEntityCache attaches an in-memory snapshot cache to this handler.
// When the cache is warm, reads within the supported query subset are served
// from it instead of the primary database. Pass nil to disable caching.
func (h *EntityHandler) SetEntityCache(c *cache.EntityCache) {
	h.entityCache = c
}

// invalidateCache marks the entity cache as stale so that the next read
// triggers a refresh from the primary database. It is a no-op when no cache
// is configured.
func (h *EntityHandler) invalidateCache() {
	if h.entityCache != nil {
		h.entityCache.Invalidate()
	}
}

// getParserConfig creates a ParserConfig from the handler's current settings
func (h *EntityHandler) getParserConfig() *query.ParserConfig {
	return &query.ParserConfig{
		MaxInClauseSize: h.maxInClauseSize,
		MaxExpandDepth:  h.maxExpandDepth,
	}
}

// IsGeospatialEnabled returns whether geospatial features are enabled for this handler.
func (h *EntityHandler) IsGeospatialEnabled() bool {
	return atomic.LoadInt32(&h.geospatialEnabled) == 1
}

// HasEntityLevelDefaultMaxTop returns true if this handler has an entity-level default max top set
func (h *EntityHandler) HasEntityLevelDefaultMaxTop() bool {
	return h.metadata != nil && h.metadata.DefaultMaxTop != nil
}

// isMethodDisabled checks if a given HTTP method is disabled for this entity
func (h *EntityHandler) isMethodDisabled(method string) bool {
	if h.metadata == nil || h.metadata.DisabledMethods == nil {
		return false
	}
	return h.metadata.DisabledMethods[method]
}

// allowedMethods returns a comma-separated Allow header value built from candidates,
// omitting any methods that are currently disabled, and always appending OPTIONS.
// HEAD is controlled by the GET disable flag.
func (h *EntityHandler) allowedMethods(candidates []string) string {
	allowed := make([]string, 0, len(candidates)+1)
	for _, m := range candidates {
		checkMethod := m
		if m == http.MethodHead {
			checkMethod = http.MethodGet
		}
		if !h.isMethodDisabled(checkMethod) {
			allowed = append(allowed, m)
		}
	}
	allowed = append(allowed, http.MethodOptions)
	return strings.Join(allowed, ", ")
}

// EnableChangeTracking turns on change tracking for this entity handler.
// It registers the entity set with the configured tracker so that delta tokens can be issued.
func (h *EntityHandler) EnableChangeTracking() error {
	if h.metadata == nil {
		return fmt.Errorf("entity metadata is not initialized")
	}
	if h.metadata.IsSingleton {
		return fmt.Errorf("change tracking is not supported for singleton '%s'", h.metadata.EntitySetName)
	}
	if h.tracker == nil {
		return fmt.Errorf("change tracker is not configured for entity set '%s'", h.metadata.EntitySetName)
	}
	if h.metadata.ChangeTrackingEnabled {
		return nil
	}

	h.metadata.ChangeTrackingEnabled = true
	h.tracker.RegisterEntity(h.metadata.EntitySetName)
	return nil
}

// IsSingleton returns true if this handler is for a singleton
func (h *EntityHandler) IsSingleton() bool {
	return h.metadata.IsSingleton
}

// SetOverwrite configures all overwrite handlers for this entity handler.
func (h *EntityHandler) SetOverwrite(ow *EntityOverwrite) {
	if ow == nil {
		h.overwrite = nil
		return
	}
	h.overwrite = &entityOverwriteHandlers{
		getCollection: ow.GetCollection,
		getEntity:     ow.GetEntity,
		create:        ow.Create,
		update:        ow.Update,
		delete:        ow.Delete,
		getCount:      ow.GetCount,
	}
}

// SetGetCollectionOverwrite configures the overwrite handler for GetCollection operation.
func (h *EntityHandler) SetGetCollectionOverwrite(handler GetCollectionHandler) {
	h.ensureOverwrite()
	h.overwrite.getCollection = handler
}

// SetGetEntityOverwrite configures the overwrite handler for GetEntity operation.
func (h *EntityHandler) SetGetEntityOverwrite(handler GetEntityHandler) {
	h.ensureOverwrite()
	h.overwrite.getEntity = handler
}

// SetCreateOverwrite configures the overwrite handler for Create operation.
func (h *EntityHandler) SetCreateOverwrite(handler CreateHandler) {
	h.ensureOverwrite()
	h.overwrite.create = handler
}

// SetUpdateOverwrite configures the overwrite handler for Update operation.
func (h *EntityHandler) SetUpdateOverwrite(handler UpdateHandler) {
	h.ensureOverwrite()
	h.overwrite.update = handler
}

// SetDeleteOverwrite configures the overwrite handler for Delete operation.
func (h *EntityHandler) SetDeleteOverwrite(handler DeleteHandler) {
	h.ensureOverwrite()
	h.overwrite.delete = handler
}

// SetGetCountOverwrite configures the overwrite handler for GetCount operation.
func (h *EntityHandler) SetGetCountOverwrite(handler GetCountHandler) {
	h.ensureOverwrite()
	h.overwrite.getCount = handler
}

// ensureOverwrite creates the overwrite handlers struct if it doesn't exist.
func (h *EntityHandler) ensureOverwrite() {
	if h.overwrite == nil {
		h.overwrite = &entityOverwriteHandlers{}
	}
}

// FetchEntity fetches an entity by its key string
// This is a public method that can be used by action/function handlers
func (h *EntityHandler) FetchEntity(entityKey string) (interface{}, error) {
	// Use empty query options since we just need to verify entity exists
	queryOptions := &query.QueryOptions{}
	return h.fetchEntityByKey(context.Background(), entityKey, queryOptions, nil)
}

// FetchTransactionalActionBinding reads the bound row using the active
// database session and mandatory query policy, without a snapshot cache.
func (h *EntityHandler) FetchTransactionalActionBinding(r *http.Request, entityKey string) (interface{}, error) {
	db, ok := TransactionFromContext(r.Context())
	if !ok {
		db = h.db
	}
	if h.metadata.IsVirtual {
		return nil, &hookerrors.HookError{StatusCode: http.StatusBadRequest, Message: "Transactional action binding requires a database-backed entity"}
	}
	filter, err := policyQueryFilter(r, h.policy, buildEntityResourceDescriptor(h.metadata, entityKey, nil))
	if err != nil {
		return nil, &hookerrors.HookError{StatusCode: http.StatusForbidden, Message: "Action binding is not authorized"}
	}
	scope, err := query.SourcePolicyScope(db, filter, h.metadata)
	if err != nil {
		return nil, &hookerrors.HookError{StatusCode: http.StatusForbidden, Message: "Action binding is not authorized"}
	}
	var scopes []func(*gorm.DB) *gorm.DB
	if scope != nil {
		scopes = append(scopes, scope)
	}
	return h.fetchEntityByKeyDB(r.Context(), db, entityKey, &query.QueryOptions{}, scopes)
}

// IsNotFoundError checks if an error is a "not found" error
func IsNotFoundError(err error) bool {
	return errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, storage.ErrNotFound)
}

// entityMatchesType checks if an entity matches a given type name.
// It supports both struct instances and map-based results (used for $select/$expand projections).
func (h *EntityHandler) entityMatchesType(entity interface{}, typeName string) bool {
	typeCandidates := uniqueStrings(h.typeNameCandidates(typeName))
	if len(typeCandidates) == 0 {
		return false
	}

	if entityMap, ok := entity.(map[string]interface{}); ok {
		if h.mapEntityMatchesType(entityMap, typeCandidates) {
			return true
		}
		return h.entityNameMatches(typeCandidates)
	}

	v := reflect.ValueOf(entity)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	if v.Kind() != reflect.Struct {
		return false
	}

	if h.structEntityMatchesType(v, typeCandidates) {
		return true
	}

	return h.entityNameMatches(typeCandidates)
}

func (h *EntityHandler) structEntityMatchesType(v reflect.Value, typeCandidates []string) bool {
	for _, fieldName := range h.discriminatorFieldNames() {
		field := v.FieldByName(fieldName)
		if !field.IsValid() || field.Kind() != reflect.String {
			continue
		}

		if typeNameMatches(field.String(), typeCandidates) {
			return true
		}
	}

	return false
}

func (h *EntityHandler) mapEntityMatchesType(entity map[string]interface{}, typeCandidates []string) bool {
	for _, key := range h.mapDiscriminatorKeys() {
		value, ok := entity[key]
		if !ok {
			continue
		}

		if strVal, ok := value.(string); ok {
			if typeNameMatches(strVal, typeCandidates) {
				return true
			}
		}
	}

	return false
}

func (h *EntityHandler) entityNameMatches(typeCandidates []string) bool {
	entityName := h.metadata.EntityName
	if entityName == "" {
		return false
	}

	qualified := h.qualifiedTypeName(entityName)

	for _, candidate := range typeCandidates {
		if candidate == entityName || candidate == qualified {
			return true
		}
	}

	return false
}

func (h *EntityHandler) typeNameCandidates(typeName string) []string {
	trimmed := strings.TrimSpace(typeName)
	if trimmed == "" {
		return nil
	}

	candidates := []string{trimmed}

	if strings.Contains(trimmed, ".") {
		parts := strings.Split(trimmed, ".")
		if len(parts) > 0 {
			simple := parts[len(parts)-1]
			if simple != "" {
				candidates = append(candidates, simple)
			}
		}
	} else {
		qualified := h.qualifiedTypeName(trimmed)
		if qualified != "" && qualified != trimmed {
			candidates = append(candidates, qualified)
		}
	}

	return candidates
}

func (h *EntityHandler) discriminatorFieldNames() []string {
	var names []string

	if prop := h.typeDiscriminatorProperty(); prop != nil {
		if prop.FieldName != "" {
			names = append(names, prop.FieldName)
		}
		if prop.Name != "" && !strings.EqualFold(prop.Name, prop.FieldName) {
			names = append(names, prop.Name)
		}
	}

	names = append(names, "ProductType", "Type", "EntityType")

	return uniqueStrings(names)
}

func (h *EntityHandler) mapDiscriminatorKeys() []string {
	var keys []string

	if prop := h.typeDiscriminatorProperty(); prop != nil {
		if prop.JsonName != "" && prop.JsonName != "-" {
			keys = append(keys, prop.JsonName)
		}
		if prop.FieldName != "" {
			keys = append(keys, prop.FieldName)
		}
		if prop.Name != "" && !strings.EqualFold(prop.Name, prop.FieldName) {
			keys = append(keys, prop.Name)
		}
	}

	keys = append(keys, "ProductType", "Type", "EntityType", "@odata.type")

	return uniqueStrings(keys)
}

func (h *EntityHandler) typeDiscriminatorProperty() *metadata.PropertyMetadata {
	if h.metadata == nil {
		return nil
	}

	candidates := h.discriminatorPropertyNames()
	for _, candidate := range candidates {
		for i := range h.metadata.Properties {
			prop := &h.metadata.Properties[i]
			primitiveType, ok := prop.EffectivePrimitiveType()
			if !ok || primitiveType != metadata.PrimitiveTypeString {
				continue
			}

			if strings.EqualFold(prop.FieldName, candidate) || strings.EqualFold(prop.Name, candidate) ||
				strings.EqualFold(prop.JsonName, candidate) {
				return prop
			}
		}
	}

	return nil
}

func (h *EntityHandler) discriminatorPropertyNames() []string {
	var names []string

	if h.metadata != nil {
		entityName := strings.TrimSpace(h.metadata.EntityName)
		if entityName != "" {
			names = append(names, entityName+"Type")
		}
	}

	names = append(names, "ProductType", "Type", "EntityType")

	return uniqueStrings(names)
}

func (h *EntityHandler) typeDiscriminatorColumn() string {
	prop := h.typeDiscriminatorProperty()
	if prop == nil {
		return ""
	}

	if column := parseGORMColumn(prop.GormTag); column != "" {
		return column
	}

	// Use cached column name from metadata
	return prop.ColumnName
}

func parseGORMColumn(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return ""
	}

	parts := strings.Split(tag, ";")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "column:") {
			column := strings.TrimSpace(strings.TrimPrefix(part, "column:"))
			if column != "" {
				return column
			}
		}
	}

	return ""
}

func typeNameMatches(value string, typeCandidates []string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return false
	}

	for _, candidate := range typeCandidates {
		if value == candidate {
			return true
		}
	}

	if idx := strings.LastIndex(value, "."); idx != -1 && idx < len(value)-1 {
		simple := value[idx+1:]
		for _, candidate := range typeCandidates {
			if candidate == simple {
				return true
			}
		}
	}

	return false
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))

	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if _, exists := seen[lower]; exists {
			continue
		}
		seen[lower] = struct{}{}
		result = append(result, trimmed)
	}

	return result
}

// SetEntityHandlers supplies the registered handlers for navigation writes.
func (h *EntityHandler) SetEntityHandlers(entityHandlers map[string]*EntityHandler) {
	h.entityHandlers = entityHandlers
}
