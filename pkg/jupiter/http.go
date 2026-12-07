// HTTP calls to the Jupiter API and the xStocks API. Each Jupiter call carries the x-api-key header when a
// key is set, is capped by JUPITER_HTTP_TIMEOUT and JUPITER_MAX_RESPONSE_BYTES,
// and turns an error reply into a venue error that shows only a safe code.

package jupiter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// noRouteCode is the error code Swap V1 answers with when no swap route exists, and the one we show for Swap V2's noRouteError message, which carries no code.
const (
	noRouteCode  = "COULD_NOT_FIND_ANY_ROUTE"
	noRouteError = "No routes found"
)

// endpoint is one HTTP API the client calls: its base address, web client, API key and largest reply it accepts.
type endpoint struct {
	base     string
	http     *http.Client
	key      string
	maxBytes int
}

// call sends a request to the Jupiter API, with an optional JSON body, and decodes the JSON reply into out.
func (c *Client) call(ctx context.Context, method, path string, q url.Values, in, out any) error {
	return c.callAt(ctx, c.jup, method, path, q, in, out)
}

// callAt sends a request to the given API, with an optional JSON body, and decodes the JSON reply into out.
func (c *Client) callAt(ctx context.Context, e endpoint, method, path string, q url.Values, in, out any) error {
	if c.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.Timeout)
		defer cancel()
	}
	u, err := venue.RequestURL(e.base, path, q)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("jupiter: encode %s: %w", path, err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return fmt.Errorf("jupiter: build request: %w", venue.RedactURLError(err))
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if e.key != "" {
		req.Header.Set(venue.APIKeyHeader, e.key)
	}
	status, raw, err := venue.Fetch(e.http, req, path, e.maxBytes)
	if err != nil {
		return fmt.Errorf("jupiter: %w", err)
	}
	if status >= 300 {
		return newAPIError(status, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("jupiter: decode %s: %w", path, venue.ErrUpstream)
	}
	return nil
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
