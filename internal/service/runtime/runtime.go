package runtime

import (
	"bytes"
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/nlstn/go-odata/internal/async"
	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/observability"
	"github.com/nlstn/go-odata/internal/preference"
	servrouter "github.com/nlstn/go-odata/internal/service/router"
	"go.opentelemetry.io/otel/trace"
)

// Logger captures the subset of slog.Logger functionality required by the runtime.
type Logger interface {
	Error(msg string, args ...any)
}

// Runtime coordinates HTTP request handling for a service instance.
type Runtime struct {
	router *servrouter.Router
	logger Logger

	asyncEnabled         bool
	asyncManager         *async.Manager
	asyncQueue           chan struct{}
	asyncMonitorPrefix   string
	defaultRetryInterval time.Duration
	requestTimeout       time.Duration

	// observability holds the OpenTelemetry configuration
	observability *observability.Config
}

// New creates a new Runtime.
func New(router *servrouter.Router, logger Logger) *Runtime {
	return &Runtime{
		router: router,
		logger: logger,
	}
}

// SetRequestTimeout sets the deadline for request processing and detached jobs.
func (rt *Runtime) SetRequestTimeout(timeout time.Duration) {
	rt.requestTimeout = timeout
}

func (rt *Runtime) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if rt.requestTimeout > 0 {
		return context.WithTimeout(ctx, rt.requestTimeout)
	}
	return context.WithCancel(ctx)
}

// SetRouter updates the router used to dispatch requests.
func (rt *Runtime) SetRouter(router *servrouter.Router) {
	rt.router = router
}

// SetLogger updates the logger used for error reporting.
func (rt *Runtime) SetLogger(logger Logger) {
	rt.logger = logger
}

// SetObservability configures observability for the runtime.
func (rt *Runtime) SetObservability(cfg *observability.Config) {
	rt.observability = cfg
}

// ConfigureAsync configures asynchronous request processing dependencies.
func (rt *Runtime) ConfigureAsync(manager *async.Manager, queue chan struct{}, monitorPrefix string, defaultRetryInterval time.Duration) {
	if manager == nil {
		rt.asyncEnabled = false
		rt.asyncManager = nil
		rt.asyncQueue = nil
		rt.asyncMonitorPrefix = ""
		rt.defaultRetryInterval = 0
		return
	}

	rt.asyncEnabled = true
	rt.asyncManager = manager
	rt.asyncQueue = queue
	rt.asyncMonitorPrefix = monitorPrefix
	rt.defaultRetryInterval = defaultRetryInterval
}

// ServeHTTP dispatches the request via the configured router.
func (rt *Runtime) ServeHTTP(w http.ResponseWriter, r *http.Request, allowAsync bool) {
	if rt.router == nil {
		http.Error(w, "service router not initialized", http.StatusInternalServerError)
		return
	}

	ctx, cancel := rt.requestContext(r.Context())
	defer cancel()
	r = r.WithContext(ctx)

	// If server timing is enabled, wrap the request handling with server-timing middleware
	if rt.observability != nil && rt.observability.ServerTimingEnabled() {
		rt.serveHTTPWithServerTiming(w, r, allowAsync)
		return
	}

	rt.serveHTTPInternal(w, r, allowAsync)
}

// serveHTTPWithServerTiming wraps the request handling with server-timing support.
// It uses a non-buffering ResponseWriter wrapper that injects the Server-Timing header
// just before the status line is written, preserving streaming / chunked-transfer behaviour.
func (rt *Runtime) serveHTTPWithServerTiming(w http.ResponseWriter, r *http.Request, allowAsync bool) {
	// Build a context that carries both the server-timing and DB-time accumulators so
	// the streaming writer can snapshot them at WriteHeader time.
	ctx := observability.WithServerTimingAccumulator(r.Context())
	ctx = observability.WithDBTimeAccumulator(ctx)
	reqWithAcc := r.WithContext(ctx)

	stw := &serverTimingResponseWriter{
		ResponseWriter: w,
		ctx:            ctx,
		start:          time.Now(),
	}
	rt.serveHTTPInternal(stw, reqWithAcc, allowAsync)
}

