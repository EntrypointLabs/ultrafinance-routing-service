// Serves the routed endpoints under /v1/route: the instruments several venues trade as the same product, a quote that
// prices one order on every eligible venue at once and names the best, and an order that places on that venue through
// the same path as /v1/{venue}/orders. Eligibility comes from the customer's own accounts on each venue.

package httpapi

import (
	"cmp"
	"context"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/route"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the error code of an order no venue can take, the header naming the venue a routed order went to, the most accounts one route takes and the asset spot buys spend.
const (
	CodeNoEligibleVenue = "no_eligible_venue"
	VenueHeader         = "X-UF-Venue"
	maxRouteAccounts    = 4
	spotQuoteAsset      = "USDC"
)

// RouteRequest is a routed order or quote: the instrument, the customer's accounts, the side and size, and the slippage and order ID the placed order carries.
type RouteRequest struct {
	Instrument string     `json:"instrument" example:"BTC-PERP"`
	Accounts   []string   `json:"accounts"`
	Side       venue.Side `json:"side" enums:"buy,sell"`
	Size       string     `json:"size" example:"0.01"`
	Slippage   string     `json:"slippage,omitempty" example:"0.01"`
	ClientID   string     `json:"clientId,omitempty"`
}

// RouteInstruments is the list of routable instruments.
type RouteInstruments struct {
	Instruments []route.Instrument `json:"instruments"`
}

// RouteOrder is a routed order's reply: the route it took and the chosen venue's answer.
type RouteOrder struct {
	Route route.Quote       `json:"route"`
	Order venue.OrderResult `json:"order"`
}

// registerRoutes adds the routed endpoints: reads under the request time limit, the order under the write guards.
func (a *API) registerRoutes(v1 *gin.RouterGroup, g Guards) {
	r := v1.Group("/route")
	r.GET("/instruments", Timeout(a.cfg.RequestTimeout), keyauth.RequireScope(apikey.ScopeMarketsRead), a.routeInstruments)
	r.POST("/quote", Timeout(a.cfg.RequestTimeout), keyauth.RequireScope(apikey.ScopeTradingRead), g.Channel, a.routeQuote)
	r.POST("/orders", keyauth.RequireScope(apikey.ScopeTradingWrite), g.Idempotency, g.Channel, a.routeOrder)
}

// routeInstruments lists the instruments routed orders can trade and each venue's market for them.
// @Summary List routable instruments
// @Description Lists the instruments that routed orders can trade.
// @Description
// @Description - Each instrument is one product that two or more venues trade as the same thing, with each venue's own symbol.
// @Description - Perps route between Hyperliquid and Phoenix. `SOL/USDC` spot routes between Jupiter and Hyperliquid spot.
// @Description - Stocks, stock perps and prediction markets are never routed.
// @Description - Needs `markets:read`.
// @Tags routed orders
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Success 200 {object} httpapi.RouteInstruments
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key"
// @Failure 403 {object} httperror.Response "API key lacks markets:read (insufficient_scope), or is used from an address or website it does not allow (ip_not_allowed, origin_not_allowed)"
// @Failure 429 {object} httperror.Response "Rate limit exceeded; wait for Retry-After"
// @Failure 503 {object} httperror.Response "API key check unavailable (auth_unavailable)"
// @Router /v1/route/instruments [get]
func (a *API) routeInstruments(c *gin.Context) {
	c.JSON(http.StatusOK, RouteInstruments{Instruments: route.Instruments()})
}

// routeQuote prices an order on every venue that trades the instrument and names the one with the best all-in price.
// @Summary Quote a routed order
// @Description Prices one order on every venue that trades the instrument and picks the best.
// @Description
// @Description | Field | Meaning |
// @Description | --- | --- |
// @Description | `instrument` | Required. An id from `GET /v1/route/instruments`, such as `BTC-PERP` or `SOL/USDC`. |
// @Description | `accounts` | Required. The customer's wallet addresses, one per chain, 1 to 4. A venue is only considered when one of them is on its chain. |
// @Description | `side` | Required. `buy` or `sell`. Routed spot orders are buys. |
// @Description | `size` | Required. Base units for a perp, such as `0.01` BTC. USDC to spend for a spot buy. |
// @Description | `slippage` | Optional. The largest price move the placed order accepts, as a fraction. |
// @Description | `clientId` | Optional. Ignored by quotes. |
// @Description
// @Description - Every venue is asked at once and given `ROUTE_QUOTE_TIMEOUT` (4 seconds) to answer.
// @Description - Book venues (Hyperliquid, Phoenix) are priced by walking their order book for the full size, then adding the venue's taker fee for this account and the business's app fee. Jupiter's quote already prices its fees in, so `feesInPrice` is `true`.
// @Description - `allInPrice` is the price per unit after fees. The lowest wins a buy and the highest wins a sell. A tie goes to the venue listed first in the instrument.
// @Description - A venue is left out, with a `code`, when the customer has no account or collateral there, its market is closed, its book is stale or too thin, or it did not answer. Perps go only to the venue where the customer already holds a position in that market. When venues' prices are more than 5% apart, none is chosen.
// @Description - `venue` and `symbol` name the chosen venue. They are absent when no venue can take the order.
// @Description - Takes no `Idempotency-Key`, because nothing is placed. Needs `trading:read`.
// @Description
// @Description | Option `code` | Meaning |
// @Description | --- | --- |
// @Description | `venue_unavailable` | The venue is not connected or did not answer. |
// @Description | `no_account` | No account was given for the venue's chain, or the customer has none on the venue. |
// @Description | `no_collateral` | The customer's perp account on the venue has no free collateral. |
// @Description | `insufficient_balance` | The customer holds less USDC on the venue than the spot buy spends. |
// @Description | `market_closed` | The venue's market is not active or not the instrument's kind. |
// @Description | `position_on_other_venue` | The customer holds a position in this market on another venue. |
// @Description | `stale_book` | The venue's order book is older than `ROUTE_MAX_BOOK_AGE` (15 seconds). |
// @Description | `insufficient_liquidity` | The venue's book cannot fill the full size. |
// @Description | `quote_failed` | The venue refused or failed to price the order. |
// @Description | `prices_disagree` | Venues' prices are more than 5% apart. |
// @Description | `venue_pinned` | The business pins this product to another venue in its trading policy, so only that venue is asked. |
// @Tags routed orders
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param request body httpapi.RouteRequest true "Order to route"
// @Success 200 {object} route.Quote
// @Failure 400 {object} httperror.Response "Invalid input, an unknown instrument or a routed spot sell"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key"
// @Failure 403 {object} httperror.Response "Caller may not act on one of the accounts, or the API key lacks trading:read (insufficient_scope); also ip_not_allowed or origin_not_allowed for a key used from elsewhere, and agent_access_denied for an agent key on a channel its agent may not use"
// @Failure 429 {object} httperror.Response "Rate limit exceeded; wait for Retry-After"
// @Failure 503 {object} httperror.Response "API key check unavailable (auth_unavailable)"
// @Failure 504 "Request timed out (empty body)"
// @Router /v1/route/quote [post]
func (a *API) routeQuote(c *gin.Context) {
	in, req, err := a.decodeRoute(c)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	q, err := a.routeFor(c.Request.Context(), c, in, req)
	a.respond(c, q, err)
}

// routeOrder routes an order and places it on the chosen venue the way /v1/{venue}/orders does.
// @Summary Place a routed order
// @Description Picks the venue with the best all-in price for the order, as `POST /v1/route/quote` does, and places a market order there.
// @Description
// @Description - Takes the same body as `POST /v1/route/quote`.
// @Description - The order goes through the same path as `POST /v1/{venue}/orders`: the customer's wallet signs it, and the business's trading rules, agent limits and signing pause apply.
// @Description - A perp order carries `size`. A spot buy on Jupiter spends `size` USDC. On Hyperliquid spot it buys the base units that `size` USDC bought on the book, rounded down to a whole lot, so it can spend up to `slippage` more.
// @Description - One venue takes the whole order. Orders are never split across venues, and a venue's refusal is not retried on another.
// @Description - `X-UF-Venue` names the chosen venue on every answer, refusals included.
// @Description - Requires an `Idempotency-Key` header. A retry with the same key returns the first answer and never routes again.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags routed orders
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param Idempotency-Key header string true "Unique key for this order; retries with the same key return the first answer"
// @Param request body httpapi.RouteRequest true "Order to route and place"
// @Success 200 {object} httpapi.RouteOrder
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); X-UF-Venue names the venue to reconcile on"
// @Header 200 {string} X-UF-Venue "The venue the order was placed on"
// @Failure 400 {object} httperror.Response "Invalid input, an unknown instrument or a routed spot sell"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key"
// @Failure 403 {object} httperror.Response "Caller may not act on one of the accounts, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also agent_access_denied, agent_daily_limit_exceeded and the other agent limit codes, and the trading policy codes leverage_cap_exceeded, region_blocked and product_not_allowed_for_tier"
// @Failure 409 {object} httperror.Response "A request with the same Idempotency-Key is still running"
// @Failure 422 {object} httperror.Response "No venue can take the order (no_eligible_venue), or the chosen venue or the business's trading rules refused it"
// @Failure 423 {object} httperror.Response "Trading is paused for the business (signing_paused), the customer is not active (customer_inactive) or the wallet is on hold (signing_refused); nothing was sent"
// @Failure 429 {object} httperror.Response "Rate limit exceeded, ours or the venue's (rate_limited); wait for Retry-After"
// @Failure 502 {object} httperror.Response "Venue error"
// @Failure 503 {object} httperror.Response "Signing not configured, or API key check unavailable (auth_unavailable)"
// @Router /v1/route/orders [post]
func (a *API) routeOrder(c *gin.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), a.cfg.WriteTimeout)
	defer cancel()
	in, req, err := a.decodeRoute(c)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	q, err := a.routeFor(ctx, c, in, req)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	chosen, ok := q.Chosen()
	if !ok {
		a.respond(c, nil, httperror.New(http.StatusUnprocessableEntity, CodeNoEligibleVenue, noRouteMessage(q)))
		return
	}
	c.Header(VenueHeader, string(chosen.Venue))
	order := venue.PlaceOrderRequest{
		Account:  chosen.Account,
		Symbol:   chosen.Symbol,
		Side:     req.Side,
		Type:     venue.MarketOrder,
		Size:     chosen.Size,
		Slippage: req.Slippage,
		ClientID: req.ClientID,
	}
	res, err := a.place(ctx, a.clients[chosen.Venue], c, order)
	if err != nil {
		a.respond(c, nil, err)
		return
	}
	a.respond(c, RouteOrder{Route: q, Order: res}, nil)
}

