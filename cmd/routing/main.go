// Package main runs the routing service: the HTTP API, or with the migrate argument only the database migrations.
// @title UltraFinance Routing Service API
// @version 1.0
// @description Routes market data, account queries and order flow to World, Phoenix, Hyperliquid, Jupiter and Jupiter prediction markets behind one REST API. Every route except /healthz and /docs needs either a login JWT or a business API key, both sent as "Bearer <token>" in the Authorization header. An API key (uf_sk_..., uf_pk_...) needs markets:read for venues and market data, trading:read for account reads and quotes, and trading:write for orders, cancels and collateral moves; test keys (uf_sk_test_...) may read but never write (403 test_key_read_only), and a key acts only on wallets of its own business's customers (403 otherwise). A JWT keeps its own rules: any valid token reads market data and acts on its own wallets.
// @BasePath /
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description Login JWT, sent as "Bearer <jwt>".
// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name Authorization
// @description Business API key, sent as "Bearer uf_sk_live_..." (secret), "Bearer uf_pk_live_..." (publishable, markets:read only) or a test key. Checked by the vendoring service; refused keys answer 401 invalid_api_key or 403 ip_not_allowed / origin_not_allowed, and 503 auth_unavailable when the check cannot run.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/counter"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	kitredis "github.com/EntrypointLabs/ultrafinance-kit/redis"
	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun/migrate"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/copytrade"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/idempotency"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/spend"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/stream"
	"github.com/EntrypointLabs/ultrafinance-routing-service/migrations"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiter"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiterpm"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/phoenix"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/vendoring"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/wallet"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/world"
)

// migrateCommand is the argument that applies database migrations instead of serving requests.
const migrateCommand = "migrate"

// main loads settings, sets up logging, runs the chosen command and exits with an error code if it fails.
func main() {
	migrating := len(os.Args) > 1 && os.Args[1] == migrateCommand
	load := config.Load
	if migrating {
		load = config.LoadDatabase
	}
	cfg, err := load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log, err := logger.New(logger.Config{
		Level:   cfg.Server.LogLevel,
		Format:  cfg.Server.LogFormat,
		Service: cfg.Server.ServiceName,
		Version: cfg.Server.ServiceVersion,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, fmt.Errorf("logger: %w", err))
		os.Exit(1)
	}
	zap.ReplaceGlobals(log)
	if migrating {
		err = migrateDatabase(cfg, log)
	} else {
		err = run(cfg, log)
	}
	if err != nil {
		log.Error("routing service stopped", zap.Error(err))
	}
	if syncErr := log.Sync(); syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) && !errors.Is(syncErr, syscall.ENOTTY) {
		fmt.Fprintln(os.Stderr, fmt.Errorf("logger sync: %w", syncErr))
	}
	if err != nil {
		os.Exit(1)
	}
}

// migrateDatabase connects to routing's own database and applies every migration that has not run yet, one replica at a time.
func migrateDatabase(cfg config.Config, log *zap.Logger) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := postgres.New(ctx, cfg.Postgres.Kit(cfg.Server.ServiceName))
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("postgres: close: %w", closeErr))
		}
	}()
	list, err := migrations.New()
	if err != nil {
		return fmt.Errorf("migrations: %w", err)
	}
	group, err := postgres.Migrate(ctx, db.DB, "routing:migrate", migrate.NewMigrator(db.DB, list), nil)
	if err != nil {
		return err
	}
	log.Info("migrations applied", zap.Stringer("group", group))
	return nil
}

// venueClients builds the World, Phoenix, Hyperliquid, Jupiter and Jupiter prediction market clients by name, giving Jupiter Hyperliquid's mid prices as its second price source and the three Solana swap venues the wallet's booked fills.
func venueClients(cfg config.Config, h venue.HTTP, sol func(venue.Name) *solana.Client, trades signer.Hyperliquid, fees signer.SpotFeeSource, fills venue.FillSource, log *zap.Logger) (map[venue.Name]venue.Client, *jupiter.Client, error) {
	worldClient, err := world.New(cfg.World, h, sol(venue.World), log)
	if err != nil {
		return nil, nil, err
	}
	phoenixClient, err := phoenix.New(cfg.Phoenix, h, sol(venue.Phoenix), log)
	if err != nil {
		return nil, nil, err
	}
	hyperliquidClient, err := hyperliquid.New(cfg.Hyperliquid, h, trades, log)
	if err != nil {
		return nil, nil, err
	}
	if cfg.Jupiter.FeeOwner == "" {
		log.Warn("JUPITER_FEE_OWNER not set: Jupiter swaps carry no platform fee")
	}
	jupiterClient, err := jupiter.New(cfg.Jupiter, h, sol(venue.Jupiter), fees, hyperliquidClient, log)
	if err != nil {
		return nil, nil, err
	}
	jupiterPMClient, err := jupiterpm.New(cfg.JupiterPM, h, sol(venue.JupiterPM), log)
	if err != nil {
		return nil, nil, err
	}
	worldClient.Recorded.Source, jupiterClient.Recorded.Source, jupiterPMClient.Recorded.Source = fills, fills, fills
	clients := map[venue.Name]venue.Client{}
	for _, c := range []venue.Client{worldClient, phoenixClient, hyperliquidClient, jupiterClient, jupiterPMClient} {
		clients[c.Name()] = c
	}
	return clients, jupiterClient, nil
}