// serveHTTPInternal contains the core request handling logic.
func (rt *Runtime) serveHTTPInternal(w http.ResponseWriter, r *http.Request, allowAsync bool) {
	ctx := r.Context()
	start := time.Now()

	// Start tracing span if observability is configured
	var tracer *observability.Tracer
	var metrics *observability.Metrics
	var span trace.Span
	if rt.observability != nil {
		tracer = rt.observability.Tracer()
		metrics = rt.observability.Metrics()

		ctx, span = tracer.StartRequest(ctx, r)
		defer span.End()

		// Record request start in metrics
		metrics.RecordRequestStart(ctx)
	}

	// Update request with context
	r = r.WithContext(ctx)

	if allowAsync && rt.tryHandleAsync(w, r) {
		return
	}

	// Wrap response writer to capture status code for metrics
	wrapped := &statusRecorder{ResponseWriter: w, request: r, statusCode: http.StatusOK}
	rt.router.ServeHTTP(wrapped, r)

	// Record metrics if observability is configured
	if rt.observability != nil {
		duration := time.Since(start)
		entitySet := extractEntitySetFromPath(r.URL.Path)
		operation := extractOperationType(r)
		metrics.RecordRequestEnd(ctx, duration, wrapped.statusCode)
		if wrapped.statusCode >= 400 {
			metrics.RecordError(ctx, entitySet, operation, http.StatusText(wrapped.statusCode))
		}
		tracer.SetHTTPStatus(ctx, wrapped.statusCode)
		if entitySet != "" && operation != "" {
			metrics.RecordRequestDuration(ctx, duration, entitySet, operation, wrapped.statusCode)
		}
	}
}

func (rt *Runtime) tryHandleAsync(w http.ResponseWriter, r *http.Request) bool {
	if !rt.asyncEnabled || rt.asyncManager == nil {
		return false
	}

	if rt.asyncMonitorPrefix != "" && strings.HasPrefix(r.URL.Path, rt.asyncMonitorPrefix) {
		return false
	}

	pref := preference.ParsePrefer(r)
	if pref == nil || !pref.RespondAsyncRequested {
		return false
	}

	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if !isAsyncEligiblePath(trimmed) {
		return false
	}

	ownerScope, required := auth.AsyncJobOwnership(r.Context())
	if required && ownerScope == "" {
		// Prefer is optional. Execute through the ordinary authorization path
		// when there is no verified identity to bind to a durable result.
		return false
	}

	body, err := bufferRequestBody(r)
	if err != nil {
		http.Error(w, "failed to buffer request body", http.StatusInternalServerError)
		return true
	}

	sanitizedPrefer := preference.SanitizeForAsyncDispatch(r.Header.Get("Prefer"))

	queueToken := rt.acquireAsyncSlot()
	if queueToken == nil {
		// Fallback to synchronous execution
		restoreRequestBody(r, body)
		return false
	}

	handler := func(ctx context.Context) (*async.StoredResponse, error) {
		defer queueToken.release()

		reqCtx, cancel := rt.requestContext(ctx)
		defer cancel()

		cloned := r.Clone(reqCtx)
		restoreRequestBody(cloned, body)
		if sanitizedPrefer == "" {
			cloned.Header.Del("Prefer")
		} else {
			cloned.Header.Set("Prefer", sanitizedPrefer)
		}

		recorder := httptest.NewRecorder()
		rt.router.ServeHTTP(recorder, cloned)

		return &async.StoredResponse{
			StatusCode: recorder.Code,
			Header:     cloneHeader(recorder.Header()),
			Body:       append([]byte(nil), recorder.Body.Bytes()...),
		}, nil
	}

	jobOpts := []async.JobOption{async.WithOwnerScope(ownerScope)}
	if rt.defaultRetryInterval > 0 {
		jobOpts = append(jobOpts, async.WithRetryAfter(rt.defaultRetryInterval))
	}

	job, err := rt.asyncManager.StartJob(context.WithoutCancel(r.Context()), handler, jobOpts...)
	if err != nil {
		restoreRequestBody(r, body)
		queueToken.release()
		http.Error(w, "failed to start async job", http.StatusInternalServerError)
		return true
	}

	// Don't restore body on original request - the async worker clones the request
	// and restores the body on the clone. Restoring here would race with r.Clone()
	// in the worker goroutine.

	if rt.asyncMonitorPrefix != "" {
		if err := job.SetMonitorURL(rt.asyncMonitorPrefix + job.ID); err != nil {
			log.Printf("odata: failed to persist async monitor URL for job %s: %v", job.ID, err)
		}
	}

	async.WriteInitialResponse(w, job)
	return true
}

