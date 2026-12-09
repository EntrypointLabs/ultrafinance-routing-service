// Package httpapi serves the routing service's REST API: API maps each route to its venue client, checks the request
// and turns venue errors into the shared JSON error shape, while NewEngine and NewGuards add request ids, logs, gzip,
// the sign-in check, rate limits and the Idempotency-Key replay store that every write goes through.
package httpapi

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apidocs"
	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/counter"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/docs"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/copytrade"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/spend"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// maxDecimalLen is the longest decimal string an order field may contain.
const maxDecimalLen = 39

// decimalPattern matches a plain number with up to 20 whole digits and 18 decimal places.
var decimalPattern = regexp.MustCompile(`^\d{1,20}(\.\d{1,18})?$`)

// Config holds the time limits, page sizes and body size limit for the HTTP API, how long a route waits for prices and how old a book it trusts, the store agent daily limits are counted in and the store copied orders are recorded in.
type Config struct {
	RequestTimeout time.Duration
	WriteTimeout   time.Duration
	DefaultDepth   int
	MaxDepth       int
	RouteTimeout   time.Duration
	MaxBookAge     time.Duration
	DefaultLimit   int
	MaxLimit       int
	MaxBodyBytes   int64
	CandleLookback time.Duration
	JWKS           http.Handler
	Spending       *spend.Store
	Copies         *copytrade.Store
}

// API serves the HTTP routes and passes each request to the right trading venue.
type API struct {
	clients map[venue.Name]venue.Client
	log     *zap.Logger
	errors  *httperror.Mapper
	cfg     Config
}

// New creates an API that talks to the given venues using the given settings.
func New(clients map[venue.Name]venue.Client, log *zap.Logger, cfg Config) *API {
	return &API{clients: clients, log: log, errors: NewErrorMapper(), cfg: cfg}
}

// Guards holds the login, rate limit and repeat-request checks placed in front of routes, the check that marks calls made through MCP, whether the
// rate limit has lost the business Redis, and the API key checker behind Auth for routes that sign callers in another way.
type Guards struct {
	Auth        gin.HandlerFunc
	Channel     gin.HandlerFunc
	RateLimit   gin.HandlerFunc
	Idempotency gin.HandlerFunc
	Degraded    func() bool
	Keys        *keyauth.Authenticator
}

// GuardConfig holds the settings used to build the route guards; with no rate limit store, limits are counted in this
// process only, which config allows only for local development, and with no Keys every API key is answered 503.
type GuardConfig struct {
	Keys             *keyauth.Authenticator
	Audience         string
	RateLimitRPS     float64
	RateLimitBurst   int
	RateLimitStore   middleware.RateLimitStore
	IdempotencyTTL   time.Duration
	IdempotencyStore middleware.IdempotencyStore
	Log              *zap.Logger
}

// NewGuards builds the login check (API keys through Keys, login tokens through v), the MCP channel check (service tokens through v), rate limit and repeat-request checks.
func NewGuards(v *auth.Verifier, cfg GuardConfig) Guards {
	limits := []middleware.RateLimitOption{middleware.WithRateLimitKey(RateLimitKey)}
	if cfg.RateLimitStore != nil {
		log := cmp.Or(cfg.Log, zap.NewNop())
		limits = append(limits, middleware.WithRateLimitStore(cfg.RateLimitStore, func(err error) {
			log.Error("rate limit store unavailable; refusing requests until it returns", zap.Error(err))
		}))
	}
	return Guards{
		Auth:      cfg.Keys.Middleware(auth.RequireAnyJWT(v, cfg.Audience)),
		Channel:   channelCheck(v, cfg.Audience),
		RateLimit: middleware.RateLimit(cfg.RateLimitRPS, cfg.RateLimitBurst, limits...),
		Idempotency: middleware.Idempotency(cfg.IdempotencyTTL,
			middleware.WithIdempotencyStore(cfg.IdempotencyStore),
			middleware.WithKeyScope(IdempotencyScope),
			middleware.WithUnknownOutcomeStatuses(http.StatusAccepted),
		),
		Degraded: func() bool { return counter.IsDegraded(cfg.RateLimitStore) },
		Keys:     cfg.Keys,
	}
}

// Principal returns who is calling: apikey|<app_id> for an API key, issuer|subject for a login token, or an empty
// string if nobody is logged in.
func Principal(c *gin.Context) string {
	return keyauth.Principal(c)
}

// IdempotencyScope keeps each caller's repeat-request keys separate from everyone else's.
func IdempotencyScope(c *gin.Context) string {
	return Principal(c)
}

// RateLimitKey picks what to count requests against: the caller if logged in, otherwise their IP address.
func RateLimitKey(c *gin.Context) string {
	if p := Principal(c); p != "" {
		return "principal:" + p
	}
	return "ip:" + c.ClientIP()
}

