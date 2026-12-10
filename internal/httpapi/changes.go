// Routes that change an open order in place and claim a resolved prediction payout. Only venues whose client
// implements venue.Modifier (today Hyperliquid) or venue.Claimer (today jupiter_pm) serve them; others answer 501.
// Each is a write behind the shared Idempotency guard and authorized like the other account routes; a change passes
// the new order trading policy on the order as it would stand.

package httpapi

import (
	"context"
	"errors"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// ClaimRequest is the body of a claim: the outcome symbol of the resolved position to pay out.
type ClaimRequest struct {
	Symbol string `json:"symbol" example:"POLY-123:YES"`
}

// modifyOrder changes an open order's price, size or trigger price in place on the venue; an API key's change passes the same trading policy and agent allowances as a new order, checked on the order as it would stand.
// @Summary Modify an order
// @Description Changes an open order in place, keeping its side and market.
// @Description
// @Description | Field | Rule |
// @Description | --- | --- |
// @Description | `account` | Required. A wallet of one of your customers. |
// @Description | `symbol` | Required. The order's market. |
// @Description | `orderId` or `clientId` | Required. Send either one. |
// @Description | `price`, `size`, `triggerPrice` | Send at least one, as a positive decimal string. A field you leave out keeps the order's value. |
// @Description
// @Description - Only Hyperliquid supports this. Other venues answer `501` `unsupported`; cancel and place a new order there.
// @Description - `triggerPrice` applies to stop, take profit and stop loss orders only.
// @Description - When the business charges a builder fee, the new size may not be larger than the open size.
// @Description - An API key's change passes the same trading policy and agent allowances as `POST /v1/{venue}/orders`, checked on the order as it would stand after the change, before anything is sent. It answers the same `403` codes, such as `agent_order_limit_exceeded` when the new size times the new price is above the agent's per-order limit. A change that only shrinks a position (`reduceOnly`) passes every rule but the agent's channel. A change is not counted against the agent's daily limit; the order was counted when it was placed.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags orders
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(hyperliquid)
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param request body venue.ModifyOrderRequest true "Order to change and its new values"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere, or a trading policy or agent allowance refuses the changed order (agent_access_denied, agent_market_not_allowed, product_not_allowed_for_tier, region_blocked, venue_pinned, leverage_cap_exceeded, agent_leverage_exceeded, agent_order_limit_exceeded)"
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
// @Router /v1/{venue}/orders [patch]
func (a *API) modifyOrder(c *gin.Context) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderResult, error) {
		var req venue.ModifyOrderRequest
		if err := a.decodeBody(c, &req); err != nil {
			return venue.OrderResult{}, err
		}
		if err := validateModify(req); err != nil {
			return venue.OrderResult{}, err
		}
		if err := authorize(c, req.Account); err != nil {
			return venue.OrderResult{}, err
		}
		if err := checkCallerAccess(c); err != nil {
			return venue.OrderResult{}, err
		}
		m, ok := vc.(venue.Modifier)
		if !ok {
			return venue.OrderResult{}, errors.Join(venue.ErrUnsupported, errors.New("venue cannot change an open order; cancel it and place a new one"))
		}
		return m.ModifyOrder(ctx, req, func(amended venue.PlaceOrderRequest) error {
			_, err := a.priceOrder(ctx, vc, c, amended)
			return err
		})
	})(c)
}

// validateModify checks that a change names an account, a market, an order and at least one positive new value.
func validateModify(req venue.ModifyOrderRequest) error {
	if err := validateCancel(venue.CancelOrderRequest{Account: req.Account, Symbol: req.Symbol, OrderID: req.OrderID, ClientID: req.ClientID}); err != nil {
		return err
	}
	if req.Price == "" && req.Size == "" && req.TriggerPrice == "" {
		return httperror.BadRequest("price, size or triggerPrice is required")
	}
	for name, v := range map[string]string{"price": req.Price, "size": req.Size, "triggerPrice": req.TriggerPrice} {
		if v != "" && !positiveDecimal(v) {
			return httperror.BadRequest(name + " must be a positive decimal")
		}
	}
	return nil
}

// claim pays out the account's winning position on a resolved prediction market.
// @Summary Claim a payout
// @Description Pays out a winning prediction position once its market has resolved.
// @Description
// @Description - `symbol` is the outcome you hold, such as `POLY-123:YES`. Each winning contract pays 1 USDC.
// @Description - Only `jupiter_pm` supports this. Other venues answer `501` `unsupported`; World pays out on its own.
// @Description - A position that is not ready to claim, or was already claimed, answers `422` `rejected`. One you do not hold answers `404`.
// @Description - `orderId` in the reply is the position account, and `filled` the contracts paid out.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags accounts
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(jupiter_pm)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param request body ClaimRequest true "Outcome to claim"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 401 {object} map[string]string "Missing or invalid token: {"error":"unauthorized"}; an unknown, expired or revoked API key answers code invalid_api_key"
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
// @Router /v1/{venue}/accounts/{account}/claim [post]
func (a *API) claim(c *gin.Context) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderResult, error) {
		acct, err := accountParam(c)
		if err != nil {
			return venue.OrderResult{}, err
		}
		var req ClaimRequest
		if err := a.decodeBody(c, &req); err != nil {
			return venue.OrderResult{}, err
		}
		if req.Symbol == "" {
			return venue.OrderResult{}, httperror.BadRequest("symbol is required")
		}
		cl, ok := vc.(venue.Claimer)
		if !ok {
			return venue.OrderResult{}, errors.Join(venue.ErrUnsupported, errors.New("venue has no payouts to claim"))
		}
		return cl.Claim(ctx, venue.ClaimRequest{Account: acct, Symbol: req.Symbol})
	})(c)
}