type queueToken struct {
	ch chan struct{}
}

func (t *queueToken) release() {
	if t == nil || t.ch == nil {
		return
	}
	<-t.ch
}

func (rt *Runtime) acquireAsyncSlot() *queueToken {
	if rt.asyncQueue == nil {
		return &queueToken{}
	}

	select {
	case rt.asyncQueue <- struct{}{}:
		return &queueToken{ch: rt.asyncQueue}
	default:
		return nil
	}
}

func bufferRequestBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	bodyReader := r.Body
	defer func(body io.ReadCloser) {
		_ = body.Close() //nolint:errcheck // best effort close
	}(bodyReader)

	body, err := io.ReadAll(bodyReader)
	if err != nil {
		return nil, err
	}
	return body, nil
}

func restoreRequestBody(r *http.Request, body []byte) {
	if r.Body != nil {
		_ = r.Body.Close() //nolint:errcheck // replace body regardless of close error
	}
	reader := bytes.NewReader(body)
	r.Body = io.NopCloser(reader)
	r.ContentLength = int64(len(body))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
}

func cloneHeader(h http.Header) http.Header {
	cloned := make(http.Header, len(h))
	for k, vals := range h {
		cloned[k] = append([]string(nil), vals...)
	}
	return cloned
}

func isAsyncEligiblePath(path string) bool {
	switch path {
	case "", "$metadata", "$batch":
		return false
	}
	return true
}

// statusRecorder wraps http.ResponseWriter to capture the status code.
type statusRecorder struct {
	http.ResponseWriter
	request    *http.Request
	statusCode int
	written    bool
}

func (r *statusRecorder) ensurePreferVary() {
	if r.request == nil || r.request.Header.Get("Prefer") == "" {
		return
	}

	pref := preference.ParsePrefer(r.request)
	if !pref.ReturnMinimal &&
		!pref.ReturnRepresentation &&
		pref.MaxPageSize == nil &&
		!pref.TrackChangesRequested &&
		pref.IncludeAnnotations == nil &&
		pref.OmitValues == nil {
		return
	}

	for name, values := range r.Header() {
		if !strings.EqualFold(name, "Vary") {
			continue
		}
		for _, value := range values {
			for _, member := range strings.Split(value, ",") {
				member = strings.TrimSpace(member)
				if member == "*" || strings.EqualFold(member, "Prefer") {
					return
				}
			}
		}
	}
	r.Header().Add("Vary", "Prefer")
}

