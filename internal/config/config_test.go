package config

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/caarlos0/env/v11"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setRequired sets the two login settings, the database, the business Redis, the idempotency hash key and the Jupiter
// fee wallet that every config load in release mode needs.
func setRequired(t *testing.T) {
	t.Helper()
	t.Setenv("AUTH_USER_ISSUER", "https://auth.example")
	t.Setenv("AUTH_USER_JWKS_URL", "https://auth.example/.well-known/jwks.json")
	t.Setenv("REDIS_BUSINESS_ADDRS", "business.redis:6379")
	t.Setenv("POSTGRES_HOST", "db.internal")
	t.Setenv("POSTGRES_USER", "routing")
	t.Setenv("POSTGRES_DB", "ultrafinance")
	t.Setenv("IDEMPOTENCY_HASH_KEY", "test-hash-key")
	t.Setenv("JUPITER_FEE_OWNER", testFeeOwner)
}

// testFeeOwner is a wallet address standing in for the Jupiter fee wallet.
const testFeeOwner = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"

// TestAuthConfig checks login settings are required and service issuers are listed and validated correctly.
func TestAuthConfig(t *testing.T) {
	t.Run("requires user issuer", func(t *testing.T) {
		_, err := Load()
		require.ErrorContains(t, err, "AUTH_USER_ISSUER")
		assert.ErrorContains(t, err, "AUTH_USER_JWKS_URL")
	})

	t.Run("issuers", func(t *testing.T) {
		setRequired(t)
		t.Setenv("AUTH_SERVICE_ISSUERS", "wallet-service=https://wallet.example/jwks,vendoring-service=https://vendoring.example/jwks")
		t.Setenv("AUTH_TRUSTED_SERVICE_ISSUERS", "wallet-service")
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, []auth.Issuer{
			{Name: "https://auth.example", JWKSURL: "https://auth.example/.well-known/jwks.json", Kind: auth.User, AllowedAlgs: []string{"EdDSA", "ES256"}},
			{Name: "vendoring-service", JWKSURL: "https://vendoring.example/jwks", Kind: auth.Service},
			{Name: "wallet-service", JWKSURL: "https://wallet.example/jwks", Kind: auth.Service, TrustAllAccounts: true},
		}, cfg.Auth.Issuers())

		tests := []struct {
			name     string
			env      map[string]string
			expected string
		}{
			{name: "unknown trusted issuer", env: map[string]string{"AUTH_TRUSTED_SERVICE_ISSUERS": "ledger-service"}, expected: "AUTH_TRUSTED_SERVICE_ISSUERS"},
			{name: "service reuses user issuer", env: map[string]string{"AUTH_SERVICE_ISSUERS": "https://auth.example=https://x.example/jwks", "AUTH_TRUSTED_SERVICE_ISSUERS": ""}, expected: "AUTH_USER_ISSUER"},
			{name: "negative skew", env: map[string]string{"AUTH_CLOCK_SKEW": "-1s"}, expected: "AUTH_CLOCK_SKEW"},
			{name: "hs256 user tokens", env: map[string]string{"AUTH_USER_ALGORITHMS": "HS256"}, expected: "AUTH_USER_ALGORITHMS"},
			{name: "none user tokens", env: map[string]string{"AUTH_USER_ALGORITHMS": "none"}, expected: "AUTH_USER_ALGORITHMS"},
			{name: "unsupported rsa method", env: map[string]string{"AUTH_USER_ALGORITHMS": "RS256,PS256"}, expected: "AUTH_USER_ALGORITHMS"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				for k, v := range tt.env {
					t.Setenv(k, v)
				}
				_, err := Load()
				assert.ErrorContains(t, err, tt.expected)
			})
		}
	})
}

