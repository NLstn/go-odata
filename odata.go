package odata

// Package odata provides functionality for building OData services in Go.
// This library implements the OData v4.01 specification, allowing you to define
// Go structs representing entities and automatically handling the necessary OData
// protocol logic.
//
// # Hooks
//
// Entity types can optionally implement hook methods to inject custom business logic
// at specific points in the request lifecycle. All hook methods are optional and are
// automatically discovered via reflection - there is no interface to implement.
//
// ## Lifecycle Hooks
//
// Implement any of these methods on your entity type to handle lifecycle events:
//
//	func (p *Product) ODataBeforeCreate(ctx context.Context, r *http.Request) error
//	func (p *Product) ODataAfterCreate(ctx context.Context, r *http.Request) error
//	func (p *Product) ODataBeforeUpdate(ctx context.Context, r *http.Request) error
//	func (p *Product) ODataAfterUpdate(ctx context.Context, r *http.Request) error
//	func (p *Product) ODataBeforeDelete(ctx context.Context, r *http.Request) error
//	func (p *Product) ODataAfterDelete(ctx context.Context, r *http.Request) error
//
// Hooks have access to the request context and HTTP request, allowing you to validate
// data, apply business rules, log changes, or check authentication/authorization.
// Returning an error from a Before* hook aborts the operation and returns the error
// to the client. Errors from After* hooks are logged but don't affect the response.
//
// ## Read Hooks
//
// Implement any of these methods to customize query behavior and response data:
//
//	func (p Product) ODataBeforeReadCollectionGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions) error
//	func (p Product) ODataAfterReadCollectionGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions, results interface{}) (interface{}, error)
//	func (p Product) ODataBeforeReadEntityGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions) error
//	func (p Product) ODataAfterReadEntityGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions, entity interface{}) (interface{}, error)
//
// Before* read hooks run before the query executes and can reject the request or adjust
// the parsed query options. For row-level authorization filters, use an authorization
// policy that implements QueryFilterProvider. After* read hooks receive the final results
// after all query processing and can redact sensitive data or append computed fields.
//
// See the EntityHook and ReadHookGeneric interface documentation for detailed hook descriptions
// and the documentation directory for comprehensive examples and use cases. Note that these
// interfaces are purely for documentation - entities do not need to implement them.

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nlstn/go-odata/internal/actions"
	"github.com/nlstn/go-odata/internal/async"
	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/cache"
	"github.com/nlstn/go-odata/internal/handlers"
	"github.com/nlstn/go-odata/internal/metadata"
	"github.com/nlstn/go-odata/internal/observability"
	"github.com/nlstn/go-odata/internal/query"
	"github.com/nlstn/go-odata/internal/service/operations"
	servrouter "github.com/nlstn/go-odata/internal/service/router"
	servruntime "github.com/nlstn/go-odata/internal/service/runtime"
	"github.com/nlstn/go-odata/internal/storage"
	"github.com/nlstn/go-odata/internal/storage/gormstore"
	"github.com/nlstn/go-odata/internal/trackchanges"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
)

// KeyGenerator describes a function that produces a key value for new entities.
type KeyGenerator func(context.Context) (interface{}, error)

// PreRequestHook is called before each request is processed, including batch sub-requests.
// It allows injecting custom logic such as authentication, context enrichment, or logging.
//
// The hook receives the HTTP request and can modify it or extract information from it.
// Return a modified context to pass values to downstream handlers, or nil to use the
// original request context. Errors produce a generic HTTP 403 response.
// The service logs errors at debug level. Keep credentials out of errors.
//
// The PreRequestHook is called:
//   - For each single HTTP request to the service
//   - For each batch sub-request (both changeset and non-changeset operations)
//
// This provides a unified mechanism for request preprocessing that works consistently
// across all request types for common use cases like authentication.
//
// # Example - Authentication context loading
//
//	service.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
//	    token := r.Header.Get("Authorization")
//	    if token == "" {
//	        return nil, errors.New("authentication required")
//	    }
//	    user, err := validateToken(token)
//	    if err != nil {
//	        return nil, errors.New("invalid token")
//	    }
//	    return context.WithValue(r.Context(), userKey, user), nil
//	})
//
// # Example - Request logging
//
//	service.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
//	    log.Printf("Processing %s %s", r.Method, r.URL.Path)
//	    return nil, nil
//	})
type PreRequestHook func(r *http.Request) (context.Context, error)

// EntityHook defines optional lifecycle hooks that entity types can implement to inject
// custom business logic at specific points in the request lifecycle.
//
// IMPORTANT: This interface is provided for documentation purposes only. Entities do NOT
// need to implement this interface. Hook methods are discovered via reflection - simply
// define any subset of these methods on your entity type and they will be automatically
// detected and called at the appropriate time.
//
// All hook methods are optional. If a method exists on an entity type, it will be
// automatically detected and called at the appropriate time.
//
// Hook methods should be defined on the entity type. While you can use pointer or
// value receivers, ensure consistency with how your entity is used elsewhere.
//
// # Lifecycle Hooks
//
// ODataBeforeCreate is called before a new entity is created via POST request. Return an
// error to prevent creation; the error will be returned to the client. Use this hook
// for validation, authorization checks, or setting default values.
//
//	func (p *Product) ODataBeforeCreate(ctx context.Context, r *http.Request) error {
//	    if p.Price < 0 {
//	        return fmt.Errorf("price cannot be negative")
//	    }
//	    p.CreatedAt = time.Now()
//	    return nil
//	}
//
// ODataAfterCreate is called after a new entity has been successfully created and persisted
// to the database. Errors returned are logged but do not affect the response to the client.
// Use this hook for audit logging or triggering external notifications.
//
//	func (p *Product) ODataAfterCreate(ctx context.Context, r *http.Request) error {
//	    log.Printf("Product created: %s", p.Name)
//	    return nil
//	}
//
// ODataBeforeUpdate is called before an entity is updated via PATCH or PUT request. Return
// an error to prevent the update. Use this for validation, authorization, or tracking
// what changed.
//
//	func (p *Product) ODataBeforeUpdate(ctx context.Context, r *http.Request) error {
//	    if p.Price < 0 {
//	        return fmt.Errorf("price cannot be negative")
//	    }
//	    return nil
//	}
//
// ODataAfterUpdate is called after an entity has been successfully updated. Errors are logged
// but do not affect the response. Use this for audit logging.
//
// ODataBeforeDelete is called before an entity is deleted via DELETE request. Return an error
// to prevent deletion. Use this for authorization checks or protecting special entities.
//
//	func (p *Product) ODataBeforeDelete(ctx context.Context, r *http.Request) error {
//	    if p.IsProtected {
//	        return fmt.Errorf("cannot delete protected products")
//	    }
//	    return nil
//	}
//
// ODataAfterDelete is called after an entity has been successfully deleted. Errors are logged
// but do not affect the response. Use this for audit logging or cleanup.
//
// # Transactional Behaviour
//
// Write hooks (Before/After Create/Update/Delete) execute inside a shared database
// transaction. Any error returned from a Before* hook aborts the operation and rolls
// back all changes made in that transaction, so hook-driven validation never leaves
// partial writes behind.
//
// The hooks themselves are storage-agnostic: they receive only the request context and
// the *http.Request. If you need to perform additional database writes atomically with
// the entity write (for example audit records), use your storage layer's own hook
// mechanism — with GORM, model callbacks such as BeforeCreate(tx *gorm.DB) run inside
// the same transaction as the entity write.
type EntityHook interface {
	// ODataBeforeCreate is called before a new entity is created via POST.
	// Return an error to prevent the creation and return that error to the client.
	ODataBeforeCreate(ctx context.Context, r *http.Request) error

	// ODataAfterCreate is called after a new entity has been successfully created.
	// Any error returned will be logged but won't affect the response to the client.
	ODataAfterCreate(ctx context.Context, r *http.Request) error

	// ODataBeforeUpdate is called before an entity is updated via PATCH or PUT.
	// Return an error to prevent the update and return that error to the client.
	ODataBeforeUpdate(ctx context.Context, r *http.Request) error

	// ODataAfterUpdate is called after an entity has been successfully updated.
	// Any error returned will be logged but won't affect the response to the client.
	ODataAfterUpdate(ctx context.Context, r *http.Request) error

	// ODataBeforeDelete is called before an entity is deleted via DELETE.
	// Return an error to prevent the deletion and return that error to the client.
	ODataBeforeDelete(ctx context.Context, r *http.Request) error

	// ODataAfterDelete is called after an entity has been successfully deleted.
	// Any error returned will be logged but won't affect the response to the client.
	ODataAfterDelete(ctx context.Context, r *http.Request) error
}

// ReadHookGeneric defines optional, storage-agnostic read hooks that entity types can
// implement to customize query behavior and response data.
//
// IMPORTANT: This interface is provided for documentation purposes only. Like EntityHook,
// entities do NOT need to implement this interface. Read hook methods are discovered via
// reflection - simply define any subset of these methods on your entity type.
//
// # Before Read Hooks
//
// ODataBeforeReadCollectionGeneric is called before fetching a collection, after the
// OData query options ($filter, $orderby, $top, $skip) have been parsed. Return an error
// to reject the request; the error is surfaced to the client (HookError and ODataError
// values control the HTTP status code).
//
//	func (p Product) ODataBeforeReadCollectionGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions) error {
//	    if r.Header.Get("X-Tenant-ID") == "" {
//	        return fmt.Errorf("missing tenant header")
//	    }
//	    return nil
//	}
//
// For row-level filtering (tenant scoping, soft-delete predicates), register an
// authorization policy that implements QueryFilterProvider; the returned filter is
// combined with the client's $filter for collections, $count, and navigation reads.
//
// ODataBeforeReadEntityGeneric is called before fetching a single entity and works the
// same as ODataBeforeReadCollectionGeneric but for individual entity reads.
//
// # After Read Hooks
//
// ODataAfterReadCollectionGeneric is called after fetching a collection. It receives the
// results after all query processing and can redact sensitive data or transform the
// response. Return nil, nil to keep the original response.
//
//	func (p Product) ODataAfterReadCollectionGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions, results interface{}) (interface{}, error) {
//	    products, ok := results.([]Product)
//	    if !ok {
//	        return results, nil
//	    }
//	    // Redact cost price for non-privileged users
//	    if !isPrivileged(r) {
//	        for i := range products {
//	            products[i].CostPrice = 0
//	        }
//	    }
//	    return products, nil
//	}
//
// ODataAfterReadEntityGeneric is called after fetching a single entity. It works the
// same as ODataAfterReadCollectionGeneric but for individual entity reads.
//
// # Hook Execution Order
//
// For any operation, hooks execute in this order:
//
//	Create: ODataBeforeCreate -> INSERT -> ODataAfterCreate
//	Update: ODataBeforeUpdate -> UPDATE -> ODataAfterUpdate
//	Delete: ODataBeforeDelete -> DELETE -> ODataAfterDelete
//	Read:   ODataBeforeReadCollectionGeneric/ODataBeforeReadEntityGeneric -> SELECT + OData options -> ODataAfterReadCollectionGeneric/ODataAfterReadEntityGeneric
type ReadHookGeneric interface {
	ODataBeforeReadCollectionGeneric(ctx context.Context, r *http.Request, opts *QueryOptions) error
	ODataAfterReadCollectionGeneric(ctx context.Context, r *http.Request, opts *QueryOptions, results interface{}) (interface{}, error)
	ODataBeforeReadEntityGeneric(ctx context.Context, r *http.Request, opts *QueryOptions) error
	ODataAfterReadEntityGeneric(ctx context.Context, r *http.Request, opts *QueryOptions, entity interface{}) (interface{}, error)
}

