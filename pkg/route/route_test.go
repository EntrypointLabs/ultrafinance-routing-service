package route_test

import (
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/route"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the two legs of the BTC perp the selection tests price.
var (
	hl  = route.Leg{Venue: venue.Hyperliquid, Symbol: "BTC"}
	phx = route.Leg{Venue: venue.Phoenix, Symbol: "BTC"}
)

// rat reads a decimal for a test, failing on a typo.
func rat(t *testing.T, s string) *big.Rat {
	t.Helper()
	r, ok := new(big.Rat).SetString(s)
	require.True(t, ok, s)
	return r
}

// quoted builds a priced option for a test.
func quoted(t *testing.T, leg route.Leg, side venue.Side, avg, venueFee, appFee string) route.Option {
	t.Helper()
	o, err := route.Priced(leg, "acct", side, "1", rat(t, avg), venue.FeeRates{Venue: venueFee, App: appFee}, false)
	require.NoError(t, err)
	return o
}

// holding marks an option as the venue where the customer holds a position.
func holding(o route.Option) route.Option {
	o.HoldsPosition = true
	return o
}

// TestSelect checks the best all-in price wins with fees, ties, sells, failed venues, positions and price gaps.
func TestSelect(t *testing.T) {
	tests := []struct {
		name     string
		side     venue.Side
		options  func(t *testing.T) []route.Option
		best     venue.Name
		excluded map[venue.Name]string
	}{
		{
			name: "cheaper book wins a buy when fees are equal",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "100.10", "0.00035", "0"), quoted(t, phx, venue.Buy, "100.00", "0.00035", "0")}
			},
			best: venue.Phoenix,
		},
		{
			name: "fees turn a cheaper book into the dearer fill",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "100.00", "0.00045", "0.001"), quoted(t, phx, venue.Buy, "100.05", "0.00035", "0")}
			},
			best: venue.Phoenix,
		},
		{
			name: "the app fee counts against the venue that charges it",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "100.00", "0.00035", "0.0005"), quoted(t, phx, venue.Buy, "100.00", "0.00035", "0")}
			},
			best: venue.Phoenix,
		},
		{
			name: "a sell takes the highest price after fees",
			side: venue.Sell,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Sell, "100.10", "0.00045", "0"), quoted(t, phx, venue.Sell, "100.00", "0.00035", "0")}
			},
			best: venue.Hyperliquid,
		},
		{
			name: "fees taken off a sell can flip it",
			side: venue.Sell,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Sell, "100.02", "0.00045", "0.001"), quoted(t, phx, venue.Sell, "100.00", "0.00035", "0")}
			},
			best: venue.Phoenix,
		},
		{
			name: "a tie goes to the leg listed first",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "100", "0.00035", "0"), quoted(t, phx, venue.Buy, "100", "0.00035", "0")}
			},
			best: venue.Hyperliquid,
		},
		{
			name: "a failed or stale venue is never chosen",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{route.Excluded(hl, "acct", route.CodeStaleBook, "old"), quoted(t, phx, venue.Buy, "101", "0.00035", "0")}
			},
			best:     venue.Phoenix,
			excluded: map[venue.Name]string{venue.Hyperliquid: route.CodeStaleBook},
		},
		{
			name: "an ineligible venue is never chosen however cheap",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "120", "0.00045", "0"), route.Excluded(phx, "acct", route.CodeNoCollateral, "none")}
			},
			best:     venue.Hyperliquid,
			excluded: map[venue.Name]string{venue.Phoenix: route.CodeNoCollateral},
		},
		{
			name: "a pinned product only goes to its venue",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{route.Excluded(hl, "acct", "venue_pinned", "perps orders must be placed on phoenix"), quoted(t, phx, venue.Buy, "101", "0.00035", "0")}
			},
			best:     venue.Phoenix,
			excluded: map[venue.Name]string{venue.Hyperliquid: "venue_pinned"},
		},
		{
			name: "an open position keeps the order on its venue",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "99", "0.00045", "0"), holding(quoted(t, phx, venue.Buy, "101", "0.00035", "0"))}
			},
			best:     venue.Phoenix,
			excluded: map[venue.Name]string{venue.Hyperliquid: route.CodePositionOnOtherVenue},
		},
		{
			name: "a position on a venue that cannot take the order routes nowhere",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				no := route.Excluded(phx, "acct", route.CodeNoCollateral, "none")
				no.HoldsPosition = true
				return []route.Option{quoted(t, hl, venue.Buy, "99", "0.00045", "0"), no}
			},
			excluded: map[venue.Name]string{venue.Hyperliquid: route.CodePositionOnOtherVenue, venue.Phoenix: route.CodeNoCollateral},
		},
		{
			name: "prices more than five percent apart route nowhere",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "100", "0", "0"), quoted(t, phx, venue.Buy, "105.01", "0", "0")}
			},
			excluded: map[venue.Name]string{venue.Hyperliquid: route.CodePricesDisagree, venue.Phoenix: route.CodePricesDisagree},
		},
		{
			name: "prices within five percent still route",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{quoted(t, hl, venue.Buy, "100", "0", "0"), quoted(t, phx, venue.Buy, "104.99", "0", "0")}
			},
			best: venue.Hyperliquid,
		},
		{
			name: "nothing quoted routes nowhere",
			side: venue.Buy,
			options: func(t *testing.T) []route.Option {
				return []route.Option{route.Excluded(hl, "", route.CodeNoAccount, "none"), route.Excluded(phx, "acct", route.CodeVenueUnavailable, "down")}
			},
			excluded: map[venue.Name]string{venue.Hyperliquid: route.CodeNoAccount, venue.Phoenix: route.CodeVenueUnavailable},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := route.Quote{Options: route.Select(tc.side, tc.options(t))}
			chosen, ok := q.Chosen()
			assert.Equal(t, tc.best != "", ok)
			assert.Equal(t, tc.best, chosen.Venue)
			for _, o := range q.Options {
				want, out := tc.excluded[o.Venue]
				if !out {
					assert.Equal(t, route.StatusQuoted, o.Status, o.Venue)
					continue
				}
				assert.Equal(t, route.StatusExcluded, o.Status, o.Venue)
				assert.Equal(t, want, o.Code, o.Venue)
				assert.False(t, o.Best, o.Venue)
			}
		})
	}
}