// Register adds the health check, the API reference pages, the service-only reads and all versioned venue routes to the router.
func (a *API) Register(r gin.IRouter, g Guards) {
	r.GET(HealthPath, g.RateLimit, health(g.Degraded))
	if a.cfg.JWKS != nil {
		r.GET(auth.JWKSPath, g.RateLimit, gin.WrapH(a.cfg.JWKS))
	}
	apidocs.Register(r, docsTitle, docs.SwaggerInfo.ReadDoc(), g.RateLimit)
	v1 := r.Group("/v1", g.Auth, g.RateLimit)
	reads := v1.Group("", Timeout(a.cfg.RequestTimeout))
	reads.GET("/venues", keyauth.RequireScope(apikey.ScopeMarketsRead), a.venues)
	internal := reads.Group("/internal", requireService)
	internal.GET("/agent-spend", a.agentSpend)
	internal.GET("/copy-volume", a.copyVolume)
	m := reads.Group("/:venue", keyauth.RequireScope(apikey.ScopeMarketsRead))
	m.GET("/markets", a.markets)
	m.GET("/markets/:symbol", a.market)
	m.GET("/markets/:symbol/orderbook", a.orderBook)
	m.GET("/markets/:symbol/trades", a.trades)
	m.GET("/markets/:symbol/candles", a.candles)
	m.GET("/markets/:symbol/ticker", a.ticker)
	v := reads.Group("/:venue", keyauth.RequireScope(apikey.ScopeTradingRead))
	v.GET("/accounts/:account", a.accountState)
	v.GET("/accounts/:account/orders", a.openOrders)
	v.GET("/accounts/:account/orders/history", a.orderHistory)
	v.GET("/accounts/:account/fills", a.fills)
	v.POST("/quote", g.Channel, a.quote)
	w := v1.Group("/:venue", keyauth.RequireScope(apikey.ScopeTradingWrite), g.Idempotency)
	w.POST("/orders", g.Channel, a.placeOrder)
	w.DELETE("/orders", a.cancelOrder)
	w.PATCH("/orders", g.Channel, a.modifyOrder)
	w.DELETE("/accounts/:account/orders", a.cancelAll)
	w.POST("/accounts/:account/register", a.registerAccount)
	w.POST("/accounts/:account/deposit", a.deposit)
	w.POST("/accounts/:account/withdraw", a.withdraw)
	w.POST("/accounts/:account/claim", a.claim)
	a.registerRoutes(v1, g)
}

// health replies that the service is up, and "degraded" while the rate limit has lost the business Redis.
// @Summary Check service health
// @Description Reports whether the service is up.
// @Description
// @Description | `status` | Meaning |
// @Description | --- | --- |
// @Description | `ok` | The service is running normally. |
// @Description | `degraded` | The service is running on its backup rate limit store. |
// @Description
// @Description - Needs no API key. Calls are rate limited per IP address.
// @Tags health
// @Produce json
// @Success 200 {object} map[string]string "{\"status\":\"ok\"}, or {\"status\":\"degraded\"} while the business Redis is down"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Router /healthz [get]
func health(degraded func() bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if degraded != nil && degraded() {
			c.JSON(http.StatusOK, map[string]string{"status": "degraded"})
			return
		}
		c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}
}

// statusCoder is a reply that chooses its own HTTP status code.
type statusCoder interface {
	StatusCode() int
}

// respond writes the result as JSON, or writes a safe error message if something failed.
func (a *API) respond(c *gin.Context, v any, err error) {
	if err != nil {
		a.errors.Handle(c, a.publicError(c, err), a.log)
		return
	}
	status := http.StatusOK
	if sc, ok := v.(statusCoder); ok {
		status = sc.StatusCode()
	}
	c.JSON(status, v)
}

// publicError turns an error into the status code and message that are safe to show the caller; a venue.Refusal keeps its own status, code, message and transient mark.
func (a *API) publicError(c *gin.Context, err error) *httperror.Error {
	if he, ok := errors.AsType[*httperror.Error](err); ok {
		return he
	}
	if refused, ok := errors.AsType[venue.Refusal](err); ok {
		return (&httperror.Error{Status: refused.Status, Code: refused.Code, Message: refused.Message, Public: true, Transient: refused.Transient}).Wrap(err)
	}
	he := a.errors.Map(err)
	switch {
	case he.Status == http.StatusAccepted:
		a.log.Warn("venue outcome unknown",
			zap.Error(err),
			zap.String("method", c.Request.Method),
			zap.String("route", c.FullPath()),
			logger.RequestIDField(logger.RequestIDFromContext(c.Request.Context())),
		)
		return httperror.New(he.Status, he.Code, unconfirmedMessage).Wrap(err)
	case he.Status >= http.StatusInternalServerError:
		return he
	case he.Status == http.StatusTooManyRequests:
		c.Header("Retry-After", venueRetryAfter)
		return he
	default:
		return httperror.New(he.Status, he.Code, plainMessage(err, he.Message)).Wrap(err)
	}
}

// plainMessage turns an error into a caller message with the matched sentinel's package prefix, such as "venue: ", removed.
func plainMessage(err error, sentinel string) string {
	plain := sentinel
	if _, after, ok := strings.Cut(sentinel, ": "); ok {
		plain = after
	}
	return strings.ReplaceAll(strings.ReplaceAll(err.Error(), sentinel, plain), "\n", "; ")
}

// partial builds a reply listing which cancels worked and which failed.
func (a *API) partial(c *gin.Context, results []venue.OrderResult, err error) PartialResponse {
	errs := []error{err}
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		errs = joined.Unwrap()
	}
	legs := make([]LegError, 0, len(errs))
	for _, e := range errs {
		he := a.publicError(c, e)
		msg := he.Message
		if he.Status >= http.StatusInternalServerError {
			a.log.Error("cancel leg failed",
				zap.Error(e),
				zap.Int("status", he.Status),
				zap.String("route", c.FullPath()),
				logger.RequestIDField(logger.RequestIDFromContext(c.Request.Context())),
			)
			msg = http.StatusText(he.Status)
		}
		legs = append(legs, LegError{Status: he.Status, Error: httperror.Body{Code: he.Code, Message: msg}})
	}
	return PartialResponse{Results: results, Errors: legs, RequestID: logger.RequestIDFromContext(c.Request.Context())}
}

// authorize checks that the caller is allowed to act on the given account: a login token by its own wallets, an API
// key only on wallets of its own business's customers.
func authorize(c *gin.Context, account string) error {
	return keyauth.Authorize(c, account)
}

// handlerFunc is a route body that gets the chosen venue and returns a result or an error.
type handlerFunc[T any] func(ctx context.Context, vc venue.Client, c *gin.Context) (T, error)

