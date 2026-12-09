// Checks copied orders against a real Postgres (skipped without POSTGRES_TEST_DSN): an order is recorded once, moves
// between pending, placed and skipped only as allowed, and the volume read adds up one app's orders within its window.

package copytrade

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/testdb"
)

// copyOf returns a copied order of app 12 under the given key, priced at notional.
func copyOf(key, notional string) Order {
	return Order{AppID: 12, Key: key, TraderID: uuid.NewString(), LeaderOrderID: "lead-1", Account: "acct1", Venue: "phoenix", Symbol: "BTC-PERP", NotionalUSD: notional}
}

// statusOf returns the state of app 12's copied order under key.
func statusOf(t *testing.T, s *Store, key string) string {
	t.Helper()
	var status string
	require.NoError(t, s.db.NewRaw("select o.status from copy_order o where o.app_id = 12 and o.order_key = ?", key).Scan(context.Background(), &status))
	return status
}

// TestOpenAndClose checks an order is recorded once however often it is retried, a placed order stays placed, only a pending order can be skipped, a retry that goes through after a skip counts as placed, and a bad notional or status is refused.
func TestOpenAndClose(t *testing.T) {
	ctx := context.Background()
	s := New(testdb.New(t).DB)
	placed := copyOf("phoenix a", "60.5")
	for range 3 {
		require.NoError(t, s.Open(ctx, placed))
	}
	assert.Equal(t, Pending, statusOf(t, s, placed.Key))
	for range 2 {
		require.NoError(t, s.Close(ctx, placed, Placed))
	}
	require.NoError(t, s.Close(ctx, placed, Skipped))
	assert.Equal(t, Placed, statusOf(t, s, placed.Key), "a placed order is never skipped")
	require.NoError(t, s.Open(ctx, placed))

	retried := copyOf("phoenix b", "")
	require.NoError(t, s.Open(ctx, retried))
	require.NoError(t, s.Close(ctx, retried, Skipped))
	assert.Equal(t, Skipped, statusOf(t, s, retried.Key))
	retried.NotionalUSD = "39.5"
	require.NoError(t, s.Open(ctx, retried))
	require.NoError(t, s.Close(ctx, retried, Placed))
	assert.Equal(t, Placed, statusOf(t, s, retried.Key), "a retry that goes through counts as placed")

	skipped := copyOf("phoenix c", "1000")
	require.NoError(t, s.Open(ctx, skipped))
	require.NoError(t, s.Close(ctx, skipped, Skipped))
	require.NoError(t, s.Open(ctx, copyOf("phoenix d", "500")))

	v, err := s.Volume(ctx, 12, 30)
	require.NoError(t, err)
	assert.Equal(t, Volume{CopiedVolumeUSD: "100.00", CopiedOrders: 2, SkippedOrders: 1}, v, "pending orders count as neither")
	v, err = s.Volume(ctx, 13, 30)
	require.NoError(t, err)
	assert.Equal(t, Volume{CopiedVolumeUSD: "0.00"}, v, "another app has its own figures")

	require.ErrorIs(t, s.Open(ctx, copyOf("phoenix e", "-1")), ErrBadNotional)
	require.ErrorIs(t, s.Open(ctx, copyOf("phoenix e", "lots")), ErrBadNotional)
	require.Error(t, s.Close(ctx, placed, "copied"))
}

// TestVolumeWindow checks only orders recorded within the last days are added up.
func TestVolumeWindow(t *testing.T) {
	ctx := context.Background()
	s := New(testdb.New(t).DB)
	for _, key := range []string{"phoenix old", "phoenix new"} {
		o := copyOf(key, "25")
		require.NoError(t, s.Open(ctx, o))
		require.NoError(t, s.Close(ctx, o, Placed))
	}
	_, err := s.db.NewRaw("update copy_order set created_at = now() - interval '10 days' where order_key = ?", "phoenix old").Exec(ctx)
	require.NoError(t, err)

	v, err := s.Volume(ctx, 12, 7)
	require.NoError(t, err)
	assert.Equal(t, Volume{CopiedVolumeUSD: "25.00", CopiedOrders: 1}, v)
	v, err = s.Volume(ctx, 12, 30)
	require.NoError(t, err)
	assert.Equal(t, Volume{CopiedVolumeUSD: "50.00", CopiedOrders: 2}, v)

	s.now = func() time.Time { return time.Now().Add(60 * 24 * time.Hour) }
	v, err = s.Volume(ctx, 12, 30)
	require.NoError(t, err)
	assert.Equal(t, Volume{CopiedVolumeUSD: "0.00"}, v)
}