// CacheLevel controls whether and how an entity's data is cached in memory.
type CacheLevel int

const (
	// CacheLevelNone disables caching for the entity. All reads go directly to the
	// primary database. This is the default.
	CacheLevelNone CacheLevel = iota

	// CacheLevelFull holds the entire dataset for the entity in an immutable
	// in-memory snapshot. When the cache is warm, reads within the supported query
	// subset — key lookups; collection $filter with eq/ne/gt/ge/lt/le, and/or/not,
	// in, contains/startswith/endswith; $orderby/$top/$skip/$count/$select; and
	// $expand (resolved against the primary database) — are served from the
	// snapshot with fully concurrent, lock-free reads. Queries outside that subset
	// (for example $apply, $compute, $search, or arithmetic/date/lambda/geo filter
	// functions) transparently fall back to the primary database. The snapshot is
	// refreshed automatically after the configured TTL and immediately after any
	// write operation (POST, PATCH, PUT, DELETE) so that reads reflect current data.
	//
	// This level is well-suited for small, slowly-changing lookup tables (for
	// example: categories, statuses, country codes) where database round-trips
	// are a measurable overhead.
	CacheLevelFull
)

// EntityCacheConfig holds the caching configuration for a single entity set.
type EntityCacheConfig struct {
	// Level selects the caching strategy. Defaults to CacheLevelNone.
	Level CacheLevel

	// TTL is the duration after which a full cache entry is considered stale and
	// must be refreshed from the primary database. A value of 0 defaults to
	// 5 minutes. Only used when Level is CacheLevelFull.
	TTL time.Duration
}

// ServiceConfig controls optional service behaviours.
type ServiceConfig struct {
	// PersistentChangeTracking enables database-backed change tracking history.
	PersistentChangeTracking bool

	// MaxInClauseSize limits the maximum number of values in an IN clause to prevent DoS attacks.
	// Default: 1000. If set to 0 or left unset, DefaultMaxInClauseSize is used. This limit is always enforced.
	MaxInClauseSize int

	// MaxExpandDepth limits the maximum depth of nested $expand operations to prevent DoS attacks.
	// Default: 10. If set to 0 or left unset, DefaultMaxExpandDepth is used. This limit is always enforced.
	MaxExpandDepth int

	// MaxPageSize caps each entity collection page, including explicit $top and
	// client page-size preferences. Nonpositive values use DefaultMaxPageSize.
	MaxPageSize int

	// RequestTimeout bounds the context for each request and async worker.
	// Nonpositive values use DefaultRequestTimeout.
	RequestTimeout time.Duration

	// MaxBatchSize limits the maximum number of sub-requests in a batch request to prevent DoS attacks.
	// Default: 100. If set to 0 or left unset, DefaultMaxBatchSize is used. This limit is always enforced.
	MaxBatchSize int

	// FTSLanguage sets the PostgreSQL text-search configuration used when building tsvector indexes
	// and when querying with websearch_to_tsquery.  Defaults to "english" when empty.
	// Common values: "english", "french", "german", "simple" (disables stemming and stop-words).
	// This setting has no effect for SQLite, which uses its own built-in tokenizer.
	FTSLanguage string
}

// DefaultNamespace is used when no explicit namespace is configured for the service.
const DefaultNamespace = "ODataService"

const (
	// DefaultMaxInClauseSize is the default maximum number of values allowed in an IN clause.
	// This conservative limit prevents DoS attacks while supporting most legitimate use cases.
	// Oracle has a hard limit of 1000, so this is a safe cross-database default.
	DefaultMaxInClauseSize = 1000

	// DefaultMaxExpandDepth is the default maximum depth for nested $expand operations.
	// This prevents exponential query complexity and stack overflow issues.
	DefaultMaxExpandDepth = 10

	// DefaultMaxPageSize limits the number of entities on one collection page.
	DefaultMaxPageSize = 1000

	// DefaultRequestTimeout is the deadline for request-scoped work.
	DefaultRequestTimeout = 30 * time.Second

	// DefaultMaxQueueSize limits simultaneous background requests per service.
	DefaultMaxQueueSize = 16

	// DefaultMaxBatchSize is the default maximum number of sub-requests allowed in a batch request.
	// This prevents DoS attacks via large batch payloads while supporting most legitimate use cases.
	DefaultMaxBatchSize = 100
)

// Service represents an OData service that can handle multiple entities.
type Service struct {
	// db holds the GORM database connection
	db *gorm.DB
	// store holds the internal storage backend abstraction
	store storage.Store
	// entities holds registered entity metadata keyed by entity set name
	entities map[string]*metadata.EntityMetadata
	// entityContainerAnnotations holds annotations applied to the entity container
	entityContainerAnnotations *metadata.AnnotationCollection
	// handlers holds entity handlers keyed by entity set name
	handlers map[string]*handlers.EntityHandler
	// metadataHandler handles metadata document requests
	metadataHandler *handlers.MetadataHandler
	// serviceDocumentHandler handles service document requests
	serviceDocumentHandler *handlers.ServiceDocumentHandler
	// batchHandler handles batch requests
	batchHandler *handlers.BatchHandler
	// actions holds registered actions keyed by action name (supports overloads)
	actions map[string][]*actions.ActionDefinition
	// functions holds registered functions keyed by function name (supports overloads)
	functions map[string][]*actions.FunctionDefinition
	// namespace used for metadata generation
	namespace string
	// deltaTracker tracks entity changes for change tracking requests
	deltaTracker *trackchanges.Tracker
	// changeTrackingPersistent indicates whether tracker state is backed by the database
	changeTrackingPersistent bool
	// router handles HTTP routing for the service
	router *servrouter.Router
	// operationsHandler orchestrates action and function execution
	operationsHandler *operations.Handler
	// runtime coordinates HTTP handling and async dispatch
	runtime *servruntime.Runtime
	// asyncManager manages asynchronous requests when enabled
	asyncManager *async.Manager
	// asyncConfig stores the configuration for async processing
	asyncConfig *AsyncConfig
	// asyncQueue limits concurrent async jobs when configured
	asyncQueue chan struct{}
	// asyncMonitorPrefix is the normalized monitor path prefix
	asyncMonitorPrefix string
	// logger is used for structured logging throughout the service
	logger *slog.Logger
	// policy handles authorization decisions when configured
	policy auth.Policy
	// ftsManager manages full-text search functionality for SQLite
	ftsManager *query.FTSManager
	// keyGenerators maintains registered key generator functions by name
	keyGenerators   map[string]KeyGenerator
	keyGeneratorsMu sync.RWMutex
	// defaultMaxTop is the default maximum number of results to return if no explicit $top is set
	defaultMaxTop *int
	// observability holds the observability configuration (tracing, metrics)
	observability *observability.Config
	// preRequestHook is called before each request is processed (including batch sub-requests).
	// It allows injecting custom logic such as authentication, context enrichment, or logging.
	preRequestHook PreRequestHook
	// geospatialEnabled indicates if geospatial features are enabled.
	// This flag is accessed atomically to prevent data races.
	// Use 0 for disabled, 1 for enabled.
	geospatialEnabled int32
	// maxInClauseSize limits the number of values in an IN clause
	maxInClauseSize int
	// maxExpandDepth limits the depth of nested $expand operations
	maxExpandDepth int
	// maxBatchSize limits the number of sub-requests in a batch request
	maxBatchSize int
	maxPageSize  int
	// schemaVersion is the advertised schema version. When set, it is included as
	// Core.SchemaVersion in the metadata document and used for $schemaversion binding validation.
	schemaVersion string
	// basePath is the configured base path for mounting the service at a custom path
	basePath   string
	basePathMu sync.RWMutex
}

// NewService creates a new OData service instance with database connection.
func NewService(db *gorm.DB) (*Service, error) {
	return NewServiceWithConfig(db, ServiceConfig{})
}

// NewServiceWithConfig creates a new OData service instance with additional configuration.
func NewServiceWithConfig(db *gorm.DB, cfg ServiceConfig) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("odata: database handle is required")
	}

	if cfg.MaxPageSize == math.MaxInt {
		return nil, fmt.Errorf("odata: MaxPageSize must leave room for one lookahead row")
	}
	if cfg.MaxPageSize <= 0 {
		cfg.MaxPageSize = DefaultMaxPageSize
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	// Some GORM operations run without a request context. Set a fallback on
	// a private session and preserve any shorter timeout set by the caller.
	if db.DefaultContextTimeout <= 0 || db.DefaultContextTimeout > cfg.RequestTimeout {
		db = db.Session(&gorm.Session{})
		db.DefaultContextTimeout = cfg.RequestTimeout
	} else {
		cfg.RequestTimeout = db.DefaultContextTimeout
	}

	entities := make(map[string]*metadata.EntityMetadata)
	handlersMap := make(map[string]*handlers.EntityHandler)
	logger := slog.Default()

	var (
		tracker *trackchanges.Tracker
		err     error
	)
	if cfg.PersistentChangeTracking {
		tracker, err = trackchanges.NewTrackerWithDB(db)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize persistent change tracker: %w", err)
		}
	} else {
		tracker, err = trackchanges.NewTracker()
		if err != nil {
			return nil, fmt.Errorf("failed to initialize change tracker: %w", err)
		}
	}

	// Initialize FTS manager for full-text search (SQLite and PostgreSQL)
	ftsManager := query.NewFTSManagerWithOptions(db, query.FTSOptions{Language: cfg.FTSLanguage})

	// Set defaults for security limits if not specified or negative
	maxInClauseSize := cfg.MaxInClauseSize
	if maxInClauseSize <= 0 {
		maxInClauseSize = DefaultMaxInClauseSize
	}
	maxExpandDepth := cfg.MaxExpandDepth
	if maxExpandDepth <= 0 {
		maxExpandDepth = DefaultMaxExpandDepth
	}
	maxBatchSize := cfg.MaxBatchSize
	if maxBatchSize <= 0 {
		maxBatchSize = DefaultMaxBatchSize
	}

	actionsMap := make(map[string][]*actions.ActionDefinition)
	functionsMap := make(map[string][]*actions.FunctionDefinition)

	s := &Service{
		db:                         db,
		store:                      gormstore.New(db),
		entities:                   entities,
		entityContainerAnnotations: metadata.NewAnnotationCollection(),
		handlers:                   handlersMap,
		actions:                    actionsMap,
		functions:                  functionsMap,
		metadataHandler:            handlers.NewMetadataHandlerWithOperations(entities, actionsMap, functionsMap),
		serviceDocumentHandler:     handlers.NewServiceDocumentHandler(entities, logger),
		namespace:                  DefaultNamespace,
		deltaTracker:               tracker,
		changeTrackingPersistent:   cfg.PersistentChangeTracking,
		logger:                     logger,
		ftsManager:                 ftsManager,
		keyGenerators:              make(map[string]KeyGenerator),
		maxInClauseSize:            maxInClauseSize,
		maxExpandDepth:             maxExpandDepth,
		maxBatchSize:               maxBatchSize,
		maxPageSize:                cfg.MaxPageSize,
	}
	s.metadataHandler.SetNamespace(DefaultNamespace)
	s.metadataHandler.SetPolicy(s.policy)
	s.metadataHandler.SetEntityContainerAnnotations(s.entityContainerAnnotations)
	s.serviceDocumentHandler.SetPolicy(s.policy)
	s.operationsHandler = operations.NewHandler(s.actions, s.functions, s.handlers, s.entities, s.namespace, logger)
	// Initialize batch handler with reference to service's internal handler (for changesets)
	s.batchHandler = handlers.NewBatchHandlerWithStore(s.store, handlersMap, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveHTTP(w, r, false)
	}), maxBatchSize)
	s.router = servrouter.NewRouter(
		func(name string) (servrouter.EntityHandler, bool) {
			handler, ok := s.handlers[name]
			if !ok {
				return nil, false
			}
			return handler, true
		},
		s.serviceDocumentHandler.HandleServiceDocument,
		s.metadataHandler.HandleMetadata,
		s.batchHandler.HandleBatch,
		s.actions,
		s.functions,
		s.operationsHandler.HandleActionOrFunction,
		logger,
	)
	s.batchHandler.SetChangesetActionHandler(s.router.TryChangesetAction)
	s.router.SetAsyncMonitor(s.asyncMonitorPrefix, s.asyncManager)
	s.router.SetNamespace(s.namespace)
	s.router.SetEntitySetNames(func() []string {
		names := make([]string, 0, len(s.handlers))
		for name := range s.handlers {
			names = append(names, name)
		}
		sort.Strings(names)
		return names
	})
	s.runtime = servruntime.New(s.router, logger)
	s.runtime.SetRequestTimeout(cfg.RequestTimeout)

	if err := s.RegisterKeyGenerator("uuid", func(context.Context) (interface{}, error) {
		uuid, err := generateUUIDBytes()
		if err != nil {
			return nil, err
		}
		return uuid, nil
	}); err != nil {
		return nil, fmt.Errorf("failed to register default key generator: %w", err)
	}

	return s, nil
}

