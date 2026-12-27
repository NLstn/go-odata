package handlers

import (
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/response"
)

// MetadataHandler handles metadata document requests
//
// # Locking Strategy
//
// This handler uses a simplified locking approach that eliminates lock ordering concerns:
//
// 1. sync.Map for caches (cachedXML, cachedJSON): Lock-free reads, internal synchronization for writes
// 2. namespaceMu: Protects only the namespace field (not the caches)
// 3. No lock ordering requirements - each lock is independent
//
// ## Why This Design Prevents Deadlocks
//
// The cache and namespace are deliberately decoupled:
// - Cache operations never acquire namespaceMu
// - Namespace operations (SetNamespace) clear the cache but don't hold locks while doing so
// - sync.Map provides lock-free reads, eliminating the most common contention point
//
// ## Thread Safety Guarantees
//
// - Concurrent metadata requests are safe (lock-free reads from sync.Map)
// - SetNamespace is safe to call concurrently (protected by namespaceMu write lock)
// - Cache eviction is safe (uses sync.Map's atomic operations and atomic.Int64 for size)
//
// ## Performance Characteristics
//
// - Cache hits: Lock-free (sync.Map.Load)
// - Cache misses: Single sync.Map.LoadOrStore per build
// - Namespace reads: Single RLock (fast path in namespaceOrDefault)
// - Namespace writes: Single Lock + cache clear (rare operation)
type MetadataHandler struct {
	entities  map[string]*metadata.EntityMetadata
	actions   map[string][]*actions.ActionDefinition
	functions map[string][]*actions.FunctionDefinition
	// Lock-free cached metadata documents by version (key: version string)
	cachedXML            sync.Map     // map[string][]byte
	cachedJSON           sync.Map     // map[string][]byte
	cacheSizeXML         atomic.Int64 // Tracks XML cache entries for eviction
	cacheSizeJSON        atomic.Int64 // Tracks JSON cache entries for eviction
	namespace            string
	namespaceMu          sync.RWMutex // Protects namespace field ONLY (not the caches)
	containerAnnotations *metadata.AnnotationCollection
	logger               *slog.Logger
	policy               auth.Policy
	// schemaVersion is the advertised schema version included in the metadata document.
	// Controlled by SetSchemaVersion; protected by namespaceMu for thread safety.
	schemaVersion string
}

const defaultNamespace = "ODataService"

// NewMetadataHandler creates a new metadata handler.
//
// It keeps backward compatibility for callers that don't need operation metadata.
func NewMetadataHandler(entities map[string]*metadata.EntityMetadata) *MetadataHandler {
	return NewMetadataHandlerWithOperations(entities, nil, nil)
}

// NewMetadataHandlerWithOperations creates a new metadata handler with action/function metadata support.
func NewMetadataHandlerWithOperations(entities map[string]*metadata.EntityMetadata, actions map[string][]*actions.ActionDefinition, functions map[string][]*actions.FunctionDefinition) *MetadataHandler {
	h := &MetadataHandler{
		entities:  entities,
		actions:   actions,
		functions: functions,
		namespace: defaultNamespace,
		logger:    slog.Default(),
	}
	// sync.Map fields are initialized to their zero value (empty map)
	h.cacheSizeXML.Store(0)
	h.cacheSizeJSON.Store(0)
	return h
}

// SetLogger sets the logger for the metadata handler.
func (h *MetadataHandler) SetLogger(logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	h.logger = logger
}

// SetPolicy sets the authorization policy for the handler.
func (h *MetadataHandler) SetPolicy(policy auth.Policy) {
	h.policy = policy
}

