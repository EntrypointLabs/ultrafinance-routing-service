// Package config reads the routing service's settings from environment variables with their defaults and checks every
// section (server, auth, upstream failover, Postgres, the two Redis instances, the wallet service and each venue), so a
// missing or invalid setting stops the service before it starts. LoadDatabase reads only what the migrate command needs.
package config

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	kitredis "github.com/EntrypointLabs/ultrafinance-kit/redis"
	"github.com/caarlos0/env/v11"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap/zapcore"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/stream"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiter"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiterpm"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/phoenix"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/vendoring"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/wallet"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/world"
)

// Server holds the HTTP server, logging, limits, timeouts, the oldest cached price a venue may check quotes against
// and Solana settings read from the environment.
type Server struct {
	HTTPAddr               string        `env:"HTTP_ADDR" envDefault:":8080"`
	LogLevel               zapcore.Level `env:"LOG_LEVEL" envDefault:"info"`
	LogFormat              logger.Format `env:"LOG_FORMAT" envDefault:"json"`
	ServiceName            string        `env:"SERVICE_NAME" envDefault:"ultrafinance-routing-service"`
	ServiceVersion         string        `env:"SERVICE_VERSION" envDefault:"dev"`
	GinMode                string        `env:"GIN_MODE" envDefault:"release"`
	TrustedProxies         []string      `env:"TRUSTED_PROXIES" envSeparator:","`
	RateLimitRPS           float64       `env:"RATE_LIMIT_RPS" envDefault:"20"`
	RateLimitBurst         int           `env:"RATE_LIMIT_BURST" envDefault:"40"`
	HTTPClientTimeout      time.Duration `env:"HTTP_CLIENT_TIMEOUT" envDefault:"15s"`
	UpstreamCooldown       time.Duration `env:"UPSTREAM_COOLDOWN" envDefault:"30s"`
	UpstreamAttemptTimeout time.Duration `env:"UPSTREAM_ATTEMPT_TIMEOUT" envDefault:"5s"`
	PriceMaxAge            time.Duration `env:"VENUE_PRICE_MAX_AGE" envDefault:"60s"`
	RequestTimeout         time.Duration `env:"REQUEST_TIMEOUT" envDefault:"30s"`
	WriteTimeout           time.Duration `env:"WRITE_TIMEOUT" envDefault:"90s"`
	ReadTimeout            time.Duration `env:"READ_TIMEOUT" envDefault:"15s"`
	ReadHeaderTimeout      time.Duration `env:"READ_HEADER_TIMEOUT" envDefault:"10s"`
	HTTPWriteTimeout       time.Duration `env:"HTTP_WRITE_TIMEOUT" envDefault:"100s"`
	IdleTimeout            time.Duration `env:"IDLE_TIMEOUT" envDefault:"120s"`
	MaxHeaderBytes         int           `env:"MAX_HEADER_BYTES" envDefault:"65536"`
	MaxBodyBytes           int64         `env:"MAX_BODY_BYTES" envDefault:"1048576"`
	GzipThreshold          int           `env:"GZIP_THRESHOLD_BYTES" envDefault:"5120"`
	ShutdownTimeout        time.Duration `env:"SHUTDOWN_TIMEOUT" envDefault:"90s"`
	DefaultDepth           int           `env:"ORDERBOOK_DEFAULT_DEPTH" envDefault:"20"`
	MaxDepth               int           `env:"ORDERBOOK_MAX_DEPTH" envDefault:"500"`
	RouteQuoteTimeout      time.Duration `env:"ROUTE_QUOTE_TIMEOUT" envDefault:"4s"`
	RouteMaxBookAge        time.Duration `env:"ROUTE_MAX_BOOK_AGE" envDefault:"15s"`
	DefaultLimit           int           `env:"PAGE_DEFAULT_LIMIT" envDefault:"100"`
	MaxLimit               int           `env:"PAGE_MAX_LIMIT" envDefault:"1000"`
	CandleLookback         time.Duration `env:"CANDLE_DEFAULT_LOOKBACK" envDefault:"24h"`
	IdempotencyTTL         time.Duration `env:"IDEMPOTENCY_TTL" envDefault:"24h"`
	IdempotencyHashKey     string        `env:"IDEMPOTENCY_HASH_KEY"`
	IdempotencyLock        time.Duration `env:"IDEMPOTENCY_LOCK" envDefault:"120s"`
	IdempotencyPerCaller   int           `env:"IDEMPOTENCY_MAX_KEYS_PER_CALLER" envDefault:"1000"`
	IdempotencyAllowMemory bool          `env:"IDEMPOTENCY_ALLOW_MEMORY" envDefault:"false"`
	SolanaRPCURL           string        `env:"SOLANA_RPC_URL"`
	SolanaRPCFallbackURLs  []string      `env:"SOLANA_RPC_FALLBACK_URLS" envSeparator:"," envDefault:"https://api.mainnet-beta.solana.com"`
	Solana                 solana.Config
}