func generateUUIDBytes() ([16]byte, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return [16]byte{}, err
	}

	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	return b, nil
}

// SetLogger sets a custom logger for the service.
// If logger is nil, slog.Default() is used.
//
// # Example
//
//	if err := service.SetLogger(slog.New(slog.NewJSONHandler(os.Stdout, nil))); err != nil {
//	    log.Fatal(err)
//	}
func (s *Service) SetLogger(logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	s.logger = logger
	s.router.SetLogger(logger)
	s.serviceDocumentHandler.SetLogger(logger)
	if s.operationsHandler != nil {
		s.operationsHandler.SetLogger(logger)
	}
	if s.runtime != nil {
		s.runtime.SetLogger(logger)
	}
	// Update logger for all existing handlers
	for _, handler := range s.handlers {
		handler.SetLogger(logger)
	}
	return nil
}

// ObservabilityConfig configures observability features (tracing, metrics) for the service.
// All providers are optional; when nil, the corresponding feature is disabled with zero overhead.
type ObservabilityConfig struct {
	// TracerProvider provides the OpenTelemetry tracer for distributed tracing.
	// If nil, tracing is disabled.
	TracerProvider trace.TracerProvider

	// MeterProvider provides the OpenTelemetry meter for metrics collection.
	// If nil, metrics collection is disabled.
	MeterProvider metric.MeterProvider

	// ServiceName identifies this service in telemetry data.
	// Defaults to "odata-service" if not specified.
	ServiceName string

	// ServiceVersion is reported in telemetry attributes.
	ServiceVersion string

	// EnableDetailedDBTracing enables per-query database spans.
	// This can generate significant trace data; disabled by default.
	EnableDetailedDBTracing bool

	// EnableServerTiming enables the Server-Timing HTTP response header.
	// When enabled, timing metrics are added to responses for debugging in browser dev tools.
	EnableServerTiming bool
}

// SetObservability configures OpenTelemetry-based observability for the service.
// This enables distributed tracing, metrics collection, and enhanced structured logging.
//
// When observability is configured:
//   - HTTP requests are automatically instrumented with traces and metrics
//   - Entity operations (CRUD) create spans with relevant attributes
//   - Database queries can optionally be traced (when EnableDetailedDBTracing is true)
//   - Batch operations and async jobs are instrumented
//   - Errors are recorded on spans and counted in metrics
//
// Example:
//
//	import (
//	    "go.opentelemetry.io/otel"
//	    "go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
//	    sdktrace "go.opentelemetry.io/otel/sdk/trace"
//	)
//
//	// Set up tracing
//	exporter, _ := otlptracehttp.New(ctx)
//	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exporter))
//	defer tp.Shutdown(ctx)
//
//	// Configure OData service
//	service, err := odata.NewService(db)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	service.SetObservability(odata.ObservabilityConfig{
//	    TracerProvider: tp,
//	    ServiceName:    "my-odata-api",
//	    ServiceVersion: "1.0.0",
//	})
func (s *Service) SetObservability(cfg ObservabilityConfig) error {
	opts := []observability.Option{}

	if cfg.TracerProvider != nil {
		opts = append(opts, observability.WithTracerProvider(cfg.TracerProvider))
	}
	if cfg.MeterProvider != nil {
		opts = append(opts, observability.WithMeterProvider(cfg.MeterProvider))
	}
	if cfg.ServiceName != "" {
		opts = append(opts, observability.WithServiceName(cfg.ServiceName))
	}
	if cfg.ServiceVersion != "" {
		opts = append(opts, observability.WithServiceVersion(cfg.ServiceVersion))
	}
	if s.logger != nil {
		opts = append(opts, observability.WithLogger(s.logger))
	}
	if cfg.EnableDetailedDBTracing {
		opts = append(opts, observability.WithDetailedDBTracing())
	}
	if cfg.EnableServerTiming {
		opts = append(opts, observability.WithServerTiming())
	}

	obsCfg := observability.NewConfig(opts...)
	if err := obsCfg.Initialize(); err != nil {
		return fmt.Errorf("failed to initialize observability: %w", err)
	}

	s.observability = obsCfg

	// Configure runtime with observability
	if s.runtime != nil {
		s.runtime.SetObservability(obsCfg)
	}

	// Configure handlers with observability
	for _, handler := range s.handlers {
		handler.SetObservability(obsCfg)
	}

	// Configure batch handler with observability
	if s.batchHandler != nil {
		s.batchHandler.SetObservability(obsCfg)
	}

	// Register GORM callbacks for detailed DB tracing if enabled
	if cfg.EnableDetailedDBTracing {
		if err := observability.RegisterGORMCallbacks(s.db, obsCfg); err != nil {
			return fmt.Errorf("failed to register GORM callbacks: %w", err)
		}
	}

	// Register GORM callbacks for server timing if enabled
	if cfg.EnableServerTiming {
		if err := observability.RegisterServerTimingCallbacks(s.db); err != nil {
			return fmt.Errorf("failed to register server timing callbacks: %w", err)
		}
	}

	if s.logger != nil {
		s.logger.Info("Observability configured",
			"tracing_enabled", cfg.TracerProvider != nil,
			"metrics_enabled", cfg.MeterProvider != nil,
			"server_timing_enabled", cfg.EnableServerTiming,
			"service_name", cfg.ServiceName,
		)
	}

	return nil
}

// ServerTimingMetric represents a Server-Timing metric that tracks the duration
// of an operation for the Server-Timing HTTP response header.
// Use StartServerTiming or StartServerTimingWithDesc to create metrics.
type ServerTimingMetric = observability.ServerTimingMetric

// StartServerTiming starts a Server-Timing metric with the given name.
// The metric tracks the duration until Stop() is called, and appears in
// the Server-Timing HTTP response header when EnableServerTiming is true.
//
// Returns a metric that should be stopped when the timed operation completes.
// If server timing is not enabled or the context doesn't contain timing info,
// returns a no-op metric that is safe to call Stop() on.
//
// Example:
//
//	func myHandler(ctx context.Context) {
//	    metric := odata.StartServerTiming(ctx, "db-query")
//	    defer metric.Stop()
//	    // perform database operation
//	}
func StartServerTiming(ctx context.Context, name string) *ServerTimingMetric {
	return observability.StartServerTiming(ctx, name)
}

// StartServerTimingWithDesc starts a Server-Timing metric with a name and description.
// The description provides additional context in browser developer tools.
//
// Returns a metric that should be stopped when the timed operation completes.
// If server timing is not enabled or the context doesn't contain timing info,
// returns a no-op metric that is safe to call Stop() on.
//
// Example:
//
//	func myHandler(ctx context.Context) {
//	    metric := odata.StartServerTimingWithDesc(ctx, "cache", "Cache lookup")
//	    defer metric.Stop()
//	    // perform cache operation
//	}
func StartServerTimingWithDesc(ctx context.Context, name, description string) *ServerTimingMetric {
	return observability.StartServerTimingWithDesc(ctx, name, description)
}

// AsyncConfig controls asynchronous request processing behaviour for a Service.
type AsyncConfig struct {
	// MonitorPathPrefix is the URL path prefix where async job monitors are exposed.
	MonitorPathPrefix string
	// DefaultRetryInterval configures the Retry-After header returned for pending jobs.
	DefaultRetryInterval time.Duration
	// MaxQueueSize limits concurrently executing async jobs. Nonpositive values use DefaultMaxQueueSize.
	MaxQueueSize int
	// JobRetention controls how long completed jobs are retained for polling clients.
	// A zero duration applies async.DefaultJobRetention unless DisableRetention is true.
	JobRetention time.Duration
	// DisableRetention disables automatic removal of completed jobs from the backing store.
	DisableRetention bool
}

// EnableAsyncProcessing configures asynchronous request handling for the service.
func (s *Service) EnableAsyncProcessing(cfg AsyncConfig) error {
	normalized := cfg
	if normalized.MaxQueueSize <= 0 {
		normalized.MaxQueueSize = DefaultMaxQueueSize
	}
	if normalized.MonitorPathPrefix == "" {
		normalized.MonitorPathPrefix = "/$async/jobs/"
	}
	if !strings.HasPrefix(normalized.MonitorPathPrefix, "/") {
		normalized.MonitorPathPrefix = "/" + normalized.MonitorPathPrefix
	}
	if !strings.HasSuffix(normalized.MonitorPathPrefix, "/") {
		normalized.MonitorPathPrefix += "/"
	}

	if s.asyncManager != nil {
		s.asyncManager.Close()
		s.asyncManager = nil
	}

	if s.runtime != nil {
		s.runtime.ConfigureAsync(nil, nil, "", 0)
	}

	managerOptions := make([]async.ManagerOption, 0, 1)
	if normalized.DisableRetention {
		managerOptions = append(managerOptions, async.WithRetentionDisabled())
	}

	mgr, err := async.NewManager(s.db, normalized.JobRetention, managerOptions...)
	if err != nil {
		return fmt.Errorf("failed to configure async processing: %w", err)
	}

	s.asyncManager = mgr
	s.asyncMonitorPrefix = normalized.MonitorPathPrefix
	cfgCopy := normalized
	s.asyncConfig = &cfgCopy

	if s.router != nil {
		s.router.SetAsyncMonitor(s.asyncMonitorPrefix, s.asyncManager)
	}

	s.asyncQueue = make(chan struct{}, normalized.MaxQueueSize)

	if s.runtime != nil {
		s.runtime.ConfigureAsync(s.asyncManager, s.asyncQueue, s.asyncMonitorPrefix, s.asyncConfig.DefaultRetryInterval)
	}

	return nil
}

