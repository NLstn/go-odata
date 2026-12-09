package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

type asyncContextKey uint8

const (
	asyncOwnerKey asyncContextKey = iota
	asyncOwnershipRequiredKey
)

// WithAsyncJobOwner stores a server-verified principal and tenant binding.
// Including field lengths prevents ambiguous boundaries between identity parts.
func WithAsyncJobOwner(ctx context.Context, principal, tenant string) context.Context {
	if strings.TrimSpace(principal) == "" {
		return context.WithValue(ctx, asyncOwnerKey, "")
	}
	sum := sha256.Sum256([]byte(strconv.Itoa(len(principal)) + ":" + principal + tenant))
	return context.WithValue(ctx, asyncOwnerKey, hex.EncodeToString(sum[:]))
}

// RequireAsyncJobOwner prevents a request from using unbound jobs.
func RequireAsyncJobOwner(ctx context.Context) context.Context {
	return context.WithValue(ctx, asyncOwnershipRequiredKey, true)
}

// AsyncJobOwnership returns the binding used for submission and polling.
func AsyncJobOwnership(ctx context.Context) (scope string, required bool) {
	scope, configured := ctx.Value(asyncOwnerKey).(string)
	required = ctx.Value(asyncOwnershipRequiredKey) == true
	return scope, required || configured
}