// TestStytchUserIssuer checks RS256 is turned on for the Stytch user issuer only when AUTH_USER_ALGORITHMS lists it, and never for service issuers.
func TestStytchUserIssuer(t *testing.T) {
	setRequired(t)
	t.Setenv("AUTH_USER_ISSUER", "stytch.com/project-live-00000000-0000-0000-0000-000000000000")
	t.Setenv("AUTH_USER_JWKS_URL", "https://api.stytch.com/v1/b2b/sessions/jwks/project-live-00000000-0000-0000-0000-000000000000")
	t.Setenv("AUTH_USER_ALGORITHMS", "RS256")
	t.Setenv("AUTH_USER_AUDIENCE", "project-live-00000000-0000-0000-0000-000000000000")
	t.Setenv("AUTH_SERVICE_ISSUERS", "wallet-service=https://wallet.example/jwks")
	cfg, err := Load()
	require.NoError(t, err)
	issuers := cfg.Auth.Issuers()
	assert.Equal(t, []string{"RS256"}, issuers[0].AllowedAlgs)
	assert.Equal(t, "project-live-00000000-0000-0000-0000-000000000000", issuers[0].Audience)
	assert.Equal(t, "ultrafinance-routing-service", cfg.Auth.Audience)
	assert.Empty(t, issuers[1].AllowedAlgs)
	_, err = auth.NewJWKSFetcher(issuers...)
	require.NoError(t, err)
}

// TestWalletConfig checks the wallet service settings need the routing service's signing key and fit the write timeout.
func TestWalletConfig(t *testing.T) {
	setRequired(t)
	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.Wallet.URL, "no wallet service by default")

	t.Setenv("WALLET_URL", "https://wallet.internal")
	_, err = Load()
	assert.ErrorContains(t, err, "AUTH_SIGNING_KEY")

	t.Setenv("AUTH_SIGNING_KEY", "c2VlZA==")
	_, err = Load()
	assert.ErrorContains(t, err, "AUTH_SIGNING_KEY_ID")

	t.Setenv("AUTH_SIGNING_KEY_ID", "k1")
	cfg, err = Load()
	require.NoError(t, err)
	assert.Equal(t, "ultrafinance-wallet-service", cfg.Wallet.Audience)

	t.Setenv("WALLET_TIMEOUT", "60s")
	_, err = Load()
	assert.ErrorContains(t, err, "WRITE_TIMEOUT")

	t.Setenv("WALLET_TIMEOUT", "10s")
	t.Setenv("WALLET_URL", "http://wallet.internal")
	_, err = Load()
	assert.ErrorContains(t, err, "WALLET_URL")
}

// TestVendoringConfig checks the vendoring service settings are optional, need the routing service's signing key,
// default the audience and refuse an unsafe URL, and that no login issuer may be named apikey.
func TestVendoringConfig(t *testing.T) {
	setRequired(t)
	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.Vendoring.URL, "API keys are answered 503 by default")

	t.Setenv("VENDORING_URL", "https://vendoring.internal")
	_, err = Load()
	assert.ErrorContains(t, err, "VENDORING_URL needs AUTH_SIGNING_KEY")

	t.Setenv("AUTH_SIGNING_KEY", "c2VlZA==")
	t.Setenv("AUTH_SIGNING_KEY_ID", "k1")
	cfg, err = Load()
	require.NoError(t, err)
	assert.Equal(t, "ultrafinance-vendoring-service", cfg.Vendoring.Audience)
	assert.Equal(t, 5*time.Second, cfg.Vendoring.Timeout)

	t.Setenv("VENDORING_URL", "http://vendoring.internal")
	_, err = Load()
	assert.ErrorContains(t, err, "VENDORING_URL")

	t.Setenv("VENDORING_URL", "")
	t.Setenv("AUTH_SERVICE_ISSUERS", "apikey=https://evil.example/jwks")
	_, err = Load()
	assert.ErrorContains(t, err, "apikey")
}