// WaitForAsyncJobs waits for the asynchronous jobs known to the service when
// the call begins. It does nothing when async processing is disabled. To
// drain the service for maintenance, stop admitting new requests first.
// Call this outside an asynchronous job, which would wait for itself.
func (s *Service) WaitForAsyncJobs() {
	if s.asyncManager != nil {
		s.asyncManager.WaitForActiveJobs()
	}
}

// AsyncMonitorPrefix returns the configured monitor path prefix.
func (s *Service) AsyncMonitorPrefix() string {
	return s.asyncMonitorPrefix
}

// SetPreRequestHook registers a hook that is called before each request is processed.
// The hook is called for all requests including batch sub-requests (both changeset and
// non-changeset operations), providing a unified mechanism for request preprocessing.
//
// Pass nil to clear the hook.
//
// This is the recommended way to implement authentication and context enrichment that
// works consistently for both single requests and batch operations. This hook is
// automatically invoked for batch sub-requests without any additional configuration.
//
// # Return Values
//
// The hook can return:
//   - (nil, nil): Request proceeds with the original context
//   - (ctx, nil): Request proceeds with the returned context
//   - (_, err): Request is aborted with HTTP 403 Forbidden
//
// # Use Cases
//
//   - Loading user information from JWT tokens into request context
//   - Validating API keys and setting tenant context
//   - Request logging and auditing
//   - Setting request-scoped values for downstream handlers
//
// # Example - Loading user from JWT
//
//	err := service.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
//	    token := r.Header.Get("Authorization")
//	    if token == "" {
//	        return nil, errors.New("authentication required")
//	    }
//	    user, err := validateAndParseToken(token)
//	    if err != nil {
//	        return nil, errors.New("authentication failed")
//	    }
//	    return context.WithValue(r.Context(), userContextKey, user), nil
//	})
func (s *Service) SetPreRequestHook(hook PreRequestHook) error {
	s.preRequestHook = hook
	if s.batchHandler != nil {
		// Wrap the hook for the batch handler. The wrapper reads s.preRequestHook on each
		// call so that subsequent calls to SetPreRequestHook are honored for batch requests.
		s.batchHandler.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
			if s.preRequestHook == nil {
				return nil, nil
			}
			return s.preRequestHook(r)
		})
	}
	return nil
}

// Close releases resources held by the service, including background managers.
// It is safe to call multiple times; subsequent calls have no effect.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}

	if s.asyncManager != nil {
		s.asyncManager.Close()
	}

	if s.router != nil {
		s.router.SetAsyncMonitor("", nil)
	}

	s.asyncManager = nil
	s.asyncConfig = nil
	s.asyncQueue = nil
	s.asyncMonitorPrefix = ""

	return nil
}

// RegisterKeyGenerator registers a key generator function under the provided name.
// Existing generators with the same name will be replaced.
func (s *Service) RegisterKeyGenerator(name string, generator KeyGenerator) error {
	trimmed := strings.ToLower(strings.TrimSpace(name))
	if trimmed == "" {
		return fmt.Errorf("key generator name cannot be empty")
	}
	if generator == nil {
		return fmt.Errorf("key generator '%s' cannot be nil", trimmed)
	}

	s.keyGeneratorsMu.Lock()
	if s.keyGenerators == nil {
		s.keyGenerators = make(map[string]KeyGenerator)
	}
	s.keyGenerators[trimmed] = generator
	s.keyGeneratorsMu.Unlock()

	metadata.RegisterKeyGeneratorName(trimmed)
	return nil
}

func (s *Service) resolveKeyGenerator(name string) (KeyGenerator, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(name))
	s.keyGeneratorsMu.RLock()
	defer s.keyGeneratorsMu.RUnlock()
	generator, ok := s.keyGenerators[trimmed]
	return generator, ok
}

// RegisterEntity registers an entity type with the OData service.
//
// Optionally pass an EntityCacheConfig to enable per-entity caching at
// registration time. When omitted, caching defaults to CacheLevelNone.
func (s *Service) RegisterEntity(entity interface{}, cacheConfigs ...EntityCacheConfig) error {
	if len(cacheConfigs) > 1 {
		return fmt.Errorf("expected at most one cache configuration, got %d", len(cacheConfigs))
	}

	cacheCfg := EntityCacheConfig{Level: CacheLevelNone}
	if len(cacheConfigs) == 1 {
		cacheCfg = cacheConfigs[0]
	}

	// Analyze the entity structure
	entityMetadata, err := metadata.AnalyzeEntity(entity)
	if err != nil {
		return fmt.Errorf("failed to analyze entity: %w", err)
	}
	if err := validateLegacyReadHooks(entityMetadata.EntityType); err != nil {
		return err
	}

	if _, exists := s.entities[entityMetadata.EntitySetName]; exists {
		return fmt.Errorf("entity set '%s' is already registered", entityMetadata.EntitySetName)
	}
	if _, exists := s.handlers[entityMetadata.EntitySetName]; exists {
		return fmt.Errorf("entity handler for '%s' is already registered", entityMetadata.EntitySetName)
	}

	// Store the metadata
	s.entities[entityMetadata.EntitySetName] = entityMetadata
	// Set the entities registry for the newly registered entity metadata
	entityMetadata.SetEntitiesRegistry(s.entities)
	// Add the new entity to the navigation target index of all existing entities
	for _, meta := range s.entities {
		if meta != entityMetadata {
			meta.AddEntityToRegistry(entityMetadata)
		}
	}

	// Create and store the handler
	handler := handlers.NewEntityHandlerWithStore(s.store, entityMetadata, s.logger)
	handler.SetNamespace(s.namespace)
	handler.SetEntitiesMetadata(s.entities)
	handler.SetEntityHandlers(s.handlers)
	handler.SetDeltaTracker(s.deltaTracker)
	handler.SetFTSManager(s.ftsManager)
	handler.SetPolicy(s.policy)
	handler.SetKeyGeneratorResolver(func(name string) (func(context.Context) (interface{}, error), bool) {
		generator, ok := s.resolveKeyGenerator(name)
		if !ok {
			return nil, false
		}
		return generator, true
	})
	// Set service-level default max top if configured
	if s.defaultMaxTop != nil {
		handler.SetDefaultMaxTop(s.defaultMaxTop)
	}
	// Set observability configuration if enabled
	if s.observability != nil {
		handler.SetObservability(s.observability)
	}
	// Set geospatial enabled flag
	handler.SetGeospatialEnabled(atomic.LoadInt32(&s.geospatialEnabled) == 1)
	// Set security limits
	handler.SetMaxInClauseSize(s.maxInClauseSize)
	handler.SetMaxExpandDepth(s.maxExpandDepth)
	handler.SetMaxPageSize(s.maxPageSize)
	// Propagate schema version if already configured
	if s.schemaVersion != "" {
		handler.SetSchemaVersion(s.schemaVersion)
	}
	s.handlers[entityMetadata.EntitySetName] = handler

	if err := s.configureEntityCache(entityMetadata, handler, cacheCfg); err != nil {
		return err
	}

	// The set of exposed entity sets changed; drop the cached service document.
	s.serviceDocumentHandler.ClearCache()

	s.logger.Debug("Registered entity",
		"entity", entityMetadata.EntityName,
		"entitySet", entityMetadata.EntitySetName)
	return nil
}

// EnableChangeTracking enables OData change tracking for the specified entity set.
// When enabled, the service will issue delta tokens and record entity changes.
func (s *Service) EnableChangeTracking(entitySetName string) error {
	handler, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	if handler == nil {
		return fmt.Errorf("entity handler for '%s' is not initialized", entitySetName)
	}

	if err := handler.EnableChangeTracking(); err != nil {
		return err
	}

	return nil
}

func (s *Service) configureEntityCache(entityMeta *metadata.EntityMetadata, handler *handlers.EntityHandler, cfg EntityCacheConfig) error {
	if entityMeta == nil {
		return fmt.Errorf("entity metadata is nil")
	}

	switch cfg.Level {
	case CacheLevelNone:
		return nil
	case CacheLevelFull:
		// continue below
	default:
		return fmt.Errorf("unsupported cache level %d", cfg.Level)
	}

	if handler == nil {
		return fmt.Errorf("entity handler for '%s' is not initialized", entityMeta.EntitySetName)
	}

	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}

	entityCache, err := cache.New(entityMeta.EntityType, ttl, handlers.EntityCacheKeyFunc(entityMeta), handlers.EntityCacheNormalizeFunc(entityMeta))
	if err != nil {
		return fmt.Errorf("failed to create entity cache for '%s': %w", entityMeta.EntitySetName, err)
	}

	handler.SetEntityCache(entityCache)
	s.logger.Debug("Enabled entity caching",
		"entitySet", entityMeta.EntitySetName,
		"level", "full",
		"ttl", ttl)
	return nil
}

// RegisterSingleton registers a singleton type with the OData service.
// Singletons are single instances of an entity type that can be accessed directly by name.
// For example, RegisterSingleton(&MyCompany{}, "Company") allows access via /Company instead of /Companies(1)
func (s *Service) RegisterSingleton(entity interface{}, singletonName string) error {
	// Analyze the singleton structure
	singletonMetadata, err := metadata.AnalyzeSingleton(entity, singletonName)
	if err != nil {
		return fmt.Errorf("failed to analyze singleton: %w", err)
	}
	if err := validateLegacyReadHooks(singletonMetadata.EntityType); err != nil {
		return err
	}

	if _, exists := s.entities[singletonName]; exists {
		return fmt.Errorf("singleton '%s' is already registered", singletonName)
	}
	if _, exists := s.handlers[singletonName]; exists {
		return fmt.Errorf("singleton handler for '%s' is already registered", singletonName)
	}

	// Store the metadata using singleton name as key
	s.entities[singletonName] = singletonMetadata
	// Set the entities registry for the newly registered singleton
	singletonMetadata.SetEntitiesRegistry(s.entities)
	// Add the new singleton to the navigation target index of all existing entities
	for _, meta := range s.entities {
		if meta != singletonMetadata {
			meta.AddEntityToRegistry(singletonMetadata)
		}
	}

	// Create and store the handler (same handler type works for both entities and singletons)
	handler := handlers.NewEntityHandlerWithStore(s.store, singletonMetadata, s.logger)
	handler.SetNamespace(s.namespace)
	handler.SetEntitiesMetadata(s.entities)
	handler.SetEntityHandlers(s.handlers)
	handler.SetFTSManager(s.ftsManager)
	handler.SetPolicy(s.policy)
	handler.SetKeyGeneratorResolver(func(name string) (func(context.Context) (interface{}, error), bool) {
		generator, ok := s.resolveKeyGenerator(name)
		if !ok {
			return nil, false
		}
		return generator, true
	})
	// Set service-level default max top if configured
	if s.defaultMaxTop != nil {
		handler.SetDefaultMaxTop(s.defaultMaxTop)
	}
	// Set observability configuration if enabled
	if s.observability != nil {
		handler.SetObservability(s.observability)
	}
	// Set geospatial enabled flag
	handler.SetGeospatialEnabled(atomic.LoadInt32(&s.geospatialEnabled) == 1)
	// Set security limits
	handler.SetMaxInClauseSize(s.maxInClauseSize)
	handler.SetMaxExpandDepth(s.maxExpandDepth)
	handler.SetMaxPageSize(s.maxPageSize)
	// Propagate schema version if already configured
	if s.schemaVersion != "" {
		handler.SetSchemaVersion(s.schemaVersion)
	}
	s.handlers[singletonName] = handler

	// The set of exposed singletons changed; drop the cached service document.
	s.serviceDocumentHandler.ClearCache()

	s.logger.Debug("Registered singleton",
		"entity", singletonMetadata.EntityName,
		"singleton", singletonName)
	return nil
}

