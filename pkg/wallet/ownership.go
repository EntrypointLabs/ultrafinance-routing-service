// The ownership half of the wallet client: it asks the wallet service who is behind an address among an app's customers,
// on any chain, so an API key acts only on its own business's customers, and returns the customer's tier, country and
// trading policy the wallet names with it. A reply without those newer fields means no policy. Nothing is cached here.

package wallet

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the scopes of a blocked region and the products a venue pin or a tier switch names.
const (
	BlockedAll    = "all"
	BlockedPerps  = "perps"
	ProductPerps  = "perps"
	ProductSpot   = "spot"
	noRestriction = ""
)

var errAccountNotFound = errors.New("wallet: account is not a customer wallet of this app")

// ownershipRoute is the wallet call that finds an app's customer behind an address; a 404 means not theirs.
var ownershipRoute = route{chain: "any", conflict: venue.ErrUpstream, notFound: errAccountNotFound}

// Trading is what a customer may trade: the products their tier allows, the leverage caps, how far their country is blocked and the venue each product is pinned to.
type Trading struct {
	SpotEnabled  bool
	PerpsEnabled bool
	MaxLeverage  string
	LeverageCaps map[string]string
	Blocked      string
	VenuePins    map[string]string
}

// Account is the customer behind an address with their tier, country and trading policy.
type Account struct {
	CustomerID string
	Tier       int
	Country    string
	Trading    Trading
}

// tradingView is the trading policy part of the wallet's account reply; a missing switch means allowed.
type tradingView struct {
	SpotEnabled  *bool             `json:"spot_enabled"`
	PerpsEnabled *bool             `json:"perps_enabled"`
	MaxLeverage  *string           `json:"max_leverage"`
	LeverageCaps map[string]string `json:"leverage_caps"`
	Blocked      string            `json:"blocked"`
	VenuePins    map[string]string `json:"venue_pins"`
}

// accountView is the wallet's reply naming the customer behind an address.
type accountView struct {
	CustomerID string      `json:"customer_id"`
	Address    string      `json:"address"`
	Tier       int         `json:"tier"`
	Country    *string     `json:"country"`
	Trading    tradingView `json:"trading"`
}

// account turns the wallet's reply into an Account, reading every missing policy field as no restriction.
func (v accountView) account() Account {
	t := v.Trading
	return Account{
		CustomerID: v.CustomerID,
		Tier:       v.Tier,
		Country:    deref(v.Country, noRestriction),
		Trading: Trading{
			SpotEnabled:  deref(t.SpotEnabled, true),
			PerpsEnabled: deref(t.PerpsEnabled, true),
			MaxLeverage:  deref(t.MaxLeverage, noRestriction),
			LeverageCaps: t.LeverageCaps,
			Blocked:      t.Blocked,
			VenuePins:    t.VenuePins,
		},
	}
}

// deref returns the value p points to, or def when p is nil.
func deref[T any](p *T, def T) T {
	if p == nil {
		return def
	}
	return *p
}

// AccountOf returns the customer of app appID behind address and true, or false when the address is not a wallet of one of the app's customers; any reply other than a clear yes or no is an error, so callers can refuse rather than guess.
func (c *Client) AccountOf(ctx context.Context, appID int, address string) (Account, bool, error) {
	if appID < 1 || address == "" {
		return Account{}, false, nil
	}
	path := "/internal/v1/apps/" + strconv.Itoa(appID) + "/accounts/" + url.PathEscape(address)
	var out accountView
	err := c.call(ctx, ownershipRoute, http.MethodGet, path, nil, &out)
	switch {
	case errors.Is(err, errAccountNotFound):
		return Account{}, false, nil
	case err != nil:
		return Account{}, false, err
	case out.CustomerID == "":
		return Account{}, false, fmt.Errorf("%w: wallet named no customer for the account", venue.ErrUpstream)
	}
	return out.account(), true, nil
}