// Auth holds which login token issuers the service accepts, how strictly it checks them, and the key it signs its own
// service tokens with.
type Auth struct {
	Audience              string            `env:"AUTH_AUDIENCE" envDefault:"ultrafinance-routing-service"`
	UserIssuer            string            `env:"AUTH_USER_ISSUER,required,notEmpty"`
	UserJWKSURL           string            `env:"AUTH_USER_JWKS_URL,required,notEmpty"`
	UserAlgorithms        []string          `env:"AUTH_USER_ALGORITHMS" envSeparator:"," envDefault:"EdDSA,ES256"`
	UserAudience          string            `env:"AUTH_USER_AUDIENCE"`
	ServiceIssuers        map[string]string `env:"AUTH_SERVICE_ISSUERS" envSeparator:"," envKeyValSeparator:"="`
	TrustedServiceIssuers []string          `env:"AUTH_TRUSTED_SERVICE_ISSUERS" envSeparator:","`
	ClockSkew             time.Duration     `env:"AUTH_CLOCK_SKEW" envDefault:"30s"`
	SigningKey            string            `env:"AUTH_SIGNING_KEY"`
	SigningKeyID          string            `env:"AUTH_SIGNING_KEY_ID"`
}

// Postgres holds the connection to the routing service's own Postgres 18 database, created by its migrations, where
// Idempotency-Keys live and where rate limits are counted while the business Redis is down.
type Postgres struct {
	Host     string `env:"POSTGRES_HOST,required,notEmpty"`
	Port     string `env:"POSTGRES_PORT" envDefault:"5432"`
	User     string `env:"POSTGRES_USER,required,notEmpty"`
	Password string `env:"POSTGRES_PASSWORD"`
	Database string `env:"POSTGRES_DB,required,notEmpty"`
	SSLMode  string `env:"POSTGRES_SSLMODE" envDefault:"require"`
	MaxOpen  int    `env:"POSTGRES_MAX_OPEN_CONNS" envDefault:"25"`
	MaxIdle  int    `env:"POSTGRES_MAX_IDLE_CONNS" envDefault:"10"`
	LogSQL   bool   `env:"POSTGRES_LOG_QUERIES" envDefault:"false"`
}

// Kit returns the database settings in the shape the shared Postgres package expects.
func (p Postgres) Kit(applicationName string) postgres.Config {
	return postgres.Config{
		Host:            p.Host,
		Port:            p.Port,
		User:            p.User,
		Password:        p.Password,
		Database:        p.Database,
		SSLMode:         p.SSLMode,
		ApplicationName: applicationName,
		MaxOpenConns:    p.MaxOpen,
		MaxIdleConns:    p.MaxIdle,
	}
}

// Redis holds how to reach one Redis instance; no address leaves it unused.
type Redis struct {
	Addrs    []string `env:"ADDRS" envSeparator:","`
	Username string   `env:"USERNAME"`
	Password string   `env:"PASSWORD"`
	DB       int      `env:"DB" envDefault:"0"`
	TLS      bool     `env:"TLS" envDefault:"false"`
}

// Enabled reports whether a Redis address is set.
func (r Redis) Enabled() bool {
	return len(r.Addrs) > 0
}