// TestPriced checks fees are added to a buy, taken off a sell and left alone when the price already holds them.
func TestPriced(t *testing.T) {
	tests := []struct {
		name        string
		side        venue.Side
		feesInPrice bool
		want        string
	}{
		{name: "buy pays fees on top", side: venue.Buy, want: "100.15"},
		{name: "sell gets fees taken off", side: venue.Sell, want: "99.85"},
		{name: "fees already in the price", side: venue.Buy, feesInPrice: true, want: "100"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, err := route.Priced(hl, "acct", tc.side, "1", rat(t, "100"), venue.FeeRates{Venue: "0.00045", App: "0.00105"}, tc.feesInPrice)
			require.NoError(t, err)
			assert.Equal(t, tc.want, o.AllInPrice)
			assert.Equal(t, "100", o.Price)
			assert.Equal(t, "0.00045", o.VenueFeeRate)
			assert.Equal(t, "0.00105", o.AppFeeRate)
		})
	}
	_, err := route.Priced(hl, "acct", venue.Buy, "1", rat(t, "100"), venue.FeeRates{Venue: "-0.1"}, false)
	assert.ErrorIs(t, err, venue.ErrUpstream)
}

// TestWalkSize checks a walk averages across levels for the full size and refuses thin, stale or broken books.
func TestWalkSize(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	book := venue.OrderBook{
		Time: now.Add(-time.Second),
		Asks: []venue.Level{{Price: "100", Size: "1"}, {Price: "102", Size: "1"}},
		Bids: []venue.Level{{Price: "99", Size: "2"}},
	}
	tests := []struct {
		name string
		book venue.OrderBook
		side venue.Side
		size string
		want string
		err  error
	}{
		{name: "one level", book: book, side: venue.Buy, size: "0.5", want: "100"},
		{name: "depth across levels", book: book, side: venue.Buy, size: "2", want: "101"},
		{name: "sell walks the bids", book: book, side: venue.Sell, size: "2", want: "99"},
		{name: "too thin for the size", book: book, side: venue.Buy, size: "2.5", err: route.ErrThinBook},
		{name: "stale book", book: venue.OrderBook{Time: now.Add(-time.Minute), Asks: book.Asks}, side: venue.Buy, size: "1", err: route.ErrStaleBook},
		{name: "book without a time", book: venue.OrderBook{Asks: book.Asks}, side: venue.Buy, size: "1", err: route.ErrStaleBook},
		{name: "broken level", book: venue.OrderBook{Time: now, Asks: []venue.Level{{Price: "x", Size: "1"}}}, side: venue.Buy, size: "1", err: route.ErrEmptyLevel},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			avg, err := route.WalkSize(tc.book, tc.side, rat(t, tc.size), now, 15*time.Second)
			if tc.err != nil {
				assert.ErrorIs(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, route.Decimal(avg))
		})
	}
}

// TestWalkSpend checks a budget buys across levels and refuses a book it would empty.
func TestWalkSpend(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	book := venue.OrderBook{Time: now, Asks: []venue.Level{{Price: "100", Size: "1"}, {Price: "200", Size: "1"}}}
	bought, avg, err := route.WalkSpend(book, rat(t, "200"), now, time.Second)
	require.NoError(t, err)
	assert.Equal(t, "1.5", route.Decimal(bought))
	assert.Equal(t, "133.3333333333", route.Decimal(avg))
	_, _, err = route.WalkSpend(book, rat(t, "301"), now, time.Second)
	assert.ErrorIs(t, err, route.ErrThinBook)
	_, _, err = route.WalkSpend(book, rat(t, "1"), now.Add(time.Hour), time.Second)
	assert.ErrorIs(t, err, route.ErrStaleBook)
}

