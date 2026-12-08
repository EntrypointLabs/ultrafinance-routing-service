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

// replyError turns a World error reply into an error; a 401 or 403 means WORLD_API_KEY is missing or refused, so it is
// a configuration error, and every other reply is an APIError.
func replyError(status int, body []byte) error {
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return fmt.Errorf("world: http %d: WORLD_API_KEY missing or refused: %w", status, venue.ErrNotConfigured)
	}
	return newAPIError(status, body)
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
	if api.key != "" {
		req.Header.Set(venue.APIKeyHeader, api.key)
	}
	status, body, err := venue.Fetch(api.http, req, path, c.cfg.MaxResponseBytes)
	if err != nil {
		return fmt.Errorf("world: %w", err)
	}
	if status >= 300 {
		return replyError(status, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("world: decode %s: %w", path, venue.ErrUpstream)
	}
	return nil
}
