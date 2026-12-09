package venue_test

import (
	"context"
	"errors"
	"math/big"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/upstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// TestRequestURL checks addresses are joined correctly, including existing query values.
func TestRequestURL(t *testing.T) {
	tests := []struct {
		name     string
		base     string
		path     string
		query    url.Values
		expected string
	}{
		{name: "host with query", base: "https://api.example", path: "/m", query: url.Values{"limit": {"5"}}, expected: "https://api.example/m?limit=5"},
		{name: "keyed path", base: "https://api.example/v2/key", path: "/info", expected: "https://api.example/v2/key/info"},
		{name: "keyed query merged", base: "https://api.example/rpc?api-key=s", path: "/m%2Fx", query: url.Values{"limit": {"5"}}, expected: "https://api.example/rpc/m%2Fx?api-key=s&limit=5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := venue.RequestURL(tt.base, tt.path, tt.query)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

// TestRedactURLError checks secrets are hidden from request errors and the cause is kept.
func TestRedactURLError(t *testing.T) {
	raw := "https://api.example/v2/key?api-key=SECRET"
	tests := []struct {
		name     string
		err      error
		expected string
		is       error
	}{
		{name: "transport failure", err: errors.New("dial tcp: refused"), expected: "Post https://api.example: request failed"},
		{name: "canceled", err: context.Canceled, expected: "Post https://api.example: context canceled", is: context.Canceled},
		{name: "deadline", err: context.DeadlineExceeded, expected: "Post https://api.example: context deadline exceeded", is: context.DeadlineExceeded},
		{name: "attempt timeout", err: upstream.ErrAttemptTimeout, expected: "Post https://api.example: " + upstream.ErrAttemptTimeout.Error(), is: upstream.ErrAttemptTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := venue.RedactURLError(&url.Error{Op: "Post", URL: raw, Err: tt.err})
			assert.EqualError(t, got, tt.expected)
			if tt.is != nil {
				assert.ErrorIs(t, got, tt.is)
			}
		})
	}
	plain := errors.New("not a url error")
	assert.Equal(t, plain, venue.RedactURLError(plain))
}

// TestCacheGetFresh checks a cached value past its max age is refused instead of served, while Get still serves it.
func TestCacheGetFresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fail atomic.Bool
		c := venue.NewCache(time.Second, func(context.Context) (int, error) {
			if fail.Load() {
				return 0, errors.New("down")
			}
			return 7, nil
		}, nil)
		ctx := context.Background()
		v, err := c.GetFresh(ctx, time.Minute)
		require.NoError(t, err)
		assert.Equal(t, 7, v)

		fail.Store(true)
		time.Sleep(30 * time.Second)
		v, err = c.GetFresh(ctx, time.Minute)
		require.NoError(t, err, "a value under the max age is served while its refresh fails")
		assert.Equal(t, 7, v)

		time.Sleep(31 * time.Second)
		_, err = c.GetFresh(ctx, time.Minute)
		assert.ErrorIs(t, err, venue.ErrUpstream, "a value over the max age fails closed")
		v, err = c.Get(ctx)
		require.NoError(t, err, "Get keeps serving the stale value to callers that allow it")
		assert.Equal(t, 7, v)

		fail.Store(false)
		v, err = c.GetFresh(ctx, time.Minute)
		require.NoError(t, err, "a refresh that succeeds makes the value fresh again")
		assert.Equal(t, 7, v)
	})
}

// TestCacheSpacesFailedRefreshes checks a failed refresh is not tried again on every read, only once the time to live has passed.
func TestCacheSpacesFailedRefreshes(t *testing.T) {
	var loads atomic.Int32
	c := venue.NewCache(time.Hour, func(context.Context) (int, error) {
		if loads.Add(1) > 1 {
			return 0, venue.ErrRateLimited
		}
		return 7, nil
	}, func(error) {})
	ctx := context.Background()
	v, err := c.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, 7, v)
	c.Expire()
	_, err = c.Get(ctx)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return loads.Load() == 2 }, time.Second, time.Millisecond)
	for range 20 {
		v, err = c.Get(ctx)
		require.NoError(t, err)
		require.Equal(t, 7, v)
		time.Sleep(time.Millisecond)
	}
	require.EqualValues(t, 2, loads.Load())
}

// TestCheckPrice checks a trade is refused only when it gets back more than the allowed share less than it pays.
func TestCheckPrice(t *testing.T) {
	tests := []struct {
		name string
		got  int64
		ok   bool
	}{
		{name: "fair", got: 100, ok: true},
		{name: "better", got: 120, ok: true},
		{name: "at the limit", got: 98, ok: true},
		{name: "past the limit", got: 97, ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := venue.CheckPrice(big.NewRat(100, 1), big.NewRat(tt.got, 1), 200)
			if tt.ok {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, venue.ErrUpstream)
			}
		})
	}
}

