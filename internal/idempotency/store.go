// Package idempotency builds the routing service's Idempotency-Key store: the kit's Postgres key store, namespaced by
// service name and capped per caller, with the caller read from the request context that Scope fills in.
package idempotency

import (
	"context"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun"
)

var ErrCallerFull = idempotency.ErrCallerFull

// callerKey is the context key the caller's identity is kept under.
type callerKey struct{}

// WithCaller returns a copy of ctx that names who is making the request.
func WithCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// callerFrom returns the caller named in ctx, or an empty string when none is.
func callerFrom(ctx context.Context) string {
	caller, _ := ctx.Value(callerKey{}).(string)
	return caller
}

// Scope runs next with the caller, as named by caller, in the request context so the store can count its keys.
func Scope(next gin.HandlerFunc, caller func(*gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = c.Request.WithContext(WithCaller(c.Request.Context(), caller(c)))
		next(c)
	}
}

// New returns a store in Postgres under namespace whose claims hold their key for lock, with request fingerprints
// keyed by hashKey and at most perCaller live keys per caller.
func New(db bun.IDB, namespace string, lock time.Duration, hashKey []byte, perCaller int) *idempotency.KeyStore {
	return idempotency.NewKeys(db, lock, hashKey, callerFrom, perCaller, idempotency.WithNamespace(namespace))
}