func (r *statusRecorder) WriteHeader(statusCode int) {
	if !r.written {
		r.ensurePreferVary()
		if statusCode >= http.StatusOK && statusCode != http.StatusNoContent && statusCode != http.StatusNotModified {
			if r.Header().Get("Content-Type") == "" {
				r.Header().Set("Content-Type", "text/plain; charset=utf-8")
			}
			r.Header().Set("X-Content-Type-Options", "nosniff")
		}
		r.statusCode = statusCode
		r.written = true
		r.ResponseWriter.WriteHeader(statusCode)
	}
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.written {
		r.ensurePreferVary()
		r.written = true
	}
	if r.Header().Get("Content-Type") == "" {
		r.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	r.Header().Set("X-Content-Type-Options", "nosniff")
	return r.ResponseWriter.Write(b)
}

// serverTimingResponseWriter is a non-buffering ResponseWriter wrapper that injects the
// Server-Timing header just before the status line is committed to the client.
// Writes are passed straight through, preserving streaming and chunked-transfer behaviour.
type serverTimingResponseWriter struct {
	http.ResponseWriter
	ctx           context.Context
	start         time.Time
	headerWritten bool
}

// Unwrap returns the underlying ResponseWriter, enabling interface delegation
// (e.g. http.Flusher, http.Hijacker) by callers that use http.ResponseController.
func (w *serverTimingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// WriteHeader snapshots all accumulated timing metrics, injects the Server-Timing header
// into the outgoing response, and then delegates to the real WriteHeader.
func (w *serverTimingResponseWriter) WriteHeader(statusCode int) {
	if !w.headerWritten {
		if statusCode >= http.StatusOK && statusCode != http.StatusNoContent && statusCode != http.StatusNotModified {
			if w.Header().Get("Content-Type") == "" {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			}
			w.Header().Set("X-Content-Type-Options", "nosniff")
		}
		w.headerWritten = true
		// Snapshot timing at the moment headers are committed.
		observability.SetServerTimingMetricDuration(w.ctx, "total", time.Since(w.start), "Total request duration")
		if acc := observability.DBTimeAccumulatorFromContext(w.ctx); acc != nil {
			observability.SetServerTimingMetricDuration(w.ctx, "db", acc.Duration(), "Database queries")
		}
		if header := observability.ServerTimingHeader(w.ctx); header != "" {
			w.ResponseWriter.Header().Add("Server-Timing", header)
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

// Write triggers an implicit WriteHeader(200) on the first call (mirroring net/http semantics)
// and then passes the bytes directly to the underlying writer — no buffering.
func (w *serverTimingResponseWriter) Write(b []byte) (int, error) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Flush implements http.Flusher by injecting the Server-Timing header first (if not yet
// written) and then forwarding to the underlying writer's Flush if available.
func (w *serverTimingResponseWriter) Flush() {
	if !w.headerWritten {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// extractEntitySetFromPath extracts the entity set name from a URL path.
// The returned value is extracted from the URL path and used only for metrics/logging.
// The value is not written to HTTP responses and does not require HTML escaping.
func extractEntitySetFromPath(path string) string {
	path = strings.TrimPrefix(path, "/")

	if path == "" || path == "$metadata" || path == "$batch" {
		return ""
	}

	parts := strings.SplitN(path, "/", 2)
	if len(parts) == 0 {
		return ""
	}

	entitySet := parts[0]
	if idx := strings.Index(entitySet, "("); idx > 0 {
		entitySet = entitySet[:idx]
	}

	return entitySet
}

// extractOperationType determines the OData operation type from the request.
// The returned value is a constant string matching the operation type and is used only for metrics/logging.
// The value is not written to HTTP responses and does not require HTML escaping.
func extractOperationType(r *http.Request) string {
	path := strings.TrimPrefix(r.URL.Path, "/")

	if path == "$metadata" {
		return observability.OpMetadata
	}
	if path == "" {
		return observability.OpServiceDoc
	}
	if path == "$batch" || strings.HasSuffix(path, "/$batch") {
		return observability.OpBatch
	}
	if strings.HasSuffix(path, "/$count") {
		return observability.OpCount
	}
	if strings.Contains(path, "/$ref") {
		return observability.OpRef
	}

	hasKey := strings.Contains(path, "(") && strings.Contains(path, ")")

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if hasKey {
			return observability.OpReadEntity
		}
		return observability.OpReadCollection
	case http.MethodPost:
		return observability.OpCreate
	case http.MethodPatch:
		return observability.OpPatch
	case http.MethodPut:
		return observability.OpUpdate
	case http.MethodDelete:
		return observability.OpDelete
	}

	return ""
}