// SetNamespace updates the namespace used for metadata generation and clears cached documents.
//
// Thread-safety: This method is safe to call concurrently. The namespaceMu write lock
// ensures that only one SetNamespace operation executes at a time. Cache clearing uses
// sync.Map.Delete which is internally synchronized.
//
// Design note: This method does NOT create lock ordering issues because:
// - It only acquires namespaceMu (never acquires cache locks - sync.Map is lock-free)
// - Cache operations (in metadata handlers) never acquire namespaceMu
// - Therefore, no circular wait condition can occur
func (h *MetadataHandler) SetNamespace(namespace string) {
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" {
		trimmed = defaultNamespace
	}

	// Acquire write lock for namespace update
	h.namespaceMu.Lock()
	defer h.namespaceMu.Unlock()

	// Check if namespace actually changed
	if trimmed == h.namespace {
		return
	}

	// Update namespace
	h.namespace = trimmed

	// Clear all cached versions since namespace changed
	// Delete all entries from sync.Map instead of replacing it
	h.cachedXML.Range(func(key, value interface{}) bool {
		h.cachedXML.Delete(key)
		return true
	})
	h.cachedJSON.Range(func(key, value interface{}) bool {
		h.cachedJSON.Delete(key)
		return true
	})
	h.cacheSizeXML.Store(0)
	h.cacheSizeJSON.Store(0)
}

// SetEntityContainerAnnotations configures the annotations applied to the entity container.
func (h *MetadataHandler) SetEntityContainerAnnotations(annotations *metadata.AnnotationCollection) {
	h.containerAnnotations = annotations
}

// SetSchemaVersion configures the schema version advertised in the metadata document.
// When set, the metadata includes a Core.SchemaVersion annotation, and data requests
// with $schemaversion are validated against this value.
// Clears the metadata cache.
func (h *MetadataHandler) SetSchemaVersion(v string) {
	h.namespaceMu.Lock()
	defer h.namespaceMu.Unlock()
	h.schemaVersion = v
	// Clear cache so updated metadata is regenerated on next request
	h.cachedXML.Range(func(key, value interface{}) bool {
		h.cachedXML.Delete(key)
		return true
	})
	h.cachedJSON.Range(func(key, value interface{}) bool {
		h.cachedJSON.Delete(key)
		return true
	})
	h.cacheSizeXML.Store(0)
	h.cacheSizeJSON.Store(0)
}

// namespaceOrDefault returns the current namespace or the default if empty.
//
// Thread-safety: Uses RLock for fast concurrent reads. This is safe because:
// - Multiple readers can hold RLock simultaneously (high throughput)
// - SetNamespace's write lock blocks until all readers release RLock
// - No cache operations occur while holding this lock (prevents lock ordering issues)
func (h *MetadataHandler) namespaceOrDefault() string {
	h.namespaceMu.RLock()
	defer h.namespaceMu.RUnlock()
	if strings.TrimSpace(h.namespace) == "" {
		return defaultNamespace
	}
	return h.namespace
}

// ClearCache clears all cached metadata documents.
// This should be called when annotations or other metadata changes.
func (h *MetadataHandler) ClearCache() {
	// Clear all cached versions
	h.cachedXML.Range(func(key, value interface{}) bool {
		h.cachedXML.Delete(key)
		return true
	})
	h.cachedJSON.Range(func(key, value interface{}) bool {
		h.cachedJSON.Delete(key)
		return true
	})
	h.cacheSizeXML.Store(0)
	h.cacheSizeJSON.Store(0)
}

// maxCacheEntries defines the maximum number of cached metadata versions to keep
// This prevents unbounded memory growth when many different OData-MaxVersion values are requested
const maxCacheEntries = 10

