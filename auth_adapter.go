package odata

import (
	"context"

	"github.com/nlstn/go-odata/internal/auth"
)

// AuthContext contains authentication and request metadata for authorization decisions.
type AuthContext = auth.AuthContext

// RequestMetadata captures HTTP request details relevant to authorization.
type RequestMetadata = auth.RequestMetadata

// ResourceDescriptor describes the resource being accessed.
type ResourceDescriptor = auth.ResourceDescriptor

// Operation defines the type of action being authorized.
type Operation = auth.Operation

// Operation values for authorization checks.
const (
	OperationRead     = auth.OperationRead
	OperationCreate   = auth.OperationCreate
	OperationUpdate   = auth.OperationUpdate
	OperationDelete   = auth.OperationDelete
	OperationQuery    = auth.OperationQuery
	OperationMetadata = auth.OperationMetadata
	OperationAction   = auth.OperationAction
	OperationFunction = auth.OperationFunction
)

// Decision represents the result of an authorization check.
type Decision = auth.Decision

// Policy defines the interface for authorization decisions.
type Policy = auth.Policy

// QueryFilterProvider defines an optional extension point for providing additional
// query filters based on authorization policy.
type QueryFilterProvider = auth.QueryFilterProvider

// Allow returns an allow decision.
func Allow() Decision {
	return auth.Allow()
}

// Deny returns a deny decision with an optional reason.
func Deny(reason string) Decision {
	return auth.Deny(reason)
}

// Context keys for standard auth data that can be stored in request context.
// Users can store auth data using these keys in PreRequestHook, and it will be
// automatically extracted by the authorization framework.
//
// Example usage in PreRequestHook:
//
//	service.SetPreRequestHook(func(r *http.Request) (context.Context, error) {
//	    // Parse and validate authentication token
//	    token := r.Header.Get("Authorization")
//	    principal, roles, claims := validateToken(token)
//
//	    // Store auth data in context using standard keys
//	    ctx := r.Context()
//	    ctx = context.WithValue(ctx, odata.PrincipalContextKey, principal)
//	    ctx = context.WithValue(ctx, odata.RolesContextKey, roles)
//	    ctx = context.WithValue(ctx, odata.ClaimsContextKey, claims)
//	    return ctx, nil
//	})
const (
	PrincipalContextKey = auth.PrincipalContextKey
	RolesContextKey     = auth.RolesContextKey
	ClaimsContextKey    = auth.ClaimsContextKey
	ScopesContextKey    = auth.ScopesContextKey
)

// SetPolicy registers an authorization policy for the service.
// Pass nil to clear the policy (all requests will be allowed).
//
// # Example
//
//	err := service.SetPolicy(myAuthPolicy)
//	if err != nil {
//	    log.Fatal(err)
//	}
func (s *Service) SetPolicy(policy Policy) error {
	s.policy = policy
	if s.metadataHandler != nil {
		s.metadataHandler.SetPolicy(policy)
	}
	if s.serviceDocumentHandler != nil {
		s.serviceDocumentHandler.SetPolicy(policy)
	}
	if s.handlers != nil {
		for _, handler := range s.handlers {
			if handler != nil {
				handler.SetPolicy(policy)
			}
		}
	}
	if s.operationsHandler != nil {
		s.operationsHandler.SetPolicy(policy)
	}
	return nil
}

// WithAsyncJobOwner binds asynchronous jobs to an authenticated principal and
// tenant. Call it in trusted middleware or PreRequestHook after verifying the
// caller, on both submission and monitor requests. Use stable IDs, including
// the tenant ID for multi-tenant services; do not pass unverified header values.
// An empty principal disables asynchronous dispatch for that request.
func WithAsyncJobOwner(ctx context.Context, principal, tenant string) context.Context {
	return auth.WithAsyncJobOwner(ctx, principal, tenant)
}
