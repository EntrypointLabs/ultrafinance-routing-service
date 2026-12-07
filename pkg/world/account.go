package world

import (
	"context"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// AccountState returns the account's CASH balance and its holdings in prediction markets.
func (c *Client) AccountState(ctx context.Context, account string) (venue.AccountState, error) {
	if c.sol == nil {
		return venue.AccountState{}, fmt.Errorf("world: solana client: %w", venue.ErrNotConfigured)
	}
	if _, err := solana.ParseKey(account); err != nil {
		return venue.AccountState{}, err
	}
	balances, err := c.sol.TokenBalances(ctx, account, solana.Token2022Program)
	if err != nil {
		return venue.AccountState{}, fmt.Errorf("world: token balances: %w: %w", venue.ErrUpstream, err)
	}
	cat, err := c.catalog(ctx)
	if err != nil {
		return venue.AccountState{}, err
	}
	st := venue.AccountState{Venue: venue.World, Account: account, Balances: []venue.Balance{}, Positions: []venue.Position{}, Time: time.Now().UTC()}
	for _, b := range balances {
		amount := b.UIAmount
		if amount == "" {
			amount = venue.FromUnits(b.Amount, tokenDecimals)
		}
		if b.Mint == c.cfg.CashMint {
			st.Balances = append(st.Balances, venue.Balance{Asset: "CASH", Total: amount, Available: amount})
			continue
		}
		o, ok := cat.byMint[b.Mint]
		if !ok || b.Amount == "0" || b.Amount == "" {
			continue
		}
		bid, _ := o.bidAsk()
		st.Positions = append(st.Positions, venue.Position{Venue: venue.World, Symbol: o.symbol(), Side: venue.Buy, Size: amount, MarkPrice: bid})
	}
	return st, nil
}

// OpenOrders returns an empty list because World orders fill straight away.
func (c *Client) OpenOrders(ctx context.Context, account string) ([]venue.Order, error) {
	return []venue.Order{}, nil
}

// OrderHistory is not supported by World and always returns an unsupported error.
func (c *Client) OrderHistory(ctx context.Context, account string, limit int) ([]venue.Order, error) {
	return nil, venue.ErrUnsupported
}

// Fills is not supported by World and always returns an unsupported error.
func (c *Client) Fills(ctx context.Context, account string, limit int) ([]venue.Fill, error) {
	return nil, venue.ErrUnsupported
}