// RegisterVirtualEntity registers a virtual entity type with the OData service.
// Virtual entities have no database backing store and require overwrite handlers for all operations.
// Operations without overwrite handlers will return HTTP 405 Method Not Allowed.
//
// Virtual entities are useful for:
//   - Exposing data from external APIs or services
//   - Creating computed or aggregated views
//   - Implementing custom business logic without database persistence
//
// Example:
//
//	type ExternalProduct struct {
//	    ID   int    `json:"id" odata:"key"`
//	    Name string `json:"name"`
//	}
//
//	service.RegisterVirtualEntity(&ExternalProduct{})
//	service.SetEntityOverwrite("ExternalProducts", &EntityOverwrite{
//	    GetCollection: func(ctx *OverwriteContext) (*CollectionResult, error) {
//	        // Fetch from external API
//	        products := fetchFromExternalAPI()
//	        return &CollectionResult{Items: products}, nil
//	    },
//	    GetEntity: func(ctx *OverwriteContext) (interface{}, error) {
//	        // Fetch single entity from external API
//	        return fetchFromExternalAPI(ctx.EntityKey)
//	    },
//	})
func (s *Service) RegisterVirtualEntity(entity interface{}) error {
	// Analyze the entity structure
	entityMetadata, err := metadata.AnalyzeVirtualEntity(entity)
	if err != nil {
		return fmt.Errorf("failed to analyze virtual entity: %w", err)
	}
	if err := validateLegacyReadHooks(entityMetadata.EntityType); err != nil {
		return err
	}

	if _, exists := s.entities[entityMetadata.EntitySetName]; exists {
		return fmt.Errorf("entity set '%s' is already registered", entityMetadata.EntitySetName)
	}
	if _, exists := s.handlers[entityMetadata.EntitySetName]; exists {
		return fmt.Errorf("entity handler for '%s' is already registered", entityMetadata.EntitySetName)
	}

	// Store the metadata
	s.entities[entityMetadata.EntitySetName] = entityMetadata
	// Set the entities registry for the newly registered virtual entity
	entityMetadata.SetEntitiesRegistry(s.entities)
	// Add the new virtual entity to the navigation target index of all existing entities
	for _, meta := range s.entities {
		if meta != entityMetadata {
			meta.AddEntityToRegistry(entityMetadata)
		}
	}

	// Create and store the handler (no database operations will be performed)
	handler := handlers.NewEntityHandlerWithStore(s.store, entityMetadata, s.logger)
	handler.SetNamespace(s.namespace)
	handler.SetEntitiesMetadata(s.entities)
	handler.SetEntityHandlers(s.handlers)
	handler.SetFTSManager(s.ftsManager)
	handler.SetPolicy(s.policy)
	handler.SetKeyGeneratorResolver(func(name string) (func(context.Context) (interface{}, error), bool) {
		generator, ok := s.resolveKeyGenerator(name)
		if !ok {
			return nil, false
		}
		return generator, true
	})
	// Set service-level default max top if configured
	if s.defaultMaxTop != nil {
		handler.SetDefaultMaxTop(s.defaultMaxTop)
	}
	// Set observability configuration if enabled
	if s.observability != nil {
		handler.SetObservability(s.observability)
	}
	// Set geospatial enabled flag
	handler.SetGeospatialEnabled(atomic.LoadInt32(&s.geospatialEnabled) == 1)
	// Set security limits
	handler.SetMaxInClauseSize(s.maxInClauseSize)
	handler.SetMaxExpandDepth(s.maxExpandDepth)
	handler.SetMaxPageSize(s.maxPageSize)
	// Propagate schema version if already configured
	if s.schemaVersion != "" {
		handler.SetSchemaVersion(s.schemaVersion)
	}
	s.handlers[entityMetadata.EntitySetName] = handler

	// The set of exposed entity sets changed; drop the cached service document.
	s.serviceDocumentHandler.ClearCache()

	s.logger.Debug("Registered virtual entity",
		"entity", entityMetadata.EntityName,
		"entitySet", entityMetadata.EntitySetName)
	return nil
}

// RegisterDynamicEntity registers a primitive, map-backed entity type at runtime.
// Registration is intended to happen during service setup, before requests are served.
func (s *Service) RegisterDynamicEntity(definition EntityDefinition, overwrite *EntityOverwrite) error {
	entityMetadata, err := metadata.AnalyzeEntityDefinition(definition)
	if err != nil {
		return fmt.Errorf("failed to analyze dynamic entity: %w", err)
	}

	if _, exists := s.entities[entityMetadata.EntitySetName]; exists {
		return fmt.Errorf("entity set '%s' is already registered", entityMetadata.EntitySetName)
	}
	if _, exists := s.handlers[entityMetadata.EntitySetName]; exists {
		return fmt.Errorf("entity handler for '%s' is already registered", entityMetadata.EntitySetName)
	}
	if err := validateDynamicEntityOverwrite(entityMetadata, overwrite); err != nil {
		return err
	}

	handler := handlers.NewEntityHandlerWithStore(s.store, entityMetadata, s.logger)
	handler.SetNamespace(s.namespace)
	handler.SetEntitiesMetadata(s.entities)
	handler.SetEntityHandlers(s.handlers)
	handler.SetFTSManager(s.ftsManager)
	handler.SetPolicy(s.policy)
	handler.SetKeyGeneratorResolver(func(name string) (func(context.Context) (interface{}, error), bool) {
		generator, ok := s.resolveKeyGenerator(name)
		if !ok {
			return nil, false
		}
		return generator, true
	})
	if s.defaultMaxTop != nil {
		handler.SetDefaultMaxTop(s.defaultMaxTop)
	}
	if s.observability != nil {
		handler.SetObservability(s.observability)
	}
	handler.SetGeospatialEnabled(atomic.LoadInt32(&s.geospatialEnabled) == 1)
	handler.SetMaxInClauseSize(s.maxInClauseSize)
	handler.SetMaxExpandDepth(s.maxExpandDepth)
	handler.SetMaxPageSize(s.maxPageSize)
	if s.schemaVersion != "" {
		handler.SetSchemaVersion(s.schemaVersion)
	}
	handler.SetOverwrite(overwrite)

	s.entities[entityMetadata.EntitySetName] = entityMetadata
	entityMetadata.SetEntitiesRegistry(s.entities)
	for _, registeredMetadata := range s.entities {
		if registeredMetadata != entityMetadata {
			registeredMetadata.AddEntityToRegistry(entityMetadata)
		}
	}
	s.handlers[entityMetadata.EntitySetName] = handler
	s.metadataHandler.ClearCache()
	s.serviceDocumentHandler.ClearCache()

	s.logger.Debug("Registered dynamic entity",
		"entity", entityMetadata.EntityName,
		"entitySet", entityMetadata.EntitySetName)
	return nil
}

func validateDynamicEntityOverwrite(entityMetadata *metadata.EntityMetadata, overwrite *EntityOverwrite) error {
	if overwrite == nil {
		return fmt.Errorf("dynamic entity '%s' requires overwrite handlers", entityMetadata.EntitySetName)
	}

	require := func(method, handlerName string, handlerPresent bool) error {
		if entityMetadata.DisabledMethods[method] || handlerPresent {
			return nil
		}
		return fmt.Errorf("dynamic entity '%s' requires %s when %s is enabled", entityMetadata.EntitySetName, handlerName, method)
	}

	if err := require(http.MethodGet, "GetCollection", overwrite.GetCollection != nil); err != nil {
		return err
	}
	if err := require(http.MethodGet, "GetEntity", overwrite.GetEntity != nil); err != nil {
		return err
	}
	if err := require(http.MethodGet, "GetCount", overwrite.GetCount != nil); err != nil {
		return err
	}
	if err := require(http.MethodPost, "Create", overwrite.Create != nil); err != nil {
		return err
	}
	if err := require(http.MethodPatch, "Update", overwrite.Update != nil); err != nil {
		return err
	}
	if err := require(http.MethodPut, "Update", overwrite.Update != nil); err != nil {
		return err
	}
	if err := require(http.MethodDelete, "Delete", overwrite.Delete != nil); err != nil {
		return err
	}

	return nil
}

// Types for registering custom OData actions and functions.
//
// The following types are re-exported from internal/actions package to provide a public API
// for defining and registering custom operations. See RegisterAction and RegisterFunction
// methods for usage examples, or refer to documentation/actions-and-functions.md for
// comprehensive guides.
type (
	// ParameterDefinition describes a single parameter for an action or function.
	// Use reflect.TypeOf to specify the expected Go type for the parameter.
	// See the full documentation on this type for field descriptions and examples.
	ParameterDefinition = actions.ParameterDefinition

	// ActionDefinition defines an OData action that can modify data (invoked with POST).
	// Actions can be bound to entities or unbound (service-level).
	// See the full documentation on this type for field descriptions and examples.
	ActionDefinition = actions.ActionDefinition

	// FunctionDefinition defines an OData function that computes values (invoked with GET).
	// Functions must be side-effect-free and can be bound to entities or unbound.
	// See the full documentation on this type for field descriptions and examples.
	FunctionDefinition = actions.FunctionDefinition

	// ActionHandler is the function signature for implementing action logic.
	// Return an error to abort the action; return nil after writing the HTTP response.
	// See the full documentation on this type for parameter descriptions and examples.
	ActionHandler = actions.ActionHandler

	// FunctionHandler is the function signature for implementing function logic.
	// Return the computed value and nil error on success; return nil and error on failure.
	// See the full documentation on this type for parameter descriptions and examples.
	FunctionHandler = actions.FunctionHandler

	// OverwriteContext provides context information for overwrite handlers.
	// It contains the parsed OData query options and entity key (for single entity operations).
	OverwriteContext = handlers.OverwriteContext

	// CollectionResult represents the result from a GetCollection overwrite handler.
	CollectionResult = handlers.CollectionResult

	// GetCollectionHandler is the function signature for overwriting the GetCollection operation.
	// It receives the overwrite context and should return the collection result or an error.
	GetCollectionHandler = handlers.GetCollectionHandler

	// GetEntityHandler is the function signature for overwriting the GetEntity operation.
	// It receives the overwrite context (including EntityKey) and should return the entity or an error.
	GetEntityHandler = handlers.GetEntityHandler

	// CreateHandler is the function signature for overwriting the Create operation.
	// It receives the overwrite context and the parsed entity data, and should return the created entity or an error.
	CreateHandler = handlers.CreateHandler

	// UpdateHandler is the function signature for overwriting the Update operation.
	// It receives the overwrite context (including EntityKey), update data, and whether it's a full replacement (PUT).
	// It should return the updated entity or an error.
	UpdateHandler = handlers.UpdateHandler

	// DeleteHandler is the function signature for overwriting the Delete operation.
	// It receives the overwrite context (including EntityKey) and should return an error if deletion fails.
	DeleteHandler = handlers.DeleteHandler

	// GetCountHandler is the function signature for overwriting the GetCount operation.
	// It receives the overwrite context and should return the count or an error.
	GetCountHandler = handlers.GetCountHandler

	// EntityOverwrite contains all overwrite handlers for an entity set.
	// Any handler that is nil will use the default GORM-based implementation.
	EntityOverwrite = handlers.EntityOverwrite

	// Annotation represents an OData vocabulary annotation.
	// Annotations can be attached to entity types, properties, navigation properties,
	// entity sets, singletons, and entity containers.
	Annotation = metadata.Annotation

	// AnnotationCollection holds a collection of annotations for a target.
	AnnotationCollection = metadata.AnnotationCollection
)