// decodeRoute reads and checks a routed order and that the caller may act on every account it names.
func (a *API) decodeRoute(c *gin.Context) (route.Instrument, RouteRequest, error) {
	var req RouteRequest
	if err := a.decodeBody(c, &req); err != nil {
		return route.Instrument{}, req, err
	}
	in, ok := route.Find(req.Instrument)
	if !ok {
		return in, req, httperror.BadRequest("unknown instrument; GET /v1/route/instruments lists them")
	}
	if err := validateRoute(in, req); err != nil {
		return in, req, err
	}
	for _, acct := range req.Accounts {
		if err := authorize(c, acct); err != nil {
			return in, req, err
		}
	}
	return in, req, nil
}

// validateRoute checks a routed order's accounts, side, size, slippage and order ID.
func validateRoute(in route.Instrument, req RouteRequest) error {
	if len(req.Accounts) == 0 || len(req.Accounts) > maxRouteAccounts {
		return httperror.BadRequest("accounts must name 1 to 4 of the customer's wallet addresses")
	}
	if slices.Contains(req.Accounts, "") {
		return httperror.BadRequest("accounts must not be empty")
	}
	if req.Side != venue.Buy && req.Side != venue.Sell {
		return httperror.BadRequest("side must be buy or sell")
	}
	if in.Kind == venue.Spot && req.Side == venue.Sell {
		return httperror.BadRequest("routed spot orders are buys; sell on the venue that holds the tokens")
	}
	if !positiveDecimal(req.Size) {
		return httperror.BadRequest("size must be a positive decimal")
	}
	if req.Slippage != "" && !positiveDecimal(req.Slippage) {
		return httperror.BadRequest("slippage must be a positive decimal")
	}
	return nil
}