// handle wraps a read route so it finds the venue and writes the reply.
func handle[T any](a *API, fn handlerFunc[T]) gin.HandlerFunc {
	return func(c *gin.Context) {
		serve(a, c, c.Request.Context(), fn)
	}
}

// handleWrite wraps a write route so it keeps running with its own time limit even if the caller hangs up.
func handleWrite[T any](a *API, fn handlerFunc[T]) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), a.cfg.WriteTimeout)
		defer cancel()
		serve(a, c, ctx, fn)
	}
}

// serve finds the venue named in the path, runs the route body and writes the reply.
func serve[T any](a *API, c *gin.Context, ctx context.Context, fn handlerFunc[T]) {
	vc, err := a.client(c)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	v, err := fn(ctx, vc, c)
	a.respond(c, v, err)
}

// client returns the venue named in the URL path, or a not found error.
func (a *API) client(c *gin.Context) (venue.Client, error) {
	name := venue.Name(strings.ToLower(c.Param("venue")))
	vc, ok := a.clients[name]
	if !ok {
		return nil, fmt.Errorf("%w: unknown venue %s", venue.ErrNotFound, name)
	}
	return vc, nil
}

// venues lists the names of all venues the service can talk to, in alphabetical order, with what each one supports.
// @Summary List venues
// @Description Lists the trading venues the API serves and what each one supports.
// @Description
// @Description - Names come back in alphabetical order.
// @Description - Use a name as the `{venue}` path segment of other routes.
// @Description - `capabilities` maps each venue to the order types, time in force values and actions it takes. Offer only those: anything else answers `501` `unsupported` or `400`.
// @Description - Needs `markets:read`.
// @Tags venues
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Success 200 {object} VenuesResponse
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 503 {object} httperror.Response "API key check unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/venues [get]
func (a *API) venues(c *gin.Context) {
	out := VenuesResponse{Venues: make([]string, 0, len(a.clients)), Capabilities: map[string]venue.Capabilities{}}
	for n, vc := range a.clients {
		out.Venues = append(out.Venues, string(n))
		if d, ok := vc.(venue.Describer); ok {
			out.Capabilities[string(n)] = d.Capabilities()
		}
	}
	slices.Sort(out.Venues)
	c.JSON(http.StatusOK, out)
}

// VenuesResponse lists the venue names in alphabetical order and what each venue supports.
type VenuesResponse struct {
	Venues       []string                      `json:"venues"`
	Capabilities map[string]venue.Capabilities `json:"capabilities"`
}

// markets returns the markets listed on the venue, sorted by symbol, all at once or a page at a time.
// @Summary List markets
// @Description Lists a venue's markets, sorted by symbol.
// @Description
// @Description | `status` | Meaning |
// @Description | --- | --- |
// @Description | `active` | Open for trading. |
// @Description | `reduce_only` | Open only to orders that shrink a position. |
// @Description | `closed` | Not trading. |
// @Description | `resolved` | A prediction market that has settled with a final outcome. |
// @Description
// @Description | Field | Markets | Meaning |
// @Description | --- | --- | --- |
// @Description | `volume24hUsd` | All | Volume over the last 24 hours, in USD |
// @Description | `liquidityUsd` | All | Liquidity, in USD |
// @Description | `openInterestUsd` | Perpetuals | Open interest, in USD |
// @Description | `volume24hContracts` | Prediction | Volume over the last 24 hours, in contracts |
// @Description | `openInterestContracts` | Prediction | Open interest, in contracts |
// @Description | `listedAt` | All | When the market was listed |
// @Description
// @Description - Each figure is `null` when the venue does not report it.
// @Description - `extra.venueStatus` holds the venue's own status word.
// @Description - `extra.usdEstimated` is `"true"` when USD figures are estimated from contracts at the mid price.
// @Description - Omit `limit` to get every market. With `limit`, the `X-Next-Cursor` header holds the cursor of the next page. The last page has no such header.
// @Description - Needs `markets:read`.
// @Tags markets
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param limit query int false "Markets per page, 1 to 1000; omit for the whole list" minimum(1)
// @Param cursor query string false "X-Next-Cursor from the previous page; omit for the first page"
// @Success 200 {array} venue.Market
// @Header 200 {string} X-Next-Cursor "Cursor of the next page; absent on the last page"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/markets [get]
func (a *API) markets(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) ([]venue.Market, error) {
		limit, err := intQuery(c, "limit", 0, a.cfg.MaxLimit)
		if err != nil {
			return nil, err
		}
		ms, err := vc.Markets(ctx)
		if err != nil {
			return nil, err
		}
		page, next := pageMarkets(ms, c.Query("cursor"), limit)
		if next != "" {
			c.Header(NextCursorHeader, next)
		}
		return page, nil
	})(c)
}

// NextCursorHeader is the reply header that carries the cursor of the next page of markets.
const NextCursorHeader = "X-Next-Cursor"

// pageMarkets sorts markets by symbol and returns those after cursor, at most limit of them when limit is positive, with the cursor of the next page, or "" on the last page.
func pageMarkets(ms []venue.Market, cursor string, limit int) ([]venue.Market, string) {
	slices.SortFunc(ms, func(x, y venue.Market) int { return strings.Compare(x.Symbol, y.Symbol) })
	if cursor != "" {
		start, _ := slices.BinarySearchFunc(ms, cursor, func(m venue.Market, s string) int { return strings.Compare(m.Symbol, s) })
		if start < len(ms) && ms[start].Symbol == cursor {
			start++
		}
		ms = ms[start:]
	}
	if limit <= 0 || len(ms) <= limit {
		return ms, ""
	}
	return ms[:limit], ms[limit-1].Symbol
}

