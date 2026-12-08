// Account reads for Jupiter prediction markets. The USDC balance comes from the chain through our own RPC; positions
// come from GET /positions and orders waiting for a keeper fill from GET /orders, both read page by page up to
// JUPITER_PM_MAX_POSITIONS, refusing an account with more rather than showing part of it.

package jupiterpm

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiter"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// listPageSize is how many positions or orders are asked for per page.
const listPageSize = 100

// page is one page of a Prediction Market API list and whether another page follows.
type page[T any] struct {
	Data       []T `json:"data"`
	Pagination struct {
		HasNext bool `json:"hasNext"`
	} `json:"pagination"`
}

// pages reads a list page by page, pageSize items at a time, until it ends or holds limit items, and reports whether more were left.
func pages[T any](ctx context.Context, c *Client, path string, q url.Values, pageSize, limit int) ([]T, bool, error) {
	var all []T
	for start := 0; start < limit; start += pageSize {
		pq := url.Values{}
		maps.Copy(pq, q)
		pq.Set("start", strconv.Itoa(start))
		pq.Set("end", strconv.Itoa(min(start+pageSize, limit)))
		var p page[T]
		if err := c.call(ctx, http.MethodGet, path, pq, nil, &p); err != nil {
			return nil, false, err
		}
		all = append(all, p.Data...)
		if !p.Pagination.HasNext || len(p.Data) == 0 {
			return all, false, nil
		}
	}
	return all, true, nil
}

// position is one holding of YES or NO contracts as GET /positions lists it, with prices in micro USD.
type position struct {
	Pubkey         string    `json:"pubkey"`
	MarketID       string    `json:"marketId"`
	IsYes          bool      `json:"isYes"`
	ContractsMicro venue.Num `json:"contractsMicro"`
	AvgPriceUsd    venue.Num `json:"avgPriceUsd"`
	MarkPriceUsd   venue.Num `json:"markPriceUsd"`
	PnlUsd         venue.Num `json:"pnlUsd"`
	Claimed        bool      `json:"claimed"`
}

// symbol returns the trading symbol of the outcome this position holds.
func (p position) symbol() string { return p.MarketID + ":" + side(p.IsYes) }

// side names the YES or NO outcome.
func side(isYes bool) string {
	if isYes {
		return OutcomeYes
	}
	return OutcomeNo
}

// positions lists an account's positions matching the filter, refusing an account with more than JUPITER_PM_MAX_POSITIONS.
func (c *Client) positions(ctx context.Context, account string, filter url.Values) ([]position, error) {
	q := url.Values{"ownerPubkey": {account}}
	maps.Copy(q, filter)
	ps, more, err := pages[position](ctx, c, "/positions", q, listPageSize, c.cfg.MaxPositions)
	if err != nil {
		return nil, err
	}
	if more {
		return nil, fmt.Errorf("jupiter pm: account holds more than %d positions: %w", c.cfg.MaxPositions, venue.ErrUpstream)
	}
	return ps, nil
}

