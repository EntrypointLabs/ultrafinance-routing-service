// Checks the routing service's migrations on a fresh database (skipped without POSTGRES_TEST_DSN): they create
// idempotency_key, limit_counter and the agent spend tables, drop the retired copy_order, running them again changes
// nothing, and rate limits counted in Postgres alone work against a database built only from these migrations.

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

// TestMigrationsCreateTables checks a fresh database gets every table from routing's migrations, that copy_order is gone, and a second run applies nothing.
func TestMigrationsCreateTables(t *testing.T) {
	db := testdb.New(t)
	ctx := context.Background()
	var tables []string
	err := db.NewRaw(`select t.tablename from pg_tables t
		where t.schemaname = current_schema() and t.tablename in ('idempotency_key', 'limit_counter', 'agent_spend_day', 'agent_spend_order', 'copy_order')
		order by t.tablename`).Scan(ctx, &tables)
	require.NoError(t, err)
	assert.Equal(t, []string{"agent_spend_day", "agent_spend_order", "idempotency_key", "limit_counter"}, tables)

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
