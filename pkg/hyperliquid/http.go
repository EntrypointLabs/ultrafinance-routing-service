package hyperliquid

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/upstream"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// send posts a JSON body to a Hyperliquid path and returns the raw reply; kind names the error for a failed status, and with 0 for a failure after the request went out.
func (c *Client) send(ctx context.Context, path string, body any, kind func(status int) error) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("hyperliquid %s: encode request: %w", path, err)
	}
	var wrote atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { wrote.Store(true) }})
	u, err := venue.RequestURL(c.base, path, nil)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: hyperliquid %s: build request", venue.ErrUpstream, path)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		c.log.Warn("hyperliquid transport failure",
			zap.String("path", path),
			zap.Bool("written", wrote.Load()),
			zap.Error(venue.RedactURLError(err)),
			logger.RequestIDField(logger.RequestIDFromContext(ctx)),
		)
		if wrote.Load() {
			return nil, fmt.Errorf("%w: hyperliquid %s: transport failure after send", kind(0), path)
		}
		return nil, fmt.Errorf("%w: hyperliquid %s: transport failure", venue.ErrUpstream, path)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.cfg.MaxResponseBytes)))
	if err != nil {
		return nil, fmt.Errorf("%w: hyperliquid %s: read response", kind(0), path)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: hyperliquid %s: status %d", kind(resp.StatusCode), path, resp.StatusCode)
	}
	return data, nil
}

// readKind names the error a failed read is: a question the venue cannot parse is the caller's, a 429 is a rate limit, and anything else, with 0 for a broken connection, is upstream.
func readKind(status int) error {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return venue.ErrInvalidOrder
	case http.StatusTooManyRequests:
		return venue.ErrRateLimited
	}
	return venue.ErrUpstream
}

// info asks the Hyperliquid read-only info endpoint a question and decodes the answer into out.
func (c *Client) info(ctx context.Context, body map[string]any, out any) error {
	data, err := c.send(upstream.WithIdempotent(ctx), "/info", body, readKind)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: hyperliquid /info: decode response", venue.ErrUpstream)
	}
	return nil
}
