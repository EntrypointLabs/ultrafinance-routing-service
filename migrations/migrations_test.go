// Checks the routing service's migrations on a fresh database (skipped without POSTGRES_TEST_DSN): they create
// idempotency_key, limit_counter, the agent spend tables and copy_order, running them again changes nothing, and rate
// limits counted in Postgres alone work against a database built only from these migrations.

package migrations_test

import (
	"context"
	"testing"

	"github.com/EntrypointLabs/ultrafinance-kit/counter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/migrate"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-routing-service/migrations"
)

// TestMigrationsCreateTables checks a fresh database gets every table from routing's migrations, that copy_order refuses an unknown status and a negative notional, and a second run applies nothing.
func TestMigrationsCreateTables(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	var tables []string
	err := db.NewRaw(`select t.tablename from pg_tables t
		where t.schemaname = current_schema() and t.tablename in ('idempotency_key', 'limit_counter', 'agent_spend_day', 'agent_spend_order', 'copy_order')
		order by t.tablename`).Scan(ctx, &tables)
	require.NoError(t, err)
	assert.Equal(t, []string{"agent_spend_day", "agent_spend_order", "copy_order", "idempotency_key", "limit_counter"}, tables)

	insert := `insert into copy_order (app_id, order_key, copy_trader_id, leader_order_id, account, venue, symbol, notional_usd, status)
		values (1, ?, '0193f6a2-0000-7000-8000-000000000001', 'lead-1', 'acct', 'phoenix', 'BTC-PERP', ?::numeric, ?)`
	_, err = db.NewRaw(insert, "phoenix k1", "10", "pending").Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(insert, "phoenix k1", "10", "pending").Exec(ctx)
	require.Error(t, err, "one row per app and order key")
	_, err = db.NewRaw(insert, "phoenix k2", "10", "copied").Exec(ctx)
	require.Error(t, err, "an unknown status is refused")
	_, err = db.NewRaw(insert, "phoenix k3", "-1", "placed").Exec(ctx)
	require.Error(t, err, "a negative notional is refused")

	list, err := migrations.New()
	require.NoError(t, err)
	group, err := migrate.NewMigrator(db.DB, list).Migrate(ctx)
	require.NoError(t, err)
	assert.True(t, group.IsZero(), "nothing is applied twice")
}

// TestRateLimitsCountInRoutingDatabase checks the rate limit store counts in routing's own limit_counter while Redis is absent, refusing past the burst.
func TestRateLimitsCountInRoutingDatabase(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	store := counter.New(nil, db.DB, "ultrafinance-routing-service:", zap.NewNop())
	for range 2 {
		wait, err := store.Take(ctx, "principal:user|1", 0.001, 2)
		require.NoError(t, err)
		require.Zero(t, wait)
	}
	wait, err := store.Take(ctx, "principal:user|1", 0.001, 2)
	require.NoError(t, err)
	assert.Positive(t, wait, "the third request in the window waits")

	n, err := db.NewSelect().Table("limit_counter").Count(ctx)
	require.NoError(t, err)
	assert.Positive(t, n)
	wait, err = store.Take(ctx, "principal:user|2", 0.001, 2)
	require.NoError(t, err)
	assert.Zero(t, wait, "another principal has its own allowance")
}