// evictOldCacheEntriesXML removes the oldest cached XML entries if the cache exceeds maxCacheEntries.
// Uses sync.Map.Range to iterate and delete entries.
func (h *MetadataHandler) evictOldCacheEntriesXML() {
	if h.cacheSizeXML.Load() <= maxCacheEntries {
		return
	}

	// Keep priority versions (most common)
	priorityVersions := map[string]bool{"4.02": true, "4.01": true, "4.0": true}
	keysToKeep := maxCacheEntries / 2

	// First pass: collect all entries and count priority versions
	var priorityKeys []string
	var nonPriorityKeys []string
	h.cachedXML.Range(func(key, value interface{}) bool {
		keyStr, ok := key.(string)
		if !ok {
			return true // Skip invalid entries
		}
		if priorityVersions[keyStr] {
			priorityKeys = append(priorityKeys, keyStr)
		} else {
			nonPriorityKeys = append(nonPriorityKeys, keyStr)
		}
		return true
	})

	// Calculate how many non-priority entries to keep
	// Total to keep = keysToKeep, minus however many priority versions we actually have
	nonPriorityToKeep := keysToKeep - len(priorityKeys)
	if nonPriorityToKeep < 0 {
		nonPriorityToKeep = 0
	}

	// Evict excess non-priority entries
	evicted := 0
	if len(nonPriorityKeys) > nonPriorityToKeep {
		for i := nonPriorityToKeep; i < len(nonPriorityKeys); i++ {
			h.cachedXML.Delete(nonPriorityKeys[i])
			evicted++
		}
	}

	// Update cache size
	newSize := h.cacheSizeXML.Add(-int64(evicted))
	h.logger.Info("Evicted old metadata XML cache entries", "newSize", newSize, "evicted", evicted)
}

// evictOldCacheEntriesJSON removes the oldest cached JSON entries if the cache exceeds maxCacheEntries.
// Uses sync.Map.Range to iterate and delete entries.
func (h *MetadataHandler) evictOldCacheEntriesJSON() {
	if h.cacheSizeJSON.Load() <= maxCacheEntries {
		return
	}

	// Keep priority versions (most common)
	priorityVersions := map[string]bool{"4.02": true, "4.01": true, "4.0": true}
	keysToKeep := maxCacheEntries / 2

	// First pass: collect all entries and count priority versions
	var priorityKeys []string
	var nonPriorityKeys []string
	h.cachedJSON.Range(func(key, value interface{}) bool {
		keyStr, ok := key.(string)
		if !ok {
			return true // Skip invalid entries
		}
		if priorityVersions[keyStr] {
			priorityKeys = append(priorityKeys, keyStr)
		} else {
			nonPriorityKeys = append(nonPriorityKeys, keyStr)
		}
		return true
	})

	// Calculate how many non-priority entries to keep
	// Total to keep = keysToKeep, minus however many priority versions we actually have
	nonPriorityToKeep := keysToKeep - len(priorityKeys)
	if nonPriorityToKeep < 0 {
		nonPriorityToKeep = 0
	}

	// Evict excess non-priority entries
	evicted := 0
	if len(nonPriorityKeys) > nonPriorityToKeep {
		for i := nonPriorityToKeep; i < len(nonPriorityKeys); i++ {
			h.cachedJSON.Delete(nonPriorityKeys[i])
			evicted++
		}
	}

	// Update cache size
	newSize := h.cacheSizeJSON.Add(-int64(evicted))
	h.logger.Info("Evicted old metadata JSON cache entries", "newSize", newSize, "evicted", evicted)
}

// HandleMetadata handles the metadata document endpoint
func (h *MetadataHandler) HandleMetadata(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if !authorizeRequest(w, r, h.policy, auth.ResourceDescriptor{}, auth.OperationMetadata, h.logger) {
			return
		}
		h.handleGetMetadata(w, r)
	case http.MethodOptions:
		if !authorizeRequest(w, r, h.policy, auth.ResourceDescriptor{}, auth.OperationMetadata, h.logger) {
			return
		}
		h.handleOptionsMetadata(w)
	default:
		if err := response.WriteMethodNotAllowed(w, r, "GET, HEAD, OPTIONS", "Method not allowed",
			fmt.Sprintf("Method %s is not supported for metadata document", r.Method)); err != nil {
			h.logger.Error("Error writing error response", "error", err)
		}
	}
}