// market returns the details of one market by its symbol.
// @Summary Get a market
// @Description Returns one market's details and trading rules.
// @Description
// @Description - URL-encode a symbol that contains `:`, such as `xyz%3ATSLA`.
// @Description - Needs `markets:read`.
// @Tags markets
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param symbol path string true "Market symbol; URL-encode symbols containing : (for example xyz%3ATSLA)"
// @Success 200 {object} venue.Market
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/markets/{symbol} [get]
func (a *API) market(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.Market, error) {
		sym, err := pathParam(c, "symbol")
		if err != nil {
			return venue.Market{}, err
		}
		return vc.Market(ctx, sym)
	})(c)
}

// orderBook returns the current buy and sell prices for a market, up to the requested depth.
// @Summary Get the order book
// @Description Returns a market's current bids and asks.
// @Description
// @Description - `depth` sets the levels per side: 20 by default, 500 at most.
// @Description - Needs `markets:read`.
// @Tags markets
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param symbol path string true "Market symbol; URL-encode symbols containing : (for example xyz%3ATSLA)"
// @Param depth query int false "Levels per side, 1 to 500; defaults to 20" minimum(1)
// @Success 200 {object} venue.OrderBook
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/markets/{symbol}/orderbook [get]
func (a *API) orderBook(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderBook, error) {
		sym, err := pathParam(c, "symbol")
		if err != nil {
			return venue.OrderBook{}, err
		}
		depth, err := intQuery(c, "depth", a.cfg.DefaultDepth, a.cfg.MaxDepth)
		if err != nil {
			return venue.OrderBook{}, err
		}
		return vc.OrderBook(ctx, sym, depth)
	})(c)
}

// trades returns the most recent trades for a market.
// @Summary List recent trades
// @Description Lists a market's most recent trades.
// @Description
// @Description - `limit` sets how many: 100 by default, 1,000 at most.
// @Description - Needs `markets:read`.
// @Tags markets
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param symbol path string true "Market symbol; URL-encode symbols containing : (for example xyz%3ATSLA)"
// @Param limit query int false "Number of trades, 1 to 1000; defaults to 100" minimum(1)
// @Success 200 {array} venue.Trade
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/markets/{symbol}/trades [get]
func (a *API) trades(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) ([]venue.Trade, error) {
		sym, err := pathParam(c, "symbol")
		if err != nil {
			return nil, err
		}
		limit, err := intQuery(c, "limit", a.cfg.DefaultLimit, a.cfg.MaxLimit)
		if err != nil {
			return nil, err
		}
		return vc.Trades(ctx, sym, limit)
	})(c)
}

// candles returns price history bars for a market over a time window.
// @Summary List candles
// @Description Returns a market's price candles over a time window.
// @Description
// @Description | Parameter | Rule |
// @Description | --- | --- |
// @Description | `interval` | Required. Hyperliquid: `1m`, `3m`, `5m`, `15m`, `30m`, `1h`, `2h`, `4h`, `8h`, `12h`, `1d`, `3d`, `1w`, `1M`. Phoenix: `1m`, `5m`, `15m`, `30m`, `1h`, `4h`, `1d`. Anything else answers `400` `bad_request`. |
// @Description | `from` | Unix seconds or RFC 3339. Defaults to 24 hours before `to`. |
// @Description | `to` | Unix seconds or RFC 3339. Defaults to now. |
// @Description | `limit` | Optional. Keeps only the most recent `limit` candles, 1 to the page maximum. |
// @Description
// @Description - Candles come oldest first; `start` is when each bar opens.
// @Description - `from` must be before `to`, or the call answers `400` `bad_request`.
// @Description - Needs `markets:read`.
// @Tags markets
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param symbol path string true "Market symbol; URL-encode symbols containing : (for example xyz%3ATSLA)"
// @Param interval query string true "Candle interval the venue offers (for example 1m)"
// @Param from query string false "Window start as unix seconds or RFC3339; defaults to 24 hours before to"
// @Param to query string false "Window end as unix seconds or RFC3339; defaults to now"
// @Param limit query int false "Keep only the most recent this many candles"
// @Success 200 {array} venue.Candle
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/markets/{symbol}/candles [get]
func (a *API) candles(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) ([]venue.Candle, error) {
		sym, err := pathParam(c, "symbol")
		if err != nil {
			return nil, err
		}
		interval := c.Query("interval")
		if interval == "" {
			return nil, httperror.BadRequest("interval is required")
		}
		to, err := timeQuery(c.Query("to"), time.Now().UTC())
		if err != nil {
			return nil, err
		}
		from, err := timeQuery(c.Query("from"), to.Add(-a.cfg.CandleLookback))
		if err != nil {
			return nil, err
		}
		if !from.Before(to) {
			return nil, httperror.BadRequest("from must be before to")
		}
		limit, err := intQuery(c, "limit", 0, a.cfg.MaxLimit)
		if err != nil {
			return nil, err
		}
		out, err := vc.Candles(ctx, venue.CandleRequest{Symbol: sym, Interval: interval, From: from, To: to})
		if err != nil {
			return nil, err
		}
		return latestCandles(out, limit), nil
	})(c)
}

// latestCandles sorts candles oldest first and keeps the most recent limit of them, or all of them when limit is 0.
func latestCandles(out []venue.Candle, limit int) []venue.Candle {
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// ticker returns the latest price summary for a market.
// @Summary Get the ticker
// @Description Returns a market's latest prices and activity.
// @Description
// @Description - Fields the venue does not report are left out.
// @Description - Needs `markets:read`.
// @Tags markets
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param symbol path string true "Market symbol; URL-encode symbols containing : (for example xyz%3ATSLA)"
// @Success 200 {object} venue.Ticker
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/markets/{symbol}/ticker [get]
func (a *API) ticker(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.Ticker, error) {
		sym, err := pathParam(c, "symbol")
		if err != nil {
			return venue.Ticker{}, err
		}
		return vc.Ticker(ctx, sym)
	})(c)
}