// TestRedisConfig checks the business and data Redis are read separately, that rate limits need the business one
// unless the in-process limiter is allowed, that the allowance is refused with GIN_MODE release even with Redis set,
// and that Postgres is always required.
func TestRedisConfig(t *testing.T) {
	setRequired(t)
	t.Setenv("REDIS_BUSINESS_DB", "1")
	t.Setenv("REDIS_DATA_ADDRS", "data-a.redis:6379,data-b.redis:6379")
	t.Setenv("REDIS_DATA_DB", "2")
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, Redis{Addrs: []string{"business.redis:6379"}, DB: 1}, cfg.Redis.Business)
	assert.Equal(t, Redis{Addrs: []string{"data-a.redis:6379", "data-b.redis:6379"}, DB: 2}, cfg.Redis.Data)
	assert.Equal(t, "ultrafinance-routing-service", cfg.Redis.Business.Kit(cfg.Server.ServiceName).Namespace)

	t.Setenv("REDIS_BUSINESS_ADDRS", "")
	_, err = Load()
	assert.ErrorContains(t, err, "REDIS_BUSINESS_ADDRS")

	t.Setenv("IDEMPOTENCY_ALLOW_MEMORY", "true")
	_, err = Load()
	assert.ErrorContains(t, err, "GIN_MODE release")

	t.Setenv("REDIS_BUSINESS_ADDRS", "business.redis:6379")
	_, err = Load()
	assert.ErrorContains(t, err, "GIN_MODE release", "release refuses the memory allowance even with Redis set")

	t.Setenv("GIN_MODE", "debug")
	t.Setenv("REDIS_BUSINESS_ADDRS", "")
	cfg, err = Load()
	require.NoError(t, err)
	assert.False(t, cfg.Redis.Business.Enabled())
	assert.Equal(t, "db.internal", cfg.Postgres.Kit(cfg.Server.ServiceName).Host)

	t.Setenv("POSTGRES_HOST", "")
	_, err = Load()
	assert.ErrorContains(t, err, "POSTGRES_HOST")
}

// TestServerConfig checks unsafe server settings and upstream addresses stop the service from starting.
func TestServerConfig(t *testing.T) {
	t.Run("validate", func(t *testing.T) {
		setRequired(t)
		cfg, err := Load()
		require.NoError(t, err)

		tests := []struct {
			name     string
			mutate   func(s *Server)
			expected string
		}{
			{name: "shutdown shorter than request plus confirm", mutate: func(s *Server) { s.ShutdownTimeout = s.RequestTimeout + s.Solana.ConfirmTimeout - time.Second }, expected: "SHUTDOWN_TIMEOUT"},
			{name: "confirm timeout too long", mutate: func(s *Server) { s.Solana.ConfirmTimeout = 2 * time.Minute }, expected: "SOLANA_CONFIRM_TIMEOUT"},
			{name: "http write timeout not above write timeout", mutate: func(s *Server) { s.HTTPWriteTimeout = s.WriteTimeout }, expected: "HTTP_WRITE_TIMEOUT"},
			{name: "no keys per caller", mutate: func(s *Server) { s.IdempotencyPerCaller = 0 }, expected: "IDEMPOTENCY_MAX_KEYS_PER_CALLER"},
			{name: "claim lock within write timeout", mutate: func(s *Server) { s.IdempotencyLock = s.WriteTimeout }, expected: "IDEMPOTENCY_LOCK"},
			{name: "zero rate limit", mutate: func(s *Server) { s.RateLimitRPS = 0 }, expected: "RATE_LIMIT_RPS"},
			{name: "zero rate burst", mutate: func(s *Server) { s.RateLimitBurst = 0 }, expected: "RATE_LIMIT_BURST"},
			{name: "attempt timeout above client timeout", mutate: func(s *Server) { s.UpstreamAttemptTimeout = s.HTTPClientTimeout + time.Second }, expected: "UPSTREAM_ATTEMPT_TIMEOUT"},
			{name: "no price max age", mutate: func(s *Server) { s.PriceMaxAge = 0 }, expected: "VENUE_PRICE_MAX_AGE"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				s := cfg.Server
				tt.mutate(&s)
				assert.ErrorContains(t, s.Validate(), tt.expected)
			})
		}

		t.Setenv("SHUTDOWN_TIMEOUT", "30s")
		_, err = Load()
		assert.ErrorContains(t, err, "SHUTDOWN_TIMEOUT")
	})

	t.Run("upstream fallbacks", func(t *testing.T) {
		setRequired(t)
		t.Setenv("SOLANA_RPC_FALLBACK_URLS", "")
		cfg, err := Load()
		require.NoError(t, err)
		assert.Equal(t, []string{"https://api.mainnet-beta.solana.com"}, cfg.Server.SolanaRPCFallbackURLs)

		t.Setenv("SOLANA_RPC_URL", "https://user:pw@rpc.example.com")
		_, err = Load()
		assert.ErrorContains(t, err, "solana rpc")

		t.Setenv("SOLANA_RPC_URL", "https://rpc.example.com/v2/key?api-key=SECRET")
		_, err = Load()
		require.NoError(t, err)

		t.Setenv("HYPERLIQUID_API_URL", "https://api.hyperliquid-testnet.xyz")
		_, err = Load()
		assert.ErrorContains(t, err, "same network")

		t.Setenv("HYPERLIQUID_API_FALLBACK_URLS", "https://api.hyperliquid-testnet.xyz")
		_, err = Load()
		require.NoError(t, err)
	})
}

