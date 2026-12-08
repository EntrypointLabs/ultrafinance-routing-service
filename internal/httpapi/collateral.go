// Routes that register a venue trader account and move USDC collateral in and out of it.
// Only venues whose client implements collateralMover (today Phoenix) serve them; others answer 501.
// Each is a write behind the shared Idempotency guard and authorized like the other account routes.

package httpapi

import (
	"context"
	"errors"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// collateralMover is a venue that can register a trader account and deposit or withdraw its USDC collateral.
type collateralMover interface {
	Register(ctx context.Context, account string) (venue.OrderResult, error)
	Deposit(ctx context.Context, account, amount string) (venue.OrderResult, error)
	Withdraw(ctx context.Context, account, amount string) (venue.OrderResult, error)
}

// CollateralRequest is the body of a deposit or withdrawal: a positive USDC amount.
type CollateralRequest struct {
	Amount string `json:"amount" example:"100.5"`
}

// mover returns the venue as a collateralMover, or an unsupported error.
func mover(vc venue.Client) (collateralMover, error) {
	m, ok := vc.(collateralMover)
	if !ok {
		return nil, errors.Join(venue.ErrUnsupported, errors.New("venue has no trader account or collateral routes"))
	}
	return m, nil
}

// collateralMove reads the account and amount, then runs a deposit or withdrawal on the venue.
func (a *API) collateralMove(c *gin.Context, move func(collateralMover, context.Context, string, string) (venue.OrderResult, error)) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderResult, error) {
		acct, err := accountParam(c)
		if err != nil {
			return venue.OrderResult{}, err
		}
		var req CollateralRequest
		if err := a.decodeBody(c, &req); err != nil {
			return venue.OrderResult{}, err
		}
		if !positiveDecimal(req.Amount) {
			return venue.OrderResult{}, httperror.BadRequest("amount must be a positive decimal")
		}
		m, err := mover(vc)
		if err != nil {
			return venue.OrderResult{}, err
		}
		return move(m, ctx, acct, req.Amount)
	})(c)
}

// deposit moves USDC from the account's wallet into its venue trader account.
// @Summary Deposit collateral
// @Description Moves USDC from the wallet into the trader account.
// @Description
// @Description - `amount` is a positive decimal string, in USDC.
// @Description - The USDC is converted and deposited into the account's cross-margin trader account.
// @Description - Only Phoenix supports this. Other venues answer `501` `unsupported`.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags accounts
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(phoenix)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param request body CollateralRequest true "USDC amount"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Router /v1/{venue}/accounts/{account}/deposit [post]
func (a *API) deposit(c *gin.Context) {
	a.collateralMove(c, collateralMover.Deposit)
}

// withdraw moves free collateral from the venue trader account back to the account's wallet as USDC.
// @Summary Withdraw collateral
// @Description Moves free collateral back to the wallet as USDC.
// @Description
// @Description - `amount` is a positive decimal string, in USDC.
// @Description - The trader account must be healthy, and `amount` must not exceed its free collateral. Otherwise the call answers `422`.
// @Description - Only Phoenix supports this. Other venues answer `501` `unsupported`.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags accounts
// @Accept json
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(phoenix)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Param request body CollateralRequest true "USDC amount"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 400 {object} httperror.Response "Invalid input"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 422 {object} httperror.Response "Amount exceeds free collateral or the account is not healthy"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Router /v1/{venue}/accounts/{account}/withdraw [post]
func (a *API) withdraw(c *gin.Context) {
	a.collateralMove(c, collateralMover.Withdraw)
}

// registerAccount has the venue register and onboard the account's trader account, or reports it as already registered.
// @Summary Register a trader account
// @Description Creates an account's trader account on the venue.
// @Description
// @Description - The venue creates a cross-margin trader account and grants it trading and collateral rights.
// @Description - An account that is already set up answers with `status` `registered`.
// @Description - Only Phoenix supports this. Other venues answer `501` `unsupported`.
// @Description - Send an `Idempotency-Key` header. A replay returns the stored response with `Idempotent-Replayed: true`.
// @Description - A `202` with code `outcome_unknown` means the venue got the request but the result is unclear. Check the account before you retry.
// @Description - Needs `trading:write`. Test keys answer `403` `test_key_read_only`.
// @Tags accounts
// @Produce json
// @Security BearerAuth
// @Security ApiKeyAuth
// @Param venue path string true "Venue name" Enums(phoenix)
// @Param account path string true "Account (wallet address) the caller is allowed to act on"
// @Param Idempotency-Key header string true "Replay key, at most 255 bytes, scoped per caller, method and path"
// @Success 200 {object} venue.OrderResult
// @Success 202 {object} httperror.Response "Submitted but outcome unknown (code outcome_unknown); reconcile before retrying"
// @Failure 403 {object} httperror.Response "Caller may not act on this account, the API key lacks trading:write (insufficient_scope) or is a test key (test_key_read_only); also ip_not_allowed or origin_not_allowed for a key used from elsewhere"
// @Failure 501 {object} httperror.Response "Operation unsupported by the venue"
// @Failure 502 {object} httperror.Response "Upstream failure; nothing was submitted"
// @Failure 503 {object} httperror.Response "Venue or signer not configured, or the API key or account check is unavailable (auth_unavailable)"
// @Router /v1/{venue}/accounts/{account}/register [post]
func (a *API) registerAccount(c *gin.Context) {
	handleWrite(a, func(ctx context.Context, vc venue.Client, c *gin.Context) (venue.OrderResult, error) {
		acct, err := accountParam(c)
		if err != nil {
			return venue.OrderResult{}, err
		}
		m, err := mover(vc)
		if err != nil {
			return venue.OrderResult{}, err
		}
		return m.Register(ctx, acct)
	})(c)
}