// Kit returns the kit's Redis settings for this instance, keeping every key under namespace.
func (r Redis) Kit(namespace string) kitredis.Config {
	return kitredis.Config{Addrs: r.Addrs, Username: r.Username, Password: r.Password, DB: r.DB, TLS: r.TLS, Namespace: namespace}
}

// Redises holds the two Redis instances: business for state such as rate limits and locks, with Postgres as the source
// of truth behind it, and data, reserved for upcoming websocket and market-data caching and not connected yet, never for business state.
type Redises struct {
	Business Redis `envPrefix:"REDIS_BUSINESS_"`
	Data     Redis `envPrefix:"REDIS_DATA_"`
}

// Config gathers every settings section the service needs to start, including the wallet service that signs trades
// and checks account ownership, the vendoring service that checks API keys, and the WebSocket stream.
type Config struct {
	Server      Server
	Auth        Auth
	Postgres    Postgres
	Redis       Redises
	World       world.Config
	Phoenix     phoenix.Config
	Hyperliquid hyperliquid.Config
	Jupiter     jupiter.Config
	JupiterPM   jupiterpm.Config
	Wallet      wallet.Config
	Vendoring   vendoring.Config
	Stream      stream.Config
}

// validator is any settings section that can check its own values.
type validator interface {
	Validate() error
}

// Load reads all settings from the environment and checks that each section is valid.
func Load() (Config, error) {
	var cfg Config
	if err := load(&cfg.Server, &cfg.Auth, &cfg.Postgres, &cfg.Redis, &cfg.World, &cfg.Phoenix, &cfg.Hyperliquid, &cfg.Jupiter, &cfg.JupiterPM, &cfg.Wallet, &cfg.Vendoring, &cfg.Stream); err != nil {
		return Config{}, err
	}
	if err := cfg.checkBusinessRedis(); err != nil {
		return Config{}, err
	}
	if cfg.Server.GinMode == gin.ReleaseMode && cfg.Server.IdempotencyHashKey == "" {
		return Config{}, errors.New("config: IDEMPOTENCY_HASH_KEY is required with GIN_MODE release, so stored request fingerprints are keyed")
	}
	if cfg.Server.GinMode == gin.ReleaseMode && cfg.Jupiter.FeeOwner == "" {
		return Config{}, errors.New("config: JUPITER_FEE_OWNER is required with GIN_MODE release, or Jupiter swaps carry no platform fee")
	}
	if cfg.Wallet.URL != "" && cfg.Auth.SigningKey == "" {
		return Config{}, errors.New("config: WALLET_URL needs AUTH_SIGNING_KEY to sign the routing service's tokens")
	}
	if cfg.Vendoring.URL != "" && cfg.Auth.SigningKey == "" {
		return Config{}, errors.New("config: VENDORING_URL needs AUTH_SIGNING_KEY to sign the routing service's tokens")
	}
	if cfg.Wallet.URL != "" && cfg.Wallet.Timeout*time.Duration(cfg.Wallet.Retries+1) >= cfg.Server.WriteTimeout {
		return Config{}, errors.New("config: WALLET_TIMEOUT times (WALLET_RETRIES + 1) must be under WRITE_TIMEOUT")
	}
	return cfg, nil
}

// LoadDatabase reads only the server and database settings, which is all that applying migrations needs.
func LoadDatabase() (Config, error) {
	var cfg Config
	return cfg, load(&cfg.Server, &cfg.Postgres)
}

// load reads the given settings sections from the environment and checks each one.
func load(targets ...any) error {
	for _, t := range targets {
		if err := env.Parse(t); err != nil {
			return fmt.Errorf("config: %w", err)
		}
	}
	for _, t := range targets {
		if v, ok := t.(validator); ok {
			if err := v.Validate(); err != nil {
				return fmt.Errorf("config: %w", err)
			}
		}
	}
	return nil
}

// checkBusinessRedis refuses to start without the business Redis unless IDEMPOTENCY_ALLOW_MEMORY opts into in-process
// rate limits, which GIN_MODE release, how production runs, never accepts.
func (c Config) checkBusinessRedis() error {
	if c.Server.IdempotencyAllowMemory && c.Server.GinMode == gin.ReleaseMode {
		return errors.New("config: IDEMPOTENCY_ALLOW_MEMORY is refused with GIN_MODE release; production needs REDIS_BUSINESS_ADDRS")
	}
	if c.Redis.Business.Enabled() || c.Server.IdempotencyAllowMemory {
		return nil
	}
	return errors.New("config: REDIS_BUSINESS_ADDRS is required so every replica shares one rate limit; set IDEMPOTENCY_ALLOW_MEMORY=true only for local development")
}