// accountState returns the balances and positions of an account the caller may access.
// @Summary Get an account
// @Description Returns an account's balances and positions.
// @Description
// @Description - The account must be a wallet of one of your customers.
// @Description - Needs `trading:read`.
// @Tags accounts
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Success 200 {object} venue.AccountState
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, or the API key lacks trading:read (insufficient_scope); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/accounts/{account} [get]
func (a *API) accountState(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.AccountState, error) {
		acct, err := accountParam(c)
		if err != nil {
			return venue.AccountState{}, err
		}
		return vc.AccountState(ctx, acct)
	})(c)
}

// openOrders returns the orders still waiting to fill for an account.
// @Summary List open orders
// @Description Lists an account's orders that are still open.
// @Description
// @Description - The account must be a wallet of one of your customers.
// @Description - Needs `trading:read`.
// @Tags accounts
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Success 200 {array} venue.Order
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, or the API key lacks trading:read (insufficient_scope); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/accounts/{account}/orders [get]
func (a *API) openOrders(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) ([]venue.Order, error) {
		acct, err := accountParam(c)
		if err != nil {
			return nil, err
		}
		return vc.OpenOrders(ctx, acct)
	})(c)
}

// orderHistory returns past orders for an account.
// @Summary List past orders
// @Description Lists an account's past orders.
// @Description
// @Description - `limit` sets how many: 100 by default, 1,000 at most.
// @Description - The account must be a wallet of one of your customers.
// @Description - Needs `trading:read`.
// @Tags accounts
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param limit query int false "Number of orders, 1 to 1000; defaults to 100" minimum(1)
// @Success 200 {array} venue.Order
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, or the API key lacks trading:read (insufficient_scope); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/accounts/{account}/orders/history [get]
func (a *API) orderHistory(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) ([]venue.Order, error) {
		acct, limit, err := a.accountAndLimit(c)
		if err != nil {
			return nil, err
		}
		return vc.OrderHistory(ctx, acct, limit)
	})(c)
}

// fills returns the completed trades for an account.
// @Summary List fills
// @Description Lists an account's completed trades.
// @Description
// @Description - `limit` sets how many: 100 by default, 1,000 at most.
// @Description - The account must be a wallet of one of your customers.
// @Description - Needs `trading:read`.
// @Tags accounts
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param limit query int false "Number of fills, 1 to 1000; defaults to 100" minimum(1)
// @Success 200 {array} venue.Fill
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, or the API key lacks trading:read (insufficient_scope); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/accounts/{account}/fills [get]
func (a *API) fills(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) ([]venue.Fill, error) {
		acct, limit, err := a.accountAndLimit(c)
		if err != nil {
			return nil, err
		}
		return vc.Fills(ctx, acct, limit)
	})(c)
}

// quote checks an order, and for an API key its trading policy, and returns what it would cost without placing it.
// @Summary Quote an order
// @Description Prices an order without placing it.
// @Description
// @Description | Field | Rule |
// @Description | --- | --- |
// @Description | `account` | Required. A wallet of one of your customers. |
// @Description | `symbol` | Required. The market symbol. |
// @Description | `side` | Required. `buy` or `sell`. |
// @Description | `type` | Required. `limit`, `market` or `stop`. `GET /v1/venues` lists the types each venue takes. |
// @Description | `size` | Required. A positive decimal string. |
// @Description | `price` | Required for `limit` orders. Optional for `market` orders. On a `stop` order, the limit price once triggered; leave it out to trade at the market. |
// @Description | `triggerPrice` | Required for `stop` orders, and only allowed on them. The price that sets the order off. |
// @Description | `tif` | Optional. `gtc` (good till cancelled), `ioc` (immediate or cancel) or `alo` (add liquidity only). |
// @Description | `leverage`, `slippage`, `takeProfit`, `stopLoss` | Optional positive decimal strings. On Hyperliquid, `leverage` is a whole number; the account's leverage on that market is set to it first, keeping its cross or isolated margin. |
// @Description | `reduceOnly` | Optional. When `true`, the order can only shrink a position. |
// @Description | `copyOf` | Ignored by quotes. |
// @Description
// @Description - Decimal strings have up to 20 whole digits and 18 decimal places.
// @Description - Unknown fields in the body answer `400` `bad_request`.
// @Description - Takes no `Idempotency-Key`, because nothing is placed.
// @Description - Needs `trading:read`.
// @Description - An API key's quote passes the same trading policy as its order would, and answers the same `403` codes. Orders that only close a position pass.
// @Description
// @Description | `403` code | Meaning |
// @Description | --- | --- |
// @Description | `agent_access_denied` | The agent key is used on a channel its agent's access does not include. |
// @Description | `agent_market_not_allowed` | The symbol is not in the agent's allowed markets. |
// @Description | `product_not_allowed_for_tier` | The customer's verification tier may not trade this product. |
// @Description | `region_blocked` | The customer's country is blocked. |
// @Description | `venue_pinned` | The product is pinned to another venue. The message names it. |
// @Description | `leverage_cap_exceeded` | The leverage is above the cap for the customer, the market's asset class or the venue. |
// @Description | `agent_leverage_exceeded` | The leverage is above the agent's. |
// @Tags orders
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param request body venue.PlaceOrderRequest true "Order to price"
// @Success 200 {object} venue.Quote
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, or the API key lacks trading:read (insufficient_scope); also ip_not_allowed or origin_not_allowed for a key used from elsewhere, or a trading policy or agent allowance refuses the order (agent_access_denied, agent_market_not_allowed, product_not_allowed_for_tier, region_blocked, venue_pinned, leverage_cap_exceeded, agent_leverage_exceeded)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 422 {object} httperror.Response "Venue rejected the order (rejected), the account holds too little (insufficient_funds), or the order is outside the business's trading rules (trade_refused, order_above_cap, daily_turnover_exceeded, price_outside_band, leverage_above_cap, builder_missing)"
// @Failure 423 {object} httperror.Response "Trading is paused for the business (signing_paused), the customer is not active (customer_inactive) or the wallet is on hold (signing_refused); nothing was sent"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/{venue}/quote [post]
func (a *API) quote(c *gin.Context) {
	handle(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.Quote, error) {
		req, err := a.decodeOrder(c)
		if err != nil {
			return venue.Quote{}, err
		}
		if err := a.checkPolicy(ctx, vc, c, req); err != nil {
			return venue.Quote{}, err
		}
		return vc.Quote(ctx, req)
	})(c)
}

