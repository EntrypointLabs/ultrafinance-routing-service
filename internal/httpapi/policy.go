// Holds the trading policy check that quotes, new orders and order changes from API keys go through before anything
// is priced or sent: the channel an agent's keys may be used on, the markets an agent may open orders in, the products the
// customer's tier allows, blocked countries, venue pins and leverage caps. Orders that only close a position skip
// everything but the channel rule, so a customer can always exit. Login token callers are not checked.

package httpapi

import (
	"context"
	"math/big"
	"net/http"
	"slices"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/marketclass"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/spend"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/route"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/wallet"
)

// These are the error codes of an order a trading policy or an agent's allowance refuses, and the header that marks a call made through the MCP channel.
const (
	CodeLeverageCapExceeded      = "leverage_cap_exceeded"
	CodeRegionBlocked            = "region_blocked"
	CodeProductNotAllowedForTier = "product_not_allowed_for_tier"
	CodeVenuePinned              = route.CodeVenuePinned
	CodeAgentOrderLimitExceeded  = "agent_order_limit_exceeded"
	CodeAgentLeverageExceeded    = "agent_leverage_exceeded"
	CodeAgentMarketNotAllowed    = "agent_market_not_allowed"
	ChannelTokenHeader           = "X-UF-Channel-Token"
)

// channelKey is the private key a request that came through the MCP channel is marked under.
type channelKey struct{}

// channelCheck marks a request whose X-UF-Channel-Token header holds a valid service token for this service as made through the MCP channel; an invalid token counts as absent.
func channelCheck(v *auth.Verifier, audience string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if raw := c.GetHeader(ChannelTokenHeader); raw != "" {
			claims, err := v.Verify(c.Request.Context(), raw)
			if err == nil && claims.Kind == auth.Service && slices.Contains(claims.Audience, audience) {
				c.Set(channelKey{}, true)
			}
		}
		c.Next()
	}
}

// checkPolicy refuses an API key's order that its agent's allowance or the customer's trading policy does not allow; an order that only closes a position is checked for the agent's channel alone.
func (a *API) checkPolicy(ctx context.Context, vc venue.Client, c *gin.Context, req venue.PlaceOrderRequest) error {
	caller, _ := keyauth.CallerFrom(c)
	key := caller.Key
	if key == nil {
		return nil
	}
	if err := checkAgentAccess(c, key); err != nil {
		return err
	}
	if req.ReduceOnly {
		return nil
	}
	acct, err := caller.Account(ctx, req.Account)
	if err != nil {
		return err
	}
	if !restricted(key, acct.Trading) {
		return nil
	}
	market, err := vc.Market(ctx, req.Symbol)
	if err != nil {
		return err
	}
	if market.Kind != venue.Perp && req.Side == venue.Sell {
		return nil
	}
	if err := checkAgentMarket(key, req.Symbol); err != nil {
		return err
	}
	if err := checkCustomer(vc.Name(), market.Kind, acct.Trading); err != nil {
		return err
	}
	if market.Kind != venue.Perp {
		return nil
	}
	return checkLeverage(vc, key, acct.Trading, market, req)
}

// restricted reports whether an agent's allowance or a trading policy limits opening orders at all, so unrestricted callers need no market read.
func restricted(key *keyauth.Key, t wallet.Trading) bool {
	agent := key.AgentAllowedMarkets != nil || key.AgentMaxLeverage != nil
	products := !t.SpotEnabled || !t.PerpsEnabled || t.Blocked != ""
	leverage := t.MaxLeverage != "" || len(t.LeverageCaps) > 0
	return agent || products || leverage || len(t.VenuePins) > 0
}

// checkAgentAccess refuses an agent key used on a channel its agent's access does not include: the REST API directly, or the MCP channel.
func checkAgentAccess(c *gin.Context, key *keyauth.Key) error {
	if key.Kind != apikey.KindAgent {
		return nil
	}
	_, mcp := c.Get(channelKey{})
	if (apikey.Row{AgentAccess: key.AgentAccess}).AllowsChannel(mcp) {
		return nil
	}
	if mcp {
		return httperror.New(http.StatusForbidden, apikey.CodeAgentAccessDenied, "this agent's keys may not be used through MCP")
	}
	return httperror.New(http.StatusForbidden, apikey.CodeAgentAccessDenied, "this agent's keys may only be used through MCP")
}

// checkCallerAccess refuses a request made with an agent key on a channel its agent's access does not include; every other caller passes.
func checkCallerAccess(c *gin.Context) error {
	caller, _ := keyauth.CallerFrom(c)
	if caller.Key == nil {
		return nil
	}
	return checkAgentAccess(c, caller.Key)
}

// checkAgentMarket refuses an opening order in a market that is not on the agent's list of allowed markets, when it has one.
func checkAgentMarket(key *keyauth.Key, symbol string) error {
	if key.AgentAllowedMarkets == nil {
		return nil
	}
	if slices.ContainsFunc(key.AgentAllowedMarkets, func(m string) bool { return strings.EqualFold(m, symbol) }) {
		return nil
	}
	return httperror.New(http.StatusForbidden, CodeAgentMarketNotAllowed, "this agent may not open orders in "+symbol)
}

