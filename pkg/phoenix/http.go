package phoenix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// baseSymbol cleans up a market name, making it upper case and dropping any -PERP ending.
func baseSymbol(symbol string) string {
	return strings.TrimSuffix(strings.ToUpper(strings.TrimSpace(symbol)), "-PERP")
}

// get sends a GET request to Phoenix and reads the reply into out.
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, q, nil, out)
}

// getHistory reads one of a wallet's history lists, leaving out empty when Phoenix answers 404 because it has never seen the wallet.
func (c *Client) getHistory(ctx context.Context, path string, q url.Values, out any) error {
	err := c.get(ctx, path, q, out)
	if errors.Is(err, venue.ErrNotFound) {
		return nil
	}
	return err
}

// post sends a POST request with a JSON body to Phoenix and reads the reply into out.
func (c *Client) post(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, http.MethodPost, path, nil, body, out)
}

// do sends a request to Phoenix, checks the status and reads the JSON reply into out.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	u, err := venue.RequestURL(c.base, path, q)
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("phoenix: encode %s: %w", path, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return fmt.Errorf("phoenix: build %s: %w", path, venue.RedactURLError(err))
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: phoenix %s %s: %w", venue.ErrUpstream, method, path, venue.RedactURLError(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.cfg.MaxResponseBytes)))
	if err != nil {
		return fmt.Errorf("%w: phoenix %s %s: read response", venue.ErrUpstream, method, path)
	}
	if resp.StatusCode >= 300 {
		return statusError(method, path, resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%w: phoenix %s %s: decode response", venue.ErrUpstream, method, path)
	}
	return nil
}

// statusError turns a failed HTTP status into an error of the matching kind; only an upstream error, which callers never see, names the call.
func statusError(method, path string, status int) error {
	sentinel := venue.ErrUpstream
	switch {
	case status == http.StatusNotFound:
		sentinel = venue.ErrNotFound
	case status == http.StatusTooManyRequests:
		sentinel = venue.ErrRateLimited
	case method == http.MethodPost && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity):
		sentinel = venue.ErrInvalidOrder
	}
	return venue.StatusError(sentinel, venue.Phoenix, method+" "+path, status)
}

// limitQuery adds a result limit to the query when one is given.
func limitQuery(q url.Values, limit int) url.Values {
	if q == nil {
		q = url.Values{}
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return q
}

// parseTime reads a time given as a date string or as milliseconds, returning zero if it cannot.
func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms).UTC()
	}
	return time.Time{}
}

// parseSide turns Phoenix's side word into buy or sell, accepting only what rust/math/src/direction.rs Side reads
// ("bid" or "ask", or the aliases "Bid" and "Ask"), so an unknown side fails rather than read as a buy.
func parseSide(s string) (venue.Side, error) {
	switch s {
	case "bid", "Bid":
		return venue.Buy, nil
	case "ask", "Ask":
		return venue.Sell, nil
	}
	return "", fmt.Errorf("%w: phoenix side %q is not bid or ask", venue.ErrUpstream, s)
}

// toSide turns buy or sell into the side word Phoenix expects.
func toSide(s venue.Side) (string, error) {
	switch s {
	case venue.Buy:
		return "bid", nil
	case venue.Sell:
		return "ask", nil
	}
	return "", fmt.Errorf("%w: side %q", venue.ErrInvalidOrder, s)
}

// decimalSum adds up decimal numbers and remembers whether any were added.
type decimalSum struct {
	r   big.Rat
	set bool
}

// add adds a number to the total.
func (d *decimalSum) add(v *big.Rat) {
	d.r.Add(&d.r, v)
	d.set = true
}

// String returns the total as text, or an empty string if nothing was added.
func (d *decimalSum) String() string {
	if !d.set {
		return ""
	}
	return ratString(&d.r)
}

// maxNumericLen is the longest number text we accept, to block oversized input.
const maxNumericLen = 32

// parseDecimal reads a plain decimal number from text and reports whether it was valid.
func parseDecimal(s string) (*big.Rat, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxNumericLen {
		return nil, false
	}
	digits, dots := 0, 0
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == '.':
			dots++
		case r == '-' && i == 0:
		default:
			return nil, false
		}
	}
	if digits == 0 || dots > 1 {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

// parsePositive reads a number that must be above zero, naming the field in the error.
func parsePositive(field, s string) (*big.Rat, error) {
	v, ok := parseDecimal(s)
	if !ok || v.Sign() <= 0 {
		return nil, fmt.Errorf("%w: %s must be a positive decimal of at most %d characters", venue.ErrInvalidOrder, field, maxNumericLen)
	}
	return v, nil
}

// pow10 returns ten raised to the given power, which may be negative.
func pow10(exp int) *big.Rat {
	n := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(max(exp, -exp))), nil)
	if exp < 0 {
		return new(big.Rat).SetFrac(big.NewInt(1), n)
	}
	return new(big.Rat).SetInt(n)
}

// lotsToUnits turns a quantity counted in lots into normal units using the market's decimals.
func lotsToUnits(lots string, decimals int) (string, error) {
	v, ok := parseDecimal(lots)
	if !ok {
		return "", fmt.Errorf("%w: phoenix lot quantity is not a decimal", venue.ErrUpstream)
	}
	return ratString(v.Quo(v, pow10(decimals))), nil
}