// placeOrder checks and sends a new order, using the request key as the order ID when none is given; an API key's order passes its trading policy and its agent's limits first, and a copied order is recorded.
// @Summary Place an order
// @Description Sends an order to the venue.
// @Description
// @Description | Field | Rule |
// @Description | --- | --- |
// @Description | `account` | Required. A wallet of one of your customers. |
// @Description | `symbol` | Required. The market symbol. |
// @Description | `side` | Required. `buy` or `sell`. |
// @Description | `type` | Required. `limit`, `market` or `stop`. `GET /v1/venues` lists the types each venue takes. |
// @Description | `size` | Required. A positive decimal string. |
// @Description | `price` | Required for `limit` orders. Optional for `market` orders. On a `stop` order, the limit price once triggered; leave it out to trade at the market. |
// @Description | `triggerPrice` | Required for `stop` orders, and only allowed on them. The price that sets the order off. |
// @Description | `tif` | Optional. `gtc` (good till cancelled), `ioc` (immediate or cancel) or `alo` (add liquidity only). |
// @Description | `leverage`, `slippage`, `takeProfit`, `stopLoss` | Optional positive decimal strings. On Hyperliquid, `leverage` is a whole number; the account's leverage on that market is set to it first, keeping its cross or isolated margin. |
// @Description | `reduceOnly` | Optional. When `true`, the order can only shrink a position. |
// @Description | `copyOf` | Optional, API keys only. Marks the order as a copy: `traderId` is the followed trader's UUID and `leaderOrderId` the id of the order it copies, 1 to 128 characters. |
// @Description
// @Description - Decimal strings have up to 20 whole digits and 18 decimal places.
// @Description - Unknown fields in the body answer `400` `bad_request`.
// @Description - Without `clientId`, the API derives one from the `Idempotency-Key`: `0x` and the first 16 bytes of its SHA-256 hash, in hex.
// @Description - `status` is the venue's answer, such as `open`, `filled` or `pending`. A Solana order that is sent but not yet confirmed comes back `pending` with `txId` set.
// @Description - The order keeps running if you disconnect.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Description - An agent key whose agent has a daily limit has each order counted in USD against that limit for the UTC day. A buy on `jupiter`, `world` or `jupiter_pm` counts its `size`. A `phoenix` or `hyperliquid` order counts its full position value, `size` times its price, whatever the leverage; a market order uses its worst price after slippage. Sells of spot and prediction shares and reduce-only orders count nothing.
// @Description - An order that would pass the limit answers `403` `agent_daily_limit_exceeded`, and the message says how much of the limit is left. A retry with the same `Idempotency-Key` is counted once. An order the venue refuses is given back; one with an unknown outcome stays counted.
// @Description - An API key's order passes a trading policy before it is priced, counted or sent. Orders that only close a position, `reduceOnly` or a sell of spot or prediction shares, pass every rule but the agent's channel.
// @Description - An order with `copyOf` is counted in the app's copied volume once, whatever the retries: as placed when the venue takes it, and as skipped when it is refused.
// @Description
// @Description | `403` code | Meaning |
// @Description | --- | --- |
// @Description | `agent_access_denied` | The agent key is used on a channel its agent's access does not include. |
// @Description | `agent_market_not_allowed` | The symbol is not in the agent's allowed markets. |
// @Description | `product_not_allowed_for_tier` | The customer's verification tier may not trade this product. |
// @Description | `region_blocked` | The customer's country is blocked. |
// @Description | `venue_pinned` | The product is pinned to another venue. The message names it. |
// @Description | `leverage_cap_exceeded` | The leverage is above the cap for the customer, the market's asset class or the venue. |
// @Description | `agent_leverage_exceeded` | The leverage is above the agent's. |
// @Description | `agent_order_limit_exceeded` | The order is priced above the agent's per-order limit. |
// @Description | `agent_daily_limit_exceeded` | The order would pass the agent's daily limit. |
// @Tags orders
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param request body venue.PlaceOrderRequest true "Order to place"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere, or agent_daily_limit_exceeded when the order would pass the agent's daily limit, or a trading policy or agent allowance refuses the order (agent_access_denied, agent_market_not_allowed, product_not_allowed_for_tier, region_blocked, venue_pinned, leverage_cap_exceeded, agent_leverage_exceeded, agent_order_limit_exceeded)"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 409 {object} httperror.Response "A request with the same Idempotency-Key is still running"
// @Failure 413 {object} httperror.Response "Request body too large"
// @Failure 422 {object} httperror.Response "Venue rejected the order (rejected), the account holds too little (insufficient_funds), the order is outside the business's trading rules (trade_refused, order_above_cap, daily_turnover_exceeded, price_outside_band, leverage_above_cap, builder_missing), or Idempotency-Key reused with a different request"
// @Failure 423 {object} httperror.Response "Trading is paused for the business (signing_paused), the customer is not active (customer_inactive) or the wallet is on hold (signing_refused); nothing was sent"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or idempotency store full, or the API key or account check is unavailable (auth_unavailable)"
// @Router /v1/{venue}/orders [post]
func (a *API) placeOrder(c *gin.Context) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderResult, error) {
		req, err := a.decodeOrder(c)
		if err != nil {
			return venue.OrderResult{}, err
		}
		return a.place(ctx, vc, c, req)
	})(c)
}