// TestFloorTo checks amounts round down to whole lots and pass through without a lot size.
func TestFloorTo(t *testing.T) {
	assert.Equal(t, "1.234", route.Decimal(route.FloorTo(rat(t, "1.23456"), "0.001")))
	assert.Equal(t, "0", route.Decimal(route.FloorTo(rat(t, "0.0009"), "0.001")))
	assert.Equal(t, "1.23456", route.Decimal(route.FloorTo(rat(t, "1.23456"), "")))
}

// TestInstruments checks every listed instrument is a routable kind on two different venues of the right kind.
func TestInstruments(t *testing.T) {
	seen := map[string]bool{}
	for _, in := range route.Instruments() {
		assert.False(t, seen[in.ID], "duplicate %s", in.ID)
		seen[in.ID] = true
		assert.Contains(t, []venue.MarketKind{venue.Perp, venue.Spot}, in.Kind, in.ID)
		require.GreaterOrEqual(t, len(in.Legs), 2, in.ID)
		venues := map[venue.Name]bool{}
		for _, l := range in.Legs {
			assert.False(t, venues[l.Venue], "%s lists %s twice", in.ID, l.Venue)
			venues[l.Venue] = true
			assert.NotContains(t, l.Symbol, ":", "%s routes a builder-deployed market", in.ID)
			if in.Kind == venue.Perp {
				assert.Contains(t, []venue.Name{venue.Hyperliquid, venue.Phoenix}, l.Venue, in.ID)
			} else {
				assert.Contains(t, []venue.Name{venue.Hyperliquid, venue.Jupiter}, l.Venue, in.ID)
			}
		}
	}
	btc, ok := route.Find("btc-perp")
	require.True(t, ok)
	assert.Equal(t, []route.Leg{{Venue: venue.Hyperliquid, Symbol: "BTC"}, {Venue: venue.Phoenix, Symbol: "BTC"}}, btc.Legs)
	sol, ok := route.Find("SOL/USDC")
	require.True(t, ok)
	assert.Equal(t, venue.Spot, sol.Kind)
	_, ok = route.Find("TSLA-PERP")
	assert.False(t, ok)
}

// TestDerive checks candidates join the same product across venues and never a stock, a prediction, a builder market or a perp with spot.
func TestDerive(t *testing.T) {
	crypto := map[string]string{"assetClass": "crypto"}
	markets := []venue.Market{
		{Venue: venue.Hyperliquid, Symbol: "BTC", Base: "BTC", Quote: "USDC", Kind: venue.Perp, Status: "active"},
		{Venue: venue.Phoenix, Symbol: "BTC", Base: "BTC", Quote: "USD", Kind: venue.Perp, Status: "active", Extra: crypto},
		{Venue: venue.Hyperliquid, Symbol: "USOL/USDC", Base: "USOL", Quote: "USDC", Kind: venue.Spot, Status: "active"},
		{Venue: venue.Jupiter, Symbol: "SOL/USDC", Base: "SOL", Quote: "USDC", Kind: venue.Spot, Status: "active", Extra: crypto},
		{Venue: venue.Phoenix, Symbol: "SOL", Base: "SOL", Quote: "USD", Kind: venue.Perp, Status: "active", Extra: crypto},
		{Venue: venue.Jupiter, Symbol: "TSLAx/USDC", Base: "TSLAx", Quote: "USDC", Kind: venue.Spot, Status: "active", Extra: map[string]string{"assetClass": "stock"}},
		{Venue: venue.Phoenix, Symbol: "TSLA", Base: "TSLA", Quote: "USD", Kind: venue.Perp, Status: "active", Extra: map[string]string{"assetClass": "stocks"}},
		{Venue: venue.Hyperliquid, Symbol: "xyz:TSLA", Base: "TSLA", Quote: "USDC", Kind: venue.Perp, Status: "active"},
		{Venue: venue.World, Symbol: "M1:YES", Base: "M1", Quote: "USDC", Kind: venue.Prediction, Status: "active"},
		{Venue: venue.JupiterPM, Symbol: "M1:YES", Base: "M1", Quote: "USDC", Kind: venue.Prediction, Status: "active"},
		{Venue: venue.Hyperliquid, Symbol: "ETH", Base: "ETH", Quote: "USDC", Kind: venue.Perp, Status: "closed"},
		{Venue: venue.Phoenix, Symbol: "ETH", Base: "ETH", Quote: "USD", Kind: venue.Perp, Status: "active", Extra: crypto},
	}
	got := route.Derive(markets)
	ids := []string{}
	for _, in := range got {
		ids = append(ids, in.ID)
	}
	assert.Equal(t, []string{"BTC-PERP", "SOL/USDC"}, ids)
	assert.Equal(t, []route.Leg{{Venue: venue.Hyperliquid, Symbol: "USOL/USDC"}, {Venue: venue.Jupiter, Symbol: "SOL/USDC"}}, got[1].Legs)
}
