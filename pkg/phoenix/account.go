package phoenix

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// pdaQuery returns query parameters that carry the configured trader index under the given name.
func (c *Client) pdaQuery(key string) url.Values {
	q := url.Values{}
	q.Set(key, strconv.Itoa(c.cfg.TraderPDAIndex))
	return q
}

// traderState fetches the current state of a trader from Phoenix.
func (c *Client) traderState(ctx context.Context, authority string) (traderStateResponse, error) {
	var res traderStateResponse
	err := c.get(ctx, "/v1/trader/state/"+url.PathEscape(authority), c.pdaQuery("traderPdaIndex"), &res)
	return res, err
}

// AccountState returns a wallet's total balance, margin and open positions across all its subaccounts; it fails when
// any subaccount's collateral or margin is missing or malformed rather than leave it out of the totals.
func (c *Client) AccountState(ctx context.Context, account string) (venue.AccountState, error) {
	res, err := c.traderState(ctx, account)
	if err != nil {
		return venue.AccountState{}, err
	}
	decimals, err := c.lotDecimals(ctx)
	if err != nil {
		return venue.AccountState{}, err
	}
	out := venue.AccountState{
		Venue:     venue.Phoenix,
		Account:   account,
		Balances:  []venue.Balance{},
		Positions: []venue.Position{},
		Time:      time.Now().UTC(),
	}
	equity, used, withdrawable, collateral := new(decimalSum), new(decimalSum), new(decimalSum), new(decimalSum)
	for _, sa := range res.Snapshot.Subaccounts {
		total, ok := parseDecimal(sa.Collateral)
		if !ok {
			return venue.AccountState{}, fmt.Errorf("%w: phoenix subaccount %d collateral is not a decimal", venue.ErrUpstream, sa.SubaccountIndex)
		}
		m, err := sa.margin()
		if err != nil {
			return venue.AccountState{}, err
		}
		collateral.add(total)
		equity.add(m.PortfolioValue.rat())
		used.add(m.InitialMargin.rat())
		withdrawable.add(m.WithdrawableQuoteCollateral.rat())
		for _, p := range sa.Positions {
			pm, ok := m.Positions[p.Symbol]
			if !ok {
				return venue.AccountState{}, fmt.Errorf("%w: phoenix subaccount %d has no margin for %s", venue.ErrUpstream, sa.SubaccountIndex, p.Symbol)
			}
			pos, err := toPosition(decimals, p, pm)
			if err != nil {
				return venue.AccountState{}, err
			}
			out.Positions = append(out.Positions, pos)
		}
	}
	out.Equity = equity.String()
	out.MarginUsed = used.String()
	out.Withdrawable = withdrawable.String()
	if collateral.set {
		out.Balances = append(out.Balances, venue.Balance{Asset: "USDC", Total: collateral.String(), Available: out.Withdrawable})
	}
	return out, nil
}

// margin returns the subaccount's margin, or an upstream error naming Phoenix's reason when it sent none.
func (sa subaccountSnapshot) margin() (*traderMargin, error) {
	if sa.Margin != nil {
		return sa.Margin, nil
	}
	reason := "none sent"
	if sa.MarginError != nil {
		reason = *sa.MarginError
	}
	return nil, fmt.Errorf("%w: phoenix subaccount %d margin unavailable: %s", venue.ErrUpstream, sa.SubaccountIndex, reason)
}

// toPosition turns a Phoenix position into the shared position format, using the market's lot size.
func toPosition(decimals map[string]int, p positionSnapshot, m positionMargin) (venue.Position, error) {
	side, lots := venue.Buy, p.BasePositionLots
	if strings.HasPrefix(lots, "-") {
		side, lots = venue.Sell, strings.TrimPrefix(lots, "-")
	}
	size, err := symbolLotsToUnits(decimals, p.Symbol, lots)
	if err != nil {
		return venue.Position{}, err
	}
	return venue.Position{
		Venue:            venue.Phoenix,
		Symbol:           p.Symbol,
		Side:             side,
		Size:             size,
		EntryPrice:       p.EntryPriceUSD,
		LiquidationPrice: m.LiquidationPrice.String(),
		Margin:           m.InitialMargin.String(),
	}, nil
}

