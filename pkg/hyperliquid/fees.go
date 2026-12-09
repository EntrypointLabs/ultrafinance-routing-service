// The fees a Hyperliquid order pays on top of its book price: the account's own taker rate from Hyperliquid's userFees,
// which already takes in its volume tier and discounts, and the business's builder fee the wallet service names for it.

package hyperliquid

import (
	"context"
	"fmt"
	"math/big"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// builderFeeDenom turns a builder fee in tenths of a basis point into a fraction of the traded value.
const builderFeeDenom = 100_000

// userFees is the part of Hyperliquid's userFees reply that names an account's taker rates.
type userFees struct {
	UserCrossRate     string `json:"userCrossRate"`
	UserSpotCrossRate string `json:"userSpotCrossRate"`
}

// Fees returns the taker rate account pays on symbol, perp or spot, and the builder fee its orders carry.
func (c *Client) Fees(ctx context.Context, account, symbol string) (venue.FeeRates, error) {
	a, err := c.resolve(ctx, symbol)
	if err != nil {
		return venue.FeeRates{}, err
	}
	var uf userFees
	if err := c.info(ctx, map[string]any{"type": "userFees", "user": account}, &uf); err != nil {
		return venue.FeeRates{}, err
	}
	taker := uf.UserCrossRate
	if a.Spot {
		taker = uf.UserSpotCrossRate
	}
	if _, err := parsePositive(taker, "taker fee"); err != nil {
		return venue.FeeRates{}, fmt.Errorf("%w: hyperliquid userFees gave no taker rate", venue.ErrUpstream)
	}
	app := "0"
	if src, ok := c.signer.(signer.BuilderSource); ok {
		fee, err := src.BuilderFor(ctx, account)
		if err != nil {
			return venue.FeeRates{}, err
		}
		if fee != nil {
			app = ratString(big.NewRat(int64(fee.Fee), builderFeeDenom))
		}
	}
	return venue.FeeRates{Venue: taker, App: app}, nil
}