// routeFor prices a routed order for the caller, keeping it on the venue the caller's trading policy pins the product to.
func (a *API) routeFor(ctx context.Context, c *gin.Context, in route.Instrument, req RouteRequest) (route.Quote, error) {
	pin, err := routePin(ctx, c, in.Kind, req.Accounts[0])
	if err != nil {
		return route.Quote{}, err
	}
	return a.price(ctx, in, req, pin), nil
}

// price asks every leg of the instrument at once, within RouteTimeout, and picks the best; when pin names a venue, every other venue is left out unasked.
func (a *API) price(ctx context.Context, in route.Instrument, req RouteRequest, pin string) route.Quote {
	ctx, cancel := context.WithTimeout(ctx, a.cfg.RouteTimeout)
	defer cancel()
	options := make([]route.Option, len(in.Legs))
	var wg sync.WaitGroup
	for i, leg := range in.Legs {
		wg.Go(func() {
			options[i] = a.priceLeg(ctx, in, leg, req, pin)
		})
	}
	wg.Wait()
	q := route.Quote{Instrument: in.ID, Kind: in.Kind, Side: req.Side, Size: req.Size, Options: route.Select(req.Side, options)}
	if chosen, ok := q.Chosen(); ok {
		q.Venue, q.Symbol = chosen.Venue, chosen.Symbol
	}
	return q
}

