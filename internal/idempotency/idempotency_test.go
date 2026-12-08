// Checks the Idempotency-Key store on a database built only from routing's migrations (skipped without POSTGRES_TEST_DSN): two
// replicas share keys and one answer, a caller at its cap is refused new keys while replays, other callers and freed
// keys pass, and the middleware counts keys against the signed-in caller.

package idempotency

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/idempotency"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/testdb"
)

// testDB returns a fresh database built only from the routing service's own migrations.
func testDB(t *testing.T) *bun.DB {
	t.Helper()
	return testdb.New(t).DB
}

// replicas returns two stores on one database, as two replicas of the service would have, each capped at most.
func replicas(t *testing.T, most int) (*idempotency.KeyStore, *idempotency.KeyStore) {
	t.Helper()
	db := testDB(t)
	return New(db, "routing", time.Minute, []byte("k"), most), New(db, "routing", time.Minute, []byte("k"), most)
}

// claimDone claims key for caller and stores a 201 answer for it.
func claimDone(t *testing.T, s *idempotency.KeyStore, caller, key string) {
	t.Helper()
	ctx := WithCaller(context.Background(), caller)
	rec, outcome, err := s.Claim(ctx, key, "fp", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimAcquired, outcome)
	rec.Completed, rec.Status, rec.Body = true, http.StatusCreated, []byte(`{"ok":true}`)
	require.NoError(t, s.Complete(ctx, key, rec, time.Hour))
}

// TestReplicasShareKeys checks keys kept in Postgres are shared by every replica: an answer stored by one is replayed by another.
func TestReplicasShareKeys(t *testing.T) {
	a, b := replicas(t, 10)
	claimDone(t, a, "user|1", "k1")
	rec, outcome, err := b.Claim(WithCaller(context.Background(), "user|1"), "k1", "fp", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, middleware.ClaimReplay, outcome)
	assert.Equal(t, http.StatusCreated, rec.Status)

	_, outcome, err = b.Claim(WithCaller(context.Background(), "user|1"), "k1", "other", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, middleware.ClaimMismatch, outcome)
}

// TestCallerCap checks one caller cannot hold more than its cap of live keys across replicas, while replays, other
// callers and freed keys still go through.
func TestCallerCap(t *testing.T) {
	a, b := replicas(t, 2)
	ctx := WithCaller(context.Background(), "user|1")
	claimDone(t, a, "user|1", "k1")
	claimDone(t, b, "user|1", "k2")

	_, _, err := a.Claim(ctx, "k3", "fp", time.Hour)
	require.ErrorIs(t, err, ErrCallerFull)
	require.ErrorIs(t, err, middleware.ErrIdempotencyStoreFull)

	_, outcome, err := b.Claim(ctx, "k1", "fp", time.Hour)
	require.NoError(t, err)
	assert.Equal(t, middleware.ClaimReplay, outcome, "a caller at the cap still replays its own keys")

	claimDone(t, b, "user|2", "k3")

	running, _, err := a.Claim(WithCaller(context.Background(), "user|3"), "r1", "fp", time.Hour)
	require.NoError(t, err)
	claimDone(t, a, "user|3", "r2")
	_, _, err = a.Claim(WithCaller(context.Background(), "user|3"), "r3", "fp", time.Hour)
	require.ErrorIs(t, err, ErrCallerFull)
	require.NoError(t, a.Release(WithCaller(context.Background(), "user|3"), "r1", running.Token))
	claimDone(t, b, "user|3", "r3")
}

// TestScope checks the middleware counts keys against the signed-in caller: a third new key from one caller is
// refused with 503 while another caller's first key goes through.
func TestScope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a, _ := replicas(t, 2)
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set("caller", c.GetHeader("X-Caller")) })
	guard := middleware.Idempotency(time.Hour, middleware.WithIdempotencyStore(a), middleware.WithKeyScope(func(c *gin.Context) string { return c.GetString("caller") }))
	engine.POST("/orders", Scope(guard, func(c *gin.Context) string { return c.GetString("caller") }), func(c *gin.Context) {
		c.JSON(http.StatusCreated, gin.H{"ok": true})
	})
	send := func(caller string, key int) int {
		req := httptest.NewRequest(http.MethodPost, "/orders", nil)
		req.Header.Set("X-Caller", caller)
		req.Header.Set(middleware.IdempotencyKeyHeader, strconv.Itoa(key))
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w.Code
	}
	assert.Equal(t, http.StatusCreated, send("user|1", 1))
	assert.Equal(t, http.StatusCreated, send("user|1", 2))
	assert.Equal(t, http.StatusServiceUnavailable, send("user|1", 3))
	assert.Equal(t, http.StatusCreated, send("user|1", 1), "a replay still answers")
	assert.Equal(t, http.StatusCreated, send("user|2", 1))
}