// handleGetMetadata handles GET requests for metadata document
func (h *MetadataHandler) handleGetMetadata(w http.ResponseWriter, r *http.Request) {
	contentType := response.MetadataDocumentContentType(r)
	if contentType == "" {
		if err := response.WriteError(w, r, http.StatusNotAcceptable, "Not Acceptable", "The requested metadata format is not supported."); err != nil {
			h.logger.Error("Error writing metadata format error", "error", err)
		}
		return
	}
	w.Header().Set("Content-Type", contentType)
	if strings.HasPrefix(contentType, "application/json") {
		h.handleMetadataJSON(w, r)
	} else {
		h.handleMetadataXML(w, r)
	}
}

// handleOptionsMetadata handles OPTIONS requests for metadata document
func (h *MetadataHandler) handleOptionsMetadata(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET, HEAD, OPTIONS")
	w.WriteHeader(http.StatusOK)
}

func (h *MetadataHandler) newMetadataModel() metadataModel {
	h.namespaceMu.RLock()
	sv := h.schemaVersion
	h.namespaceMu.RUnlock()

	model := metadataModel{
		namespace:            h.namespaceOrDefault(),
		entities:             h.entities,
		actions:              h.actions,
		functions:            h.functions,
		containerAnnotations: h.containerAnnotations,
		schemaVersion:        sv,
	}
	model.buildEntityTypeToSetNameMap()
	return model
}

type metadataModel struct {
	namespace              string
	entities               map[string]*metadata.EntityMetadata
	actions                map[string][]*actions.ActionDefinition
	functions              map[string][]*actions.FunctionDefinition
	containerAnnotations   *metadata.AnnotationCollection
	entityTypeToSetNameMap map[string]string // Cache for EntityName -> EntitySetName lookups
	// schemaVersion is the advertised schema version for Core.SchemaVersion annotation.
	// Empty string means schema versioning is not advertised.
	schemaVersion string
}

type enumTypeInfo struct {
	Members        []metadata.EnumMember
	IsFlags        bool
	UnderlyingType string
}

type typeDefinitionInfo struct {
	Name           string
	UnderlyingType string
	Precision      int
	Scale          int
	MaxLength      int
}

// csdlReferentialConstraints translates ORM field references to the names
// exposed by the CSDL model. Collection navigation constraints have no CSDL
// representation, and a relationship whose dependent property lives on the
// target (or whose fields cannot be resolved) must not advertise an invalid
// constraint on the source.
func (m metadataModel) csdlReferentialConstraints(source *metadata.EntityMetadata, nav *metadata.PropertyMetadata) map[string]string {
	if source == nil || nav == nil || nav.NavigationIsArray || len(nav.ReferentialConstraints) == 0 {
		return nil
	}
	target := m.entities[m.getEntitySetNameForType(nav.NavigationTarget)]
	if target == nil {
		return nil
	}
	resolve := func(entity *metadata.EntityMetadata, field string) string {
		for _, prop := range entity.Properties {
			if !prop.IsNavigationProp && (prop.Name == field || prop.FieldName == field || prop.JsonName == field || prop.ColumnName == field) {
				return prop.JsonName
			}
		}
		return ""
	}
	result := make(map[string]string, len(nav.ReferentialConstraints))
	for dependent, principal := range nav.ReferentialConstraints {
		d, p := resolve(source, dependent), resolve(target, principal)
		if d == "" || p == "" {
			return nil
		}
		result[d] = p
	}
	return result
}

func (m metadataModel) qualifiedTypeName(typeName string) string {
	return fmt.Sprintf("%s.%s", m.namespace, typeName)
}

func (m metadataModel) collectEnumDefinitions() map[string]*enumTypeInfo {
	enumDefinitions := make(map[string]*enumTypeInfo)

	for _, entityMeta := range m.entities {
		for _, prop := range entityMeta.Properties {
			if !prop.IsEnum || prop.EnumTypeName == "" {
				continue
			}

			info, exists := enumDefinitions[prop.EnumTypeName]
			if !exists {
				info = &enumTypeInfo{}
				enumDefinitions[prop.EnumTypeName] = info
			}

			if len(info.Members) == 0 && len(prop.EnumMembers) > 0 {
				info.Members = append([]metadata.EnumMember(nil), prop.EnumMembers...)
			}
			if info.UnderlyingType == "" && prop.EnumUnderlyingType != "" {
				info.UnderlyingType = prop.EnumUnderlyingType
			}
			if prop.IsFlags {
				info.IsFlags = true
			}
		}
	}

	return enumDefinitions
}