// RegisterAction registers a custom OData action with the service.
//
// Actions are operations that modify data and are invoked via HTTP POST. They can be bound to
// specific entities or unbound (accessible at the service root).
//
// # Required Fields
//
//   - Name: The action name (e.g., "ApplyDiscount")
//   - Handler: The function implementing the action logic (see ActionHandler)
//
// # Bound vs Unbound Actions
//
// Bound actions (IsBound = true):
//   - Must specify EntitySet (e.g., "Products")
//   - Invoked on entity instances: POST /Products(1)/ApplyDiscount
//   - The ctx parameter in the handler contains the entity instance
//   - EntitySet must match a registered entity set
//
// Unbound actions (IsBound = false):
//   - Invoked at service root: POST /ResetAllPrices
//   - The ctx parameter in the handler is nil
//
// # Parameters
//
// Parameters can be defined in two ways:
//
//  1. Explicitly using Parameters field:
//     Parameters: []ParameterDefinition{
//         {Name: "percentage", Type: reflect.TypeOf(float64(0)), Required: true},
//     }
//
//  2. Automatically via ParameterStructType field:
//     ParameterStructType: reflect.TypeOf(MyParamsStruct{})
//     The framework derives parameters from struct fields
//
// Parameters are passed in the JSON request body for actions.
//
// # Return Values
//
//   - Set ReturnType to nil for actions that return no value (should return HTTP 204 No Content)
//   - Set ReturnType to reflect.TypeOf(MyType{}) for actions that return values
//
// # Error Handling
//
// Return an error to abort the action and send an error response to the client.
// The handler must write the HTTP response (status, headers, body) before returning nil.
//
// # Example - Bound Action with Return Value
//
//	err := service.RegisterAction(ActionDefinition{
//	    Name:      "ApplyDiscount",
//	    IsBound:   true,
//	    EntitySet: "Products",
//	    Parameters: []ParameterDefinition{
//	        {Name: "percentage", Type: reflect.TypeOf(float64(0)), Required: true},
//	    },
//	    ReturnType: reflect.TypeOf(Product{}),
//	    Handler: func(w http.ResponseWriter, r *http.Request, ctx interface{}, params map[string]interface{}) error {
//	        product := ctx.(*Product)
//	        percentage := params["percentage"].(float64)
//	        product.Price = product.Price * (1 - percentage/100)
//	        if err := db.Save(product).Error; err != nil {
//	            return err
//	        }
//	        w.Header().Set("Content-Type", "application/json;odata.metadata=minimal")
//	        w.WriteHeader(http.StatusOK)
//	        response := map[string]interface{}{
//	            "@odata.context": "$metadata#Products/$entity",
//	            "value":          product,
//	        }
//	        return json.NewEncoder(w).Encode(response)
//	    },
//	})
//
// Invoke: POST /Products(1)/ApplyDiscount with body {"percentage": 10}
//
// # Example - Unbound Action with No Return Value
//
//	err := service.RegisterAction(ActionDefinition{
//	    Name:       "ResetAllPrices",
//	    IsBound:    false,
//	    Parameters: []ParameterDefinition{},
//	    ReturnType: nil,
//	    Handler: func(w http.ResponseWriter, r *http.Request, ctx interface{}, params map[string]interface{}) error {
//	        if err := db.Model(&Product{}).Update("Price", 0).Error; err != nil {
//	            return err
//	        }
//	        w.WriteHeader(http.StatusNoContent)
//	        return nil
//	    },
//	})
//
// Invoke: POST /ResetAllPrices
//
// # Overloading
//
// Multiple actions with the same name but different parameter signatures can be registered
// (action overloading). The framework selects the appropriate overload based on the
// parameters provided in the request.
//
// See documentation/actions-and-functions.md for comprehensive examples and best practices.

func (s *Service) RegisterAction(action actions.ActionDefinition) error {
	return s.registerAction(action, false)
}

// TransactionalActionHandler receives the active database session in addition to
// the usual action inputs. Inside a changeset, db is the shared transaction.
type TransactionalActionHandler func(w http.ResponseWriter, r *http.Request, binding any, params map[string]any, db *gorm.DB) error

// RegisterTransactionalAction opts an action into changesets. Leave action.Handler
// unset and perform all transactional database work through the supplied db.
// Inside a changeset, do not commit, roll back, or retain db; go-odata owns its
// lifetime. Outside a changeset, db is the normal request-scoped service session.
func (s *Service) RegisterTransactionalAction(action ActionDefinition, handler TransactionalActionHandler) error {
	if handler == nil || action.Handler != nil {
		return fmt.Errorf("provide only a transactional action handler")
	}
	action.Handler = func(w http.ResponseWriter, r *http.Request, binding any, params map[string]any) error {
		db, ok := handlers.TransactionFromContext(r.Context())
		if !ok {
			db = s.db
		}
		return handler(w, r, binding, params, db.WithContext(r.Context()))
	}
	return s.registerAction(action, true)
}

func (s *Service) registerAction(action actions.ActionDefinition, transactional bool) error {
	if action.Name == "" {
		return fmt.Errorf("action name cannot be empty")
	}
	if action.Handler == nil {
		return fmt.Errorf("action handler cannot be nil")
	}
	if action.ParameterStructType != nil {
		derived, err := actions.ParameterDefinitionsFromStruct(action.ParameterStructType)
		if err != nil {
			return fmt.Errorf("invalid parameter struct for action '%s': %w", action.Name, err)
		}
		if len(action.Parameters) == 0 {
			action.Parameters = derived
		} else if !parameterDefinitionsCompatible(action.Parameters, derived) {
			return fmt.Errorf("parameter definitions do not match struct type for action '%s'", action.Name)
		}
	}
	if action.IsBound && action.EntitySet == "" {
		return fmt.Errorf("bound action must specify entity set")
	}
	if action.IsBound {
		// Verify entity set exists
		if _, exists := s.entities[action.EntitySet]; !exists {
			return fmt.Errorf("entity set '%s' not found", action.EntitySet)
		}
	}

	// Check for duplicate overloads (same name, binding, entity set, and parameters)
	existingActions := s.actions[action.Name]
	for _, existing := range existingActions {
		if actions.ActionSignaturesMatch(existing, &action) {
			return fmt.Errorf("action '%s' with this signature is already registered", action.Name)
		}
	}

	// Add to the list of overloads
	s.actions[action.Name] = append(s.actions[action.Name], &action)
	if transactional {
		s.operationsHandler.AllowChangesetAction(&action)
	}
	s.logger.Debug("Registered action",
		"name", action.Name,
		"bound", action.IsBound,
		"entitySet", action.EntitySet,
		"parameters", len(action.Parameters))
	return nil
}

// RegisterFunction registers a custom OData function with the service.
//
// Functions are side-effect-free operations that compute and return values. They are invoked via
// HTTP GET and must not modify data. Functions can be bound to specific entities or unbound
// (accessible at the service root).
//
// # Required Fields
//
//   - Name: The function name (e.g., "GetTotalPrice")
//   - Handler: The function implementing the logic (see FunctionHandler)
//   - ReturnType: The Go type of the return value (e.g., reflect.TypeOf(float64(0)))
//
// # Bound vs Unbound Functions
//
// Bound functions (IsBound = true):
//   - Must specify EntitySet (e.g., "Products")
//   - Invoked on entity instances: GET /Products(1)/GetTotalPrice(taxRate=0.08)
//   - The ctx parameter in the handler contains the entity instance
//   - EntitySet must match a registered entity set
//
// Unbound functions (IsBound = false):
//   - Invoked at service root: GET /GetTopProducts(count=10)
//   - The ctx parameter in the handler is nil
//
// # Parameters
//
// Parameters can be defined in two ways:
//
//  1. Explicitly using Parameters field:
//     Parameters: []ParameterDefinition{
//     {Name: "taxRate", Type: reflect.TypeOf(float64(0)), Required: true},
//     }
//
//  2. Automatically via ParameterStructType field:
//     ParameterStructType: reflect.TypeOf(MyParamsStruct{})
//     The framework derives parameters from struct fields
//
// Parameters are passed in the URL query string or using OData function call syntax:
//   - Query string: GET /GetTopProducts?count=10
//   - Function call: GET /GetTopProducts(count=10)
//
// # Return Values
//
// Functions must always return a value. The ReturnType field is required and specifies
// the Go type of the return value:
//   - Primitive types: reflect.TypeOf(float64(0)), reflect.TypeOf(""), etc.
//   - Complex types: reflect.TypeOf(Product{})
//   - Collections: reflect.TypeOf([]Product{})
//
// The framework automatically serializes the return value to JSON with appropriate OData annotations.
//
// # Error Handling
//
// Return (nil, error) to abort the function and send an error response to the client.
// Return (value, nil) on success. The framework handles response formatting automatically.
//
// # Example - Bound Function
//
//	err := service.RegisterFunction(FunctionDefinition{
//	    Name:      "GetTotalPrice",
//	    IsBound:   true,
//	    EntitySet: "Products",
//	    Parameters: []ParameterDefinition{
//	        {Name: "taxRate", Type: reflect.TypeOf(float64(0)), Required: true},
//	    },
//	    ReturnType: reflect.TypeOf(float64(0)),
//	    Handler: func(w http.ResponseWriter, r *http.Request, ctx interface{}, params map[string]interface{}) (interface{}, error) {
//	        product := ctx.(*Product)
//	        taxRate := params["taxRate"].(float64)
//	        totalPrice := product.Price * (1 + taxRate)
//	        return totalPrice, nil
//	    },
//	})
//
// Invoke: GET /Products(1)/GetTotalPrice(taxRate=0.08)
//
// Response:
//
//	{
//	  "@odata.context": "$metadata#Edm.Double",
//	  "value": 1079.99
//	}
//
// # Example - Unbound Function Returning Collection
//
//	err := service.RegisterFunction(FunctionDefinition{
//	    Name:    "GetTopProducts",
//	    IsBound: false,
//	    Parameters: []ParameterDefinition{
//	        {Name: "count", Type: reflect.TypeOf(int64(0)), Required: true},
//	    },
//	    ReturnType: reflect.TypeOf([]Product{}),
//	    Handler: func(w http.ResponseWriter, r *http.Request, ctx interface{}, params map[string]interface{}) (interface{}, error) {
//	        count := params["count"].(int64)
//	        var products []Product
//	        if err := db.Order("price DESC").Limit(int(count)).Find(&products).Error; err != nil {
//	            return nil, err
//	        }
//	        return products, nil
//	    },
//	})
//
// Invoke: GET /GetTopProducts(count=10)
//
// Response:
//
//	{
//	  "@odata.context": "$metadata#Products",
//	  "value": [
//	    {"ID": 1, "Name": "Laptop", "Price": 999.99},
//	    ...
//	  ]
//	}
//
// # Overloading
//
// Multiple functions with the same name but different parameter signatures can be registered
// (function overloading). The framework selects the appropriate overload based on the
// parameters provided in the request.
//
// See documentation/actions-and-functions.md for comprehensive examples and best practices.
func (s *Service) RegisterFunction(function actions.FunctionDefinition) error {
	if function.Name == "" {
		return fmt.Errorf("function name cannot be empty")
	}
	if function.Handler == nil {
		return fmt.Errorf("function handler cannot be nil")
	}
	if function.ReturnType == nil {
		return fmt.Errorf("function must have a return type")
	}
	if function.ParameterStructType != nil {
		derived, err := actions.ParameterDefinitionsFromStruct(function.ParameterStructType)
		if err != nil {
			return fmt.Errorf("invalid parameter struct for function '%s': %w", function.Name, err)
		}
		if len(function.Parameters) == 0 {
			function.Parameters = derived
		} else if !parameterDefinitionsCompatible(function.Parameters, derived) {
			return fmt.Errorf("parameter definitions do not match struct type for function '%s'", function.Name)
		}
	}
	if function.IsBound && function.EntitySet == "" {
		return fmt.Errorf("bound function must specify entity set")
	}
	if function.IsBound {
		// Verify entity set exists
		if _, exists := s.entities[function.EntitySet]; !exists {
			return fmt.Errorf("entity set '%s' not found", function.EntitySet)
		}
	}

	// Check for duplicate overloads (same name, binding, entity set, and parameters)
	existingFunctions := s.functions[function.Name]
	for _, existing := range existingFunctions {
		if actions.FunctionSignaturesMatch(existing, &function) {
			return fmt.Errorf("function '%s' with this signature is already registered", function.Name)
		}
	}

	// Add to the list of overloads
	s.functions[function.Name] = append(s.functions[function.Name], &function)
	s.logger.Debug("Registered function",
		"name", function.Name,
		"bound", function.IsBound,
		"entitySet", function.EntitySet,
		"parameters", len(function.Parameters))
	return nil
}