// Validate checks that the server settings are positive, consistent with each other and in allowed ranges.
func (s Server) Validate() error {
	var errs []error
	for _, f := range []struct {
		name string
		v    int64
	}{
		{"HTTP_CLIENT_TIMEOUT", int64(s.HTTPClientTimeout)},
		{"UPSTREAM_COOLDOWN", int64(s.UpstreamCooldown)},
		{"UPSTREAM_ATTEMPT_TIMEOUT", int64(s.UpstreamAttemptTimeout)},
		{"VENUE_PRICE_MAX_AGE", int64(s.PriceMaxAge)},
		{"RATE_LIMIT_BURST", int64(s.RateLimitBurst)},
		{"REQUEST_TIMEOUT", int64(s.RequestTimeout)},
		{"WRITE_TIMEOUT", int64(s.WriteTimeout)},
		{"READ_TIMEOUT", int64(s.ReadTimeout)},
		{"READ_HEADER_TIMEOUT", int64(s.ReadHeaderTimeout)},
		{"HTTP_WRITE_TIMEOUT", int64(s.HTTPWriteTimeout)},
		{"IDLE_TIMEOUT", int64(s.IdleTimeout)},
		{"MAX_HEADER_BYTES", int64(s.MaxHeaderBytes)},
		{"MAX_BODY_BYTES", s.MaxBodyBytes},
		{"GZIP_THRESHOLD_BYTES", int64(s.GzipThreshold)},
		{"ORDERBOOK_DEFAULT_DEPTH", int64(s.DefaultDepth)},
		{"ROUTE_QUOTE_TIMEOUT", int64(s.RouteQuoteTimeout)},
		{"ROUTE_MAX_BOOK_AGE", int64(s.RouteMaxBookAge)},
		{"PAGE_DEFAULT_LIMIT", int64(s.DefaultLimit)},
		{"CANDLE_DEFAULT_LOOKBACK", int64(s.CandleLookback)},
		{"IDEMPOTENCY_TTL", int64(s.IdempotencyTTL)},
		{"IDEMPOTENCY_LOCK", int64(s.IdempotencyLock)},
		{"IDEMPOTENCY_MAX_KEYS_PER_CALLER", int64(s.IdempotencyPerCaller)},
	} {
		if f.v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive", f.name))
		}
	}
	if s.RateLimitRPS <= 0 {
		errs = append(errs, errors.New("RATE_LIMIT_RPS must be positive"))
	}
	if s.UpstreamAttemptTimeout > s.HTTPClientTimeout {
		errs = append(errs, errors.New("UPSTREAM_ATTEMPT_TIMEOUT must not exceed HTTP_CLIENT_TIMEOUT"))
	}
	if s.LogFormat != logger.FormatJSON && s.LogFormat != logger.FormatConsole {
		errs = append(errs, fmt.Errorf("LOG_FORMAT must be %s or %s", logger.FormatJSON, logger.FormatConsole))
	}
	if s.ServiceName == "" || s.ServiceVersion == "" {
		errs = append(errs, errors.New("SERVICE_NAME and SERVICE_VERSION must not be empty"))
	}
	if !slices.Contains([]string{gin.DebugMode, gin.ReleaseMode, gin.TestMode}, s.GinMode) {
		errs = append(errs, fmt.Errorf("GIN_MODE must be %s, %s or %s", gin.DebugMode, gin.ReleaseMode, gin.TestMode))
	}
	if s.IdempotencyLock <= s.WriteTimeout || s.IdempotencyLock > s.IdempotencyTTL {
		errs = append(errs, errors.New("IDEMPOTENCY_LOCK must exceed WRITE_TIMEOUT and not exceed IDEMPOTENCY_TTL"))
	}
	if s.MaxDepth < s.DefaultDepth {
		errs = append(errs, errors.New("ORDERBOOK_MAX_DEPTH must be at least ORDERBOOK_DEFAULT_DEPTH"))
	}
	if s.RouteQuoteTimeout >= s.RequestTimeout {
		errs = append(errs, errors.New("ROUTE_QUOTE_TIMEOUT must be shorter than REQUEST_TIMEOUT"))
	}
	if s.MaxLimit < s.DefaultLimit {
		errs = append(errs, errors.New("PAGE_MAX_LIMIT must be at least PAGE_DEFAULT_LIMIT"))
	}
	if s.HTTPWriteTimeout <= max(s.RequestTimeout, s.WriteTimeout) {
		errs = append(errs, errors.New("HTTP_WRITE_TIMEOUT must exceed REQUEST_TIMEOUT and WRITE_TIMEOUT"))
	}
	if s.ShutdownTimeout < max(s.RequestTimeout+s.Solana.ConfirmTimeout, s.WriteTimeout) {
		errs = append(errs, errors.New("SHUTDOWN_TIMEOUT must be at least REQUEST_TIMEOUT + SOLANA_CONFIRM_TIMEOUT and at least WRITE_TIMEOUT"))
	}
	if _, err := venue.Endpoints("solana rpc", s.SolanaRPCURL, s.SolanaRPCFallbackURLs); err != nil {
		errs = append(errs, err)
	}
	if err := s.Solana.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Validate checks that the login issuer settings are filled in, name only allowed user signing methods and refer to each other correctly.
