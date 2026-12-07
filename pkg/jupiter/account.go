// Account reads: a wallet's USDC and catalog token balances, read over Solana
// RPC from both the classic token program and Token-2022 (where xStocks live).
// Amounts are tokens, raw units over decimals, and for xStocks shares: raw
// units times the effective multiplier, as wallets show them. Swaps fill at once, so there are never open orders.

package jupiter

import (
	"context"
	"fmt"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// AccountState returns the wallet's USDC balance and its non-zero balances of catalog tokens, stocks in shares; a stock
// balance whose multiplier cannot be read fails the call rather than show raw units as shares.
func (c *Client) AccountState(ctx context.Context, account string) (venue.AccountState, error) {
	if c.sol == nil {
		return venue.AccountState{}, fmt.Errorf("jupiter: solana client: %w", venue.ErrNotConfigured)
	}
	if _, err := solana.ParseKey(account); err != nil {
		return venue.AccountState{}, fmt.Errorf("jupiter: %w", err)
	}
	cat := c.cat.Load()
	st := venue.AccountState{Venue: venue.Jupiter, Account: account, Balances: []venue.Balance{}, Positions: []venue.Position{}, Time: time.Now().UTC()}
	for _, program := range []string{solana.TokenProgram, solana.Token2022Program} {
		balances, err := c.sol.TokenBalances(ctx, account, program)
		if err != nil {
			return venue.AccountState{}, fmt.Errorf("jupiter: token balances: %w: %w", venue.ErrUpstream, err)
		}
		for _, b := range balances {
			t, ok := cat.byMint[b.Mint]
			switch {
			case b.Mint == USDCMint:
				t = usdc
			case !ok || b.Amount == "" || b.Amount == "0":
				continue
			}
			mult, _, err := c.multiplier(ctx, t)
			if err != nil {
				return venue.AccountState{}, err
			}
			amount := rawToShares(b.Amount, t.Decimals, mult)
			st.Balances = append(st.Balances, venue.Balance{Asset: t.Symbol, Total: amount, Available: amount})
		}
	}
	return st, nil
}

// OpenOrders returns an empty list because Jupiter swaps fill straight away.
func (c *Client) OpenOrders(ctx context.Context, account string) ([]venue.Order, error) {
	return []venue.Order{}, nil
}

// OrderHistory is not supported by Jupiter and always returns an unsupported error.
func (c *Client) OrderHistory(ctx context.Context, account string, limit int) ([]venue.Order, error) {
	return nil, venue.ErrUnsupported
}

// Fills is not supported by Jupiter and always returns an unsupported error.
func (c *Client) Fills(ctx context.Context, account string, limit int) ([]venue.Fill, error) {
	return nil, venue.ErrUnsupported
}
