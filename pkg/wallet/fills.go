package wallet

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// fillView is one fill as the wallet service's venue-fills route lists it.
type fillView struct {
	Venue    string    `json:"venue"`
	Symbol   string    `json:"symbol"`
	Side     string    `json:"side"`
	Size     string    `json:"size"`
	Price    string    `json:"price"`
	Fee      string    `json:"fee"`
	OrderID  string    `json:"order_id"`
	TradeID  string    `json:"trade_id"`
	FilledAt time.Time `json:"filled_at"`
}

// RecordedFills reads the fills the wallet service booked for an account on one venue, newest first, at most limit.
func (c *Client) RecordedFills(ctx context.Context, v venue.Name, account string, limit int) ([]venue.Fill, error) {
	q := url.Values{"venue": {string(v)}, "account": {account}, "limit": {strconv.Itoa(limit)}}
	var out struct {
		Fills []fillView `json:"fills"`
	}
	if err := c.call(ctx, solanaRoute, http.MethodGet, "/internal/v1/venue-fills?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	fills := make([]venue.Fill, 0, len(out.Fills))
	for _, f := range out.Fills {
		fills = append(fills, venue.Fill{Venue: venue.Name(f.Venue), Symbol: f.Symbol, OrderID: f.OrderID, TradeID: f.TradeID, Side: venue.Side(f.Side), Price: f.Price, Size: f.Size, Fee: f.Fee, Time: f.FilledAt})
	}
	return fills, nil
}

// This line makes the build fail if Client stops being able to read booked fills.
var _ venue.FillSource = (*Client)(nil)
