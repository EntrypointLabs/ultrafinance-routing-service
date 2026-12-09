package venue

import (
	"context"
	"fmt"
)

// FillSource reads the fills the platform booked for one account on one venue, newest first.
type FillSource interface {
	RecordedFills(ctx context.Context, v Name, account string, limit int) ([]Fill, error)
}

// Recorded answers fills and order history for a venue that keeps none of its own, from the fills the platform booked when its trades settled.
type Recorded struct {
	Source FillSource
	Venue  Name
}

// Fills returns the account's booked fills on this venue, newest first.
func (r Recorded) Fills(ctx context.Context, account string, limit int) ([]Fill, error) {
	if r.Source == nil {
		return nil, fmt.Errorf("%w: %s fills are read from the wallet service, which is not set up", ErrNotConfigured, r.Venue)
	}
	return r.Source.RecordedFills(ctx, r.Venue, account, limit)
}

// OrderHistory returns the account's booked fills on this venue as filled market orders, because each trade there fills at once and in full.
func (r Recorded) OrderHistory(ctx context.Context, account string, limit int) ([]Order, error) {
	fills, err := r.Fills(ctx, account, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Order, 0, len(fills))
	for _, f := range fills {
		out = append(out, Order{Venue: f.Venue, Symbol: f.Symbol, OrderID: f.OrderID, Side: f.Side, Type: MarketOrder, Price: f.Price, Size: f.Size, Filled: f.Size, Status: StatusFilled, Time: f.Time})
	}
	return out, nil
}