// checkCustomer refuses an opening order in a product the customer's tier does not allow, from a blocked country, or on a venue other than the one the product is pinned to.
func checkCustomer(name venue.Name, kind venue.MarketKind, t wallet.Trading) error {
	product, enabled := productOf(kind), true
	switch product {
	case wallet.ProductPerps:
		enabled = t.PerpsEnabled
	case wallet.ProductSpot:
		enabled = t.SpotEnabled
	}
	if !enabled {
		return httperror.New(http.StatusForbidden, CodeProductNotAllowedForTier, "this customer's verification tier may not trade "+product)
	}
	if t.Blocked == wallet.BlockedAll || (t.Blocked == wallet.BlockedPerps && kind == venue.Perp) {
		return httperror.New(http.StatusForbidden, CodeRegionBlocked, "trading this product is blocked in this customer's country")
	}
	if pin := t.VenuePins[product]; product != "" && pin != "" && !strings.EqualFold(pin, string(name)) {
		return httperror.New(http.StatusForbidden, CodeVenuePinned, product+" orders must be placed on "+pin)
	}
	return nil
}

// productOf names the trading policy product a market kind belongs to, or "" when the policy has none for it.
func productOf(kind venue.MarketKind) string {
	switch kind {
	case venue.Perp:
		return wallet.ProductPerps
	case venue.Spot:
		return wallet.ProductSpot
	}
	return ""
}

// routePin refuses an agent key used on a channel its agent's access does not include and returns the venue an API key caller's trading policy pins a routed product to, or "" when the caller is not an API key or nothing is pinned.
func routePin(ctx context.Context, c *gin.Context, kind venue.MarketKind, account string) (string, error) {
	caller, _ := keyauth.CallerFrom(c)
	if err := checkCallerAccess(c); err != nil || caller.Key == nil {
		return "", err
	}
	acct, err := caller.Account(ctx, account)
	if err != nil {
		return "", err
	}
	return acct.Trading.VenuePins[productOf(kind)], nil
}

// checkLeverage refuses an opening perp order whose leverage is above the trading policy's cap, which is never above the venue's own, or above the agent's; an order that names none is checked at the leverage its venue would apply.
func checkLeverage(vc venue.Client, key *keyauth.Key, t wallet.Trading, market venue.Market, req venue.PlaceOrderRequest) error {
	asked := req.Leverage
	if asked == "" {
		d, ok := vc.(venue.DefaultLeverager)
		if !ok {
			return nil
		}
		own := lowest(d.DefaultLeverage())
		if own == nil {
			return nil
		}
		asked = leverageText(lowest(leverageText(own), market.MaxLeverage))
	}
	leverage, ok := new(big.Rat).SetString(asked)
	if !ok {
		return nil
	}
	policy := lowest(t.MaxLeverage, t.LeverageCaps[marketclass.Of(req.Symbol, market.Extra[venue.ExtraAssetClass])])
	if policy != nil {
		limit := lowest(policy.FloatString(4), market.MaxLeverage)
		if leverage.Cmp(limit) > 0 {
			return httperror.New(http.StatusForbidden, CodeLeverageCapExceeded, "this order would use "+asked+"x leverage but at most "+leverageText(limit)+"x is allowed in this market")
		}
	}
	if key.AgentMaxLeverage == nil {
		return nil
	}
	if limit := lowest(*key.AgentMaxLeverage); limit != nil && leverage.Cmp(limit) > 0 {
		return httperror.New(http.StatusForbidden, CodeAgentLeverageExceeded, "this order would use "+asked+"x leverage but this agent may use at most "+leverageText(limit)+"x")
	}
	return nil
}

// leverageText writes a leverage as a plain number without trailing zeros.
func leverageText(leverage *big.Rat) string {
	return venue.TrimDecimal(leverage.FloatString(4))
}

// lowest returns the smallest of the given decimal numbers, skipping empty and unreadable ones, or nil when none is left.
func lowest(values ...string) *big.Rat {
	var low *big.Rat
	for _, v := range values {
		r, ok := new(big.Rat).SetString(v)
		if v == "" || !ok {
			continue
		}
		if low == nil || r.Cmp(low) < 0 {
			low = r
		}
	}
	return low
}

// checkOrderLimit refuses an agent key's order priced above its agent's per-order limit, when it has one.
func checkOrderLimit(c *gin.Context, amount string) error {
	caller, _ := keyauth.CallerFrom(c)
	if caller.Key == nil || caller.Key.Kind != apikey.KindAgent || caller.Key.AgentOrderLimitUSD == nil {
		return nil
	}
	need, err := spend.Cents(amount, true)
	if err != nil {
		return err
	}
	limit, err := spend.Cents(*caller.Key.AgentOrderLimitUSD, false)
	if err != nil {
		return err
	}
	if need.Cmp(limit) <= 0 {
		return nil
	}
	return httperror.New(http.StatusForbidden, CodeAgentOrderLimitExceeded,
		"this order needs "+spend.Money(need)+" USD but the agent may move at most "+spend.Money(limit)+" USD per order")
}