// place sends a checked order to its venue the one way every order goes, venue-addressed or routed: the request key becomes the order ID when none is given, the order must pass admitOrder first and a copy of a leader's trade is recorded with its outcome.
func (a *API) place(ctx context.Context, vc venue.Client, c *gin.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	if req.ClientID == "" {
		req.ClientID = ClientIDFromKey(c.GetHeader(middleware.IdempotencyKeyHeader))
	}
	copied, err := a.copyOrder(vc, c, req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	settle, err := a.admitOrder(ctx, vc, c, req, copied)
	if err != nil {
		a.closeCopy(ctx, c, copied, copytrade.Skipped)
		return venue.OrderResult{}, err
	}
	res, err := vc.PlaceOrder(ctx, req)
	settle(err)
	a.closeCopy(ctx, c, copied, a.copyStatus(err))
	return res, err
}

// admitOrder runs everything a new order must pass before it is sent: the trading policy, pricing it once, the agent's per-order limit, recording it when it is a copy and counting it against the agent's daily limit. It returns what to do once the venue answers.
func (a *API) admitOrder(ctx context.Context, vc venue.Client, c *gin.Context, req venue.PlaceOrderRequest, copied *copytrade.Order) (func(error), error) {
	amount, err := a.priceOrder(ctx, vc, c, req)
	if openErr := a.openCopy(ctx, copied, amount); err == nil {
		err = openErr
	}
	if err != nil {
		return nil, err
	}
	return a.reserveSpend(ctx, vc, c, amount)
}

// priceOrder checks an order against the trading policy, prices it once in USD when something needs the figure and checks the agent's per-order limit; nothing is priced when the policy refuses.
func (a *API) priceOrder(ctx context.Context, vc venue.Client, c *gin.Context, req venue.PlaceOrderRequest) (string, error) {
	if err := a.checkPolicy(ctx, vc, c, req); err != nil {
		return "", err
	}
	amount, err := a.orderCost(ctx, vc, c, req)
	if err != nil {
		return "", err
	}
	return amount, checkOrderLimit(c, amount)
}

// cancelOrder cancels one order for an account the caller may access.
// @Summary Cancel an order
// @Description Cancels one order on an account.
// @Description
// @Description | Field | Rule |
// @Description | --- | --- |
// @Description | `account` | Required. A wallet of one of your customers. |
// @Description | `symbol` | Required. The order's market. |
// @Description | `orderId` or `clientId` | Required. Send either one. |
// @Description
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags orders
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param request body venue.CancelOrderRequest true "Order to cancel; orderId or clientId is required"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 409 {object} httperror.Response "A request with the same Idempotency-Key is still running"
// @Failure 413 {object} httperror.Response "Request body too large"
// @Failure 422 {object} httperror.Response "Venue rejected the order (rejected), the account holds too little (insufficient_funds), the order is outside the business's trading rules (trade_refused, order_above_cap, daily_turnover_exceeded, price_outside_band, leverage_above_cap, builder_missing), or Idempotency-Key reused with a different request"
// @Failure 423 {object} httperror.Response "Trading is paused for the business (signing_paused), the customer is not active (customer_inactive) or the wallet is on hold (signing_refused); nothing was sent"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or idempotency store full, or the API key or account check is unavailable (auth_unavailable)"
// @Router /v1/{venue}/orders [delete]
func (a *API) cancelOrder(c *gin.Context) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderResult, error) {
		var req venue.CancelOrderRequest
		if err := a.decodeBody(c, &req); err != nil {
			return venue.OrderResult{}, err
		}
		if err := validateCancel(req); err != nil {
			return venue.OrderResult{}, err
		}
		if err := authorize(c, req.Account); err != nil {
			return venue.OrderResult{}, err
		}
		return vc.CancelOrder(ctx, req)
	})(c)
}

// cancelAll cancels every open order for an account, optionally for one market only.
// @Summary Cancel all orders
// @Description Cancels every open order on an account.
// @Description
// @Description | Status | Meaning |
// @Description | --- | --- |
// @Description | `200` | Every cancel worked. |
// @Description | `207` | Some cancels failed. `results` lists the ones that worked and `errors` the ones that failed. |
// @Description | `4xx`, `5xx` | No cancel worked. The body is a normal error. |
// @Description
// @Description - Pass `symbol` to cancel orders in one market only.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags orders
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(world, phoenix, hyperliquid, jupiter, jupiter_pm)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param symbol query string false "Only cancel orders in this market"
// @Success 200 {array} venue.OrderResult
// @Success 207 {object} PartialResponse "Some cancels failed"
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key, and an agent key whose access has expired answers agent_expired"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 404 {object} httperror.Response "Venue, market or order not found"
// @Failure 409 {object} httperror.Response "A request with the same Idempotency-Key is still running"
// @Failure 413 {object} httperror.Response "Request body too large"
// @Failure 422 {object} httperror.Response "Venue rejected the order (rejected), the account holds too little (insufficient_funds), the order is outside the business's trading rules (trade_refused, order_above_cap, daily_turnover_exceeded, price_outside_band, leverage_above_cap, builder_missing), or Idempotency-Key reused with a different request"
// @Failure 423 {object} httperror.Response "Trading is paused for the business (signing_paused), the customer is not active (customer_inactive) or the wallet is on hold (signing_refused); nothing was sent"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 500 {object} httperror.Response "Internal error"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or idempotency store full, or the API key or account check is unavailable (auth_unavailable)"
// @Router /v1/{venue}/accounts/{account}/orders [delete]
func (a *API) cancelAll(c *gin.Context) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (any, error) {
		acct, err := accountParam(c)
		if err != nil {
			return nil, err
		}
		results, err := vc.CancelAll(ctx, acct, strings.TrimSpace(c.Query("symbol")))
		if err != nil && len(results) > 0 {
			return a.partial(c, results, err), nil
		}
		return results, err
	})(c)
}

