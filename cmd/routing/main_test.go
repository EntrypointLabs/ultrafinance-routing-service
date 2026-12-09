// Tests for the service's startup wiring: the venue clients build from a release config, and Jupiter is
// handed Hyperliquid's mid prices so its second price check is live.

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// TestVenueClients checks the startup path builds all four venues, which jupiter.New only allows with a mid price source.
func TestVenueClients(t *testing.T) {
	t.Setenv("AUTH_USER_ISSUER", "https://auth.example")
	t.Setenv("AUTH_USER_JWKS_URL", "https://auth.example/.well-known/jwks.json")
	t.Setenv("REDIS_BUSINESS_ADDRS", "business.redis:6379")
	t.Setenv("POSTGRES_HOST", "db.internal")
	t.Setenv("POSTGRES_USER", "routing")
	t.Setenv("POSTGRES_DB", "ultrafinance")
	t.Setenv("IDEMPOTENCY_HASH_KEY", "test-hash-key")
	t.Setenv("JUPITER_FEE_OWNER", "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM")
	cfg, err := config.Load()
	require.NoError(t, err)
	sol := func(venue.Name) *solana.Client { return nil }

	clients, jup, err := venueClients(cfg, venue.HTTP{}, sol, signer.Unconfigured{}, nil, nil, zap.NewNop())

	require.NoError(t, err)
	require.NotNil(t, jup)
	for _, name := range []venue.Name{venue.World, venue.Phoenix, venue.Hyperliquid, venue.Jupiter} {
		assert.Contains(t, clients, name)
	}
	assert.Same(t, jup, clients[venue.Jupiter])
}
