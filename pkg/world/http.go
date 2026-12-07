package world

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// newAPIError builds an error from a World reply, keeping its code only if it looks safe.
func newAPIError(status int, body []byte) *venue.APIError {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	return venue.NewAPIError(venue.World, status, e.Code, e.Code == "route_not_found")
}

// getJSON fetches a path from a World backend and decodes the JSON reply into out.
func (c *Client) getJSON(ctx context.Context, api upstreamAPI, path string, q url.Values, out any) error {
	if c.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.cfg.Timeout)
		defer cancel()
	}
	u, err := venue.RequestURL(api.base, path, q)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return fmt.Errorf("world: build request: %w", venue.RedactURLError(err))
	}
	req.Header.Set("Accept", "application/json")
	if c.cfg.Origin != "" {
		req.Header.Set("Origin", c.cfg.Origin)
	}
	if c.cfg.APIKey != "" {
		req.Header.Set(venue.APIKeyHeader, c.cfg.APIKey)
	}
	status, body, err := venue.Fetch(api.http, req, path, c.cfg.MaxResponseBytes)
	if err != nil {
		return fmt.Errorf("world: %w", err)
	}
	if status >= 300 {
		return newAPIError(status, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("world: decode %s: %w", path, venue.ErrUpstream)
	}
	return nil
}