// SetNamespace updates the namespace used for metadata generation and @odata.type annotations.
func (s *Service) SetNamespace(namespace string) error {
	trimmed := strings.TrimSpace(namespace)
	if trimmed == "" {
		return fmt.Errorf("namespace cannot be empty")
	}

	if trimmed == s.namespace {
		return nil
	}

	s.namespace = trimmed
	s.metadataHandler.SetNamespace(trimmed)
	s.operationsHandler.SetNamespace(trimmed)
	s.router.SetNamespace(trimmed)
	for _, handler := range s.handlers {
		handler.SetNamespace(trimmed)
	}
	return nil
}

// SetSchemaVersion configures the schema version advertised by the service.
//
// When set, the service includes a Core.SchemaVersion annotation in the metadata
// document, signalling to OData 4.01 clients that $schemaversion binding is supported.
// Entity requests that supply $schemaversion must match this value or use the wildcard
// "*".  Requests with an unrecognised schema version receive HTTP 404.
//
// Call this before registering entities or, if called after, be aware that only
// handlers registered afterwards will pick it up automatically. All already-registered
// handlers are updated when this method is called.
//
// An empty string disables schema versioning.
func (s *Service) SetSchemaVersion(v string) error {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" && v != "" {
		return fmt.Errorf("schema version cannot be blank: got %q", v)
	}
	if trimmed == "*" {
		return fmt.Errorf("schema version cannot be the wildcard %q", "*")
	}

	s.schemaVersion = trimmed
	s.metadataHandler.SetSchemaVersion(trimmed)
	for _, handler := range s.handlers {
		handler.SetSchemaVersion(trimmed)
	}
	return nil
}

// SetBasePath configures the path prefix for the service mount point.
// When set, the service will automatically strip this prefix from incoming requests
// and include it in all generated response URLs.
//
// Each service instance maintains its own independent base path, allowing
// multiple services with different mount points to run in the same process.
// Thread-safe for concurrent access during request handling.
//
// The base path must:
//   - Start with "/" (e.g., "/odata")
//   - NOT end with "/" (e.g., NOT "/odata/")
//   - Be empty string "" for root mounting (default)
//
// Example:
//
//	service, err := odata.NewService(db)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	if err := service.SetBasePath("/odata"); err != nil {
//	    log.Fatal(err)
//	}
//	mux.Handle("/odata/", service)  // No http.StripPrefix needed!
//
// The service will:
//  1. Strip "/odata" from incoming request paths automatically
//  2. Include "/odata" in all generated response URLs:
//     - @odata.context: "http://host/odata/$metadata#Products"
//     - @odata.id: "http://host/odata/Products(1)"
//     - @odata.nextLink: "http://host/odata/Products?$skip=10"
func (s *Service) SetBasePath(basePath string) error {
	trimmed := strings.TrimSpace(basePath)

	// Empty string is valid (root mounting)
	if trimmed == "" {
		s.basePathMu.Lock()
		s.basePath = ""
		s.basePathMu.Unlock()
		return nil
	}

	// MUST start with "/"
	if !strings.HasPrefix(trimmed, "/") {
		return fmt.Errorf("base path must start with '/': got %q", trimmed)
	}

	// MUST NOT end with "/"
	if strings.HasSuffix(trimmed, "/") {
		return fmt.Errorf("base path must not end with '/': got %q", trimmed)
	}

	// Reject path traversal attempts
	if strings.Contains(trimmed, "..") {
		return fmt.Errorf("base path cannot contain '..': got %q", trimmed)
	}

	s.basePathMu.Lock()
	s.basePath = trimmed
	s.basePathMu.Unlock()

	s.logger.Debug("Base path configured", "base_path", trimmed)

	return nil
}

// GetBasePath returns the configured base path.
// Returns empty string if the service is mounted at root.
func (s *Service) GetBasePath() string {
	s.basePathMu.RLock()
	defer s.basePathMu.RUnlock()
	return s.basePath
}

// SetEntityOverwrite configures all overwrite handlers for the specified entity set.
//
// Overwrite handlers completely replace the default GORM-based data access for entity operations.
// The library still validates OData query syntax before calling overwrite handlers, and handlers
// receive parsed OData query options that they can apply to their custom data sources.
//
// # Example
//
//	err := service.SetEntityOverwrite("Products", &EntityOverwrite{
//	    GetCollection: func(ctx *OverwriteContext) (*CollectionResult, error) {
//	        // Fetch products from external API instead of database
//	        products, err := externalAPI.GetProducts()
//	        if err != nil {
//	            return nil, err
//	        }
//	        return &CollectionResult{Items: products}, nil
//	    },
//	    GetEntity: func(ctx *OverwriteContext) (interface{}, error) {
//	        // Fetch single product by key from external API
//	        return externalAPI.GetProduct(ctx.EntityKey)
//	    },
//	})
//
// Any handler that is nil will use the default GORM-based implementation.
func (s *Service) SetEntityOverwrite(entitySetName string, overwrite *EntityOverwrite) error {
	handler, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	handler.SetOverwrite(overwrite)
	s.logger.Debug("Set entity overwrite",
		"entitySet", entitySetName,
		"hasGetCollection", overwrite != nil && overwrite.GetCollection != nil,
		"hasGetEntity", overwrite != nil && overwrite.GetEntity != nil,
		"hasCreate", overwrite != nil && overwrite.Create != nil,
		"hasUpdate", overwrite != nil && overwrite.Update != nil,
		"hasDelete", overwrite != nil && overwrite.Delete != nil,
		"hasGetCount", overwrite != nil && overwrite.GetCount != nil)
	return nil
}

// SetGetCollectionOverwrite configures the overwrite handler for the GetCollection operation.
//
// The handler replaces the default collection retrieval logic (GET /EntitySet).
// OData query options ($filter, $select, $expand, $orderby, $top, $skip, $search, $count)
// are parsed and validated before the handler is called, and are available in the context.
//
// # Example
//
//	err := service.SetGetCollectionOverwrite("Products", func(ctx *OverwriteContext) (*CollectionResult, error) {
//	    products, err := customDB.Query(ctx.QueryOptions.Filter, ctx.QueryOptions.Top)
//	    if err != nil {
//	        return nil, err
//	    }
//	    return &CollectionResult{Items: products}, nil
//	})
func (s *Service) SetGetCollectionOverwrite(entitySetName string, handler GetCollectionHandler) error {
	h, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	h.SetGetCollectionOverwrite(handler)
	return nil
}

// SetGetEntityOverwrite configures the overwrite handler for the GetEntity operation.
//
// The handler replaces the default single entity retrieval logic (GET /EntitySet(key)).
// The entity key is available in ctx.EntityKey.
//
// # Example
//
//	err := service.SetGetEntityOverwrite("Products", func(ctx *OverwriteContext) (interface{}, error) {
//	    return customDB.GetById(ctx.EntityKey)
//	})
func (s *Service) SetGetEntityOverwrite(entitySetName string, handler GetEntityHandler) error {
	h, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	h.SetGetEntityOverwrite(handler)
	return nil
}

// SetCreateOverwrite configures the overwrite handler for the Create operation.
//
// The handler replaces the default entity creation logic (POST /EntitySet).
// The entity parameter contains the parsed entity from the request body.
// The handler should return the created entity with any server-generated values.
//
// # Example
//
//	err := service.SetCreateOverwrite("Products", func(ctx *OverwriteContext, entity interface{}) (interface{}, error) {
//	    product := entity.(*Product)
//	    product.ID = generateID()
//	    if err := customDB.Insert(product); err != nil {
//	        return nil, err
//	    }
//	    return product, nil
//	})
func (s *Service) SetCreateOverwrite(entitySetName string, handler CreateHandler) error {
	h, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	h.SetCreateOverwrite(handler)
	return nil
}

// SetUpdateOverwrite configures the overwrite handler for the Update operation.
//
// The handler replaces the default entity update logic (PATCH/PUT /EntitySet(key)).
// The entity key is available in ctx.EntityKey. The updateData contains the properties to update.
// The isFullReplace parameter is true for PUT requests (complete replacement) and false for PATCH (partial update).
// The handler should return the updated entity.
//
// # Example
//
//	err := service.SetUpdateOverwrite("Products", func(ctx *OverwriteContext, updateData map[string]interface{}, isFullReplace bool) (interface{}, error) {
//	    if isFullReplace {
//	        return customDB.Replace(ctx.EntityKey, updateData)
//	    }
//	    return customDB.PartialUpdate(ctx.EntityKey, updateData)
//	})
func (s *Service) SetUpdateOverwrite(entitySetName string, handler UpdateHandler) error {
	h, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	h.SetUpdateOverwrite(handler)
	return nil
}

// SetDeleteOverwrite configures the overwrite handler for the Delete operation.
//
// The handler replaces the default entity deletion logic (DELETE /EntitySet(key)).
// The entity key is available in ctx.EntityKey.
// Return nil to indicate successful deletion, or an error to abort.
//
// # Example
//
//	err := service.SetDeleteOverwrite("Products", func(ctx *OverwriteContext) error {
//	    return customDB.Delete(ctx.EntityKey)
//	})
func (s *Service) SetDeleteOverwrite(entitySetName string, handler DeleteHandler) error {
	h, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	h.SetDeleteOverwrite(handler)
	return nil
}

// SetGetCountOverwrite configures the overwrite handler for the GetCount operation.
//
// The handler replaces the default count retrieval logic (GET /EntitySet/$count).
// OData $filter query option is parsed and available in ctx.QueryOptions for filtering the count.
//
// # Example
//
//	err := service.SetGetCountOverwrite("Products", func(ctx *OverwriteContext) (int64, error) {
//	    return customDB.Count(ctx.QueryOptions.Filter)
//	})
func (s *Service) SetGetCountOverwrite(entitySetName string, handler GetCountHandler) error {
	h, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	h.SetGetCountOverwrite(handler)
	return nil
}