func (a Auth) Validate() error {
	var errs []error
	if a.Audience == "" {
		errs = append(errs, errors.New("AUTH_AUDIENCE must not be empty"))
	}
	if slices.ContainsFunc(append(slices.Collect(maps.Keys(a.ServiceIssuers)), a.UserIssuer), func(name string) bool { return name+"|" == keyauth.PrincipalPrefix }) {
		errs = append(errs, errors.New("no issuer may be named apikey: API key callers are counted under that name"))
	}
	if a.ClockSkew < 0 {
		errs = append(errs, errors.New("AUTH_CLOCK_SKEW must not be negative"))
	}
	if err := auth.CheckAlgorithms(auth.User, a.UserAlgorithms); len(a.UserAlgorithms) > 0 && err != nil {
		errs = append(errs, fmt.Errorf("AUTH_USER_ALGORITHMS: %w", err))
	}
	for name, jwksURL := range a.ServiceIssuers {
		if name == "" || jwksURL == "" {
			errs = append(errs, errors.New("AUTH_SERVICE_ISSUERS entries must be name=jwksURL"))
		}
		if name == a.UserIssuer {
			errs = append(errs, errors.New("AUTH_SERVICE_ISSUERS must not reuse AUTH_USER_ISSUER"))
		}
	}
	if (a.SigningKey == "") != (a.SigningKeyID == "") {
		errs = append(errs, errors.New("AUTH_SIGNING_KEY and AUTH_SIGNING_KEY_ID must be set together"))
	}
	for _, name := range a.TrustedServiceIssuers {
		if _, ok := a.ServiceIssuers[name]; !ok {
			errs = append(errs, fmt.Errorf("AUTH_TRUSTED_SERVICE_ISSUERS: %q is not in AUTH_SERVICE_ISSUERS", name))
		}
	}
	return errors.Join(errs...)
}

// Issuers lists the user issuer first, with its signing methods and own audience, then each service issuer in name order, marking the trusted ones.
func (a Auth) Issuers() []auth.Issuer {
	issuers := []auth.Issuer{{Name: a.UserIssuer, JWKSURL: a.UserJWKSURL, Kind: auth.User, AllowedAlgs: a.UserAlgorithms, Audience: a.UserAudience}}
	for _, name := range slices.Sorted(maps.Keys(a.ServiceIssuers)) {
		issuers = append(issuers, auth.Issuer{
			Name:             name,
			JWKSURL:          a.ServiceIssuers[name],
			Kind:             auth.Service,
			TrustAllAccounts: slices.Contains(a.TrustedServiceIssuers, name),
		})
	}
	return issuers
}