// collectTypeDefinitions returns a map of TypeDefinition name to typeDefinitionInfo
// collected from all registered type definition properties across all entities.
func (m metadataModel) collectTypeDefinitions() map[string]*typeDefinitionInfo {
	typeDefinitions := make(map[string]*typeDefinitionInfo)

	for _, entityMeta := range m.entities {
		for _, prop := range entityMeta.Properties {
			if !prop.IsTypeDefinition || prop.TypeDefinitionName == "" {
				continue
			}

			if _, exists := typeDefinitions[prop.TypeDefinitionName]; exists {
				continue
			}

			tdInfo, ok := metadata.GetTypeDefinition(prop.Type)
			if !ok {
				continue
			}

			typeDefinitions[prop.TypeDefinitionName] = &typeDefinitionInfo{
				Name:           tdInfo.Name,
				UnderlyingType: string(tdInfo.UnderlyingType),
				Precision:      tdInfo.Precision,
				Scale:          tdInfo.Scale,
				MaxLength:      tdInfo.MaxLength,
			}
		}
	}

	return typeDefinitions
}

const odataVersionsTerm = "Org.OData.Core.V1.ODataVersions"

// collectUsedVocabularies returns a sorted list of unique vocabulary namespaces used in annotations
func (m metadataModel) collectUsedVocabularies() []string {
	// The generated Core.ODataVersions annotation always references Core.
	seen := map[string]bool{"Org.OData.Core.V1": true}

	if m.containerAnnotations != nil {
		for _, ns := range m.containerAnnotations.UsedVocabularies() {
			seen[ns] = true
		}
	}

	for _, entityMeta := range m.entities {
		// Collect from entity annotations
		if entityMeta.Annotations != nil {
			for _, ns := range entityMeta.Annotations.UsedVocabularies() {
				seen[ns] = true
			}
		}

		if entityMeta.EntitySetAnnotations != nil {
			for _, ns := range entityMeta.EntitySetAnnotations.UsedVocabularies() {
				seen[ns] = true
			}
		}

		if entityMeta.SingletonAnnotations != nil {
			for _, ns := range entityMeta.SingletonAnnotations.UsedVocabularies() {
				seen[ns] = true
			}
		}

		// Collect from property annotations
		for _, prop := range entityMeta.Properties {
			if prop.Annotations != nil {
				for _, ns := range prop.Annotations.UsedVocabularies() {
					seen[ns] = true
				}
			}
		}
	}

	// Convert to sorted slice
	result := make([]string, 0, len(seen))
	for ns := range seen {
		result = append(result, ns)
	}
	sort.Strings(result)
	return result
}

// buildEntityTypeToSetNameMap creates a reverse lookup map from EntityName to EntitySetName
// for efficient navigation property binding resolution.
func (m *metadataModel) buildEntityTypeToSetNameMap() {
	m.entityTypeToSetNameMap = make(map[string]string, len(m.entities))
	for entitySetName, entityMeta := range m.entities {
		m.entityTypeToSetNameMap[entityMeta.EntityName] = entitySetName
	}
}

// getEntitySetNameForType looks up the entity set name for a given entity type name.
// This respects custom EntitySetName() methods by using the cached lookup map.
// If the entity type is not found, it falls back to pluralization.
func (m metadataModel) getEntitySetNameForType(entityTypeName string) string {
	// Use cached lookup map for O(1) performance
	if entitySetName, exists := m.entityTypeToSetNameMap[entityTypeName]; exists {
		return entitySetName
	}

	// Fall back to pluralization if entity not found
	return pluralize(entityTypeName)
}

