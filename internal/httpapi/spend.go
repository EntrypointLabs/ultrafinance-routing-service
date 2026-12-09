// Holds the agent daily limit check on new orders. An agent key whose agent has a daily limit has each order priced in
// USD by its venue, once, and counted against the agent's UTC day before it is sent; an order that certainly failed is
// given back, and one that went through or whose outcome is unknown stays counted. Callers nothing is counted for are never priced.

package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/spend"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the error code of an order over its agent's daily limit and how long giving back a failed order may take.
const (
	CodeAgentDailyLimitExceeded = "agent_daily_limit_exceeded"
	releaseTimeout              = 5 * time.Second
)

// orderKey names an order across retries: its venue and its Idempotency-Key.
func orderKey(vc venue.Client, c *gin.Context) string {
	return string(vc.Name()) + " " + c.GetHeader(middleware.IdempotencyKeyHeader)
}

// orderCost prices an order once in USD when something needs the figure: an agent's daily or per-order limit, or a copied order; any other order is not priced and costs "".
func (a *API) orderCost(ctx context.Context, vc venue.Client, c *gin.Context, req venue.PlaceOrderRequest) (string, error) {
	caller, _ := keyauth.CallerFrom(c)
	key := caller.Key
	if key == nil {
		return "", nil
	}
	limited := key.Kind == apikey.KindAgent && (key.AgentSpendLimitUSDDay != nil || key.AgentOrderLimitUSD != nil)
	if !limited && req.CopyOf == nil {
		return "", nil
	}
	return vc.SpendUSD(ctx, req)
}

// reserveSpend counts an agent key's order, priced at amount, against its agent's daily limit before it is placed and returns what to do once the venue answers; callers that are not agents with a limit pass, and an order over the limit is a transient refusal.
func (a *API) reserveSpend(ctx context.Context, vc venue.Client, c *gin.Context, amount string) (func(error), error) {
	keep := func(error) {}
	caller, _ := keyauth.CallerFrom(c)
	if caller.Key == nil || caller.Key.Kind != apikey.KindAgent || caller.Key.AgentSpendLimitUSDDay == nil {
		return keep, nil
	}
	if a.cfg.Spending == nil {
		return nil, httperror.New(http.StatusServiceUnavailable, CodeNotConfigured, "agent daily limits cannot be checked right now")
	}
	order := spend.Order{
		AgentID:   caller.Key.AgentID,
		Key:       orderKey(vc, c),
		AmountUSD: amount,
		LimitUSD:  *caller.Key.AgentSpendLimitUSDDay,
	}
	counted, err := a.cfg.Spending.Reserve(ctx, order)
	if over, ok := errors.AsType[*spend.LimitError](err); ok {
		return nil, httperror.New(http.StatusForbidden, CodeAgentDailyLimitExceeded, over.Error()).AsTransient()
	}
	if err != nil {
		return nil, err
	}
	if !counted {
		return keep, nil
	}
	return func(placeErr error) {
		if placeErr == nil || !a.certainlyFailed(placeErr) {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if err := a.cfg.Spending.Release(releaseCtx, order.AgentID, order.Key); err != nil {
			a.log.Error("agent spend release failed; the order stays counted",
				zap.Error(err),
				zap.String("agent_id", order.AgentID),
				logger.RequestIDField(logger.RequestIDFromContext(c.Request.Context())),
			)
		}
	}, nil
}

// certainlyFailed reports whether a placed order's error means the venue did not take it: a refusal, or a 501, 502 or 503 that sent nothing. An unknown outcome, a timeout or an internal error is not certain.
func (a *API) certainlyFailed(err error) bool {
	he, ok := errors.AsType[*httperror.Error](err)
	if !ok {
		he = a.errors.Map(err)
	}
	switch he.Status {
	case http.StatusNotImplemented, http.StatusBadGateway, http.StatusServiceUnavailable:
		return true
	}
	return he.Status >= http.StatusBadRequest && he.Status < http.StatusInternalServerError
}