// priceLeg checks one venue can take the order for this customer and is not ruled out by a venue pin, and prices it, or says why not; the account and the price are read at once.
func (a *API) priceLeg(ctx context.Context, in route.Instrument, leg route.Leg, req RouteRequest, pin string) route.Option {
	if pin != "" && !strings.EqualFold(pin, string(leg.Venue)) {
		return route.Excluded(leg, accountFor(leg.Venue, req.Accounts), route.CodeVenuePinned, "the business pins "+productOf(in.Kind)+" orders to "+pin)
	}
	vc, ok := a.clients[leg.Venue]
	if !ok {
		return route.Excluded(leg, "", route.CodeVenueUnavailable, "this venue is not connected")
	}
	account := accountFor(leg.Venue, req.Accounts)
	if account == "" {
		return route.Excluded(leg, "", route.CodeNoAccount, "no account on this venue's chain was given")
	}
	m, err := vc.Market(ctx, leg.Symbol)
	if err != nil {
		return a.failed(ctx, leg, account, err)
	}
	if m.Kind != in.Kind || m.Status != "active" {
		return route.Excluded(leg, account, route.CodeMarketClosed, "this venue's market is not an active "+string(in.Kind)+" market")
	}
	var (
		st    venue.AccountState
		stErr error
		o     route.Option
		wg    sync.WaitGroup
	)
	wg.Go(func() { st, stErr = vc.AccountState(ctx, account) })
	wg.Go(func() { o = a.quoteLeg(ctx, vc, m, leg, account, req) })
	wg.Wait()
	if errors.Is(stErr, venue.ErrNotFound) {
		return route.Excluded(leg, account, route.CodeNoAccount, "the customer has no account on this venue")
	}
	if stErr != nil {
		return a.failed(ctx, leg, account, stErr)
	}
	holds, refusal := eligible(in, leg, st, req.Size)
	if refusal != nil {
		o = *refusal
	}
	o.HoldsPosition = holds
	return o
}

// eligible reports whether the customer holds a position in the leg's market and, when the account cannot take the order, the option that says why.
func eligible(in route.Instrument, leg route.Leg, st venue.AccountState, size string) (bool, *route.Option) {
	if in.Kind == venue.Spot {
		if !covers(balanceOf(st, spotQuoteAsset), size) {
			o := route.Excluded(leg, st.Account, route.CodeInsufficientBalance, "the customer holds less than "+size+" USDC on this venue")
			return false, &o
		}
		return false, nil
	}
	holds := slices.ContainsFunc(st.Positions, func(p venue.Position) bool {
		return strings.EqualFold(p.Symbol, leg.Symbol) && positive(p.Size)
	})
	if !positive(st.Withdrawable) {
		o := route.Excluded(leg, st.Account, route.CodeNoCollateral, "the customer has no free collateral on this venue")
		return holds, &o
	}
	return holds, nil
}

// quoteLeg prices the order on one venue: a book venue by walking its book and adding its fees, read at once, any other by its own quote.
func (a *API) quoteLeg(ctx context.Context, vc venue.Client, m venue.Market, leg route.Leg, account string, req RouteRequest) route.Option {
	fees, book := vc.(venue.Fees)
	if !book {
		q, err := vc.Quote(ctx, venue.PlaceOrderRequest{Account: account, Symbol: leg.Symbol, Side: req.Side, Type: venue.MarketOrder, Size: req.Size, Slippage: req.Slippage})
		if err != nil {
			return a.failed(ctx, leg, account, err)
		}
		avg, ok := new(big.Rat).SetString(q.Price)
		if !ok || avg.Sign() <= 0 {
			return route.Excluded(leg, account, route.CodeQuoteFailed, "the venue's quote has no price")
		}
		rates := venue.FeeRates{Venue: "0", App: route.Decimal(big.NewRat(int64(q.FeeBps), venue.BpsDenom))}
		return priced(leg, account, req.Side, req.Size, avg, rates, true)
	}
	var (
		rates           venue.FeeRates
		ob              venue.OrderBook
		feeErr, bookErr error
		wg              sync.WaitGroup
	)
	wg.Go(func() { rates, feeErr = fees.Fees(ctx, account, leg.Symbol) })
	wg.Go(func() { ob, bookErr = vc.OrderBook(ctx, leg.Symbol, a.cfg.MaxDepth) })
	wg.Wait()
	if err := cmp.Or(feeErr, bookErr); err != nil {
		return a.failed(ctx, leg, account, err)
	}
	size, _ := new(big.Rat).SetString(req.Size)
	now := time.Now()
	if m.Kind == venue.Perp {
		avg, err := route.WalkSize(ob, req.Side, size, now, a.cfg.MaxBookAge)
		if err != nil {
			return walkFailed(leg, account, err)
		}
		return priced(leg, account, req.Side, req.Size, avg, rates, false)
	}
	bought, avg, err := route.WalkSpend(ob, size, now, a.cfg.MaxBookAge)
	if err != nil {
		return walkFailed(leg, account, err)
	}
	lots := route.FloorTo(bought, m.LotSize)
	if lots.Sign() <= 0 {
		return route.Excluded(leg, account, route.CodeQuoteFailed, "this size buys less than one lot on this venue")
	}
	return priced(leg, account, req.Side, route.Decimal(lots), avg, rates, false)
}

