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

// send posts a JSON body to a Hyperliquid path and returns the raw reply, flagging failures that happen after the request went out.
func (c *Client) send(ctx context.Context, path string, body any, afterWrite error) ([]byte, error) {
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
			return nil, fmt.Errorf("%w: hyperliquid %s: transport failure after send", afterWrite, path)
		}
		return nil, fmt.Errorf("%w: hyperliquid %s: transport failure", venue.ErrUpstream, path)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.cfg.MaxResponseBytes)))
	if err != nil {
		return nil, fmt.Errorf("%w: hyperliquid %s: read response", afterWrite, path)
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: hyperliquid %s: status %d", afterWrite, path, resp.StatusCode)
	}
	return data, nil
}

// info asks the Hyperliquid read-only info endpoint a question and decodes the answer into out.
func (c *Client) info(ctx context.Context, body map[string]any, out any) error {
	data, err := c.send(upstream.WithIdempotent(ctx), "/info", body, venue.ErrUpstream)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: hyperliquid /info: decode response", venue.ErrUpstream)
	}
	return nil
}