// getEdmType converts a Go type to an EDM (Entity Data Model) type
func getEdmType(goType reflect.Type) string {
	if goType == nil {
		return ""
	}
	// Handle pointer types
	if goType.Kind() == reflect.Ptr {
		goType = goType.Elem()
	}

	// interface{} / any → Edm.Untyped
	if goType.Kind() == reflect.Interface {
		return "Edm.Untyped"
	}

	// json.RawMessage must be matched by type identity, not name: since
	// Go 1.27 it is an alias for jsontext.Value, so its reflect name changed.
	if goType == metadata.JSONRawMessageType {
		return "Edm.Untyped"
	}

	// Check for specific types by name
	typeName := goType.String()
	switch typeName {
	case "time.Time":
		return "Edm.DateTimeOffset"
	case "uuid.UUID", "github.com/google/uuid.UUID":
		return "Edm.Guid"
	case "decimal.Decimal", "github.com/shopspring/decimal.Decimal":
		return "Edm.Decimal"
	}

	switch goType.Kind() {
	case reflect.String:
		return "Edm.String"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		return "Edm.Int32"
	case reflect.Int64:
		return "Edm.Int64"
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return "Edm.Int32"
	case reflect.Uint64:
		return "Edm.Int64"
	case reflect.Float32:
		return "Edm.Single"
	case reflect.Float64:
		return "Edm.Double"
	case reflect.Bool:
		return "Edm.Boolean"
	default:
		if goType.Kind() == reflect.Slice && goType.Elem().Kind() == reflect.Uint8 {
			return "Edm.Binary"
		}
		return "Edm.String"
	}
}

// complexTypeInfo holds metadata for a complex type discovered in entity properties.
type complexTypeInfo struct {
	TypeName string
	Fields   []*metadata.PropertyMetadata // deduplicated, sorted property list
}

// collectComplexTypes scans all registered entities and returns a map from complex type name
// to its complexTypeInfo. Duplicate complex type definitions (same Go struct used by multiple
// entities or properties) are merged into a single entry.
func (m metadataModel) collectComplexTypes() map[string]*complexTypeInfo {
	complexTypes := make(map[string]*complexTypeInfo)

	for _, entityMeta := range m.entities {
		for i := range entityMeta.Properties {
			prop := &entityMeta.Properties[i]
			if !prop.IsComplexType || len(prop.ComplexTypeFields) == 0 {
				continue
			}

			typeName := complexTypeGoName(prop)
			if typeName == "" {
				continue
			}

			if _, exists := complexTypes[typeName]; exists {
				continue
			}

			complexTypes[typeName] = &complexTypeInfo{
				TypeName: typeName,
				Fields:   uniqueComplexTypeProps(prop.ComplexTypeFields),
			}
		}
	}

	return complexTypes
}

// complexTypeGoName returns the Go struct name used as the OData complex type name.
func complexTypeGoName(prop *metadata.PropertyMetadata) string {
	t := prop.Type
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return ""
	}
	return t.Name()
}

// uniqueComplexTypeProps returns a deduplicated, struct-name-sorted list of properties from a
// ComplexTypeFields map. The map stores each property twice (by struct name and by JSON
// name), so pointer-based deduplication is required.
func uniqueComplexTypeProps(fields map[string]*metadata.PropertyMetadata) []*metadata.PropertyMetadata {
	seen := make(map[*metadata.PropertyMetadata]bool, len(fields))
	result := make([]*metadata.PropertyMetadata, 0, len(fields)/2+1)

	for _, prop := range fields {
		if seen[prop] {
			continue
		}
		seen[prop] = true
		result = append(result, prop)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})

	return result
}

// pluralize creates a simple pluralized form of the entity name
func pluralize(word string) string {
	if word == "" {
		return word
	}

	switch {
	case strings.HasSuffix(word, "y"):
		return word[:len(word)-1] + "ies"
	case strings.HasSuffix(word, "s") || strings.HasSuffix(word, "x") || strings.HasSuffix(word, "z") ||
		strings.HasSuffix(word, "ch") || strings.HasSuffix(word, "sh"):
		return word + "es"
	default:
		return word + "s"
	}
}