// AccountState returns the account's USDC balance and its open and unclaimed prediction market positions.
func (c *Client) AccountState(ctx context.Context, account string) (venue.AccountState, error) {
	if c.sol == nil {
		return venue.AccountState{}, fmt.Errorf("jupiter pm: solana client: %w", venue.ErrNotConfigured)
	}
	if _, err := solana.ParseKey(account); err != nil {
		return venue.AccountState{}, err
	}
	balances, err := c.sol.TokenBalances(ctx, account, solana.TokenProgram)
	if err != nil {
		return venue.AccountState{}, fmt.Errorf("jupiter pm: token balances: %w: %w", venue.ErrUpstream, err)
	}
	ps, err := c.positions(ctx, account, nil)
	if err != nil {
		return venue.AccountState{}, err
	}
	st := venue.AccountState{Venue: venue.JupiterPM, Account: account, Balances: []venue.Balance{}, Positions: []venue.Position{}, Time: time.Now().UTC()}
	for _, b := range balances {
		if b.Mint != jupiter.USDCMint {
			continue
		}
		amount := b.UIAmount
		if amount == "" {
			amount = venue.FromUnits(b.Amount, microDecimals)
		}
		st.Balances = append(st.Balances, venue.Balance{Asset: "USDC", Total: amount, Available: amount})
	}
	for _, p := range ps {
		size := micro(p.ContractsMicro)
		if p.Claimed || size == "" || size == "0" {
			continue
		}
		st.Positions = append(st.Positions, venue.Position{
			Venue:         venue.JupiterPM,
			Symbol:        p.symbol(),
			Side:          venue.Buy,
			Size:          size,
			EntryPrice:    price(p.AvgPriceUsd),
			MarkPrice:     price(p.MarkPriceUsd),
			UnrealizedPnl: micro(p.PnlUsd),
		})
	}
	return st, nil
}

// order is one order account as GET /orders lists it, with prices in micro USD.
type order struct {
	Pubkey           string    `json:"pubkey"`
	MarketID         string    `json:"marketId"`
	Status           string    `json:"status"`
	IsYes            bool      `json:"isYes"`
	IsBuy            bool      `json:"isBuy"`
	Contracts        venue.Num `json:"contracts"`
	ContractsDecimal venue.Num `json:"contractsDecimal"`
	FilledDecimal    venue.Num `json:"filledContractsDecimal"`
	MaxBuyPriceUsd   venue.Num `json:"maxBuyPriceUsd"`
	MinSellPriceUsd  venue.Num `json:"minSellPriceUsd"`
	ExternalOrderID  string    `json:"externalOrderId"`
	CreatedAt        int64     `json:"createdAt"`
}

// toOrder turns an order waiting for a fill into the shared order format, open at its limit price.
func (o order) toOrder() venue.Order {
	out := venue.Order{
		Venue:    venue.JupiterPM,
		Symbol:   o.MarketID + ":" + side(o.IsYes),
		OrderID:  o.Pubkey,
		ClientID: o.ExternalOrderID,
		Side:     venue.Sell,
		Type:     venue.MarketOrder,
		Price:    price(o.MinSellPriceUsd),
		Size:     string(o.ContractsDecimal),
		Filled:   string(o.FilledDecimal),
		Status:   venue.StatusOpen,
		Time:     time.Unix(o.CreatedAt, 0).UTC(),
	}
	if o.IsBuy {
		out.Side, out.Price = venue.Buy, price(o.MaxBuyPriceUsd)
	}
	if out.Size == "" {
		out.Size = string(o.Contracts)
	}
	return out
}

// OpenOrders returns the account's orders still waiting for Jupiter's keepers to fill them.
func (c *Client) OpenOrders(ctx context.Context, account string) ([]venue.Order, error) {
	if _, err := solana.ParseKey(account); err != nil {
		return nil, err
	}
	os, more, err := pages[order](ctx, c, "/orders", url.Values{"ownerPubkey": {account}}, listPageSize, c.cfg.MaxPositions)
	if err != nil {
		return nil, err
	}
	if more {
		return nil, fmt.Errorf("jupiter pm: account has more than %d orders: %w", c.cfg.MaxPositions, venue.ErrUpstream)
	}
	out := []venue.Order{}
	for _, o := range os {
		if o.Status == "pending" {
			out = append(out, o.toOrder())
		}
	}
	return out, nil
}

// OrderHistory is not supported because Jupiter closes an order's account once it is done.
func (c *Client) OrderHistory(ctx context.Context, account string, limit int) ([]venue.Order, error) {
	return nil, venue.ErrUnsupported
}

// Fills is not supported by Jupiter prediction markets.
func (c *Client) Fills(ctx context.Context, account string, limit int) ([]venue.Fill, error) {
	return nil, venue.ErrUnsupported
}