// OpenOrders returns every order a wallet still has resting on Phoenix.
func (c *Client) OpenOrders(ctx context.Context, account string) ([]venue.Order, error) {
	res, err := c.traderState(ctx, account)
	if err != nil {
		return nil, err
	}
	decimals, err := c.lotDecimals(ctx)
	if err != nil {
		return nil, err
	}
	out := []venue.Order{}
	for _, sa := range res.Snapshot.Subaccounts {
		for _, mo := range sa.Orders {
			for _, o := range mo.Orders {
				size, err := symbolLotsToUnits(decimals, mo.Symbol, o.SizeRemainingLots)
				if err != nil {
					return nil, err
				}
				side, err := parseSide(o.Side)
				if err != nil {
					return nil, err
				}
				typ := venue.LimitOrder
				if strings.EqualFold(o.OrderType, "market") {
					typ = venue.MarketOrder
				}
				out = append(out, venue.Order{
					Venue:      venue.Phoenix,
					Symbol:     mo.Symbol,
					OrderID:    o.OrderSequenceNumber,
					Side:       side,
					Type:       typ,
					Price:      o.PriceUSD,
					Size:       size,
					Status:     o.Status,
					ReduceOnly: o.ReduceOnly,
				})
			}
		}
	}
	return out, nil
}

// OrderHistory returns a wallet's past orders, up to the given limit; a wallet Phoenix has never seen has none.
func (c *Client) OrderHistory(ctx context.Context, account string, limit int) ([]venue.Order, error) {
	var res page[orderHistoryItem]
	if err := c.getHistory(ctx, "/v1/trader/"+url.PathEscape(account)+"/order-history", limitQuery(c.pdaQuery("traderPdaIndex"), limit), &res); err != nil {
		return nil, err
	}
	out := make([]venue.Order, 0, len(res.Data))
	for _, o := range res.Data {
		side, err := parseSide(o.Side)
		if err != nil {
			return nil, err
		}
		var placed time.Time
		if o.PlacedAt != nil {
			placed = parseTime(*o.PlacedAt)
		}
		out = append(out, venue.Order{
			Venue:      venue.Phoenix,
			Symbol:     o.MarketSymbol,
			OrderID:    o.OrderSequenceNumber,
			Side:       side,
			Type:       venue.LimitOrder,
			Price:      o.Price,
			Size:       o.BaseQty,
			Filled:     o.FilledBaseQty,
			Status:     o.Status,
			ReduceOnly: o.IsReduceOnly,
			Time:       placed,
		})
	}
	return out, nil
}

// Fills returns a wallet's past trades, up to the given limit; a wallet Phoenix has never seen has none.
func (c *Client) Fills(ctx context.Context, account string, limit int) ([]venue.Fill, error) {
	var res page[tradeHistoryItem]
	if err := c.getHistory(ctx, "/v1/trader/"+url.PathEscape(account)+"/trades-history", limitQuery(c.pdaQuery("pdaIndex"), limit), &res); err != nil {
		return nil, err
	}
	out := make([]venue.Fill, 0, len(res.Data))
	for _, t := range res.Data {
		side, size := venue.Buy, t.BaseLotsDelta
		if strings.HasPrefix(size, "-") {
			side, size = venue.Sell, strings.TrimPrefix(size, "-")
		}
		f := venue.Fill{
			Venue:  venue.Phoenix,
			Symbol: t.MarketSymbol,
			Side:   side,
			Price:  t.Price,
			Size:   size,
			Fee:    t.Fees,
			Time:   parseTime(string(t.Timestamp)),
		}
		if t.OrderSequenceNumber != nil {
			f.OrderID = t.OrderSequenceNumber.String()
		}
		switch {
		case t.FillID != nil:
			f.TradeID = *t.FillID
		case t.Signature != nil:
			f.TradeID = *t.Signature
		}
		out = append(out, f)
	}
	return out, nil
}