// TestListingFigures checks listing figures become dollar amounts, and missing or bad values become null, not zero.
func TestListingFigures(t *testing.T) {
	assert.Equal(t, "1000000.12", *venue.USD("1000000.123"))
	assert.Equal(t, "0", *venue.USD("0"))
	assert.Nil(t, venue.USD(""))
	assert.Nil(t, venue.USD("NaN"))
	assert.Nil(t, venue.USD("-1"))
	assert.Equal(t, "1550500", *venue.USDProduct("500", "3101"))
	assert.Nil(t, venue.USDProduct("500", ""))
	assert.Equal(t, "3000.75", *venue.USDSum("1000.5", "2000.25"))
	assert.Nil(t, venue.USDSum("", "2000.25"))
	assert.Equal(t, "1234.5", *venue.Metric("1234.50"))
	assert.Nil(t, venue.Metric(""))
	assert.Nil(t, venue.ParseListedAt(""))
	assert.Equal(t, 2024, venue.ParseListedAt("2024-05-01T10:00:00Z").Year())
}

// TestAPIErrorKinds checks a venue's 401 and 403 are upstream errors, its other 4xx invalid orders, 404 not found, 429 rate limited and 5xx upstream.
func TestAPIErrorKinds(t *testing.T) {
	for status, want := range map[int]error{
		400: venue.ErrInvalidOrder,
		401: venue.ErrUpstream,
		403: venue.ErrUpstream,
		404: venue.ErrNotFound,
		422: venue.ErrInvalidOrder,
		429: venue.ErrRateLimited,
		500: venue.ErrUpstream,
	} {
		err := venue.NewAPIError(venue.World, status, "", false)
		require.ErrorIs(t, err, want, "status %d", status)
	}
	require.ErrorIs(t, venue.NewAPIError(venue.Jupiter, 400, "no_route", true), venue.ErrNotFound)
}

// TestStatusError checks a failed venue reply names its call only for kinds the caller never reads, and that a refusal sorts as rejected below 500 and upstream above.
func TestStatusError(t *testing.T) {
	for _, kind := range []error{venue.ErrNotFound, venue.ErrInvalidOrder, venue.ErrRejected, venue.ErrRateLimited} {
		err := venue.StatusError(kind, venue.Phoenix, "GET /v1/trader/abc/order-history", 404)
		require.ErrorIs(t, err, kind)
		require.NotContains(t, err.Error(), "/v1/")
	}
	for _, kind := range []error{venue.ErrUpstream, venue.ErrUnconfirmed} {
		err := venue.StatusError(kind, venue.Hyperliquid, "/exchange", 500)
		require.ErrorIs(t, err, kind)
		require.Contains(t, err.Error(), "/exchange: status 500")
	}
	require.ErrorIs(t, venue.Refusal{Status: 422, Code: "builder_missing"}, venue.ErrRejected)
	require.NotErrorIs(t, venue.Refusal{Status: 422, Code: "builder_missing"}, venue.ErrUpstream)
	require.ErrorIs(t, venue.Refusal{Status: 503, Code: "not_configured"}, venue.ErrUpstream)
}

// TestSwapSpend checks a swap buy spends its whole size in USD and a sell spends nothing.
func TestSwapSpend(t *testing.T) {
	assert.Equal(t, "25.5", venue.SwapSpend(venue.PlaceOrderRequest{Side: venue.Buy, Size: "25.5"}))
	assert.Equal(t, "0", venue.SwapSpend(venue.PlaceOrderRequest{Side: venue.Sell, Size: "40"}))
}

// TestCleanFloat checks floating point noise is rounded off while exact numbers and non-numbers keep their value.
func TestCleanFloat(t *testing.T) {
	for in, want := range map[string]string{
		"60.03999999999999":   "60.04",
		"0.30000000000000004": "0.3",
		"72.82":               "72.82",
		"100":                 "100",
		"1e-05":               "0.00001",
		"-0.02":               "-0.02",
		"123456.789":          "123456.789",
		"":                    "",
		"n/a":                 "n/a",
	} {
		assert.Equal(t, want, venue.CleanFloat(in), in)
	}
}

// TestCheckInterval checks an offered candle interval passes and any other is an invalid request naming the offered ones.
func TestCheckInterval(t *testing.T) {
	offered := []string{"1m", "1h"}
	require.NoError(t, venue.CheckInterval("1h", offered))
	for _, interval := range []string{"", "7q", "1H"} {
		err := venue.CheckInterval(interval, offered)
		require.ErrorIs(t, err, venue.ErrInvalidOrder, interval)
		assert.Contains(t, err.Error(), "1m, 1h")
	}
}