// priced builds a priced option, turning bad fee rates into a failed quote.
func priced(leg route.Leg, account string, side venue.Side, size string, avg *big.Rat, rates venue.FeeRates, feesInPrice bool) route.Option {
	o, err := route.Priced(leg, account, side, size, avg, rates, feesInPrice)
	if err != nil {
		return route.Excluded(leg, account, route.CodeQuoteFailed, "the venue named fees that are not fractions")
	}
	return o
}

// walkFailed says why walking a venue's book did not price the order.
func walkFailed(leg route.Leg, account string, err error) route.Option {
	switch {
	case errors.Is(err, route.ErrStaleBook):
		return route.Excluded(leg, account, route.CodeStaleBook, "this venue's order book is too old to trust")
	case errors.Is(err, route.ErrThinBook):
		return route.Excluded(leg, account, route.CodeInsufficientLiquid, "this venue's order book cannot fill the full size")
	}
	return route.Excluded(leg, account, route.CodeQuoteFailed, "this venue's order book could not be read")
}

// failed turns a venue error into an option left out of the route: a refusal or a client error keeps its plain message, anything else says the venue did not answer, and the error is logged.
func (a *API) failed(ctx context.Context, leg route.Leg, account string, err error) route.Option {
	if refused, ok := errors.AsType[venue.Refusal](err); ok {
		return route.Excluded(leg, account, route.CodeQuoteFailed, refused.Message)
	}
	he := a.errors.Map(err)
	if he.Status >= http.StatusBadRequest && he.Status < http.StatusInternalServerError && he.Status != http.StatusTooManyRequests {
		return route.Excluded(leg, account, route.CodeQuoteFailed, plainMessage(err, he.Message))
	}
	a.log.Warn("route leg unavailable",
		zap.Error(err),
		zap.String("venue", string(leg.Venue)),
		logger.RequestIDField(logger.RequestIDFromContext(ctx)),
	)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return route.Excluded(leg, account, route.CodeVenueUnavailable, "this venue did not answer in time")
	}
	return route.Excluded(leg, account, route.CodeVenueUnavailable, "this venue did not answer")
}

// accountFor returns the first account on the venue's chain: an EVM address for Hyperliquid, a Solana address for the rest.
func accountFor(name venue.Name, accounts []string) string {
	evm := name == venue.Hyperliquid
	for _, acct := range accounts {
		if strings.HasPrefix(acct, "0x") == evm {
			return acct
		}
	}
	return ""
}

// balanceOf returns the available amount of asset in an account, or "0" when it holds none.
func balanceOf(st venue.AccountState, asset string) string {
	for _, b := range st.Balances {
		if strings.EqualFold(b.Asset, asset) {
			return b.Available
		}
	}
	return "0"
}

// covers reports whether have is at least need, both decimals.
func covers(have, need string) bool {
	h, ok1 := new(big.Rat).SetString(have)
	n, ok2 := new(big.Rat).SetString(need)
	return ok1 && ok2 && h.Cmp(n) >= 0
}

// positive reports whether s is a decimal above zero.
func positive(s string) bool {
	r, ok := new(big.Rat).SetString(s)
	return ok && r.Sign() > 0
}

// noRouteMessage says why no venue could take an order, naming each venue's reason.
func noRouteMessage(q route.Quote) string {
	parts := make([]string, 0, len(q.Options))
	for _, o := range q.Options {
		parts = append(parts, string(o.Venue)+": "+o.Reason)
	}
	return "no venue can take this order (" + strings.Join(parts, "; ") + ")"
}
