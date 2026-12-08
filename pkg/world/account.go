package world

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// keyedPosition is one position from World's keyed GET /api/v1/positions, with size and PnL in raw base units.
type keyedPosition struct {
	MarketTicker     string    `json:"marketTicker"`
	Outcome          string    `json:"outcome"`
	OutcomeMint      string    `json:"outcomeMint"`
	Size             venue.Num `json:"size"`
	AvgEntryPrice    venue.Num `json:"avgEntryPrice"`
	MarkPrice        venue.Num `json:"markPrice"`
	UnrealizedPnlUsd venue.Num `json:"unrealizedPnlUsd"`
}

// AccountState returns the on-chain CASH balance and the positions, from World's keyed positions API when WORLD_API_KEY is set and from on-chain outcome tokens otherwise.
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
	st := venue.AccountState{Venue: venue.World, Account: account, Balances: []venue.Balance{}, Positions: []venue.Position{}, Time: time.Now().UTC()}
	for _, b := range balances {
		if b.Mint == c.cfg.CashMint {
			amount := tokenAmount(b)
			st.Balances = append(st.Balances, venue.Balance{Asset: "CASH", Total: amount, Available: amount})
		}
	}
	if c.cfg.APIKey != "" {
		st.Positions, err = c.keyedPositions(ctx, account)
	} else {
		st.Positions, err = c.chainPositions(ctx, balances)
	}
	if err != nil {
		return venue.AccountState{}, err
	}
	return st, nil
}

// tokenAmount returns a token balance as a readable amount, worked out from raw units when the RPC gives none.
func tokenAmount(b solana.TokenBalance) string {
	if b.UIAmount != "" {
		return b.UIAmount
	}
	return venue.FromUnits(b.Amount, tokenDecimals)
}

// chainPositions turns non-zero outcome token balances of markets in the active catalog into positions marked at the bid.
func (c *Client) chainPositions(ctx context.Context, balances []solana.TokenBalance) ([]venue.Position, error) {
	cat, err := c.catalog(ctx)
	if err != nil {
		return nil, err
	}
	out := []venue.Position{}
	for _, b := range balances {
		o, ok := cat.byMint[b.Mint]
		if !ok || b.Amount == "0" || b.Amount == "" {
			continue
		}
		bid, _ := o.bidAsk()
		out = append(out, venue.Position{Venue: venue.World, Symbol: o.symbol(), Side: venue.Buy, Size: tokenAmount(b), MarkPrice: bid})
	}
	return out, nil
}

// keyedPositions reads the wallet's active, inactive and determined positions from World's GET /api/v1/positions.
func (c *Client) keyedPositions(ctx context.Context, account string) ([]venue.Position, error) {
	var resp struct {
		Positions []keyedPosition `json:"positions"`
	}
	if err := c.getJSON(ctx, c.markets, "/api/v1/positions", url.Values{"wallet": {account}}, &resp); err != nil {
		return nil, err
	}
	byMint := map[string]outcomeRef{}
	if cat, err := c.catalog(ctx); err != nil {
		c.log.Warn("world catalog unavailable, naming positions by ticker", zap.Error(err))
	} else {
		byMint = cat.byMint
	}
	out := make([]venue.Position, 0, len(resp.Positions))
	for _, p := range resp.Positions {
		outcome := strings.ToUpper(p.Outcome)
		size := venue.FromUnits(string(p.Size), tokenDecimals)
		if p.MarketTicker == "" || (outcome != OutcomeYes && outcome != OutcomeNo) || size == "" {
			return nil, fmt.Errorf("world: positions reply has a malformed position: %w", venue.ErrUpstream)
		}
		symbol := p.MarketTicker + ":" + outcome
		if o, ok := byMint[p.OutcomeMint]; ok && p.OutcomeMint != "" {
			symbol = o.symbol()
		}
		out = append(out, venue.Position{
			Venue:         venue.World,
			Symbol:        symbol,
			Side:          venue.Buy,
			Size:          size,
			EntryPrice:    string(p.AvgEntryPrice),
			MarkPrice:     string(p.MarkPrice),
			UnrealizedPnl: venue.FromUnits(string(p.UnrealizedPnlUsd), tokenDecimals),
		})
	}
	return out, nil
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