// run builds every venue client and the HTTP API, serves requests and shuts down cleanly on a stop signal.
func run(cfg config.Config, log *zap.Logger) (err error) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fetcher, err := auth.NewJWKSFetcher(cfg.Auth.Issuers()...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := fetcher.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("auth: closing jwks fetcher: %w", closeErr))
		}
	}()
	if err := fetcher.FetchOnStartup(ctx); err != nil {
		return err
	}
	if pending := fetcher.Pending(); len(pending) > 0 {
		log.Warn("service signing keys not reachable yet; they load on first use", zap.Strings("jwks", pending))
	}
	upstreams := fetcher.Upstreams()
	upstreams["solana rpc"] = firstURL(cfg.Server.SolanaRPCURL, cfg.Server.SolanaRPCFallbackURLs)
	upstreams["hyperliquid"] = firstURL(cfg.Hyperliquid.APIURL, cfg.Hyperliquid.APIFallbackURLs)
	upstreams["jupiter"] = firstURL(cfg.Jupiter.APIURL, cfg.Jupiter.APIFallbackURLs)
	upstreams["jupiter pm"] = firstURL(cfg.JupiterPM.APIURL, cfg.JupiterPM.APIFallbackURLs)
	upstreams["phoenix"] = firstURL(cfg.Phoenix.APIURL, cfg.Phoenix.APIFallbackURLs)
	upstreams["world markets"] = firstURL(cfg.World.MarketsURL, cfg.World.MarketsFallbackURLs)
	upstreams["world orders"] = firstURL(cfg.World.OrderURL, cfg.World.OrderFallbackURLs)
	upstreams["wallet"] = cfg.Wallet.URL
	upstreams["vendoring"] = cfg.Vendoring.URL
	go pqtls.Report(ctx, log, upstreams)
	verifier := auth.NewVerifier(fetcher, auth.WithClockSkew(cfg.Auth.ClockSkew), auth.WithLogger(log))

	h := venue.HTTP{
		Timeout:        cfg.Server.HTTPClientTimeout,
		Cooldown:       cfg.Server.UpstreamCooldown,
		AttemptTimeout: cfg.Server.UpstreamAttemptTimeout,
		PriceMaxAge:    cfg.Server.PriceMaxAge,
	}
	rpcURL, rpcClient, err := h.Client("solana rpc", cfg.Server.SolanaRPCURL, cfg.Server.SolanaRPCFallbackURLs)
	if err != nil {
		return err
	}
	var dbOpts []postgres.Option
	if cfg.Postgres.LogSQL {
		dbOpts = append(dbOpts, postgres.WithQueryLogger(log))
	}
	db, err := postgres.New(ctx, cfg.Postgres.Kit(cfg.Server.ServiceName), dbOpts...)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("postgres: close: %w", closeErr))
		}
	}()
	limits, closeLimits, err := rateLimitStore(ctx, cfg, db, log)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := closeLimits(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("redis: closing business redis: %w", closeErr))
		}
	}()
	if cfg.Server.IdempotencyHashKey == "" {
		log.Warn("IDEMPOTENCY_HASH_KEY not set: stored request fingerprints are unkeyed hashes")
	}
	store := idempotency.New(db.DB, cfg.Server.ServiceName, cfg.Server.IdempotencyLock, []byte(cfg.Server.IdempotencyHashKey), cfg.Server.IdempotencyPerCaller)
	tokens, wallets, err := walletSigner(cfg)
	if err != nil {
		return err
	}
	keys, err := keyAuthenticator(cfg, tokens, wallets, log)
	if err != nil {
		return err
	}
	var trades signer.Hyperliquid = signer.Unconfigured{}
	var fees signer.SpotFeeSource
	var fills venue.FillSource
	solanaSigner := func(venue.Name) signer.Solana { return signer.Unconfigured{} }
	if wallets != nil {
		trades, fees, fills, solanaSigner = wallets, wallets, wallets, wallets.Solana
	}
	sol := func(v venue.Name) *solana.Client {
		return solana.New(cfg.Server.Solana, rpcURL, rpcClient, solanaSigner(v))
	}

	clients, jupiterClient, err := venueClients(cfg, h, sol, trades, fees, fills, log)
	if err != nil {
		return err
	}
	go jupiterClient.RunCatalog(ctx)

	spending := spend.New(db.DB, spend.DefaultKeep, log)
	go spending.Run(ctx)

	gin.SetMode(cfg.Server.GinMode)
	engine, err := httpapi.NewEngine(log, httpapi.EngineConfig{
		TrustedProxies: cfg.Server.TrustedProxies,
		GzipThreshold:  cfg.Server.GzipThreshold,
	})
	if err != nil {
		return err
	}
	api := httpapi.New(clients, log, httpapi.Config{
		RequestTimeout: cfg.Server.RequestTimeout,
		WriteTimeout:   cfg.Server.WriteTimeout,
		DefaultDepth:   cfg.Server.DefaultDepth,
		MaxDepth:       cfg.Server.MaxDepth,
		RouteTimeout:   cfg.Server.RouteQuoteTimeout,
		MaxBookAge:     cfg.Server.RouteMaxBookAge,
		DefaultLimit:   cfg.Server.DefaultLimit,
		MaxLimit:       cfg.Server.MaxLimit,
		MaxBodyBytes:   cfg.Server.MaxBodyBytes,
		CandleLookback: cfg.Server.CandleLookback,
		JWKS:           jwks(tokens),
		Spending:       spending,
		Copies:         copytrade.New(db.DB),
	})
	guards := httpapi.NewGuards(verifier, httpapi.GuardConfig{
		Keys:             keys,
		Audience:         cfg.Auth.Audience,
		RateLimitRPS:     cfg.Server.RateLimitRPS,
		RateLimitBurst:   cfg.Server.RateLimitBurst,
		IdempotencyTTL:   cfg.Server.IdempotencyTTL,
		IdempotencyStore: store,
		RateLimitStore:   limits,
		Log:              log,
	})
	guards.Idempotency = idempotency.Scope(guards.Idempotency, httpapi.Principal)
	api.Register(engine, guards)
	hub := stream.New(cfg.Stream, stream.Deps{Clients: clients, Auth: stream.KeyAuth(guards.Auth, guards.Keys), Depth: cfg.Server.DefaultDepth, Limit: cfg.Server.DefaultLimit, Log: log})
	engine.GET(stream.Path, guards.RateLimit, hub.Handler)

	srv := &http.Server{
		Addr:              cfg.Server.HTTPAddr,
		Handler:           engine,
		ReadTimeout:       cfg.Server.ReadTimeout,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		WriteTimeout:      cfg.Server.HTTPWriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		MaxHeaderBytes:    cfg.Server.MaxHeaderBytes,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("routing service listening", zap.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	return errors.Join(hub.Close(shutdownCtx), srv.Shutdown(shutdownCtx))
}

// rateLimitStore returns the rate limit store on the business Redis with Postgres answering whenever Redis is down,
// or nil, which counts in this process only, when config allowed that for local development; and how to close it.
func rateLimitStore(ctx context.Context, cfg config.Config, db *postgres.DB, log *zap.Logger) (middleware.RateLimitStore, func() error, error) {
	if !cfg.Redis.Business.Enabled() {
		log.Warn("REDIS_BUSINESS_ADDRS not set: rate limits are counted in this process only and do not span replicas")
		return nil, func() error { return nil }, nil
	}
	client, err := kitredis.New(ctx, cfg.Redis.Business.Kit(cfg.Server.ServiceName))
	if err != nil {
		return nil, nil, fmt.Errorf("business redis: %w", err)
	}
	return counter.New(client.Raw(), db.DB, cfg.Server.ServiceName+":", log), client.Close, nil
}

// walletSigner builds the signer for the routing service's own service tokens and the wallet service client that
// signs customers' Hyperliquid and Solana trades and names their fees; without WALLET_URL the client is nil.
func walletSigner(cfg config.Config) (*auth.Signer, *wallet.Client, error) {
	var tokens *auth.Signer
	if cfg.Auth.SigningKey != "" {
		var err error
		tokens, err = auth.NewSigner(cfg.Server.ServiceName, cfg.Auth.SigningKey, cfg.Auth.SigningKeyID)
		if err != nil {
			return nil, nil, err
		}
	}
	if cfg.Wallet.URL == "" {
		return tokens, nil, nil
	}
	client, err := wallet.New(cfg.Wallet, tokens, nil)
	if err != nil {
		return nil, nil, err
	}
	return tokens, client, nil
}

// keyAuthenticator builds the API key checker: keys through the vendoring service when VENDORING_URL is set, and
// account ownership through the wallet service when WALLET_URL is set; either missing answers those checks 503.
func keyAuthenticator(cfg config.Config, tokens *auth.Signer, wallets *wallet.Client, log *zap.Logger) (*keyauth.Authenticator, error) {
	var keys keyauth.KeyVerifier
	if cfg.Vendoring.URL != "" {
		client, err := vendoring.New(cfg.Vendoring, tokens, nil)
		if err != nil {
			return nil, err
		}
		keys = client
	} else {
		log.Warn("VENDORING_URL not set: every API key is answered 503; login tokens still work")
	}
	var owners keyauth.AccountOwners
	if wallets != nil {
		owners = wallets
	} else {
		log.Warn("WALLET_URL not set: API keys cannot act on any account (503)")
	}
	return keyauth.New(keys, owners, log), nil
}

// jwks returns the handler that publishes the service token public keys, or nil when this service signs none.
func jwks(tokens *auth.Signer) http.Handler {
	if tokens == nil {
		return nil
	}
	return tokens.JWKSHandler()
}

// firstURL returns the main address of an upstream, or its first backup when no main one is set.
func firstURL(primary string, fallbacks []string) string {
	if primary != "" || len(fallbacks) == 0 {
		return primary
	}
	return fallbacks[0]
}
