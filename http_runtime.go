package odata

import (
	"context"
	"net/http"
	"strings"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/handlers"
	"github.com/nlstn/go-odata/internal/response"
	"github.com/nlstn/go-odata/internal/version"
)

// ServeHTTP implements http.Handler by delegating to the runtime.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.serveHTTP(w, r, true)
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request, allowAsync bool) {
	if s.runtime == nil {
		http.Error(w, "service runtime not initialized", http.StatusInternalServerError)
		return
	}

	// Read basePath with lock
	s.basePathMu.RLock()
	basePath := s.basePath
	s.basePathMu.RUnlock()

	// Inject base path into request context for response generation
	if basePath != "" {
		ctx := context.WithValue(r.Context(), response.BasePathContextKey, basePath)
		r = r.WithContext(ctx)
	}

	requestVersion, responseVersion, requestVersionErr := version.ResolveRequestVersions(r.Header, r.ContentLength != 0)
	r = r.WithContext(version.WithVersion(r.Context(), responseVersion))
	if requestVersionErr != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, handlers.ErrMsgVersionNotSupported, handlers.ErrDetailRequestVersion); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
		}
		return
	}
	r = r.WithContext(version.WithRequestVersion(r.Context(), requestVersion))

	// Negotiate content format once per request and cache the result on the
	// context. The $format query parameter and Accept header are immutable for
	// the request, so the response layer reuses this decision instead of
	// re-parsing the raw query string on every helper call.
	r = r.WithContext(response.WithNegotiation(r.Context(), r))

	if response.RequiresSnapshotIsolation(r.Header) {
		if err := response.WriteUnsupportedSnapshot(w, r); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	// Strip base path from incoming request path
	if basePath != "" && strings.HasPrefix(r.URL.Path, basePath) {
		newPath := strings.TrimPrefix(r.URL.Path, basePath)
		// Handle exact match of base path
		if newPath == "" {
			newPath = "/"
		}
		// Ensure we only strip if followed by "/" or exact match
		// This prevents /odatax/foo from being incorrectly stripped to x/foo
		if newPath == "/" || strings.HasPrefix(newPath, "/") {
			r.URL.Path = newPath
		}
	}

	// Validate odata.metadata parameter before processing
	if err := response.ValidateODataMetadata(r); err != nil {
		if writeErr := response.WriteError(w, r, http.StatusBadRequest, "InvalidMetadataValue", err.Error()); writeErr != nil {
			http.Error(w, writeErr.Error(), http.StatusInternalServerError)
		}
		return
	}

	// Call the pre-request hook if configured
	if s.preRequestHook != nil {
		ctx, err := s.preRequestHook(r)
		if err != nil {
			if s.logger != nil {
				s.logger.DebugContext(r.Context(), "Pre-request hook denied request", "error", err)
			}
			if writeErr := response.WriteError(w, r, http.StatusForbidden, "Forbidden", ""); writeErr != nil {
				http.Error(w, writeErr.Error(), http.StatusInternalServerError)
			}
			return
		}
		if ctx != nil {
			r = r.WithContext(ctx)
		}
	}

	if s.asyncManager != nil {
		principal, roles, claims, scopes := auth.ExtractFromContext(r.Context())
		if s.policy != nil || principal != nil || len(roles) > 0 || len(claims) > 0 || len(scopes) > 0 {
			r = r.WithContext(auth.RequireAsyncJobOwner(r.Context()))
		}
	}
	s.runtime.ServeHTTP(w, r, allowAsync)
}
