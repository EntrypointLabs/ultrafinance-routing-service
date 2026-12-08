// HTTP calls to the Jupiter API and the xStocks API. Each Jupiter call carries the x-api-key header when a
// key is set, is capped by JUPITER_HTTP_TIMEOUT and JUPITER_MAX_RESPONSE_BYTES,
// and turns an error reply into a venue error that shows only a safe code.

package jupiter

import (
	"context"
	"encoding/json"
	"net/url"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// noRouteCode is the error code Swap V1 answers with when no swap route exists, and the one we show for Swap V2's noRouteError message, which carries no code.
const (
	noRouteCode  = "COULD_NOT_FIND_ANY_ROUTE"
	noRouteError = "No routes found"
)

// call sends a request to the Jupiter API, with an optional JSON body, and decodes the JSON reply into out.
func (c *Client) call(ctx context.Context, method, path string, q url.Values, in, out any) error {
	return c.callAt(ctx, c.jup, method, path, q, in, out)
}

// callAt sends a request to the given API, with an optional JSON body, and decodes the JSON reply into out.
func (c *Client) callAt(ctx context.Context, e venue.Endpoint, method, path string, q url.Values, in, out any) error {
	return e.CallJSON(ctx, venue.Jupiter, c.cfg.Timeout, method, path, q, in, out, func(status int, body []byte) error {
		return newAPIError(status, body)
	})
}

// newAPIError builds an error from a Jupiter reply, keeping its error code only if it looks safe, and treats both swap APIs' no-route replies as not found.
func newAPIError(status int, body []byte) *venue.APIError {
	var e struct {
		Error     string `json:"error"`
		ErrorCode string `json:"errorCode"`
	}
	_ = json.Unmarshal(body, &e)
	if e.Error == noRouteError {
		e.ErrorCode = noRouteCode
	}
	return venue.NewAPIError(venue.Jupiter, status, e.ErrorCode, e.ErrorCode == noRouteCode)
}