// TestIdempotencyHashKey checks GIN_MODE release refuses to start without IDEMPOTENCY_HASH_KEY while debug starts without it.
func TestIdempotencyHashKey(t *testing.T) {
	setRequired(t)
	t.Setenv("IDEMPOTENCY_HASH_KEY", "")
	_, err := Load()
	require.ErrorContains(t, err, "IDEMPOTENCY_HASH_KEY is required with GIN_MODE release")

	t.Setenv("GIN_MODE", "debug")
	cfg, err := Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.Server.IdempotencyHashKey)

	t.Setenv("GIN_MODE", "release")
	t.Setenv("IDEMPOTENCY_HASH_KEY", "k")
	_, err = Load()
	require.NoError(t, err)
}

// TestJupiterFeeOwner checks GIN_MODE release refuses to start without JUPITER_FEE_OWNER while debug starts without it,
// and that the price max age defaults to a minute.
func TestJupiterFeeOwner(t *testing.T) {
	setRequired(t)
	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, time.Minute, cfg.Server.PriceMaxAge)

	t.Setenv("JUPITER_FEE_OWNER", "")
	_, err = Load()
	require.ErrorContains(t, err, "JUPITER_FEE_OWNER is required with GIN_MODE release")

	t.Setenv("GIN_MODE", "debug")
	cfg, err = Load()
	require.NoError(t, err)
	assert.Empty(t, cfg.Jupiter.FeeOwner)
}

// TestLoadDatabaseNeedsOnlyDatabase checks the migrate command starts with only the database settings, no login, Redis or hash key.
func TestLoadDatabaseNeedsOnlyDatabase(t *testing.T) {
	_, err := LoadDatabase()
	require.ErrorContains(t, err, "POSTGRES_HOST")
	t.Setenv("POSTGRES_HOST", "db.internal")
	t.Setenv("POSTGRES_USER", "routing")
	t.Setenv("POSTGRES_DB", "routing")
	cfg, err := LoadDatabase()
	require.NoError(t, err)
	assert.Equal(t, "routing", cfg.Postgres.Database)
}

// envExampleKeys reads the setting names listed in the .env.example file.
func envExampleKeys(t *testing.T) []string {
	f, err := os.Open("../../.env.example")
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	var keys []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, ok := strings.Cut(line, "=")
		require.True(t, ok, line)
		keys = append(keys, key)
	}
	require.NoError(t, sc.Err())
	return keys
}

// TestEnvExampleMatchesConfig checks that .env.example lists exactly the settings the code reads, with no duplicates.
func TestEnvExampleMatchesConfig(t *testing.T) {
	var cfg Config
	var tags []string
	for _, target := range []any{&cfg.Server, &cfg.Auth, &cfg.Postgres, &cfg.Redis, &cfg.World, &cfg.Phoenix, &cfg.Hyperliquid, &cfg.Jupiter, &cfg.JupiterPM, &cfg.Wallet, &cfg.Stream} {
		params, err := env.GetFieldParams(target)
		require.NoError(t, err)
		for _, p := range params {
			tags = append(tags, p.Key)
		}
	}
	keys := envExampleKeys(t)
	for _, k := range keys {
		assert.Contains(t, tags, k, ".env.example key %s has no env tag", k)
	}
	for _, tag := range tags {
		assert.Contains(t, keys, tag, "env tag %s missing from .env.example", tag)
	}
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	assert.Len(t, slices.Compact(sorted), len(keys), "duplicate keys in .env.example")
}
