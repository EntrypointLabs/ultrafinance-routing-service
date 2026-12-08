// The ownership half of the wallet client: it asks the wallet service whether an address is a wallet of one of an
// app's customers, on any chain, so an API key acts only on its own business's customers. Nothing is cached here.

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

var errAccountNotFound = errors.New("wallet: account is not a customer wallet of this app")

// ownershipRoute is the wallet call that finds an app's customer behind an address; a 404 means not theirs.
var ownershipRoute = route{chain: "any", conflict: venue.ErrUpstream, notFound: errAccountNotFound}

// accountView is the wallet's reply naming the customer behind an address.
type accountView struct {
	CustomerID string `json:"customer_id"`
	Address    string `json:"address"`
}

// AccountOwned reports whether address is a wallet of one of app appID's customers; any reply other than a clear yes
// or no is an error, so callers can refuse rather than guess.
func (c *Client) AccountOwned(ctx context.Context, appID int, address string) (bool, error) {
	if appID < 1 || address == "" {
		return false, nil
	}
	path := "/internal/v1/apps/" + strconv.Itoa(appID) + "/accounts/" + url.PathEscape(address)
	var out accountView
	err := c.call(ctx, ownershipRoute, http.MethodGet, path, nil, &out)
	switch {
	case errors.Is(err, errAccountNotFound):
		return false, nil
	case err != nil:
		return false, err
	case out.CustomerID == "":
		return false, fmt.Errorf("%w: wallet named no customer for the account", venue.ErrUpstream)
	}
	return true, nil
}