// ClientIDFromKey turns a request key into a fixed order ID so retries reuse the same ID.
func ClientIDFromKey(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return "0x" + hex.EncodeToString(sum[:16])
}

// pathParam reads and cleans a value from the URL path, rejecting empty or overly long values.
func pathParam(c *gin.Context, name string) (string, error) {
	v, err := url.PathUnescape(c.Param(name))
	if err != nil {
		return "", httperror.BadRequest("invalid " + name)
	}
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 256 {
		return "", httperror.BadRequest(name + " is required")
	}
	return v, nil
}

// accountParam reads the account from the URL path and checks the caller may access it.
func accountParam(c *gin.Context) (string, error) {
	acct, err := pathParam(c, "account")
	if err != nil {
		return "", err
	}
	return acct, authorize(c, acct)
}

// intQuery reads a whole number from the query string, using a default and enforcing a maximum.
func intQuery(c *gin.Context, name string, def, max int) (int, error) {
	raw := c.Query(name)
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > max {
		return 0, httperror.BadRequest(name + " must be an integer between 1 and " + strconv.Itoa(max))
	}
	return n, nil
}

// accountAndLimit reads the account from the path and the result limit from the query string.
func (a *API) accountAndLimit(c *gin.Context) (string, int, error) {
	acct, err := accountParam(c)
	if err != nil {
		return "", 0, err
	}
	limit, err := intQuery(c, "limit", a.cfg.DefaultLimit, a.cfg.MaxLimit)
	return acct, limit, err
}

// timeQuery reads a time given as unix seconds or a date string, or returns the default if empty.
func timeQuery(raw string, def time.Time) (time.Time, error) {
	if raw == "" {
		return def, nil
	}
	if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(sec, 0).UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, httperror.BadRequest("time must be unix seconds or RFC3339: " + raw)
	}
	return t.UTC(), nil
}

// decodeBody reads the JSON request body into v, rejecting unknown fields and oversized bodies.
func (a *API) decodeBody(c *gin.Context, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, c.Request.Body, a.cfg.MaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return httperror.BadRequest("invalid JSON body: " + err.Error())
	}
	return nil
}

// decodeOrder reads an order from the request body, checks it and checks the caller owns the account.
func (a *API) decodeOrder(c *gin.Context) (venue.PlaceOrderRequest, error) {
	var req venue.PlaceOrderRequest
	if err := a.decodeBody(c, &req); err != nil {
		return req, err
	}
	if err := validateOrder(req); err != nil {
		return req, err
	}
	return req, authorize(c, req.Account)
}

// validateOrder checks that an order has all required fields and sensible values.
func validateOrder(req venue.PlaceOrderRequest) error {
	if req.Account == "" || req.Symbol == "" {
		return httperror.BadRequest("account and symbol are required")
	}
	if req.Side != venue.Buy && req.Side != venue.Sell {
		return httperror.BadRequest("side must be buy or sell")
	}
	switch req.Type {
	case venue.LimitOrder:
		if !positiveDecimal(req.Price) {
			return httperror.BadRequest("limit orders require a positive decimal price")
		}
	case venue.MarketOrder, venue.StopOrder:
		if req.Price != "" && !positiveDecimal(req.Price) {
			return httperror.BadRequest("price must be a positive decimal")
		}
	default:
		return httperror.BadRequest("type must be limit, market or stop")
	}
	if (req.Type == venue.StopOrder) != (req.TriggerPrice != "") {
		return httperror.BadRequest("triggerPrice is required for stop orders and only allowed on them")
	}
	if req.TriggerPrice != "" && !positiveDecimal(req.TriggerPrice) {
		return httperror.BadRequest("triggerPrice must be a positive decimal")
	}
	if !positiveDecimal(req.Size) {
		return httperror.BadRequest("size must be a positive decimal")
	}
	switch req.TIF {
	case "", venue.GTC, venue.IOC, venue.ALO:
	default:
		return httperror.BadRequest("tif must be gtc, ioc or alo")
	}
	for name, v := range map[string]string{"leverage": req.Leverage, "slippage": req.Slippage, "takeProfit": req.TakeProfit, "stopLoss": req.StopLoss} {
		if v != "" && !positiveDecimal(v) {
			return httperror.BadRequest(name + " must be a positive decimal")
		}
	}
	return nil
}

// validateCancel checks that a cancel request names an account, a market and an order.
func validateCancel(req venue.CancelOrderRequest) error {
	if req.Account == "" || req.Symbol == "" {
		return httperror.BadRequest("account and symbol are required")
	}
	if req.OrderID == "" && req.ClientID == "" {
		return httperror.BadRequest("orderId or clientId is required")
	}
	return nil
}

// positiveDecimal reports whether s is a plain number greater than zero.
func positiveDecimal(s string) bool {
	if len(s) > maxDecimalLen || !decimalPattern.MatchString(s) {
		return false
	}
	v, ok := new(big.Rat).SetString(s)
	return ok && v.Sign() > 0
}