// DisableHTTPMethods disables specific HTTP methods for an entity set.
// This allows you to restrict certain operations on entities without needing hooks.
//
// Supported methods: GET, POST, PUT, PATCH, DELETE
//
// # Example - Disable POST for Users
//
//	err := service.DisableHTTPMethods("Users", "POST")
//	if err != nil {
//	    log.Fatal(err)
//	}
//
// After this, POST requests to /Users will return HTTP 405 Method Not Allowed.
// Other methods like GET, PUT, PATCH, DELETE will continue to work normally.
//
// # Example - Disable Multiple Methods
//
//	err := service.DisableHTTPMethods("Products", "POST", "DELETE")
//
// This disables both creating and deleting products while allowing read and update operations.
func (s *Service) DisableHTTPMethods(entitySetName string, methods ...string) error {
	_, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	metadata, exists := s.entities[entitySetName]
	if !exists {
		return fmt.Errorf("entity metadata for '%s' not found", entitySetName)
	}

	if metadata.DisabledMethods == nil {
		metadata.DisabledMethods = make(map[string]bool)
	}

	// Validate and normalize methods
	for _, method := range methods {
		normalized := strings.ToUpper(strings.TrimSpace(method))
		switch normalized {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
			metadata.DisabledMethods[normalized] = true
		default:
			return fmt.Errorf("unsupported HTTP method '%s'; supported methods are GET, POST, PUT, PATCH, DELETE", method)
		}
	}

	s.logger.Debug("Disabled HTTP methods",
		"entitySet", entitySetName,
		"methods", methods)

	return nil
}

// SetDefaultMaxTop sets the default maximum number of results to return when no explicit $top is provided.
// This applies to all entity sets in the service unless overridden at the entity level.
// Pass 0 or a negative value to remove the default limit.
//
// # Example
//
//	if err := service.SetDefaultMaxTop(100); err != nil {
//	    log.Fatal(err)
//	}
func (s *Service) SetDefaultMaxTop(maxTop int) error {
	if maxTop <= 0 {
		s.defaultMaxTop = nil
		s.logger.Debug("Removed default max top for service")
	} else {
		s.defaultMaxTop = &maxTop
		s.logger.Debug("Set default max top for service", "maxTop", maxTop)
	}
	// Update all existing handlers that don't have entity-level defaults
	s.updateHandlersDefaultMaxTop()
	return nil
}

// updateHandlersDefaultMaxTop updates all handlers with the service-level default,
// unless they have an entity-level default set
func (s *Service) updateHandlersDefaultMaxTop() {
	for _, handler := range s.handlers {
		// Only update if there's no entity-level default set
		if !handler.HasEntityLevelDefaultMaxTop() {
			handler.SetDefaultMaxTop(s.defaultMaxTop)
		}
	}
}

// SetEntityDefaultMaxTop sets the default maximum number of results for a specific entity set.
// This overrides the service-level default for this entity set.
// Pass 0 or a negative value to remove the entity-level default (falls back to service default).
//
// # Example
//
//	service.SetEntityDefaultMaxTop("Products", 50) // Products limited to 50 by default
//	service.SetEntityDefaultMaxTop("Orders", 200)  // Orders limited to 200 by default
func (s *Service) SetEntityDefaultMaxTop(entitySetName string, maxTop int) error {
	handler, exists := s.handlers[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	metadata, exists := s.entities[entitySetName]
	if !exists {
		return fmt.Errorf("entity metadata for '%s' not found", entitySetName)
	}

	if maxTop <= 0 {
		// Remove entity-level default and fall back to service default
		metadata.DefaultMaxTop = nil
		handler.SetDefaultMaxTop(s.defaultMaxTop)
		s.logger.Debug("Removed default max top for entity", "entitySet", entitySetName)
	} else {
		// Store entity-level default in metadata
		// Note: handler.defaultMaxTop continues to hold the service-level default as fallback
		metadata.DefaultMaxTop = &maxTop
		s.logger.Debug("Set default max top for entity", "entitySet", entitySetName, "maxTop", maxTop)
	}

	return nil
}

// ResetFTS clears the internal FTS (Full-Text Search) cache
// This should be called after dropping FTS tables (e.g., during database reseeding)
// to ensure the FTS manager will recreate them when needed
func (s *Service) ResetFTS() {
	if s.ftsManager != nil {
		s.ftsManager.ClearFTSCache()
		s.logger.Debug("FTS cache cleared")
	}
}

// RegisterEntityAnnotation adds an OData vocabulary annotation to an entity type.
//
// Annotations can be used to provide additional metadata about entities, such as
// descriptions, permissions, or capabilities. Common annotations include:
//   - Org.OData.Core.V1.Description: Human-readable description
//   - Org.OData.Core.V1.OptimisticConcurrency: Properties used for ETag computation
//   - Org.OData.Capabilities.V1.InsertRestrictions: Insert restrictions for the entity
//
// # Example
//
//	err := service.RegisterEntityAnnotation("Products",
//	    "Org.OData.Core.V1.Description",
//	    "Product catalog items")
//
// See https://docs.oasis-open.org/odata/odata/v4.01/os/vocabularies/ for standard vocabularies.
func (s *Service) RegisterEntityAnnotation(entitySetName string, term string, value interface{}) error {
	entityMeta, exists := s.entities[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	parsedTerm, qualifier, err := metadata.ParseAnnotationTerm(term)
	if err != nil {
		return err
	}

	if entityMeta.Annotations == nil {
		entityMeta.Annotations = metadata.NewAnnotationCollection()
	}
	annotation := metadata.Annotation{
		Term:      parsedTerm,
		Qualifier: qualifier,
		Value:     value,
	}
	entityMeta.Annotations.Add(annotation)

	// Clear metadata cache since annotations changed
	s.metadataHandler.ClearCache()

	s.logger.Debug("Registered entity annotation",
		"entitySet", entitySetName,
		"term", annotation.QualifiedTerm())
	return nil
}

// RegisterEntitySetAnnotation adds an OData vocabulary annotation to an entity set.
//
// Entity set annotations describe collection-level capabilities, such as insert or
// delete restrictions, paging limits, or custom metadata for the entity set itself.
//
// # Example
//
//	err := service.RegisterEntitySetAnnotation("Products",
//	    "Org.OData.Capabilities.V1.DeleteRestrictions",
//	    map[string]interface{}{"Deletable": false})
func (s *Service) RegisterEntitySetAnnotation(entitySetName string, term string, value interface{}) error {
	entityMeta, exists := s.entities[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}
	if entityMeta.IsSingleton {
		return fmt.Errorf("entity set '%s' is a singleton; use RegisterSingletonAnnotation", entitySetName)
	}

	term = metadata.ExpandAnnotationAlias(term)

	if entityMeta.EntitySetAnnotations == nil {
		entityMeta.EntitySetAnnotations = metadata.NewAnnotationCollection()
	}
	entityMeta.EntitySetAnnotations.AddTerm(term, value)

	s.metadataHandler.ClearCache()

	s.logger.Debug("Registered entity set annotation",
		"entitySet", entitySetName,
		"term", term)
	return nil
}

// RegisterSingletonAnnotation adds an OData vocabulary annotation to a singleton.
//
// Singleton annotations describe the singleton instance exposed by name in the entity container.
//
// # Example
//
//	err := service.RegisterSingletonAnnotation("Company",
//	    "Org.OData.Core.V1.Description",
//	    "Company-wide settings and information")
func (s *Service) RegisterSingletonAnnotation(singletonName string, term string, value interface{}) error {
	entityMeta, exists := s.entities[singletonName]
	if !exists {
		return fmt.Errorf("singleton '%s' is not registered", singletonName)
	}
	if !entityMeta.IsSingleton {
		return fmt.Errorf("entity '%s' is not a singleton; use RegisterEntitySetAnnotation", singletonName)
	}

	term = metadata.ExpandAnnotationAlias(term)

	if entityMeta.SingletonAnnotations == nil {
		entityMeta.SingletonAnnotations = metadata.NewAnnotationCollection()
	}
	entityMeta.SingletonAnnotations.AddTerm(term, value)

	s.metadataHandler.ClearCache()

	s.logger.Debug("Registered singleton annotation",
		"singleton", singletonName,
		"term", term)
	return nil
}

// RegisterEntityContainerAnnotation adds an OData vocabulary annotation to the entity container.
//
// Entity container annotations apply to the container itself and describe service-wide
// capabilities or metadata.
//
// # Example
//
//	err := service.RegisterEntityContainerAnnotation("Org.OData.Core.V1.Description",
//	    "Primary service container")
func (s *Service) RegisterEntityContainerAnnotation(term string, value interface{}) error {
	term = metadata.ExpandAnnotationAlias(term)

	s.entityContainerAnnotations.AddTerm(term, value)

	s.metadataHandler.ClearCache()

	s.logger.Debug("Registered entity container annotation",
		"term", term)
	return nil
}

// RegisterPropertyAnnotation adds an OData vocabulary annotation to a property.
//
// Property annotations provide metadata about specific properties, such as whether
// they are computed, immutable, or have special formatting requirements.
// Common annotations include:
//   - Org.OData.Core.V1.Computed: Property is computed server-side (clients cannot set)
//   - Org.OData.Core.V1.Immutable: Property cannot be changed after creation
//   - Org.OData.Core.V1.Description: Human-readable description
//
// # Example
//
//	// Mark CreatedAt property as computed
//	err := service.RegisterPropertyAnnotation("Products", "CreatedAt",
//	    "Org.OData.Core.V1.Computed", true)
//
//	// Add description to Name property
//	err := service.RegisterPropertyAnnotation("Products", "Name",
//	    "Org.OData.Core.V1.Description", "The product display name")
func (s *Service) RegisterPropertyAnnotation(entitySetName string, propertyName string, term string, value interface{}) error {
	entityMeta, exists := s.entities[entitySetName]
	if !exists {
		return fmt.Errorf("entity set '%s' is not registered", entitySetName)
	}

	// Find the property index
	propIndex := -1
	for i := range entityMeta.Properties {
		if entityMeta.Properties[i].Name == propertyName || entityMeta.Properties[i].JsonName == propertyName {
			propIndex = i
			break
		}
	}

	if propIndex == -1 {
		return fmt.Errorf("property '%s' not found in entity set '%s'", propertyName, entitySetName)
	}

	parsedTerm, qualifier, err := metadata.ParseAnnotationTerm(term)
	if err != nil {
		return err
	}

	// Work on a copy of the property metadata to avoid mutating a slice element via pointer
	prop := entityMeta.Properties[propIndex]
	if prop.Annotations == nil {
		prop.Annotations = metadata.NewAnnotationCollection()
	}
	ann := metadata.Annotation{
		Term:      parsedTerm,
		Qualifier: qualifier,
		Value:     value,
	}
	prop.Annotations.Add(ann)
	entityMeta.Properties[propIndex] = prop

	// Clear metadata cache since annotations changed
	s.metadataHandler.ClearCache()

	s.logger.Debug("Registered property annotation",
		"entitySet", entitySetName,
		"property", propertyName,
		"term", ann.QualifiedTerm())
	return nil
}

func parameterDefinitionsCompatible(existing, derived []actions.ParameterDefinition) bool {
	if len(existing) != len(derived) {
		return false
	}

	expected := make(map[string]actions.ParameterDefinition, len(derived))
	for _, def := range derived {
		expected[def.Name] = def
	}

	for _, def := range existing {
		if match, ok := expected[def.Name]; !ok || match.Type != def.Type || match.Required != def.Required {
			return false
		}
	}

	return true
}
