// Holds copy trading attribution on new orders. An API key's order that names the trader and order it copies in copyOf
// is recorded as pending before it is sent, then marked placed once the venue took it or skipped when it was refused
// or certainly failed, so copied volume can be counted per app. An order with an unknown outcome stays pending.

package httpapi

import (
	"context"
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/copytrade"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// maxLeaderOrderIDLen is the longest id of a copied trader's order.
const maxLeaderOrderIDLen = 128

// copyOrder checks an order's copyOf and returns the copied order to record, or nil when the order copies nothing; only an API key may send one.
func (a *API) copyOrder(vc venue.Client, c *gin.Context, req venue.PlaceOrderRequest) (*copytrade.Order, error) {
	if req.CopyOf == nil {
		return nil, nil
	}
	caller, _ := keyauth.CallerFrom(c)
	if caller.Key == nil {
		return nil, httperror.BadRequest("copyOf may only be sent with an API key")
	}
	trader, err := uuid.Parse(req.CopyOf.TraderID)
	if err != nil {
		return nil, httperror.BadRequest("copyOf.traderId must be a UUID")
	}
	if n := len(req.CopyOf.LeaderOrderID); n < 1 || n > maxLeaderOrderIDLen {
		return nil, httperror.BadRequest("copyOf.leaderOrderId must be 1 to 128 characters")
	}
	if a.cfg.Copies == nil {
		return nil, httperror.New(http.StatusServiceUnavailable, CodeNotConfigured, "copied orders cannot be recorded right now")
	}
	return &copytrade.Order{
		AppID:         caller.Key.AppID,
		Key:           orderKey(vc, c),
		TraderID:      trader.String(),
		LeaderOrderID: req.CopyOf.LeaderOrderID,
		Account:       req.Account,
		Venue:         string(vc.Name()),
		Symbol:        req.Symbol,
	}, nil
}

// openCopy records a copied order as pending with what it was priced at, before it is sent; an order that copies nothing records nothing.
func (a *API) openCopy(ctx context.Context, copied *copytrade.Order, amount string) error {
	if copied == nil {
		return nil
	}
	copied.NotionalUSD = amount
	return a.cfg.Copies.Open(ctx, *copied)
}

// closeCopy marks a recorded copied order placed or skipped, and leaves it pending when the outcome is unknown; a failure is logged and the order stays as it was.
func (a *API) closeCopy(ctx context.Context, c *gin.Context, copied *copytrade.Order, status string) {
	if copied == nil || status == copytrade.Pending {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if err := a.cfg.Copies.Close(closeCtx, *copied, status); err != nil {
		a.log.Error("copied order not marked; it stays as it was",
			zap.Error(err),
			zap.Int("app_id", copied.AppID),
			zap.String("status", status),
			logger.RequestIDField(logger.RequestIDFromContext(c.Request.Context())),
		)
	}
}

// copyStatus turns the venue's answer to a sent order into the copied order's state: placed, skipped when it certainly failed, or still pending when the outcome is unknown.
func (a *API) copyStatus(placeErr error) string {
	switch {
	case placeErr == nil:
		return copytrade.Placed
	case a.certainlyFailed(placeErr):
		return copytrade.Skipped
	}
	return copytrade.Pending
}
