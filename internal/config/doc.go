// Package config reads the routing service's settings from the environment.
//
// # How it works
//
// Load fills every section (server, auth, upstream failover, the wallet service
// that signs Hyperliquid trades, and each venue: Hyperliquid, Phoenix, World,
// Solana) from environment variables with their defaults, then checks each
// section. Any missing or invalid setting stops the service before it starts;
// the README's Environment section lists every variable. Postgres (POSTGRES_*)
// is routing's own database, built by its migrations and never the business
// database: it is required, holds Idempotency-Keys and is the source of truth
// for rate limits. GIN_MODE release refuses to start without
// IDEMPOTENCY_HASH_KEY. LoadDatabase reads only the server and database
// settings, for the migrate command. There are two
// Redis instances: business (REDIS_BUSINESS_*) counts rate limits first and is
// required unless IDEMPOTENCY_ALLOW_MEMORY opts into in-process rate limits
// outside GIN_MODE release, and data (REDIS_DATA_*) is reserved for upcoming
// websocket and market-data caching, never business state; it is parsed but
// not connected yet, and venue catalogs are cached in process.
package config
