package phoenix

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	sol "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// route describes one fake API path for tests: what it answers and an optional check on the request.
type route struct {
	method string
	path   string
	body   string
	status int
	check  func(t *testing.T, r *http.Request)
	reply  func(body map[string]any) string
}

// newTestClient starts a fake Phoenix server with the given routes and returns a client pointed at it.
func newTestClient(t *testing.T, routes ...route) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, rt := range routes {
			if rt.method == r.Method && rt.path == r.URL.Path {
				if rt.check != nil {
					rt.check(t, r)
				}
				if rt.status != 0 {
					w.WriteHeader(rt.status)
				}
				if rt.reply != nil {
					var body map[string]any
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					_, _ = io.WriteString(w, rt.reply(body))
					return
				}
				_, _ = io.WriteString(w, rt.body)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"not found"}`)
	}))
	t.Cleanup(srv.Close)
	cfg := testConfig()
	cfg.APIURL = srv.URL
	c, err := New(cfg, venue.HTTP{Base: srv.Client().Transport}, nil, zap.NewNop())
	require.NoError(t, err)
	return c
}

// testConfig returns the default Phoenix settings with a placeholder API address.
func testConfig() Config {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{}})
	if err != nil {
		panic(err)
	}
	cfg.APIURL, cfg.APIFallbackURLs = "http://127.0.0.1:1", nil
	return cfg
}

// marketJSON is a sample market reply used by the tests.
const marketJSON = `{"symbol":"SOL","assetId":1,"marketStatus":"active","marketPubkey":"Mkt","splinePubkey":"Spl","tickSize":100,"baseLotsDecimals":2,"takerFee":0.0005,"makerFee":0.0001,"leverageTiers":[{"maxLeverage":20,"maxSizeBaseLots":1000,"limitOrderRiskFactor":0.1},{"maxLeverage":10,"maxSizeBaseLots":5000,"limitOrderRiskFactor":0.1}],"isolatedOnly":false,"metadata":{"name":"Solana","assetClass":"crypto"}}`

// bookJSON is a sample order book reply used by the tests.
const bookJSON = `{"slot":42,"symbol":"SOL","bids":[[99.5,1],[99,2]],"asks":[[100.5,1],[101,3]],"mid":100}`

// stateJSON is a sample trader state reply used by the tests.
const stateJSON = `{"authority":"Auth","traderPdaIndex":0,"slot":1,"slotIndex":0,"snapshot":{"version":1,"capabilities":{},"makerFeeOverrideMultiplier":1,"takerFeeOverrideMultiplier":1,"subaccounts":[{"subaccountIndex":0,"sequence":1,"collateral":"500.5","margin":{"effectiveCollateral":{"value":510000000,"decimals":6,"ui":"x"},"withdrawableQuoteCollateral":{"value":300000000,"decimals":6,"ui":"x"},"unrealizedPnl":{"value":9500000,"decimals":6,"ui":"x"},"portfolioValue":{"value":510000000,"decimals":6,"ui":"x"},"initialMargin":{"value":200000000,"decimals":6,"ui":"x"},"maintenanceMargin":{"value":100000000,"decimals":6,"ui":"x"},"riskState":"healthy","riskTier":"safe","positions":{"SOL":{"positionValue":{"value":1000000000,"decimals":6,"ui":"x"},"initialMargin":{"value":200000000,"decimals":6,"ui":"x"},"liquidationPrice":{"value":805,"decimals":1,"ui":"x"}}}},"orders":[{"symbol":"SOL","orders":[{"orderSequenceNumber":"77","side":"ask","orderType":"limit","priceTicks":"1","priceUsd":"110","sizeRemainingLots":"250","initialSizeLots":"250","reduceOnly":false,"status":"open"}]}],"positions":[{"symbol":"SOL","basePositionLots":"-1050","entryPriceUsd":"100"}]}]}}`

// fakeSender stands in for the Solana client in tests and records what it was asked to send.
type fakeSender struct {
	sig      string
	err      error
	feePayer string
	ixs      []solana.Instruction
	policy   solana.Policy
	calls    int
	trade    signer.TradeInfo
	hasTrade bool
	move     signer.Collateral
	hasMove  bool
}

// SendInstructions records the call and returns the preset signature and error.
func (f *fakeSender) SendInstructions(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy) (string, error) {
	f.calls++
	f.trade, f.hasTrade = signer.TradeFrom(ctx)
	f.move, f.hasMove = signer.CollateralFrom(ctx)
	f.feePayer, f.ixs, f.policy = feePayer, ixs, policy
	return f.sig, f.err
}

// SendInstructionsVia records the call, hands the relay a stand-in signed transaction and returns what the relay says.
func (f *fakeSender) SendInstructionsVia(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy, relay solana.Relay) (string, error) {
	f.calls++
	f.trade, f.hasTrade = signer.TradeFrom(ctx)
	f.feePayer, f.ixs, f.policy = feePayer, ixs, policy
	sig, err := relay(ctx, []byte("signed by the wallet"))
	if err != nil {
		return "", err
	}
	return sig, f.err
}

// fixture holds a test wallet, its trader account addresses and an unrelated address.
type fixture struct {
	authority string
	traderPDA string
	childPDA  string
	other     string
}

// newFixture makes a fresh test wallet and works out its trader account addresses.
func newFixture(t *testing.T) fixture {
	t.Helper()
	auth := sol.NewWallet().PublicKey()
	prog := sol.MustPublicKeyFromBase58(testProgramID)
	parent, _, err := sol.FindProgramAddress([][]byte{[]byte("trader"), auth[:], {0, 0}}, prog)
	require.NoError(t, err)
	child, _, err := sol.FindProgramAddress([][]byte{[]byte("trader"), auth[:], {0, 3}}, prog)
	require.NoError(t, err)
	return fixture{authority: auth.String(), traderPDA: parent.String(), childPDA: child.String(), other: sol.NewWallet().PublicKey().String()}
}

// ixJSON builds a sample instruction in Phoenix's JSON form, with the first account as the signer.
func ixJSON(program string, keys ...string) string {
	metas := make([]string, 0, len(keys))
	for i, k := range keys {
		metas = append(metas, fmt.Sprintf(`{"pubkey":%q,"isSigner":%t,"isWritable":true}`, k, i == 0))
	}
	return fmt.Sprintf(`{"programId":%q,"keys":[%s],"data":[1,2,255]}`, program, strings.Join(metas, ","))
}

// cancelIxJSON builds Phoenix's cancel_conditional_order for a trader account, as conditional_order.rs lays it out.
func cancelIxJSON(t *testing.T, authority, trader string, index byte) string {
	t.Helper()
	p, err := newProgramAddresses(testProgramID, USDCMint)
	require.NoError(t, err)
	data := append(discCancelConditionalOrder[:], index, 1, 0)
	keys := []string{
		p.program.String(), p.logAuthority.String(), p.globalConfig.String(), trader, authority,
		sol.NewWallet().PublicKey().String(), sol.NewWallet().PublicKey().String(),
	}
	return rawIxJSON(testProgramID, keys, 4, data)
}

// testProgramID is the default Phoenix program id used in tests.
var testProgramID = testConfig().ProgramID

// TestEndToEnd walks the main flow: read markets and prices, read the account, quote, place orders, then cancel.
func TestEndToEnd(t *testing.T) {
	t.Run("markets", func(t *testing.T) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "]"},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
		)
		ms, err := c.Markets(context.Background())
		require.NoError(t, err)
		require.Len(t, ms, 1)
		assert.Equal(t, "SOL", ms[0].Symbol)
		assert.Equal(t, "0.01", ms[0].LotSize)
		assert.Equal(t, "20", ms[0].MaxLeverage)
		assert.Equal(t, "Solana", ms[0].Title)
		assert.Equal(t, venue.Perp, ms[0].Kind)

		m, err := c.Market(context.Background(), "sol-perp")
		require.NoError(t, err)
		assert.Equal(t, "SOL-PERP", m.Extra["perpSymbol"])

		_, err = c.Market(context.Background(), "NOPE")
		assert.ErrorIs(t, err, venue.ErrNotFound)
	})

	t.Run("order book and ticker", func(t *testing.T) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "]"},
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/market/SOL/stats/latest", body: `{"symbol":"SOL","timestamp_ms":"1700000000000","mark_price":60.03999999999999,"oracle_price":100.05,"prev_day_mark_price":95,"open_interest":1234.5,"day_volume_usd":1000000,"day_volume_base":10000,"current_funding_rate":0.30000000000000004,"eight_hour_funding_rate":0.0008,"annualized_funding_rate":0.876}`},
		)
		ob, err := c.OrderBook(context.Background(), "SOL-PERP", 1)
		require.NoError(t, err)
		assert.Equal(t, []venue.Level{{Price: "99.5", Size: "1"}}, ob.Bids)
		assert.Equal(t, []venue.Level{{Price: "100.5", Size: "1"}}, ob.Asks)
		assert.Equal(t, uint64(42), ob.Sequence)

		tk, err := c.Ticker(context.Background(), "SOL")
		require.NoError(t, err)
		assert.Equal(t, "60.04", tk.Mark, "floating point noise from Phoenix is rounded off")
		assert.Equal(t, "99.5", tk.BestBid)
		assert.Equal(t, "100.5", tk.BestAsk)
		assert.Equal(t, "0.3", tk.FundingRate)
		assert.Equal(t, time.UnixMilli(1700000000000).UTC(), tk.Time)
	})

	t.Run("trades and candles", func(t *testing.T) {
		c := newTestClient(t,
			route{
				method: http.MethodGet, path: "/v1/trades/SOL/fills", body: `{"data":[{"marketSymbol":"SOL","baseQty":"-0.02","quoteQty":"1.4564","price":"72.82","timestamp":"2026-12-02T09:01:01Z","transactionSignature":"sig1","instructionType":"PlaceMarketOrder"}],"hasMore":false}`,
				check: func(t *testing.T, r *http.Request) { assert.Equal(t, "5", r.URL.Query().Get("limit")) },
			},
			route{
				method: http.MethodGet, path: "/v1/candles/SOL", body: `[{"time":1700000000000,"open":1.5,"high":2,"low":1,"close":1.75,"volume":10}]`,
				check: func(t *testing.T, r *http.Request) {
					assert.Equal(t, "1h", r.URL.Query().Get("timeframe"))
					assert.Equal(t, "1700000000000", r.URL.Query().Get("startTime"))
				},
			},
		)
		tr, err := c.Trades(context.Background(), "SOL", 5)
		require.NoError(t, err)
		require.Len(t, tr, 1)
		assert.Equal(t, venue.Sell, tr[0].Side)
		assert.Equal(t, "0.02", tr[0].Size)

		cs, err := c.Candles(context.Background(), venue.CandleRequest{Symbol: "SOL-PERP", Interval: "1h", From: time.UnixMilli(1700000000000)})
		require.NoError(t, err)
		require.Len(t, cs, 1)
		assert.Equal(t, "1.75", cs[0].Close)
		assert.Equal(t, "10", cs[0].Volume)
	})

	t.Run("account", func(t *testing.T) {
		c := newTestClient(t,
			route{
				method: http.MethodGet, path: "/v1/trader/state/Auth", body: stateJSON,
				check: func(t *testing.T, r *http.Request) { assert.Equal(t, "0", r.URL.Query().Get("traderPdaIndex")) },
			},
			route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "]"},
			route{method: http.MethodGet, path: "/v1/trader/Auth/order-history", body: `{"data":[{"orderSequenceNumber":"5","marketSymbol":"SOL","status":"filled","side":"bid","isReduceOnly":false,"price":"100","baseQty":"1","remainingBaseQty":"0","filledBaseQty":"1","placedAt":"2026-12-01T00:00:00Z"}],"hasMore":false}`},
			route{method: http.MethodGet, path: "/v1/trader/Auth/trades-history", body: `{"data":[{"marketSymbol":"SOL","timestamp":"2026-12-01T00:00:00Z","baseLotsDelta":"1.5","price":"100","fees":"0.05","fillId":"f1","orderSequenceNumber":5,"realizedPnl":"0"}],"hasMore":false}`},
		)
		ctx := context.Background()
		st, err := c.AccountState(ctx, "Auth")
		require.NoError(t, err)
		assert.Equal(t, "510", st.Equity)
		assert.Equal(t, "300", st.Withdrawable)
		require.Len(t, st.Positions, 1)
		assert.Equal(t, venue.Sell, st.Positions[0].Side)
		assert.Equal(t, "10.5", st.Positions[0].Size)
		assert.Equal(t, "80.5", st.Positions[0].LiquidationPrice)
		assert.Equal(t, "500.5", st.Balances[0].Total)
		oo, err := c.OpenOrders(ctx, "Auth")
		require.NoError(t, err)
		require.Len(t, oo, 1)
		assert.Equal(t, "77", oo[0].OrderID)
		assert.Equal(t, venue.Sell, oo[0].Side)
		assert.Equal(t, "2.5", oo[0].Size)
		assert.True(t, oo[0].Time.IsZero())
		oh, err := c.OrderHistory(ctx, "Auth", 10)
		require.NoError(t, err)
		require.Len(t, oh, 1)
		assert.Equal(t, "filled", oh[0].Status)
		fs, err := c.Fills(ctx, "Auth", 10)
		require.NoError(t, err)
		require.Len(t, fs, 1)
		assert.Equal(t, "5", fs[0].OrderID)
		assert.Equal(t, "f1", fs[0].TradeID)
	})

	t.Run("quote", func(t *testing.T) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
		)
		q, err := c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "SOL", Side: venue.Buy, Size: "2"})
		require.NoError(t, err)
		assert.Equal(t, "100.75", q.Price)
		assert.Equal(t, "201.5", q.InAmount)
		assert.Equal(t, "2", q.OutAmount)
		assert.Equal(t, "0.10075", q.Fee)
		_, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "SOL", Side: venue.Sell, Size: "100"})
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	})

	t.Run("place market order with price bound", func(t *testing.T) {
		f := newFixture(t)
		var bodies []map[string]any
		echo := echoOrder(f, nil)
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{
				method: http.MethodPost, path: "/v1/ix/place-isolated-market-order-enhanced",
				reply: func(body map[string]any) string {
					bodies = append(bodies, body)
					return echo(body)
				},
			},
		)
		fs := &fakeSender{sig: "sig1"}
		c.sol = fs
		ctx := context.Background()
		req := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL-PERP", Side: venue.Buy, Type: venue.MarketOrder, Size: "0.25"}

		res, err := c.PlaceOrder(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "sig1", res.TxID)
		assert.Equal(t, statusSubmitted, res.Status)

		req.Slippage = "0.02"
		_, err = c.PlaceOrder(ctx, req)
		require.NoError(t, err)

		req.Side, req.Slippage = venue.Sell, ""
		_, err = c.PlaceOrder(ctx, req)
		require.NoError(t, err)

		require.Len(t, bodies, 3)
		assert.Equal(t, 10150.0, bodies[0]["maxPriceInTicks"])
		assert.Equal(t, 10251.0, bodies[1]["maxPriceInTicks"])
		assert.Equal(t, 9851.0, bodies[2]["maxPriceInTicks"])
		assert.Equal(t, "SOL", bodies[0]["symbol"])
		assert.Equal(t, 0.25, bodies[0]["quantity"])
		assert.NotContains(t, bodies[0], "feePayer")
		assert.NotContains(t, bodies[0], "transferAmount")

		assert.Equal(t, f.authority, fs.feePayer)
		assert.Equal(t, []string{testProgramID, solana.ComputeBudgetProgram}, fs.policy.AllowedPrograms)
		assert.Equal(t, []string{f.authority}, fs.policy.AllowedSigners)
		assert.Equal(t, uint64(2_000_000), fs.policy.MaxComputeUnitPrice)
		assert.Equal(t, uint64(50_000_000), fs.policy.MaxSOLSpend)

		for _, slip := range []string{"0.031", "-0.01", "abc"} {
			req.Slippage = slip
			_, err = c.PlaceOrder(ctx, req)
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, slip)
		}
		assert.Equal(t, 3, fs.calls)
	})

	t.Run("place limit order", func(t *testing.T) {
		f := newFixture(t)
		echo := echoOrder(f, nil)
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{
				method: http.MethodPost, path: limitWithConditionalsPath,
				reply: func(body map[string]any) string {
					assert.Equal(t, "bid", body["side"])
					assert.Equal(t, 150.5, body["price"])
					assert.Equal(t, true, body["isPostOnly"])
					assert.Equal(t, 12.5, body["targetLeverage"])
					assert.NotContains(t, body, "maxPriceInTicks")
					assert.NotContains(t, body, "tpSl")
					assert.NotContains(t, body, "sizePercent")
					assert.Equal(t, map[string]any{"side": "ask", "orderKind": "limit", "triggerPriceInTicks": 17000.0, "executionPriceInTicks": 17000.0}, body["greaterTrigger"])
					assert.Equal(t, map[string]any{"side": "ask", "orderKind": "ioc", "triggerPriceInTicks": 14000.0, "executionPriceInTicks": 13580.0}, body["lessTrigger"])
					return echo(body)
				},
			},
		)
		c.sol = &fakeSender{sig: "sig2"}
		res, err := c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{
			Account: f.authority, Symbol: "SOL-PERP", Side: venue.Buy, Type: venue.LimitOrder, Size: "0.25", Price: "150.50",
			TIF: venue.ALO, TakeProfit: "170", StopLoss: "140", Leverage: "12.5",
		})
		require.NoError(t, err)
		assert.Equal(t, "sig2", res.TxID)
		_, err = c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "1"})
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "1", Price: "1", Leverage: "0.00001"})
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	})

	t.Run("cancel", func(t *testing.T) {
		f := newFixture(t)
		c := newTestClient(t,
			route{
				method: http.MethodPost, path: "/v1/ix/cancel-conditional-order", body: `[` + cancelIxJSON(t, f.authority, f.childPDA, 3) + `]`,
				check: func(t *testing.T, r *http.Request) {
					var body cancelConditionalBody
					require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, 3, body.ConditionalOrderIndex)
					assert.Equal(t, "greater_than", body.ExecutionDirection)
				},
			},
		)
		ctx := context.Background()
		req := venue.CancelOrderRequest{Account: f.authority, Symbol: "SOL", OrderID: "cond:3:greater_than"}
		_, err := c.CancelOrder(ctx, req)
		assert.ErrorIs(t, err, venue.ErrNotConfigured)
		cs := &fakeSender{sig: "sigC"}
		c.sol = cs
		res, err := c.CancelOrder(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "sigC", res.TxID)
		assert.False(t, cs.hasTrade)
		assert.Equal(t, statusCancelSubmit, res.Status)
		for _, id := range []string{"cond:3:greaterThan", "cond:-1:less_than", "cond:x:less_than"} {
			_, err = c.CancelOrder(ctx, venue.CancelOrderRequest{Account: f.authority, Symbol: "SOL", OrderID: id})
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, id)
		}
		for _, id := range []string{"cond:3", "sl:greater_than", "-1", "1.5"} {
			_, err = c.CancelOrder(ctx, venue.CancelOrderRequest{Account: f.authority, Symbol: "SOL", OrderID: id})
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, id)
		}
	})
}

// TestFees checks a market's taker fee comes from the catalog and Phoenix orders carry no app fee.
func TestFees(t *testing.T) {
	c := newTestClient(t, route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "]"})
	got, err := c.Fees(context.Background(), "acct", "SOL-PERP")
	require.NoError(t, err)
	assert.Equal(t, venue.FeeRates{Venue: "0.0005", App: "0"}, got)
	_, err = c.Fees(context.Background(), "acct", "NOPE")
	assert.ErrorIs(t, err, venue.ErrNotFound)
}

// TestOrderSafety checks that unsafe inputs, unsafe instructions and unclear sends are handled without losing money.
func TestOrderSafety(t *testing.T) {
	t.Run("cancel refuses anything but the requested cancel", func(t *testing.T) {
		f := newFixture(t)
		order := rawIxJSON(testProgramID, []string{testProgramID, f.authority, f.childPDA}, 1, append(discPlaceMarketOrder[:], 2, 0, 0))
		for name, reply := range map[string]string{
			"place order":        `[` + order + `]`,
			"cancel and order":   `[` + cancelIxJSON(t, f.authority, f.childPDA, 3) + `,` + order + `]`,
			"other index":        `[` + cancelIxJSON(t, f.authority, f.childPDA, 4) + `]`,
			"another trader":     `[` + cancelIxJSON(t, f.authority, f.other, 3) + `]`,
			"two cancels":        `[` + cancelIxJSON(t, f.authority, f.childPDA, 3) + `,` + cancelIxJSON(t, f.authority, f.childPDA, 3) + `]`,
			"unknown phoenix ix": `[` + ixJSON(testProgramID, f.authority, f.childPDA) + `]`,
		} {
			c := newTestClient(t, route{method: http.MethodPost, path: "/v1/ix/cancel-conditional-order", body: reply})
			cs := &fakeSender{sig: "sigC"}
			c.sol = cs
			_, err := c.CancelOrder(context.Background(), venue.CancelOrderRequest{Account: f.authority, Symbol: "SOL", OrderID: "cond:3:greater_than"})
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
			assert.Zero(t, cs.calls, name)
		}
	})

	t.Run("numeric input bounds", func(t *testing.T) {
		for _, s := range []string{"1e999999999", "1/3", strings.Repeat("1", 33), "0x10", "1.2.3", ".", "-1", "0", "Inf", "NaN"} {
			_, err := parsePositive("size", s)
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, s)
		}
		v, err := parsePositive("size", strings.Repeat("1", 32))
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("1", 32), ratString(v))
		c := newTestClient(t)
		_, err = c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: "Auth", Symbol: "SOL", Side: venue.Buy, Type: venue.MarketOrder, Size: "1e999999999"})
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "SOL", Side: venue.Buy, Size: strings.Repeat("9", 40)})
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	})

	t.Run("price bound ticks", func(t *testing.T) {
		m := MarketConfig{Symbol: "SOL", TickSize: "100", BaseLotsDecimals: 2}
		ticks, err := priceBoundTicks(big.NewRat(1005, 10), big.NewRat(1, 100), venue.Buy, m)
		require.NoError(t, err)
		assert.Equal(t, uint64(10150), ticks)
		ticks, err = priceBoundTicks(big.NewRat(995, 10), big.NewRat(1, 100), venue.Sell, m)
		require.NoError(t, err)
		assert.Equal(t, uint64(9851), ticks)
		_, err = priceBoundTicks(big.NewRat(1, 1000), big.NewRat(0, 1), venue.Buy, m)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		m.TickSize = "0"
		_, err = priceBoundTicks(big.NewRat(1, 1), big.NewRat(0, 1), venue.Buy, m)
		assert.ErrorIs(t, err, venue.ErrUpstream)
	})

	t.Run("instruction validation", func(t *testing.T) {
		f := newFixture(t)
		c := newTestClient(t)
		decode := func(raw string) []apiInstruction {
			var out []apiInstruction
			require.NoError(t, json.Unmarshal([]byte(raw), &out))
			return out
		}
		ok := decode("[" + ixJSON(solana.ComputeBudgetProgram) + "," + ixJSON(testProgramID, f.authority, f.childPDA) + "]")
		for i := range ok[0].Keys {
			ok[0].Keys[i].IsSigner = false
		}
		ixs, err := c.toInstructions(f.authority, ok)
		require.NoError(t, err)
		require.Len(t, ixs, 2)
		assert.Equal(t, []byte{1, 2, 255}, ixs[1].Data)
		assert.True(t, ixs[1].Accounts[0].IsSigner)

		for name, raw := range map[string]string{
			"disallowed program": "[" + ixJSON(solana.TokenProgram, f.authority, f.traderPDA) + "]",
			"foreign signer":     "[" + ixJSON(testProgramID, f.other, f.traderPDA) + "]",
			"foreign trader pda": "[" + ixJSON(testProgramID, f.authority, f.other) + "]",
			"empty":              "[]",
		} {
			_, err := c.toInstructions(f.authority, decode(raw))
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
		}
		bad := decode("[" + ixJSON(testProgramID, f.authority, f.traderPDA) + "]")
		bad[0].Data = []int{256}
		_, err = c.toInstructions(f.authority, bad)
		assert.ErrorIs(t, err, venue.ErrUpstream)
		_, err = c.toInstructions("not-a-key", bad)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	})

	t.Run("unsafe builder output never sent", func(t *testing.T) {
		f := newFixture(t)
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{
				method: http.MethodPost, path: "/v1/ix/place-isolated-market-order-enhanced",
				body: `{"instructions":[` + ixJSON(solana.SystemProgram, f.authority, f.other) + `]}`,
			},
		)
		fs := &fakeSender{sig: "sig"}
		c.sol = fs
		_, err := c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.MarketOrder, Size: "1"})
		assert.ErrorIs(t, err, venue.ErrUpstream)
		assert.Zero(t, fs.calls)
	})

	t.Run("unconfirmed keeps signature", func(t *testing.T) {
		f := newFixture(t)
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{method: http.MethodPost, path: "/v1/ix/place-isolated-market-order-enhanced", reply: echoOrder(f, nil)},
		)
		req := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.MarketOrder, Size: "1", ClientID: "c1"}

		c.sol = &fakeSender{sig: "sigU", err: fmt.Errorf("confirm: %w", venue.ErrUnconfirmed)}
		res, err := c.PlaceOrder(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, venue.StatusPending, res.Status)
		assert.Equal(t, "sigU", res.TxID)
		assert.Equal(t, "c1", res.ClientID)

		c.sol = &fakeSender{sig: "sigF", err: venue.ErrRejected}
		res, err = c.PlaceOrder(context.Background(), req)
		assert.ErrorIs(t, err, venue.ErrRejected)
		assert.Equal(t, "sigF", res.TxID)

		c.sol = &fakeSender{err: venue.ErrUnconfirmed}
		_, err = c.PlaceOrder(context.Background(), req)
		assert.ErrorIs(t, err, venue.ErrUnconfirmed)
	})

	t.Run("without solana", func(t *testing.T) {
		c := newTestClient(t)
		_, err := c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: "Auth", Symbol: "SOL", Side: venue.Buy, Type: venue.MarketOrder, Size: "1"})
		assert.ErrorIs(t, err, venue.ErrNotConfigured)
		c, err = New(testConfig(), venue.HTTP{}, nil, zap.NewNop())
		require.NoError(t, err)
		assert.Nil(t, c.sol)
	})

	t.Run("account unknown market", func(t *testing.T) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/trader/state/Auth", body: stateJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: `[]`},
		)
		_, err := c.AccountState(context.Background(), "Auth")
		assert.ErrorIs(t, err, venue.ErrUpstream)
		_, err = c.OpenOrders(context.Background(), "Auth")
		assert.ErrorIs(t, err, venue.ErrUpstream)
	})
}

// TestKeyedEndpointNeverLeaksSecret checks that an API key in the URL works but never shows up in error messages.
func TestKeyedEndpointNeverLeaksSecret(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api-key") != "SECRET" || r.URL.Path != "/v2/key/v1/view/exchange/market/SOL" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = io.WriteString(w, marketJSON)
	}))
	t.Cleanup(srv.Close)
	cfg := testConfig()
	cfg.APIURL = srv.URL + "/v2/key?api-key=SECRET"
	c, err := New(cfg, venue.HTTP{}, nil, zap.NewNop())
	require.NoError(t, err)

	_, err = c.MarketConfig(context.Background(), "SOL")
	require.NoError(t, err)

	srv.Close()
	_, err = c.MarketConfig(context.Background(), "SOL")
	require.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), "SECRET")
	assert.NotContains(t, err.Error(), "/v2/key")
}

// TestErrorRedaction checks that error messages never include upstream details or the API address.
func TestErrorRedaction(t *testing.T) {
	const secret = "upstream-secret-detail"
	c := newTestClient(t,
		route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", status: http.StatusInternalServerError, body: secret},
		route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: `{"bad json ` + secret},
	)
	c.sol = &fakeSender{}
	_, err := c.MarketConfig(context.Background(), "SOL")
	require.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), secret)
	assert.NotContains(t, err.Error(), c.cfg.APIURL)
	assert.Contains(t, err.Error(), "500")

	pc := newTestClient(t,
		route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
		route{method: http.MethodPost, path: "/v1/ix/place-isolated-limit-order-enhanced", status: http.StatusBadRequest, body: `{"error":"` + secret + `"}`},
	)
	pc.sol = &fakeSender{}
	_, err = pc.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: "Auth", Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "1", Price: "1"})
	require.ErrorIs(t, err, venue.ErrInvalidOrder)
	assert.NotContains(t, err.Error(), secret)

	_, err = c.Markets(context.Background())
	require.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), secret)

	c.cfg.APIURL = "http://127.0.0.1:1/?token=" + secret
	_, err = c.Markets(context.Background())
	require.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), secret)
	assert.NotContains(t, err.Error(), "127.0.0.1:1")
}

// TestConfigValidate checks that the default settings pass and each bad setting is caught.
func TestConfigValidate(t *testing.T) {
	require.NoError(t, testConfig().Validate())
	for name, mut := range map[string]func(*Config){
		"no endpoints":     func(c *Config) { c.APIURL = "" },
		"userinfo in url":  func(c *Config) { c.APIURL = "https://user:pw@perp-api.phoenix.trade" },
		"bad program":      func(c *Config) { c.ProgramID = "nope" },
		"pda index":        func(c *Config) { c.TraderPDAIndex = 256 },
		"max slippage":     func(c *Config) { c.MaxSlippage = "1" },
		"default too high": func(c *Config) { c.DefaultSlippage = "0.05" },
		"response limit":   func(c *Config) { c.MaxResponseBytes = 0 },
		"max leverage":     func(c *Config) { c.MaxLeverage = "0" },
		"usdc mint":        func(c *Config) { c.USDCMint = "nope" },
	} {
		cfg := testConfig()
		mut(&cfg)
		assert.ErrorIs(t, cfg.Validate(), venue.ErrNotConfigured, name)
	}
}

// testOrder is the order instruction a fake Phoenix API answers with, which tests can tamper with.
type testOrder struct {
	disc         [8]byte
	kind         byte
	side         byte
	price        uint64
	noPrice      bool
	lots         uint64
	quoteLots    uint64
	hasQuoteLots bool
	minBase      uint64
	minQuote     uint64
	flags        byte
	signer       string
	trader       string
	orderbook    string
	legs         []testLeg
	extra        []string
	bare         bool
}

// encodePacket writes an order packet the way rise-public's order_packet.rs lays it out, independently of the decoder.
func (o testOrder) encodePacket() []byte {
	u64 := func(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }
	out := []byte{o.kind, o.side}
	switch o.kind {
	case packetPostOnly:
		out = append(out, u64(o.price)...)
		out = append(out, u64(o.lots)...)
		out = append(out, make([]byte, 16)...)
		out = append(out, 0, 0)
	case packetLimit:
		out = append(out, u64(o.price)...)
		out = append(out, u64(o.lots)...)
		out = append(out, 0, 0)
		out = append(out, make([]byte, 16)...)
		out = append(out, 0)
	default:
		if o.noPrice {
			out = append(out, 0)
		} else {
			out = append(out, 1)
			out = append(out, u64(o.price)...)
		}
		out = append(out, u64(o.lots)...)
		if o.hasQuoteLots {
			out = append(out, 1)
			out = append(out, u64(o.quoteLots)...)
		} else {
			out = append(out, 0)
		}
		out = append(out, u64(o.minBase)...)
		out = append(out, u64(o.minQuote)...)
		out = append(out, 0, 0)
		out = append(out, make([]byte, 16)...)
		out = append(out, 0)
	}
	return append(out, o.flags, 0)
}

// testLeg is one trigger leg of a conditional order in a fake Phoenix reply; a zero exec executes at the trigger.
type testLeg struct {
	direction byte
	side      byte
	ticks     uint64
	kind      byte
	exec      uint64
}

// legBytes writes the greater and less Option<TriggerOrderParams> the way conditional_order.rs lays them out, each slot
// holding the first leg with that direction.
func legBytes(legs ...testLeg) []byte {
	var data []byte
	for _, slot := range []byte{triggerGreater, triggerLess} {
		i := slices.IndexFunc(legs, func(l testLeg) bool { return l.direction == slot })
		if i < 0 {
			data = append(data, 0)
			continue
		}
		l := legs[i]
		data = append(data, 1, l.direction, l.side, l.kind)
		data = binary.LittleEndian.AppendUint64(data, l.ticks)
		data = binary.LittleEndian.AppendUint64(data, cmp.Or(l.exec, l.ticks))
	}
	return data
}

// conditionalIxJSON lays out a place_position_conditional_order, or with attached a place_attached_conditional_order,
// on the fixture's child trader account the way conditional_order.rs does, with size the position order's two
// trailing Borsh options.
func conditionalIxJSON(f fixture, attached bool, size []byte, legs ...testLeg) string {
	disc := discPlacePositionConditional
	keys := []string{testProgramID, "Log", "Glob", f.authority, f.childPDA, "Pam", "Gti", "Atb", "Mkt", "Spl", f.authority, "Cond", "Sys"}
	signerIdx := 3
	if attached {
		disc = discPlaceAttachedConditional
		keys = []string{testProgramID, "Log", "Glob", f.childPDA, f.authority, "Mkt", "Cond", "Payer", "Gti", "Atb", "Sys"}
		signerIdx = 4
	}
	data := append([]byte{}, disc[:]...)
	if attached {
		data = append(data, make([]byte, 16)...)
	}
	data = binary.LittleEndian.AppendUint32(data, 1)
	data = append(data, legBytes(legs...)...)
	if !attached {
		data = append(data, size...)
	}
	return rawIxJSON(testProgramID, keys, signerIdx, data)
}

// ixJSON renders the order alone as a Phoenix API instruction; with legs it is a place_limit_order_with_conditionals
// carrying them, with the payer, conditional orders account and system program conditional_order.rs appends.
func (o testOrder) ixJSON() string {
	keys := []string{testProgramID, "Log", "Glob", o.signer, o.trader, "Pam", "Gti", "Atb", o.orderbook, "Spl"}
	data := append(o.disc[:], o.encodePacket()...)
	if o.legs != nil {
		keys = append(keys, o.signer, "Cond", "Sys")
		data = append(append(data, make([]byte, slotLen)...), legBytes(o.legs...)...)
	}
	return rawIxJSON(testProgramID, keys, 3, data)
}

// json renders the order as a Phoenix API reply followed by any extra instructions.
func (o testOrder) json() string {
	list := `[` + strings.Join(append([]string{o.ixJSON()}, o.extra...), ",") + `]`
	if o.bare {
		return list
	}
	return `{"instructions":` + list + `}`
}

// bodyLegs reads the greaterTrigger and lessTrigger of an order request back as the legs Phoenix would place.
func bodyLegs(body map[string]any) []testLeg {
	var legs []testLeg
	for direction, key := range []string{"greaterTrigger", "lessTrigger"} {
		t, ok := body[key].(map[string]any)
		if !ok {
			continue
		}
		l := testLeg{direction: byte(direction), ticks: uint64(t["triggerPriceInTicks"].(float64)), exec: uint64(t["executionPriceInTicks"].(float64))}
		if t["side"] == "ask" {
			l.side = sideAsk
		}
		if t["orderKind"] == "limit" {
			l.kind = legKindLimit
		}
		legs = append(legs, l)
	}
	return legs
}

// rawIxJSON builds an instruction in Phoenix's JSON form with the given data and one signer at signerIdx.
func rawIxJSON(program string, keys []string, signerIdx int, data []byte) string {
	metas := make([]string, 0, len(keys))
	for i, k := range keys {
		metas = append(metas, fmt.Sprintf(`{"pubkey":%q,"isSigner":%t,"isWritable":true}`, k, i == signerIdx))
	}
	ints := make([]string, 0, len(data))
	for _, b := range data {
		ints = append(ints, fmt.Sprint(b))
	}
	return fmt.Sprintf(`{"programId":%q,"keys":[%s],"data":[%s]}`, program, strings.Join(metas, ","), strings.Join(ints, ","))
}

// echoOrder answers an order request with the faithful order instruction for it and its requested legs, after an
// optional tamper: a limit order's legs ride in a place_limit_order_with_conditionals answered as a bare list, a market
// order's in a place_position_conditional_order sized by the request's sizePercent.
func echoOrder(f fixture, mutate func(*testOrder)) func(body map[string]any) string {
	return func(body map[string]any) string {
		o := testOrder{disc: discPlaceLimitOrder, kind: packetLimit, signer: f.authority, trader: f.childPDA, orderbook: "Mkt"}
		if body["side"] == "ask" {
			o.side = sideAsk
		}
		o.lots = uint64(math.Round(body["quantity"].(float64) * 100))
		switch {
		case body["maxPriceInTicks"] != nil:
			o.disc, o.kind, o.price = discPlaceMarketOrder, packetImmediateOrCancel, uint64(body["maxPriceInTicks"].(float64))
		case body["isPostOnly"] == true:
			o.kind, o.price = packetPostOnly, uint64(math.Round(body["price"].(float64)*100))
		default:
			o.price = uint64(math.Round(body["price"].(float64) * 100))
		}
		if body["isReduceOnly"] == true {
			o.flags = orderFlagReduceOnly
		}
		if legs := bodyLegs(body); legs != nil {
			if body["maxPriceInTicks"] == nil {
				o.disc, o.legs, o.bare = discPlaceLimitWithConditionals, legs, true
			} else {
				o.extra = []string{conditionalIxJSON(f, false, []byte{0, 1, byte(body["sizePercent"].(float64))}, legs...)}
			}
		}
		if mutate != nil {
			mutate(&o)
		}
		return o.json()
	}
}

// TestSourceVectors pins the ported constants, PDAs and instruction bytes to rise-public's own fixtures and tests.
func TestSourceVectors(t *testing.T) {
	t.Run("discriminators match sdk-instruction-fixtures.json", func(t *testing.T) {
		for name, want := range map[string]string{
			"place_market_order":                  "5a76c0fcc0632791",
			"place_limit_order":                   "6cb021ba92e501c5",
			"withdraw_funds":                      "f1241d6fd01f68d9",
			"deposit_funds":                       "ca2734d33514fa58",
			"register_trader":                     "4bf3e0a701053320",
			"deposit":                             "f223c68952e1f2b6",
			"withdraw":                            "b712469c946da122",
			"transfer_collateral":                 hex.EncodeToString(discTransferCollateral[:]),
			"withdraw_to_target_leverage":         hex.EncodeToString(discWithdrawToTargetLeverage[:]),
			"transfer_collateral_child_to_parent": hex.EncodeToString(discTransferChildToParent[:]),
			"place_limit_order_with_conditionals": "5f2d44a8e8dad25c",
		} {
			d := discriminator(name)
			assert.Equal(t, want, hex.EncodeToString(d[:]), name)
		}
		for disc, want := range map[[8]byte]string{discDepositFunds: "ca2734d33514fa58", discWithdrawFunds: "f1241d6fd01f68d9", discRegisterTrader: "4bf3e0a701053320", discEmberDeposit: "f223c68952e1f2b6", discEmberWithdraw: "b712469c946da122", discPlaceMarketOrder: "5a76c0fcc0632791", discPlaceLimitOrder: "6cb021ba92e501c5", discPlaceLimitWithConditionals: "5f2d44a8e8dad25c"} {
			assert.Equal(t, want, hex.EncodeToString(disc[:]))
		}
	})

	t.Run("limit order with conditionals decodes instructions.json", func(t *testing.T) {
		data, err := hex.DecodeString("5f2d44a8e8dad25c0100e80300000000000064000000000000000000000000000000000000000000000000000000000000000000000000010001004c040000000000004b040000000000000101010084030000000000008303000000000000")
		require.NoError(t, err)
		require.Equal(t, discPlaceLimitWithConditionals, [8]byte(data[:8]))
		p, legs, err := decodeLimitWithConditionals(data[8:])
		require.NoError(t, err)
		assert.Equal(t, orderPacket{kind: packetLimit, side: sideBid, price: 1000, hasPrice: true, baseLots: 100}, p)
		assert.Equal(t, []triggerOrder{
			{slot: triggerGreater, direction: triggerGreater, side: sideAsk, kind: legKindIOC, triggerTicks: 1100, executionTicks: 1099},
			{slot: triggerLess, direction: triggerLess, side: sideAsk, kind: legKindIOC, triggerTicks: 900, executionTicks: 899},
		}, legs)
		_, _, err = decodeLimitWithConditionals(append(data[8:], 0))
		assert.Error(t, err)
		_, _, err = decodeLimitWithConditionals(append(slices.Clone(data[8:len(data)-40]), 0, 0))
		assert.Error(t, err, "a limit order with conditionals needs at least one trigger")
	})

	t.Run("limit order with conditionals accounts follow conditional_order.rs", func(t *testing.T) {
		f := newFixture(t)
		o := testOrder{disc: discPlaceLimitWithConditionals, kind: packetLimit, lots: 100, price: 1000, signer: f.authority, trader: f.childPDA, orderbook: "Mkt", legs: []testLeg{{triggerGreater, sideAsk, 1100, legKindLimit, 1100}}}
		var ix apiInstruction
		require.NoError(t, json.Unmarshal([]byte(o.ixJSON()), &ix))
		require.Len(t, ix.Keys, withConditionalsAccountsMin)
		assert.Equal(t, f.authority, ix.Keys[3].Pubkey)
		assert.Equal(t, f.childPDA, ix.Keys[4].Pubkey)
		assert.Equal(t, "Mkt", ix.Keys[len(ix.Keys)-5].Pubkey)
	})

	t.Run("stop-loss execution never goes past max slippage", func(t *testing.T) {
		m := MarketConfig{Symbol: "SOL", TickSize: "100", BaseLotsDecimals: 2}
		slip := big.NewRat(3, 100)
		for ticks := int64(1); ticks <= 20_000; ticks += 7 {
			price := new(big.Rat).SetFrac64(ticks*2+1, 200)
			for _, closing := range []venue.Side{venue.Sell, venue.Buy} {
				leg, err := bracketLeg(ratString(price), triggerLess, closing, slip, m)
				require.NoError(t, err)
				trigger, exec := new(big.Rat).SetUint64(leg.triggerTicks), new(big.Rat).SetUint64(leg.executionTicks)
				moved := new(big.Rat).Quo(new(big.Rat).Sub(exec, trigger), trigger)
				one := new(big.Rat).Quo(big.NewRat(1, 1), trigger)
				if closing == venue.Sell {
					require.True(t, moved.Sign() <= 0 && new(big.Rat).Neg(moved).Cmp(slip) <= 0, "sell %s: %d -> %d", price.FloatString(3), leg.triggerTicks, leg.executionTicks)
					require.True(t, new(big.Rat).Add(new(big.Rat).Neg(moved), one).Cmp(slip) > 0 || leg.executionTicks == 1, "sell bound is the furthest whole tick")
					require.Equal(t, byte(sideAsk), leg.side)
				} else {
					require.True(t, moved.Sign() >= 0 && moved.Cmp(slip) <= 0, "buy %s: %d -> %d", price.FloatString(3), leg.triggerTicks, leg.executionTicks)
					require.True(t, new(big.Rat).Add(moved, one).Cmp(slip) > 0, "buy bound is the furthest whole tick")
					require.Equal(t, byte(sideBid), leg.side)
				}
				require.Equal(t, byte(legKindIOC), leg.kind)
			}
		}
		tp, err := bracketLeg("170.005", triggerGreater, venue.Sell, nil, m)
		require.NoError(t, err)
		assert.Equal(t, triggerOrder{slot: triggerGreater, direction: triggerGreater, side: sideAsk, kind: legKindLimit, triggerTicks: 17001, executionTicks: 17001}, *tp, "a sell trigger rounds up as order_price_to_ticks rounds an ask")
		tp, err = bracketLeg("130.005", triggerLess, venue.Buy, nil, m)
		require.NoError(t, err)
		assert.Equal(t, uint64(13000), tp.triggerTicks, "a buy trigger rounds down as order_price_to_ticks rounds a bid")
	})

	t.Run("program addresses match constants.ts and default-localnet.json", func(t *testing.T) {
		p, err := newProgramAddresses("EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih", USDCMint)
		require.NoError(t, err)
		assert.Equal(t, "GdxfTLSsdSY37G6fZoYtdGDSfgFnbT2EmRpuePZxWShS", p.logAuthority.String())
		assert.Equal(t, "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ", p.globalConfig.String())
		assert.Equal(t, "6ur7v6AXNpnHeEb6xuk7PyezvZ1i5GrgYyWZkNCpzbRz", p.emberState.String())
		assert.Equal(t, "FKcEb4TdPDTRuMnQDpSEPQBcrm15S73xiUD6Qf8ZLUkq", p.emberVault.String())
		beta, err := newProgramAddresses("phDEVv4w6BcfkLrLNeXr8HhhgQxnxziVGXpGPcaadMf", "DPTSTVhvfzQhY8pAJL5EeqfZxf9aNKTmHErfG4R3Z1SE")
		require.NoError(t, err)
		assert.Equal(t, "8Q1zeC7qAPUhJ2ncHAW8N1TGcpMVDsSxdSBPLaE8G2ab", beta.logAuthority.String())
		assert.Equal(t, "3CkM38UaZW6nyTJku4ABE5jjS5AComQErrkd55LGTfxa", beta.globalConfig.String())
		assert.Equal(t, "HVpfk2HMkR85rvaXezoNjXfB5J4ds4PurSfi6n4DPm2Z", beta.emberState.String())
	})

	t.Run("pdas match default-localnet.json and pda-addresses.test.ts", func(t *testing.T) {
		prog := sol.MustPublicKeyFromBase58("EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih")
		assert.Equal(t, localnet.globalVault, pda(prog, []byte(seedVault), sol.MustPublicKeyFromBase58(localnet.phoenixMint).Bytes()).String())
		assert.Equal(t, localnet.gti, arenaAddress(prog, seedGlobalTraderIndex, 0).String())
		assert.Equal(t, localnet.atb, arenaAddress(prog, seedActiveTraderBuffer, 0).String())
		assert.Equal(t, "4UswZSTcY6CGu6tTLFzjG95CZqm2hp39US22uViiW5ob", arenaAddress(prog, seedGlobalTraderIndex, 1).String())
		assert.Equal(t, "9A4sNR4yXPN5LWDKKSfarJz9xvt5KAFXiTajFhzoEVAR", arenaAddress(prog, seedGlobalTraderIndex, 256).String())
		assert.Equal(t, "GdEPmjgrFJhJ6bUnYMgE6DEie7zonKDf4UQuaZ2TxChb", arenaAddress(prog, seedActiveTraderBuffer, 1).String())
		assert.Equal(t, "5uUyGLNX3Sx2B7UZLvus691uZD6aBdrQwgdtA4byEaBT", arenaAddress(prog, seedActiveTraderBuffer, 256).String())
		taker := sol.MustPublicKeyFromBase58(localnet.taker)
		assert.Equal(t, localnet.takerTrader, traderAddress(prog, taker, 0, 0).String())
		assert.Equal(t, localnet.takerUSDCATA, ataAddress(taker, sol.MustPublicKeyFromBase58(localnet.fakeUSDC)).String())
		assert.Equal(t, localnet.takerPhoenixATA, ataAddress(taker, sol.MustPublicKeyFromBase58(localnet.phoenixMint)).String())
	})

	t.Run("instructions match seedTaker0Collateral in default-localnet.json", func(t *testing.T) {
		p, k := localnetAddresses(t)
		taker, admin := sol.MustPublicKeyFromBase58(localnet.taker), sol.MustPublicKeyFromBase58(localnet.admin)
		const amount = 10_000_000_000_000

		assertIx(t, createATAIdempotentIx(admin, taker, k.canonicalMint), solana.AssociatedTokenProgram, "01",
			"CFupopDymBDnia6zh8vRxY6oKJp8WPaKahv4ooFebyEw SW", localnet.takerPhoenixATA+" -W", localnet.taker+" --", localnet.phoenixMint+" --",
			"11111111111111111111111111111111 --", solana.TokenProgram+" --")
		assertIx(t, p.emberDepositIx(taker, k.canonicalMint, amount), EmberProgramID, "f223c68952e1f2b600a0724e18090000",
			localnet.taker+" S-", "6ur7v6AXNpnHeEb6xuk7PyezvZ1i5GrgYyWZkNCpzbRz --", localnet.fakeUSDC+" --", localnet.phoenixMint+" -W",
			localnet.takerUSDCATA+" -W", localnet.takerPhoenixATA+" -W", "FKcEb4TdPDTRuMnQDpSEPQBcrm15S73xiUD6Qf8ZLUkq -W", solana.TokenProgram+" --")
		assertIx(t, p.registerTraderIx(admin, taker, 0, 0, crossMarginMaxPosition), testProgramID, "4bf3e0a70105332080000000000000000000",
			testProgramID+" --", "GdxfTLSsdSY37G6fZoYtdGDSfgFnbT2EmRpuePZxWShS --", "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ --",
			"CFupopDymBDnia6zh8vRxY6oKJp8WPaKahv4ooFebyEw SW", localnet.taker+" --", localnet.takerTrader+" -W", "11111111111111111111111111111111 --")
		assertIx(t, p.depositFundsIx(taker, sol.MustPublicKeyFromBase58(localnet.takerTrader), k, amount), testProgramID, "ca2734d33514fa5800a0724e18090000",
			testProgramID+" --", "GdxfTLSsdSY37G6fZoYtdGDSfgFnbT2EmRpuePZxWShS --", "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ -W",
			localnet.taker+" S-", localnet.takerPhoenixATA+" -W", localnet.takerTrader+" -W", localnet.globalVault+" -W", solana.TokenProgram+" --",
			localnet.gti+" -W", localnet.atb+" -W")
	})

	t.Run("withdraw instructions follow withdraw_funds.rs, spl_approve.rs and ember_withdraw.rs", func(t *testing.T) {
		p, k := localnetAddresses(t)
		taker, trader := sol.MustPublicKeyFromBase58(localnet.taker), sol.MustPublicKeyFromBase58(localnet.takerTrader)
		ixs := p.withdrawIxs(taker, trader, k, 1_000_000)
		require.Len(t, ixs, 5)
		assertIx(t, ixs[1], solana.TokenProgram, "0440420f0000000000",
			localnet.takerPhoenixATA+" -W", "6ur7v6AXNpnHeEb6xuk7PyezvZ1i5GrgYyWZkNCpzbRz --", localnet.taker+" S-")
		assertIx(t, ixs[2], solana.AssociatedTokenProgram, "01",
			localnet.taker+" SW", localnet.takerUSDCATA+" -W", localnet.taker+" --", localnet.fakeUSDC+" --",
			"11111111111111111111111111111111 --", solana.TokenProgram+" --")
		assertIx(t, ixs[3], testProgramID, "f1241d6fd01f68d940420f0000000000",
			testProgramID+" --", "GdxfTLSsdSY37G6fZoYtdGDSfgFnbT2EmRpuePZxWShS --", "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ -W",
			localnet.taker+" S-", localnet.takerTrader+" -W", localnet.perpAssetMap+" -W", localnet.globalVault+" -W", localnet.takerPhoenixATA+" -W",
			solana.TokenProgram+" --", localnet.gti+" -W", localnet.atb+" -W", localnet.withdrawQueue+" -W")
		assertIx(t, ixs[4], EmberProgramID, "b712469c946da1220140420f0000000000",
			localnet.taker+" S-", "6ur7v6AXNpnHeEb6xuk7PyezvZ1i5GrgYyWZkNCpzbRz --", localnet.fakeUSDC+" --", localnet.phoenixMint+" -W",
			localnet.takerUSDCATA+" -W", localnet.takerPhoenixATA+" -W", "FKcEb4TdPDTRuMnQDpSEPQBcrm15S73xiUD6Qf8ZLUkq -W", solana.TokenProgram+" --")
	})
}

// localnet holds the addresses of rise-public's test-fixtures/default-localnet.json used as vectors.
var localnet = struct {
	admin, taker, takerTrader, takerUSDCATA, takerPhoenixATA, fakeUSDC, phoenixMint string
	globalVault, gti, atb, perpAssetMap, withdrawQueue                              string
}{
	admin: "CFupopDymBDnia6zh8vRxY6oKJp8WPaKahv4ooFebyEw", taker: "7isfNVgkf2Wz22DRuB1Yipdk7pLz3wVG8vroJCCQpVKX",
	takerTrader: "GHkq1eHeZGi96RmGPZ23e3BDEcdfpPzsPwpYdm17SWgc", takerUSDCATA: "3GZzGngsEc9fLD2C8VJuzE57nULwUJUrA2gLhDHy1bSm",
	takerPhoenixATA: "9jWJtznQEpViojse6fpk5dS8Kuo6KUtujbXDk6DYPUGv", fakeUSDC: "CN3tY5cGA7CwgEZsgdTW7FaLXkK9NkdtDbb9ix6U11vT",
	phoenixMint: "3Jht9GbHnD4q4jdMuLs9Z4dBBwCkLjugrEBVh8SE2Bfz", globalVault: "99DGXmqavGrSBB67bnHySiAoU8u4aQWxCCFGp45XwRnz",
	gti: "HCrPXLByGqRh2szQi3gj7oRdRVBNi1gccAyn4CQCT3HK", atb: "2U32rSzzrQS3eVmGHsnbw5kcqKF3wQXpHGd3hMq5YJok",
	perpAssetMap: "2yLiFHyZiTj6339LJfn8PJfZPNpxdtDsq6iXi8A7Xt67", withdrawQueue: "E2PdNFupWRyfTersboFbTKroQ7hLvcZtgzNQ81buCDbT",
}

// localnetKeysJSON is an exchange keys reply carrying the localnet fixture's accounts.
var localnetKeysJSON = fmt.Sprintf(`{"programId":%q,"globalConfig":"2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ","currentAuthorities":{},"pendingAuthorities":{},"canonicalMint":%q,"globalVault":%q,"perpAssetMap":%q,"globalTraderIndex":[%q],"activeTraderBuffer":[%q],"withdrawQueue":%q}`,
	"EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih", localnet.phoenixMint, localnet.globalVault, localnet.perpAssetMap, localnet.gti, localnet.atb, localnet.withdrawQueue)

// localnetAddresses returns the program accounts and checked exchange keys of the localnet fixture, with its fake USDC.
func localnetAddresses(t *testing.T) (programAddresses, exchangeKeys) {
	t.Helper()
	p, err := newProgramAddresses(testProgramID, localnet.fakeUSDC)
	require.NoError(t, err)
	var v exchangeKeysView
	require.NoError(t, json.Unmarshal([]byte(localnetKeysJSON), &v))
	c := &Client{}
	k, err := checkExchangeKeys(v, p, c.arenaSet(p.program))
	require.NoError(t, err)
	return p, k
}

// assertIx checks an instruction's program, hex data and accounts, each given as "pubkey SW" with S signer and W writable or "-".
func assertIx(t *testing.T, ix solana.Instruction, program, dataHex string, accounts ...string) {
	t.Helper()
	assert.Equal(t, program, ix.ProgramID)
	assert.Equal(t, dataHex, hex.EncodeToString(ix.Data))
	got := make([]string, 0, len(ix.Accounts))
	for _, a := range ix.Accounts {
		flags := []byte("--")
		if a.IsSigner {
			flags[0] = 'S'
		}
		if a.IsWritable {
			flags[1] = 'W'
		}
		got = append(got, a.Pubkey+" "+string(flags))
	}
	assert.Equal(t, accounts, got)
}

// TestOrderHardening checks that an order Phoenix's API built differently from the request is never signed, and the leverage cap.
func TestOrderHardening(t *testing.T) {
	f := newFixture(t)
	market := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.MarketOrder, Size: "1", Leverage: "5"}
	limit := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Sell, Type: venue.LimitOrder, Size: "1", Price: "150", ReduceOnly: true}
	var sentBody map[string]any
	place := func(t *testing.T, req venue.PlaceOrderRequest, mutate func(*testOrder)) (*fakeSender, error) {
		path := "/v1/ix/place-isolated-market-order-enhanced"
		switch {
		case req.Type == venue.LimitOrder && (req.TakeProfit != "" || req.StopLoss != ""):
			path = limitWithConditionalsPath
		case req.Type == venue.LimitOrder:
			path = "/v1/ix/place-isolated-limit-order-enhanced"
		}
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{method: http.MethodPost, path: path, reply: func(body map[string]any) string {
				sentBody = body
				return echoOrder(f, mutate)(body)
			}},
		)
		fs := &fakeSender{sig: "sig"}
		c.sol = fs
		_, err := c.PlaceOrder(context.Background(), req)
		return fs, err
	}
	leverageIx := func(bps uint64) string {
		return rawIxJSON(testProgramID, []string{testProgramID, f.authority, f.childPDA}, 1, binary.LittleEndian.AppendUint64(discWithdrawToTargetLeverage[:], bps))
	}
	transferIx := func(src, dst string) string {
		keys := []string{testProgramID, "Log", "Global", f.authority, src, dst, "AssetMap"}
		return rawIxJSON(testProgramID, keys, 3, binary.LittleEndian.AppendUint64(discTransferCollateral[:], 1_000_000))
	}

	t.Run("faithful orders are signed with trade info", func(t *testing.T) {
		opening := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "2", Price: "150.25", Leverage: "5"}
		for _, tc := range []struct {
			req      venue.PlaceOrderRequest
			notional string
		}{
			{req: market, notional: "102"},
			{req: opening, notional: "301"},
			{req: limit},
		} {
			fs, err := place(t, tc.req, func(o *testOrder) { o.extra = []string{transferIx(f.traderPDA, f.childPDA), leverageIx(50_000)} })
			require.NoError(t, err)
			assert.Equal(t, 1, fs.calls)
			require.True(t, fs.hasTrade)
			assert.Equal(t, "SOL", fs.trade.Market)
			assert.Equal(t, tc.req.ReduceOnly, fs.trade.ReduceOnly)
			assert.Equal(t, tc.notional, fs.trade.NotionalUSDC, "an opening order names the most USDC it moves, rounded up")
		}
	})

	t.Run("spend is the full notional the signer sees", func(t *testing.T) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON},
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
		)
		opening := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "2", Price: "150.25", Leverage: "5"}
		short := opening
		short.Side, short.Leverage = venue.Sell, "10"
		for _, tc := range []struct {
			req   venue.PlaceOrderRequest
			spend string
		}{
			{req: market, spend: "102"},
			{req: opening, spend: "301"},
			{req: short, spend: "301"},
			{req: limit, spend: "0"},
		} {
			got, err := c.SpendUSD(context.Background(), tc.req)
			require.NoError(t, err)
			assert.Equal(t, tc.spend, got, "leverage never shrinks what an order counts")
		}
		_, err := c.SpendUSD(context.Background(), venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: "up", Type: venue.MarketOrder, Size: "1"})
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
	})

	for name, tc := range map[string]struct {
		req    venue.PlaceOrderRequest
		mutate func(*testOrder)
	}{
		"flipped side":                    {market, func(o *testOrder) { o.side = sideAsk }},
		"bigger size":                     {market, func(o *testOrder) { o.lots++ }},
		"worse market bound":              {market, func(o *testOrder) { o.price++ }},
		"no market bound":                 {market, func(o *testOrder) { o.noPrice = true }},
		"limit instead of market":         {market, func(o *testOrder) { o.disc, o.kind = discPlaceLimitOrder, packetLimit }},
		"worse limit price":               {limit, func(o *testOrder) { o.price-- }},
		"dropped reduce only":             {limit, func(o *testOrder) { o.flags = 0 }},
		"other market":                    {market, func(o *testOrder) { o.orderbook = "OtherMkt" }},
		"foreign trader account":          {market, func(o *testOrder) { o.trader = f.other }},
		"leverage above request":          {market, func(o *testOrder) { o.extra = []string{leverageIx(50_001)} }},
		"leverage above cap":              {limit, func(o *testOrder) { o.extra = []string{leverageIx(200_001)} }},
		"second order":                    {market, func(o *testOrder) { o.extra = []string{o.ixJSON()} }},
		"collateral to foreign account":   {market, func(o *testOrder) { o.extra = []string{transferIx(f.traderPDA, f.other)} }},
		"collateral from foreign account": {market, func(o *testOrder) { o.extra = []string{transferIx(f.other, f.childPDA)} }},
		"unknown instruction": {market, func(o *testOrder) {
			o.extra = []string{rawIxJSON(testProgramID, []string{testProgramID, f.authority, f.childPDA}, 1, discWithdrawFunds[:])}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fs, err := place(t, tc.req, tc.mutate)
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, fs.calls)
		})
	}

	t.Run("leverage cap", func(t *testing.T) {
		var sent []map[string]any
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{method: http.MethodPost, path: "/v1/ix/place-isolated-limit-order-enhanced", reply: func(body map[string]any) string {
				sent = append(sent, body)
				return echoOrder(f, nil)(body)
			}},
		)
		fs := &fakeSender{sig: "sig"}
		c.sol = fs
		req := limit
		req.Leverage = "20.01"
		_, err := c.PlaceOrder(context.Background(), req)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		assert.Empty(t, sent)

		req.Leverage = ""
		_, err = c.PlaceOrder(context.Background(), req)
		require.NoError(t, err)
		require.Len(t, sent, 1)
		assert.Equal(t, 20.0, sent[0]["targetLeverage"])
		assert.Equal(t, "20", fs.trade.Leverage)

		c.cfg.MaxLeverage = "3"
		assert.Equal(t, "3", c.DefaultLeverage(), "an order that names no leverage is sent at the cap")
		req.Leverage = "4"
		_, err = c.PlaceOrder(context.Background(), req)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		req.Leverage = "3"
		_, err = c.PlaceOrder(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, "3", fs.trade.Leverage)
	})

	t.Run("take-profit and stop-loss legs must be the requested ones", func(t *testing.T) {
		bracket := market
		bracket.TakeProfit, bracket.StopLoss = "110", "90"
		odd := bracket
		odd.TakeProfit = "110.005"
		tp, sl := testLeg{triggerGreater, sideAsk, 11000, legKindLimit, 0}, testLeg{triggerLess, sideAsk, 9000, legKindIOC, 8730}
		whole, lots := []byte{0, 1, 100}, []byte{1, 100, 0, 0, 0, 0, 0, 0, 0, 0}
		withLegs := func(ixs ...string) func(*testOrder) { return func(o *testOrder) { o.extra = ixs } }
		for name, tc := range map[string]struct {
			req    venue.PlaceOrderRequest
			mutate func(*testOrder)
			ok     bool
		}{
			"both legs on the whole position":    {bracket, withLegs(conditionalIxJSON(f, false, whole, tp, sl)), true},
			"one leg each sized as the order":    {bracket, withLegs(conditionalIxJSON(f, false, lots, tp), conditionalIxJSON(f, false, lots, sl)), true},
			"attached legs":                      {bracket, withLegs(conditionalIxJSON(f, true, nil, tp, sl)), true},
			"take-profit placed twice":           {bracket, withLegs(conditionalIxJSON(f, true, nil, tp, sl), conditionalIxJSON(f, true, nil, tp)), false},
			"trigger rounded to a tick":          {odd, withLegs(conditionalIxJSON(f, true, nil, testLeg{triggerGreater, sideAsk, 11001, legKindLimit, 0}, sl)), true},
			"trigger not rounded as sent":        {odd, withLegs(conditionalIxJSON(f, true, nil, testLeg{triggerGreater, sideAsk, 11000, legKindLimit, 0}, sl)), false},
			"conditional order never requested":  {market, withLegs(conditionalIxJSON(f, false, whole, sl)), false},
			"stop-loss at another price":         {bracket, withLegs(conditionalIxJSON(f, false, whole, tp, testLeg{triggerLess, sideAsk, 8000, legKindIOC, 7760})), false},
			"take-profit one tick off":           {bracket, withLegs(conditionalIxJSON(f, false, whole, testLeg{triggerGreater, sideAsk, 11001, legKindLimit, 0}, sl)), false},
			"leg on the order's own side":        {bracket, withLegs(conditionalIxJSON(f, false, whole, testLeg{triggerGreater, sideBid, 11000, legKindLimit, 0}, sl)), false},
			"half the position":                  {bracket, withLegs(conditionalIxJSON(f, false, []byte{0, 1, 50}, tp, sl)), false},
			"other size in lots":                 {bracket, withLegs(conditionalIxJSON(f, false, []byte{1, 101, 0, 0, 0, 0, 0, 0, 0, 0}, tp, sl)), false},
			"requested stop-loss missing":        {bracket, withLegs(conditionalIxJSON(f, false, whole, tp)), false},
			"no legs at all":                     {bracket, withLegs(), false},
			"stop-loss at phoenix's 10% default": {bracket, withLegs(conditionalIxJSON(f, false, whole, tp, testLeg{triggerLess, sideAsk, 9000, legKindIOC, 8100})), false},
			"stop-loss one tick past":            {bracket, withLegs(conditionalIxJSON(f, false, whole, tp, testLeg{triggerLess, sideAsk, 9000, legKindIOC, 8729})), false},
			"stop-loss one tick short":           {bracket, withLegs(conditionalIxJSON(f, false, whole, tp, testLeg{triggerLess, sideAsk, 9000, legKindIOC, 8731})), false},
			"stop-loss as a limit":               {bracket, withLegs(conditionalIxJSON(f, false, whole, tp, testLeg{triggerLess, sideAsk, 9000, legKindLimit, 8730})), false},
			"take-profit as an ioc":              {bracket, withLegs(conditionalIxJSON(f, false, whole, testLeg{triggerGreater, sideAsk, 11000, legKindIOC, 0}, sl)), false},
			"foreign trader account":             {bracket, withLegs(strings.Replace(conditionalIxJSON(f, false, whole, tp, sl), f.childPDA, f.other, 1)), false},
		} {
			t.Run(name, func(t *testing.T) {
				fs, err := place(t, tc.req, tc.mutate)
				if tc.ok {
					require.NoError(t, err)
					assert.Equal(t, 1, fs.calls)
					return
				}
				assert.ErrorIs(t, err, venue.ErrUpstream)
				assert.Zero(t, fs.calls)
			})
		}
	})

	t.Run("limit order with conditionals must be the requested one", func(t *testing.T) {
		both := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "2", Price: "150.25", Leverage: "5", TakeProfit: "170", StopLoss: "140"}
		tpOnly, slOnly, plain := both, both, both
		tpOnly.StopLoss, slOnly.TakeProfit, plain.TakeProfit, plain.StopLoss = "", "", "", ""
		tp := testLeg{triggerGreater, sideAsk, 17000, legKindLimit, 17000}
		sl := testLeg{triggerLess, sideAsk, 14000, legKindIOC, 13580}
		with := func(legs []testLeg, tamper func(*testOrder)) func(*testOrder) {
			return func(o *testOrder) {
				o.disc, o.legs = discPlaceLimitWithConditionals, legs
				if tamper != nil {
					tamper(o)
				}
			}
		}
		for name, tc := range map[string]struct {
			req    venue.PlaceOrderRequest
			mutate func(*testOrder)
		}{
			"take-profit only": {tpOnly, with([]testLeg{tp}, nil)},
			"stop-loss only":   {slOnly, with([]testLeg{sl}, nil)},
			"both legs":        {both, with([]testLeg{tp, sl}, nil)},
		} {
			t.Run("signed with "+name, func(t *testing.T) {
				fs, err := place(t, tc.req, tc.mutate)
				require.NoError(t, err)
				assert.Equal(t, 1, fs.calls)
				require.True(t, fs.hasTrade)
				assert.Equal(t, "301", fs.trade.NotionalUSDC)
				assert.Equal(t, "5", fs.trade.Leverage)
			})
		}
		for name, tc := range map[string]struct {
			req    venue.PlaceOrderRequest
			mutate func(*testOrder)
		}{
			"wrong trigger":             {both, with([]testLeg{{triggerGreater, sideAsk, 17002, legKindLimit, 17002}, sl}, nil)},
			"wrong side":                {both, with([]testLeg{{triggerGreater, sideBid, 17000, legKindLimit, 17000}, sl}, nil)},
			"wrong size":                {both, with([]testLeg{tp, sl}, func(o *testOrder) { o.lots++ })},
			"extra leg":                 {tpOnly, with([]testLeg{tp, sl}, nil)},
			"leg placed again":          {both, with([]testLeg{tp, sl}, func(o *testOrder) { o.extra = []string{conditionalIxJSON(f, true, nil, tp)} })},
			"missing leg":               {both, with([]testLeg{tp}, nil)},
			"no legs":                   {both, with([]testLeg{}, nil)},
			"wrong limit price":         {both, with([]testLeg{tp, sl}, func(o *testOrder) { o.price++ })},
			"foreign trader":            {both, with([]testLeg{tp, sl}, func(o *testOrder) { o.trader = f.other })},
			"other market":              {both, with([]testLeg{tp, sl}, func(o *testOrder) { o.orderbook = "OtherMkt" })},
			"unrequested conditional":   {plain, with([]testLeg{sl}, nil)},
			"post-only instead":         {both, with([]testLeg{tp, sl}, func(o *testOrder) { o.kind = packetPostOnly })},
			"market order requested":    {market, with([]testLeg{tp, sl}, nil)},
			"take-profit limit too low": {both, with([]testLeg{{triggerGreater, sideAsk, 17000, legKindLimit, 16999}, sl}, nil)},
			"stop-loss at 10% default":  {both, with([]testLeg{tp, {triggerLess, sideAsk, 14000, legKindIOC, 12600}}, nil)},
			"stop-loss one tick past":   {both, with([]testLeg{tp, {triggerLess, sideAsk, 14000, legKindIOC, 13579}}, nil)},
			"stop-loss one tick short":  {both, with([]testLeg{tp, {triggerLess, sideAsk, 14000, legKindIOC, 13581}}, nil)},
			"stop-loss as a limit":      {both, with([]testLeg{tp, {triggerLess, sideAsk, 14000, legKindLimit, 13580}}, nil)},
			"take-profit as an ioc":     {both, with([]testLeg{{triggerGreater, sideAsk, 17000, legKindIOC, 17000}, sl}, nil)},
			"stop-loss above trigger":   {both, with([]testLeg{tp, {triggerLess, sideAsk, 14000, legKindIOC, 14001}}, nil)},
			"unknown execution kind":    {both, with([]testLeg{tp, {triggerLess, sideAsk, 14000, 2, 14000}}, nil)},
		} {
			t.Run("refused with "+name, func(t *testing.T) {
				fs, err := place(t, tc.req, tc.mutate)
				assert.ErrorIs(t, err, venue.ErrUpstream)
				assert.Zero(t, fs.calls)
			})
		}
	})

	t.Run("legs are sent per leg with exact ticks in both directions and signed", func(t *testing.T) {
		limitBuy := venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.LimitOrder, Size: "2", Price: "150.25", Leverage: "5"}
		limitSell, marketBuy, marketSell := limitBuy, market, market
		limitSell.Side, marketSell.Side = venue.Sell, venue.Sell
		trigger := func(side, kind string, ticks, exec float64) map[string]any {
			return map[string]any{"side": side, "orderKind": kind, "triggerPriceInTicks": ticks, "executionPriceInTicks": exec}
		}
		for name, tc := range map[string]struct {
			req           venue.PlaceOrderRequest
			tp, sl        string
			greater, less map[string]any
			notional      string
		}{
			"limit buy, both":          {limitBuy, "170", "140", trigger("ask", "limit", 17000, 17000), trigger("ask", "ioc", 14000, 13580), "301"},
			"limit buy, tp only":       {limitBuy, "170", "", trigger("ask", "limit", 17000, 17000), nil, "301"},
			"limit buy, sl only":       {limitBuy, "", "140", nil, trigger("ask", "ioc", 14000, 13580), "301"},
			"limit sell, both":         {limitSell, "130", "160", trigger("bid", "ioc", 16000, 16480), trigger("bid", "limit", 13000, 13000), "301"},
			"limit sell, tp only":      {limitSell, "130", "", nil, trigger("bid", "limit", 13000, 13000), "301"},
			"limit sell, sl only":      {limitSell, "", "160", trigger("bid", "ioc", 16000, 16480), nil, "301"},
			"market buy, both":         {marketBuy, "110", "90", trigger("ask", "limit", 11000, 11000), trigger("ask", "ioc", 9000, 8730), "102"},
			"market buy, tp only":      {marketBuy, "110", "", trigger("ask", "limit", 11000, 11000), nil, "102"},
			"market buy, sl only":      {marketBuy, "", "90", nil, trigger("ask", "ioc", 9000, 8730), "102"},
			"market sell, both":        {marketSell, "90", "110", trigger("bid", "ioc", 11000, 11330), trigger("bid", "limit", 9000, 9000), "99"},
			"market sell, tp only":     {marketSell, "90", "", nil, trigger("bid", "limit", 9000, 9000), "99"},
			"market sell, sl only":     {marketSell, "", "110", trigger("bid", "ioc", 11000, 11330), nil, "99"},
			"odd prices round inwards": {limitBuy, "170.005", "140.005", trigger("ask", "limit", 17001, 17001), trigger("ask", "ioc", 14001, 13581), "301"},
		} {
			t.Run(name, func(t *testing.T) {
				req := tc.req
				req.TakeProfit, req.StopLoss = tc.tp, tc.sl
				fs, err := place(t, req, nil)
				require.NoError(t, err)
				assert.Equal(t, 1, fs.calls)
				assert.Equal(t, tc.notional, fs.trade.NotionalUSDC)
				assert.NotContains(t, sentBody, "tpSl")
				for key, want := range map[string]map[string]any{"greaterTrigger": tc.greater, "lessTrigger": tc.less} {
					if want == nil {
						assert.NotContains(t, sentBody, key)
					} else {
						assert.Equal(t, want, sentBody[key], key)
					}
				}
				if req.Type == venue.MarketOrder {
					assert.Equal(t, 100.0, sentBody["sizePercent"])
				} else {
					assert.NotContains(t, sentBody, "sizePercent")
				}
			})
		}
	})

	t.Run("reduce-only limit with a take-profit or stop-loss is refused before any call", func(t *testing.T) {
		c := newTestClient(t, route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON, check: func(t *testing.T, _ *http.Request) {
			t.Error("phoenix was called")
		}})
		fs := &fakeSender{sig: "sig"}
		c.sol = fs
		for _, legs := range [][2]string{{"130", ""}, {"", "160"}, {"130", "160"}} {
			req := limit
			req.TakeProfit, req.StopLoss = legs[0], legs[1]
			_, err := c.PlaceOrder(context.Background(), req)
			assert.ErrorIs(t, err, venue.ErrInvalidOrder)
			assert.Contains(t, err.Error(), "reduce-only limit order")
		}
		assert.Zero(t, fs.calls)
	})

	t.Run("market order fill limits must be the request's", func(t *testing.T) {
		for name, mutate := range map[string]func(*testOrder){
			"quote-lot limit":    func(o *testOrder) { o.quoteLots, o.hasQuoteLots = 1, true },
			"minimum base lots":  func(o *testOrder) { o.minBase = 1 },
			"minimum quote lots": func(o *testOrder) { o.minQuote = 1 },
		} {
			t.Run(name, func(t *testing.T) {
				fs, err := place(t, market, mutate)
				assert.ErrorIs(t, err, venue.ErrUpstream)
				assert.Zero(t, fs.calls)
			})
		}
	})

	t.Run("fractional lots refused", func(t *testing.T) {
		req := market
		req.Size = "0.001"
		fs, err := place(t, req, nil)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		assert.Zero(t, fs.calls)
	})
}

// TestCollateral checks deposit, withdraw and register build the source's instructions, check health and keys, and set no trade info.
func TestCollateral(t *testing.T) {
	zero := `{"value":0,"decimals":6,"ui":"0"}`
	healthy := func(free, risk string) string {
		return `{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"subaccounts":[{"subaccountIndex":0,"collateral":"500","margin":{"effectiveCollateral":` + zero + `,"withdrawableQuoteCollateral":{"value":` + free + `,"decimals":6,"ui":"x"},"unrealizedPnl":` + zero + `,"portfolioValue":` + zero + `,"initialMargin":` + zero + `,"maintenanceMargin":` + zero + `,"riskState":"` + risk + `","riskTier":"safe","positions":{}},"orders":[],"positions":[]}]}}`
	}
	newClient := func(t *testing.T, keys, state string, stateStatus int) (*Client, *fakeSender) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: exchangeKeysAPIPath, body: keys},
			route{method: http.MethodGet, path: "/v1/trader/state/" + localnet.taker, body: state, status: stateStatus},
		)
		c.cfg.USDCMint = localnet.fakeUSDC
		fs := &fakeSender{sig: "sigC"}
		c.sol = fs
		return c, fs
	}
	ctx := context.Background()

	t.Run("deposit", func(t *testing.T) {
		c, fs := newClient(t, localnetKeysJSON, "", 0)
		res, err := c.Deposit(ctx, localnet.taker, "10000000")
		require.NoError(t, err)
		assert.Equal(t, "sigC", res.TxID)
		require.Len(t, fs.ixs, 3)
		assert.Equal(t, "f223c68952e1f2b600a0724e18090000", hex.EncodeToString(fs.ixs[1].Data))
		assert.Equal(t, "ca2734d33514fa5800a0724e18090000", hex.EncodeToString(fs.ixs[2].Data))
		assert.Equal(t, localnet.takerTrader, fs.ixs[2].Accounts[5].Pubkey)
		assert.Equal(t, []solana.BalanceChange{{Owner: localnet.taker, Mint: localnet.fakeUSDC, MaxDecrease: "10000000000000"}}, fs.policy.Expect)
		assert.Equal(t, []string{testProgramID, solana.ComputeBudgetProgram, EmberProgramID, solana.AssociatedTokenProgram}, fs.policy.AllowedPrograms)
		assert.False(t, fs.hasTrade)
		assert.Nil(t, fs.policy.AllowedApprove)
		assert.Equal(t, signer.Collateral{Kind: signer.CollateralDeposit, Amount: "10000000000000"}, fs.move)
		for _, amt := range []string{"0", "0.0000001", "-1", "abc", "99999999999999999999"} {
			_, err := c.Deposit(ctx, localnet.taker, amt)
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, amt)
		}
		assert.Equal(t, 1, fs.calls)
	})

	t.Run("withdraw only free collateral of a healthy account", func(t *testing.T) {
		c, fs := newClient(t, localnetKeysJSON, healthy("300000000", "healthy"), 0)
		_, err := c.Withdraw(ctx, localnet.taker, "300")
		require.NoError(t, err)
		require.Len(t, fs.ixs, 5)
		assert.Equal(t, []solana.BalanceChange{{Owner: localnet.taker, Mint: localnet.fakeUSDC, MinDelta: "300000000"}}, fs.policy.Expect)
		assert.Contains(t, fs.policy.AllowedPrograms, solana.TokenProgram)
		assert.False(t, fs.hasTrade)
		assert.Equal(t, &solana.AllowedApprove{Delegate: "6ur7v6AXNpnHeEb6xuk7PyezvZ1i5GrgYyWZkNCpzbRz", Source: localnet.takerPhoenixATA, Amount: 300_000_000}, fs.policy.AllowedApprove)
		assert.Equal(t, fs.ixs[1].Accounts[0].Pubkey, fs.policy.AllowedApprove.Source)
		assert.Equal(t, fs.ixs[1].Accounts[1].Pubkey, fs.policy.AllowedApprove.Delegate)
		assert.Equal(t, signer.Collateral{Kind: signer.CollateralWithdraw, Amount: "300000000"}, fs.move)

		_, err = c.Withdraw(ctx, localnet.taker, "300.01")
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		c, fs = newClient(t, localnetKeysJSON, healthy("300000000", "unhealthy"), 0)
		_, err = c.Withdraw(ctx, localnet.taker, "1")
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		assert.Zero(t, fs.calls)
	})

	t.Run("withdraw reads the source fixture's object-shaped margin and fails closed", func(t *testing.T) {
		fixture := strings.ReplaceAll(sourceTraderState(t, nil), "AUTHORITY", localnet.taker)
		c, fs := newClient(t, localnetKeysJSON, fixture, 0)
		_, err := c.Withdraw(ctx, localnet.taker, "900")
		require.NoError(t, err)
		_, err = c.Withdraw(ctx, localnet.taker, "900.000001")
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		assert.Equal(t, 1, fs.calls)
		for name, edit := range brokenMargins() {
			c, fs := newClient(t, localnetKeysJSON, sourceTraderState(t, edit), 0)
			_, err := c.Withdraw(ctx, localnet.taker, "1")
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
			assert.Zero(t, fs.calls, name)
		}
	})

	t.Run("tampered exchange keys refused", func(t *testing.T) {
		for name, keys := range map[string]string{
			"foreign vault":  strings.Replace(localnetKeysJSON, localnet.globalVault, f0, 1),
			"foreign header": strings.Replace(localnetKeysJSON, localnet.gti, f0, 1),
			"foreign arena":  strings.Replace(localnetKeysJSON, `["`+localnet.atb+`"]`, `["`+localnet.atb+`","`+f0+`"]`, 1),
			"other program":  strings.Replace(localnetKeysJSON, `"programId":"EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih"`, `"programId":"`+f0+`"`, 1),
			"other config":   strings.Replace(localnetKeysJSON, "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ", f0, 1),
		} {
			c, fs := newClient(t, keys, "", 0)
			_, err := c.Deposit(ctx, localnet.taker, "1")
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
			assert.Zero(t, fs.calls, name)
		}
		c, _ := newClient(t, strings.Replace(localnetKeysJSON, `["`+localnet.atb+`"]`, `["`+localnet.atb+`","GdEPmjgrFJhJ6bUnYMgE6DEie7zonKDf4UQuaZ2TxChb"]`, 1), "", 0)
		_, err := c.Deposit(ctx, localnet.taker, "1")
		assert.NoError(t, err)
	})
}

// sourceTraderState returns rise-public's trader_state_snapshot.json fixture, with edit applied to subaccount 0 when given.
func sourceTraderState(t *testing.T, edit func(sub map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/trader_state_snapshot.json")
	require.NoError(t, err)
	if edit == nil {
		return string(raw)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var doc map[string]any
	require.NoError(t, dec.Decode(&doc))
	edit(doc["snapshot"].(map[string]any)["subaccounts"].([]any)[0].(map[string]any))
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return string(out)
}

// brokenMargins lists edits to subaccount 0 of the source fixture that must each be refused rather than read as zero.
func brokenMargins() map[string]func(sub map[string]any) {
	margin := func(sub map[string]any) map[string]any { return sub["margin"].(map[string]any) }
	return map[string]func(sub map[string]any){
		"string instead of object": func(sub map[string]any) { margin(sub)["withdrawableQuoteCollateral"] = "900" },
		"missing field":            func(sub map[string]any) { delete(margin(sub), "withdrawableQuoteCollateral") },
		"null field":               func(sub map[string]any) { margin(sub)["portfolioValue"] = nil },
		"missing decimals": func(sub map[string]any) {
			margin(sub)["withdrawableQuoteCollateral"] = map[string]any{"value": 900000000, "ui": "900"}
		},
		"fractional value": func(sub map[string]any) {
			margin(sub)["withdrawableQuoteCollateral"] = map[string]any{"value": 1.5, "decimals": 6, "ui": "900"}
		},
		"unknown risk tier":  func(sub map[string]any) { margin(sub)["riskTier"] = "safeish" },
		"missing risk state": func(sub map[string]any) { delete(margin(sub), "riskState") },
		"position margin as string": func(sub map[string]any) {
			margin(sub)["positions"].(map[string]any)["SOL"].(map[string]any)["liquidationPrice"] = "125"
		},
		"margin unavailable": func(sub map[string]any) {
			delete(sub, "margin")
			sub["marginError"] = "margin_unavailable"
		},
	}
}

// TestTraderStateShapes checks trader state is read in the shapes rise-public serialises: margin numbers as exact
// {value, decimals} objects, sides as bid or ask, and history timestamps as text or numbers; anything else is refused.
func TestTraderStateShapes(t *testing.T) {
	ctx := context.Background()
	markets := route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "]"}
	stateRoute := func(body string) route {
		return route{method: http.MethodGet, path: "/v1/trader/state/AUTHORITY", body: body}
	}

	t.Run("source fixture decodes exactly", func(t *testing.T) {
		var res traderStateResponse
		require.NoError(t, json.Unmarshal([]byte(sourceTraderState(t, nil)), &res))
		require.Len(t, res.Snapshot.Subaccounts, 2)
		m := res.Snapshot.Subaccounts[0].Margin
		require.NotNil(t, m)
		assert.Equal(t, "900", m.WithdrawableQuoteCollateral.String())
		assert.Equal(t, 0, m.WithdrawableQuoteCollateral.rat().Cmp(big.NewRat(900, 1)))
		assert.Equal(t, "1000", m.PortfolioValue.String())
		assert.Equal(t, "10", m.UnrealizedPnl.String())
		assert.Equal(t, riskStateHealthy, m.RiskState)
		assert.Equal(t, riskTierSafe, m.RiskTier)
		assert.Equal(t, "125", m.Positions["SOL"].LiquidationPrice.String())
		assert.True(t, res.Snapshot.Capabilities.onboarded())
	})

	t.Run("decimal never reads ui", func(t *testing.T) {
		var d apiDecimal
		require.NoError(t, json.Unmarshal([]byte(`{"value":-1234567,"decimals":6,"ui":"999"}`), &d))
		assert.Equal(t, "-1.234567", d.String())
		require.NoError(t, json.Unmarshal([]byte(`{"value":9223372036854775807,"decimals":2,"ui":"0"}`), &d))
		assert.Equal(t, "92233720368547758.07", d.String())
		for _, bad := range []string{`"1000"`, `1000`, `null`, `{"value":"1000","decimals":6}`, `{"value":1}`, `{"decimals":6}`, `{"value":1,"decimals":300}`} {
			assert.Error(t, json.Unmarshal([]byte(bad), new(apiDecimal)), bad)
		}
	})

	t.Run("account state sums the fixture", func(t *testing.T) {
		c := newTestClient(t, stateRoute(sourceTraderState(t, nil)), markets)
		st, err := c.AccountState(ctx, "AUTHORITY")
		require.NoError(t, err)
		assert.Equal(t, "1250", st.Equity)
		assert.Equal(t, "100", st.MarginUsed)
		assert.Equal(t, "1150", st.Withdrawable)
		assert.Equal(t, "1250", st.Balances[0].Total)
	})

	t.Run("account state without subaccounts has no blank balance", func(t *testing.T) {
		c := newTestClient(t, stateRoute(`{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"subaccounts":[]}}`), markets)
		st, err := c.AccountState(ctx, "AUTHORITY")
		require.NoError(t, err)
		assert.Empty(t, st.Balances)
	})

	t.Run("account state refuses broken margin", func(t *testing.T) {
		for name, edit := range brokenMargins() {
			c := newTestClient(t, stateRoute(sourceTraderState(t, edit)), markets)
			_, err := c.AccountState(ctx, "AUTHORITY")
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
		}
		c := newTestClient(t, stateRoute(sourceTraderState(t, func(sub map[string]any) { sub["collateral"] = "lots" })), markets)
		_, err := c.AccountState(ctx, "AUTHORITY")
		assert.ErrorIs(t, err, venue.ErrUpstream)
		c = newTestClient(t, stateRoute(sourceTraderState(t, func(sub map[string]any) {
			sub["positions"] = []any{map[string]any{"symbol": "ETH", "basePositionLots": "1", "entryPriceUsd": "1"}}
		})), markets)
		_, err = c.AccountState(ctx, "AUTHORITY")
		assert.ErrorIs(t, err, venue.ErrUpstream)
	})

	t.Run("unknown side refused", func(t *testing.T) {
		c := newTestClient(t, route{method: http.MethodGet, path: "/v1/trader/state/Auth", body: strings.Replace(stateJSON, `"side":"ask"`, `"side":"short"`, 1)}, markets)
		_, err := c.OpenOrders(ctx, "Auth")
		assert.ErrorIs(t, err, venue.ErrUpstream)
		c = newTestClient(t, route{method: http.MethodGet, path: "/v1/trader/Auth/order-history", body: `{"data":[{"orderSequenceNumber":"5","marketSymbol":"SOL","status":"filled","side":"","isReduceOnly":false,"price":"100","baseQty":"1","remainingBaseQty":"0","filledBaseQty":"1","placedAt":null}],"hasMore":false}`})
		_, err = c.OrderHistory(ctx, "Auth", 10)
		assert.ErrorIs(t, err, venue.ErrUpstream)
	})

	t.Run("numeric timestamps accepted", func(t *testing.T) {
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/trades/SOL/fills", body: `{"data":[{"marketSymbol":"SOL","baseQty":"1","quoteQty":"1","price":"1","timestamp":1764666061000,"transactionSignature":"s","instructionType":"PlaceMarketOrder"}],"hasMore":false}`},
			route{method: http.MethodGet, path: "/v1/trader/Auth/trades-history", body: `{"data":[{"marketSymbol":"SOL","timestamp":1764666061000,"baseLotsDelta":"1","price":"1","fees":"0","fillId":"f","orderSequenceNumber":"5","realizedPnl":"0"}],"hasMore":false}`},
		)
		tr, err := c.Trades(ctx, "SOL", 1)
		require.NoError(t, err)
		assert.Equal(t, time.UnixMilli(1764666061000).UTC(), tr[0].Time)
		fs, err := c.Fills(ctx, "Auth", 1)
		require.NoError(t, err)
		assert.Equal(t, time.UnixMilli(1764666061000).UTC(), fs[0].Time)
		assert.Equal(t, "5", fs[0].OrderID)
	})

	t.Run("repeated display reads share one call to Phoenix", func(t *testing.T) {
		calls := map[string]int{}
		count := func(_ *testing.T, r *http.Request) { calls[r.URL.Path]++ }
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "]", check: count},
			route{method: http.MethodGet, path: "/v1/markets/stats/latest", body: `{"markets":[{"symbol":"SOL","mark_price":60}]}`, check: count},
			route{method: http.MethodGet, path: "/v1/view/orderbook/SOL", body: bookJSON, check: count},
		)
		for range 5 {
			tk, err := c.Ticker(ctx, "SOL")
			require.NoError(t, err)
			assert.Equal(t, "60", tk.Mark)
			_, err = c.OrderBook(ctx, "SOL", 1)
			require.NoError(t, err)
			_, err = c.Markets(ctx)
			require.NoError(t, err)
			_, err = c.Market(ctx, "SOL")
			require.NoError(t, err)
		}
		assert.Equal(t, map[string]int{"/v1/view/exchange/markets": 1, "/v1/markets/stats/latest": 1, "/v1/view/orderbook/SOL": 1}, calls)
		_, err := c.OrderBook(ctx, "NOPE", 1)
		require.ErrorIs(t, err, venue.ErrNotFound)
	})

	t.Run("a wallet Phoenix has never seen has an empty history, and a missing market names no upstream path", func(t *testing.T) {
		c := newTestClient(t)
		orders, err := c.OrderHistory(ctx, "Unseen", 10)
		require.NoError(t, err)
		assert.Equal(t, []venue.Order{}, orders)
		fills, err := c.Fills(ctx, "Unseen", 10)
		require.NoError(t, err)
		assert.Equal(t, []venue.Fill{}, fills)
		_, err = c.MarketConfig(ctx, "NOPE")
		require.ErrorIs(t, err, venue.ErrNotFound)
		assert.NotContains(t, err.Error(), "/v1/")
		assert.NotContains(t, err.Error(), "GET")
	})
}

// f0 is a valid public key that belongs to nothing in the fixtures.
var f0 = sol.MustPublicKeyFromBase58("Vote111111111111111111111111111111111111111").String()

// testOnboarder is a made-up Phoenix onboarder key for the registration tests.
var testOnboarder = sol.MustPublicKeyFromBase58("Stake11111111111111111111111111111111111111").String()

// apiIxJSON writes an instruction in Phoenix's JSON form.
func apiIxJSON(ix solana.Instruction) string {
	metas := make([]string, 0, len(ix.Accounts))
	for _, a := range ix.Accounts {
		metas = append(metas, fmt.Sprintf(`{"pubkey":%q,"isSigner":%t,"isWritable":%t}`, a.Pubkey, a.IsSigner, a.IsWritable))
	}
	data := make([]string, 0, len(ix.Data))
	for _, b := range ix.Data {
		data = append(data, fmt.Sprint(b))
	}
	return fmt.Sprintf(`{"programId":%q,"keys":[%s],"data":[%s]}`, ix.ProgramID, strings.Join(metas, ","), strings.Join(data, ","))
}

// registration is a build-register-ixs reply in parts the tests can tamper with.
type registration struct {
	ixs       []solana.Instruction
	trader    string
	onboarder string
	payer     string
	include   bool
}

// honestRegistration is what Phoenix should build for the localnet taker: a compute price, register_trader and the capability grant.
func honestRegistration(t *testing.T) registration {
	p, k := localnetAddresses(t)
	taker, trader := sol.MustPublicKeyFromBase58(localnet.taker), sol.MustPublicKeyFromBase58(localnet.takerTrader)
	onboarder := sol.MustPublicKeyFromBase58(testOnboarder)
	grant := solana.Instruction{
		ProgramID: testProgramID,
		Accounts: slices.Concat([]solana.AccountMeta{
			meta(p.program, false, false), meta(p.logAuthority, false, false), meta(p.globalConfig, false, false), meta(onboarder, true, false),
			meta(pda(p.program, []byte("permission"), f0key[:], onboarder[:]), false, true), meta(trader, false, true),
		}, writableKeys(k.globalTraderIndex), writableKeys(k.activeTraderBuffer)),
		Data: append(slices.Clone(discSetCapabilitiesDelegated[:]), allCapabilities...),
	}
	price := solana.Instruction{ProgramID: solana.ComputeBudgetProgram, Data: binary.LittleEndian.AppendUint64([]byte{3}, 1000)}
	return registration{
		ixs:       []solana.Instruction{price, p.registerTraderIx(taker, taker, 0, 0, crossMarginMaxPosition), grant},
		trader:    localnet.takerTrader,
		onboarder: testOnboarder,
		payer:     localnet.taker,
		include:   true,
	}
}

// json writes the registration as Phoenix's build-register-ixs reply.
func (r registration) json() string {
	ixs := make([]string, 0, len(r.ixs))
	for _, ix := range r.ixs {
		ixs = append(ixs, apiIxJSON(ix))
	}
	return fmt.Sprintf(`{"instructions":[%s],"traderPda":%q,"traderOnboarder":%q,"txFeePayer":%q,"maxPositions":128,"includeRegisterTrader":%t}`,
		strings.Join(ixs, ","), r.trader, r.onboarder, r.payer, r.include)
}

// f0key is f0 as a public key.
var f0key = sol.MustPublicKeyFromBase58(f0)

// TestRegister checks registration goes through Phoenix's onboarder only for exactly the expected instructions, and once.
func TestRegister(t *testing.T) {
	ctx := context.Background()
	onboarded := `{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"capabilities":{"flags":63,"state":"active","capabilities":{"placeLimitOrder":{"immediate":true},"placeMarketOrder":{"immediate":true},"riskIncreasingTrade":{"immediate":true},"riskReducingTrade":{"immediate":true},"depositCollateral":{"immediate":true},"withdrawCollateral":{"immediate":true}}},"subaccounts":[{"subaccountIndex":0,"collateral":"0","orders":[],"positions":[]}]}}`
	notOnboarded := strings.Replace(onboarded, `"withdrawCollateral":{"immediate":true}`, `"withdrawCollateral":{"immediate":false}`, 1)
	type sent struct {
		builds  []map[string]any
		submits []map[string]any
	}
	newClient := func(t *testing.T, state string, stateStatus int, reg registration) (*Client, *fakeSender, *sent) {
		got := &sent{}
		c := newTestClient(t,
			route{method: http.MethodGet, path: exchangeKeysAPIPath, body: localnetKeysJSON},
			route{method: http.MethodGet, path: "/v1/trader/state/" + localnet.taker, body: state, status: stateStatus},
			route{method: http.MethodPost, path: buildRegisterPath, reply: func(body map[string]any) string {
				got.builds = append(got.builds, body)
				return reg.json()
			}},
			route{method: http.MethodPost, path: sendRegisterPath, reply: func(body map[string]any) string {
				got.submits = append(got.submits, body)
				return `{"signature":"sigR","traderPda":"` + localnet.takerTrader + `","traderOnboarder":"` + testOnboarder + `","txFeePayer":"` + localnet.taker + `","maxPositions":128,"includeRegisterTrader":true}`
			}},
		)
		c.cfg.USDCMint, c.cfg.Onboarder = localnet.fakeUSDC, testOnboarder
		fs := &fakeSender{}
		c.sol = fs
		return c, fs, got
	}

	t.Run("honest registration is signed by the wallet and sent through the onboarder", func(t *testing.T) {
		c, fs, got := newClient(t, `{"error":"not found"}`, http.StatusNotFound, honestRegistration(t))
		res, err := c.Register(ctx, localnet.taker)
		require.NoError(t, err)
		assert.Equal(t, statusRegistered, res.Status)
		assert.Equal(t, "sigR", res.TxID)
		require.Len(t, got.builds, 1)
		assert.Equal(t, map[string]any{"traderAuthority": localnet.taker, "txFeePayer": localnet.taker, "maxPositions": 128.0}, got.builds[0])
		require.Len(t, got.submits, 1)
		assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("signed by the wallet")), got.submits[0]["transaction"])
		assert.Equal(t, 0.0, got.submits[0]["traderPdaIndex"])
		assert.Equal(t, localnet.taker, fs.feePayer)
		assert.Len(t, fs.ixs, 3)
		assert.Equal(t, []string{localnet.taker, testOnboarder}, fs.policy.AllowedSigners)
		assert.Equal(t, []string{testProgramID, solana.ComputeBudgetProgram}, fs.policy.AllowedPrograms)
		assert.Equal(t, c.cfg.MaxSOLSpendLamports, fs.policy.MaxSOLSpend)
		assert.False(t, fs.hasTrade)
	})

	t.Run("an account without its capabilities is onboarded without registering again", func(t *testing.T) {
		reg := honestRegistration(t)
		reg.ixs, reg.include = []solana.Instruction{reg.ixs[2]}, false
		c, fs, _ := newClient(t, notOnboarded, 0, reg)
		_, err := c.Register(ctx, localnet.taker)
		require.NoError(t, err)
		assert.Len(t, fs.ixs, 1)
	})

	t.Run("an onboarded account is registered and nothing is built or sent", func(t *testing.T) {
		c, fs, got := newClient(t, onboarded, 0, honestRegistration(t))
		res, err := c.Register(ctx, localnet.taker)
		require.NoError(t, err)
		assert.Equal(t, statusRegistered, res.Status)
		assert.Empty(t, got.builds)
		assert.Zero(t, fs.calls)
	})

	t.Run("an unconfirmed registration is pending", func(t *testing.T) {
		c, fs, _ := newClient(t, `{"error":"not found"}`, http.StatusNotFound, honestRegistration(t))
		fs.err = fmt.Errorf("confirm: %w", venue.ErrUnconfirmed)
		res, err := c.Register(ctx, localnet.taker)
		require.NoError(t, err)
		assert.Equal(t, venue.StatusPending, res.Status)
	})

	t.Run("no onboarder configured", func(t *testing.T) {
		c, fs, got := newClient(t, `{"error":"not found"}`, http.StatusNotFound, honestRegistration(t))
		c.cfg.Onboarder = ""
		_, err := c.Register(ctx, localnet.taker)
		assert.ErrorIs(t, err, venue.ErrNotConfigured)
		assert.Empty(t, got.builds)
		assert.Zero(t, fs.calls)
	})

	taker := sol.MustPublicKeyFromBase58(localnet.taker)
	for name, tamper := range map[string]func(r *registration){
		"other onboarder":          func(r *registration) { r.onboarder = f0 },
		"other trader account":     func(r *registration) { r.trader = f0 },
		"other fee payer":          func(r *registration) { r.payer = f0 },
		"register not announced":   func(r *registration) { r.include = false },
		"no capability grant":      func(r *registration) { r.ixs = r.ixs[:2] },
		"two capability grants":    func(r *registration) { r.ixs = append(r.ixs, r.ixs[2]) },
		"fewer capabilities":       func(r *registration) { r.ixs[2].Data = r.ixs[2].Data[:len(r.ixs[2].Data)-2] },
		"capability for other":     func(r *registration) { r.ixs[2].Accounts[5].Pubkey = f0 },
		"grant signed by other":    func(r *registration) { r.ixs[2].Accounts[3].Pubkey = f0 },
		"permission is the wallet": func(r *registration) { r.ixs[2].Accounts[4].Pubkey = localnet.taker },
		"foreign index account":    func(r *registration) { r.ixs[2].Accounts[6].Pubkey = f0 },
		"register paid by other":   func(r *registration) { r.ixs[1].Accounts[3] = meta(f0key, true, true) },
		"register other settings":  func(r *registration) { r.ixs[1].Data[17] = 5 },
		"register preference bits": func(r *registration) { r.ixs[1].Data[12] = 2 },
		"withdraw slipped in": func(r *registration) {
			r.ixs = append(r.ixs, solana.Instruction{ProgramID: testProgramID, Data: discWithdrawFunds[:]})
		},
		"system transfer": func(r *registration) {
			r.ixs = append(r.ixs, solana.Instruction{ProgramID: solana.SystemProgram, Data: []byte{2, 0, 0, 0}})
		},
		"token program": func(r *registration) {
			r.ixs = append(r.ixs, solana.Instruction{ProgramID: solana.TokenProgram, Data: []byte{3}})
		},
		"foreign signer":            func(r *registration) { r.ixs[0].Accounts = []solana.AccountMeta{meta(f0key, true, false)} },
		"wallet signs capabilities": func(r *registration) { r.ixs[2].Accounts[3] = meta(taker, true, false) },
	} {
		t.Run(name, func(t *testing.T) {
			reg := honestRegistration(t)
			tamper(&reg)
			c, fs, got := newClient(t, `{"error":"not found"}`, http.StatusNotFound, reg)
			_, err := c.Register(ctx, localnet.taker)
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, fs.calls)
			assert.Empty(t, got.submits)
		})
	}

	t.Run("trader account rent from the source's layout fits the default SOL spend cap", func(t *testing.T) {
		const header, mapPrefix, entry, rentPerByteYear, exemptYears, accountOverhead, signatureFee = 224, 16, 40, 3480, 2, 128, 5000
		size := header + mapPrefix + crossMarginMaxPosition*entry
		rent := (size + accountOverhead) * rentPerByteYear * exemptYears
		assert.Equal(t, 5360, size)
		assert.LessOrEqual(t, uint64(rent+2*signatureFee), testConfig().MaxSOLSpendLamports)
	})
}

// TestMarketMetricsAndStatus checks listings take day volume and open interest in dollars from the all-markets stats call, fall back to null figures when stats are missing or the call fails, and map Phoenix statuses onto the shared ones.
func TestMarketMetricsAndStatus(t *testing.T) {
	paused := strings.Replace(marketJSON, `"symbol":"SOL"`, `"symbol":"ETH"`, 1)
	paused = strings.Replace(paused, `"marketStatus":"active"`, `"marketStatus":"paused"`, 1)
	markets := route{method: http.MethodGet, path: "/v1/view/exchange/markets", body: "[" + marketJSON + "," + paused + "]"}
	stats := route{method: http.MethodGet, path: "/v1/markets/stats/latest", body: `{"markets":[{"symbol":"SOL","timestamp_ms":"1700000000000","mark_price":100,"oracle_price":100.05,"prev_day_mark_price":95,"open_interest":1234.5,"day_volume_usd":1000000.123,"day_volume_base":10000,"current_funding_rate":0.0001,"eight_hour_funding_rate":0.0008,"annualized_funding_rate":0.876}]}`}

	ms, err := newTestClient(t, markets, stats).Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 2)
	require.NotNil(t, ms[0].Volume24hUSD)
	assert.Equal(t, "1000000.12", *ms[0].Volume24hUSD)
	require.NotNil(t, ms[0].OpenInterestUSD)
	assert.Equal(t, "123450", *ms[0].OpenInterestUSD)
	assert.Nil(t, ms[0].LiquidityUSD)
	assert.Equal(t, venue.MarketActive, ms[0].Status)
	assert.Nil(t, ms[1].Volume24hUSD)
	assert.Nil(t, ms[1].OpenInterestUSD)
	assert.Equal(t, venue.MarketClosed, ms[1].Status)
	assert.Equal(t, "paused", ms[1].Extra["venueStatus"])

	ms, err = newTestClient(t, markets).Markets(context.Background())
	require.NoError(t, err)
	assert.Nil(t, ms[0].Volume24hUSD)

	for raw, want := range map[string]string{"active": venue.MarketActive, "postOnly": venue.MarketActive, "uninitialized": venue.MarketClosed, "closed": venue.MarketClosed, "tombstoned": venue.MarketClosed, "new": venue.MarketClosed} {
		assert.Equal(t, want, marketStatus(raw), raw)
	}
}

// TestCandleIntervalAndRateLimit checks an interval Phoenix does not offer is refused before any call, and a 429 from Phoenix is a rate limit rather than an upstream fault.
func TestCandleIntervalAndRateLimit(t *testing.T) {
	c := newTestClient(t, route{method: http.MethodGet, path: "/v1/candles/SOL", status: http.StatusTooManyRequests, body: `{}`})
	_, err := c.Candles(context.Background(), venue.CandleRequest{Symbol: "SOL", Interval: "1h"})
	require.ErrorIs(t, err, venue.ErrRateLimited)

	c = newTestClient(t, route{method: http.MethodGet, path: "/v1/candles/SOL", check: func(t *testing.T, _ *http.Request) {
		t.Error("an interval Phoenix does not offer must not reach it")
	}})
	_, err = c.Candles(context.Background(), venue.CandleRequest{Symbol: "SOL", Interval: "7q"})
	require.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// bookFixture is a wallet with resting and conditional orders on two subaccounts, served by a fake Phoenix.
type bookFixture struct {
	fixture
	p      programAddresses
	k      exchangeKeys
	sol    marketKeys
	eth    marketKeys
	state  string
	routes []route
}

// newBookFixture serves a wallet whose subaccount 0 rests an ask on SOL and whose subaccount 3 rests a bid and holds conditional orders on SOL and ETH.
func newBookFixture(t *testing.T) bookFixture {
	t.Helper()
	b := bookFixture{fixture: newFixture(t)}
	b.p, b.k = localnetAddresses(t)
	market := func(symbol string) (marketKeys, route) {
		book := sol.NewWallet().PublicKey()
		m := marketKeys{orderbook: book, spline: pda(b.p.program, []byte(seedSpline), book[:])}
		body := fmt.Sprintf(`{"symbol":%q,"marketPubkey":%q,"splinePubkey":%q,"tickSize":100,"baseLotsDecimals":2}`, symbol, book, m.spline)
		return m, route{method: http.MethodGet, path: "/v1/view/exchange/market/" + symbol, body: body}
	}
	var solRoute, ethRoute route
	b.sol, solRoute = market("SOL")
	b.eth, ethRoute = market("ETH")
	b.state = `{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"subaccounts":[` +
		`{"subaccountIndex":0,"collateral":"1","orders":[{"symbol":"SOL","orders":[{"orderSequenceNumber":"77","side":"ask","orderType":"limit","priceTicks":"11000","priceUsd":"110","sizeRemainingLots":"250","initialSizeLots":"250","reduceOnly":false,"status":"open"}]}]},` +
		`{"subaccountIndex":3,"collateral":"1","orders":[{"symbol":"SOL-PERP","orders":[{"orderSequenceNumber":"9223372036854775908","side":"bid","orderType":"limit","priceTicks":"15050","priceUsd":"150.5","sizeRemainingLots":"25","initialSizeLots":"25","reduceOnly":false,"status":"open"}]}],` +
		`"triggers":[{"symbol":"SOL","takeProfitTriggers":[],"stopLossTriggers":[{"stopLossId":"sl-3-1-lt"}],"conditionalTakeProfitTriggers":[],"conditionalStopLossTriggers":[{"conditionalStopLossId":"csl-3-1-lt","status":"active"}]},` +
		`{"symbol":"ETH","conditionalTakeProfitTriggers":[{"conditionalTakeProfitId":"ctp-3-2-gt","status":"active"}],"conditionalStopLossTriggers":[]}]}]}}`
	b.routes = []route{solRoute, ethRoute, {method: http.MethodGet, path: exchangeKeysAPIPath, body: localnetKeysJSON}}
	return b
}

// client returns a Phoenix client answering with the fixture's markets and the given trader state, and its sender.
func (b bookFixture) client(t *testing.T, state string) (*Client, *fakeSender) {
	t.Helper()
	c := newTestClient(t, append(b.routes, route{method: http.MethodGet, path: "/v1/trader/state/" + b.authority, body: state})...)
	fs := &fakeSender{sig: "sigX"}
	c.sol = fs
	return c, fs
}

// cancelAccounts renders the ten accounts cancel_orders.rs gives a cancel on trader in market m, as assertIx reads them.
func (b bookFixture) cancelAccounts(trader string, m marketKeys) []string {
	return []string{
		b.p.program.String() + " --", b.p.logAuthority.String() + " --", b.p.globalConfig.String() + " -W",
		b.authority + " S-", trader + " -W", localnet.perpAssetMap + " -W", localnet.gti + " -W", localnet.atb + " -W",
		m.orderbook.String() + " -W", m.spline.String() + " -W",
	}
}

// TestCancels checks resting and cancel-all transactions match rise-public's builders and that gone orders, refusals and failed sends are reported clearly.
func TestCancels(t *testing.T) {
	ctx := context.Background()

	t.Run("discriminators match the TS program metadata", func(t *testing.T) {
		assert.Equal(t, [8]byte{234, 204, 126, 94, 222, 22, 141, 24}, discCancelOrdersByID)
		assert.Equal(t, [8]byte{98, 191, 75, 220, 115, 40, 71, 237}, discCancelAll)
		assert.Equal(t, [8]byte{142, 173, 238, 126, 79, 19, 53, 103}, discCancelAllPlusConditional)
	})

	t.Run("cancel_orders_by_id layout", func(t *testing.T) {
		data := cancelOrdersByIDData([]cancelID{{priceTicks: 50000, sequence: 12345}, {priceTicks: 1, sequence: 2}})
		assert.Equal(t, "eacc7e5ede168d18"+"02000000"+"00000000"+"50c3000000000000"+"3930000000000000"+"00000000"+"0100000000000000"+"0200000000000000", hex.EncodeToString(data))
		assert.Len(t, data, 8+4+2*20)
	})

	t.Run("resting order on an isolated subaccount", func(t *testing.T) {
		b := newBookFixture(t)
		c, fs := b.client(t, b.state)
		res, err := c.CancelOrder(ctx, venue.CancelOrderRequest{Account: b.authority, Symbol: "SOL-PERP", OrderID: "9223372036854775908", ClientID: "c1"})
		require.NoError(t, err)
		assert.Equal(t, venue.OrderResult{Venue: venue.Phoenix, Symbol: "SOL", OrderID: "9223372036854775908", ClientID: "c1", Status: statusCancelSubmit, TxID: "sigX"}, res)
		require.Len(t, fs.ixs, 1)
		assertIx(t, fs.ixs[0], testProgramID, "eacc7e5ede168d18"+"01000000"+"00000000"+"ca3a000000000000"+"6400000000000080", b.cancelAccounts(b.childPDA, b.sol)...)
		assert.Equal(t, b.authority, fs.feePayer)
		assert.False(t, fs.hasTrade)
		assert.Equal(t, []string{testProgramID, solana.ComputeBudgetProgram}, fs.policy.AllowedPrograms)
	})

	t.Run("an order no longer open sends nothing", func(t *testing.T) {
		b := newBookFixture(t)
		c, fs := b.client(t, b.state)
		for _, req := range []venue.CancelOrderRequest{
			{Account: b.authority, Symbol: "SOL", OrderID: "12345"},
			{Account: b.authority, Symbol: "ETH", OrderID: "77"},
		} {
			_, err := c.CancelOrder(ctx, req)
			assert.ErrorIs(t, err, venue.ErrNotFound, req.OrderID)
		}
		assert.Zero(t, fs.calls)
	})

	t.Run("cancel-all on one market leaves conditionals that reach other markets", func(t *testing.T) {
		b := newBookFixture(t)
		c, fs := b.client(t, b.state)
		res, err := c.CancelAll(ctx, b.authority, "SOL")
		assert.ErrorIs(t, err, venue.ErrUnsupported)
		assert.Equal(t, []venue.OrderResult{
			{Venue: venue.Phoenix, Symbol: "SOL", OrderID: "77", Status: statusCancelSubmit, TxID: "sigX"},
			{Venue: venue.Phoenix, Symbol: "SOL", OrderID: "csl-3-1-lt"},
			{Venue: venue.Phoenix, Symbol: "SOL", OrderID: "9223372036854775908", Status: statusCancelSubmit, TxID: "sigX"},
		}, res)
		assert.Equal(t, 2, fs.calls)
		assertIx(t, fs.ixs[0], testProgramID, "62bf4bdc732847ed", b.cancelAccounts(b.childPDA, b.sol)...)
	})

	t.Run("cancel-all everywhere takes conditionals with cancel_all_plus_conditional", func(t *testing.T) {
		b := newBookFixture(t)
		c, fs := b.client(t, b.state)
		var sent [][]solana.Instruction
		c.sol = &recordingSender{fakeSender: fs, sent: &sent}
		res, err := c.CancelAll(ctx, b.authority, "")
		require.NoError(t, err)
		ids := make([]string, 0, len(res))
		for _, r := range res {
			assert.Equal(t, statusCancelSubmit, r.Status, r.OrderID)
			ids = append(ids, r.Symbol+"/"+r.OrderID)
		}
		assert.Equal(t, []string{"SOL/77", "ETH/ctp-3-2-gt", "SOL/9223372036854775908", "SOL/csl-3-1-lt"}, ids)
		require.Len(t, sent, 3)
		assertIx(t, sent[0][0], testProgramID, "62bf4bdc732847ed", b.cancelAccounts(b.traderPDA, b.sol)...)
		child := sol.MustPublicKeyFromBase58(b.childPDA)
		cond := conditionalOrdersAddress(b.p.program, child).String() + " -W"
		assertIx(t, sent[1][0], testProgramID, "8eadee7e4f133567", append(b.cancelAccounts(b.childPDA, b.eth), cond)...)
		assertIx(t, sent[2][0], testProgramID, "8eadee7e4f133567", append(b.cancelAccounts(b.childPDA, b.sol), cond)...)
	})

	t.Run("nothing open sends nothing", func(t *testing.T) {
		b := newBookFixture(t)
		c, fs := b.client(t, `{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"subaccounts":[{"subaccountIndex":0,"collateral":"1"}]}}`)
		res, err := c.CancelAll(ctx, b.authority, "")
		require.NoError(t, err)
		assert.Equal(t, []venue.OrderResult{}, res)
		assert.Zero(t, fs.calls)
	})

	t.Run("a failed send is reported per order", func(t *testing.T) {
		b := newBookFixture(t)
		c, fs := b.client(t, b.state)
		fs.sig, fs.err = "", errors.New("rpc down")
		res, err := c.CancelAll(ctx, b.authority, "")
		require.Error(t, err)
		require.Len(t, res, 4)
		for _, r := range res {
			assert.Empty(t, r.Status, r.OrderID)
			assert.Empty(t, r.TxID, r.OrderID)
		}
	})

	t.Run("malformed state, market or account is refused before signing", func(t *testing.T) {
		b := newBookFixture(t)
		for name, state := range map[string]string{
			"no price ticks": strings.Replace(b.state, `"priceTicks":"15050"`, `"priceTicks":""`, 1),
			"bad sequence":   strings.Replace(b.state, `"77"`, `"x77"`, 1),
			"subaccount 256": strings.Replace(b.state, `"subaccountIndex":3`, `"subaccountIndex":256`, 1),
		} {
			c, fs := b.client(t, state)
			_, err := c.CancelAll(ctx, b.authority, "")
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
			assert.Zero(t, fs.calls, name)
		}
		bad := newBookFixture(t)
		bad.routes[0].body = strings.Replace(bad.routes[0].body, bad.sol.spline.String(), bad.eth.spline.String(), 1)
		c, fs := bad.client(t, bad.state)
		_, err := c.CancelOrder(ctx, venue.CancelOrderRequest{Account: bad.authority, Symbol: "SOL", OrderID: "77"})
		assert.ErrorIs(t, err, venue.ErrUpstream)
		assert.Zero(t, fs.calls)
		_, err = c.CancelAll(ctx, "not-a-key", "")
		assert.ErrorIs(t, err, venue.ErrInvalidOrder)
		c.sol = nil
		_, err = c.CancelAll(ctx, bad.authority, "")
		assert.ErrorIs(t, err, venue.ErrNotConfigured)
	})

	t.Run("verify refuses any cancel but the expected one", func(t *testing.T) {
		b := newBookFixture(t)
		c, _ := b.client(t, b.state)
		auth := sol.MustPublicKeyFromBase58(b.authority)
		child := sol.MustPublicKeyFromBase58(b.childPDA)
		ids := []cancelID{{priceTicks: 15050, sequence: 9}}
		byID := bookCancel{disc: discCancelOrdersByID, traderAccount: child, orderbook: b.sol.orderbook, ids: ids}
		all := bookCancel{disc: discCancelAllPlusConditional, traderAccount: child, orderbook: b.sol.orderbook}
		good := func() solana.Instruction { return b.p.cancelOrdersByIDIx(auth, child, b.k, b.sol, ids) }
		require.NoError(t, c.verifyBookCancel(b.authority, []solana.Instruction{good()}, []bookCancel{byID}))
		require.NoError(t, c.verifyBookCancel(b.authority, []solana.Instruction{b.p.cancelAllPlusConditionalIx(auth, child, b.k, b.sol)}, []bookCancel{all}))
		other := sol.MustPublicKeyFromBase58(b.other)
		for name, ix := range map[string]solana.Instruction{
			"other trader":     b.p.cancelOrdersByIDIx(auth, other, b.k, b.sol, ids),
			"other order":      b.p.cancelOrdersByIDIx(auth, child, b.k, b.sol, []cancelID{{priceTicks: 15050, sequence: 10}}),
			"two orders":       b.p.cancelOrdersByIDIx(auth, child, b.k, b.sol, append(ids, ids...)),
			"other market":     b.p.cancelOrdersByIDIx(auth, child, b.k, b.eth, ids),
			"cancel all":       b.p.cancelAllIx(auth, child, b.k, b.sol),
			"other signer":     b.p.cancelOrdersByIDIx(other, child, b.k, b.sol, ids),
			"other program":    func() solana.Instruction { ix := good(); ix.ProgramID = b.other; return ix }(),
			"extra signer":     func() solana.Instruction { ix := good(); ix.Accounts[5].IsSigner = true; return ix }(),
			"read-only trader": func() solana.Instruction { ix := good(); ix.Accounts[4].IsWritable = false; return ix }(),
			"too few accounts": func() solana.Instruction { ix := good(); ix.Accounts = ix.Accounts[:9]; return ix }(),
		} {
			assert.ErrorIs(t, c.verifyBookCancel(b.authority, []solana.Instruction{ix}, []bookCancel{byID}), venue.ErrUpstream, name)
		}
		assert.ErrorIs(t, c.verifyBookCancel(b.authority, []solana.Instruction{good(), good()}, []bookCancel{byID}), venue.ErrUpstream)
		wrongCond := b.p.cancelAllPlusConditionalIx(auth, child, b.k, b.sol)
		wrongCond.Accounts[len(wrongCond.Accounts)-1].Pubkey = b.other
		assert.ErrorIs(t, c.verifyBookCancel(b.authority, []solana.Instruction{wrongCond}, []bookCancel{all}), venue.ErrUpstream)
		assert.ErrorIs(t, c.verifyBookCancel(b.authority, []solana.Instruction{good()}, []bookCancel{{disc: discCancelOrdersByID, traderAccount: child, orderbook: b.sol.orderbook}}), venue.ErrUpstream)
	})
}

// recordingSender keeps every transaction a fakeSender is asked to send, in order.
type recordingSender struct {
	*fakeSender
	sent *[][]solana.Instruction
}

// SendInstructions records the transaction and answers as the wrapped fakeSender does.
func (r *recordingSender) SendInstructions(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy) (string, error) {
	*r.sent = append(*r.sent, ixs)
	return r.fakeSender.SendInstructions(ctx, feePayer, ixs, policy)
}

// TestStopOrders checks a stop order closes the right position with exactly the leg it asks for and that nothing else Phoenix builds is signed.
func TestStopOrders(t *testing.T) {
	ctx := context.Background()
	stateWith := func(lots string) string {
		return `{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"subaccounts":[{"subaccountIndex":0,"collateral":"1"},` +
			`{"subaccountIndex":3,"collateral":"1","positions":[{"symbol":"SOL","basePositionLots":"` + lots + `","entryPriceUsd":"150"}]}]}}`
	}
	sizeLots := func(lots uint64) []byte { return append(binary.LittleEndian.AppendUint64([]byte{1}, lots), 0) }
	newStopClient := func(t *testing.T, f fixture, state string, reply func(body map[string]any) string) (*Client, *fakeSender, *map[string]any) {
		var seen map[string]any
		c := newTestClient(t,
			route{method: http.MethodGet, path: "/v1/view/exchange/market/SOL", body: marketJSON},
			route{method: http.MethodGet, path: "/v1/trader/state/" + f.authority, body: state},
			route{method: http.MethodPost, path: positionConditionalPath, reply: func(body map[string]any) string { seen = body; return reply(body) }},
		)
		fs := &fakeSender{sig: "sigS"}
		c.sol = fs
		return c, fs, &seen
	}
	echo := func(f fixture) func(body map[string]any) string {
		return func(body map[string]any) string {
			return `[` + conditionalIxJSON(f, false, sizeLots(uint64(body["numBaseLots"].(float64))), bodyLegs(body)...) + `]`
		}
	}

	t.Run("sell stop-market closes a long", func(t *testing.T) {
		f := newFixture(t)
		c, fs, seen := newStopClient(t, f, stateWith("250"), echo(f))
		res, err := c.PlaceOrder(ctx, venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Sell, Type: venue.StopOrder, Size: "1", TriggerPrice: "140", ClientID: "c9"})
		require.NoError(t, err)
		assert.Equal(t, venue.OrderResult{Venue: venue.Phoenix, Symbol: "SOL", ClientID: "c9", Status: statusSubmitted, TxID: "sigS"}, res)
		assert.Equal(t, map[string]any{
			"authority": f.authority, "traderPdaIndex": float64(0), "traderSubaccountIndex": float64(3), "isIsolated": true, "symbol": "SOL",
			"numBaseLots": float64(100),
			"lessTrigger": map[string]any{"side": "ask", "orderKind": "ioc", "triggerPriceInTicks": float64(14000), "executionPriceInTicks": float64(13860)},
		}, *seen)
		assert.True(t, fs.hasTrade)
		assert.Equal(t, signer.PerpOrder("SOL", "", "", true), fs.trade)
		spend, err := c.SpendUSD(ctx, venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Sell, Type: venue.StopOrder, Size: "1", TriggerPrice: "140"})
		require.NoError(t, err)
		assert.Equal(t, "0", spend)
	})

	t.Run("buy stop-limit closes a short", func(t *testing.T) {
		f := newFixture(t)
		c, _, seen := newStopClient(t, f, stateWith("-250"), echo(f))
		_, err := c.PlaceOrder(ctx, venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Buy, Type: venue.StopOrder, Size: "2.5", TriggerPrice: "160", Price: "161"})
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"side": "bid", "orderKind": "limit", "triggerPriceInTicks": float64(16000), "executionPriceInTicks": float64(16100)}, (*seen)["greaterTrigger"])
		assert.Equal(t, float64(250), (*seen)["numBaseLots"])
	})

	t.Run("a stop with nothing to close or a bad request is refused", func(t *testing.T) {
		f := newFixture(t)
		for name, tc := range map[string]struct {
			state string
			req   venue.PlaceOrderRequest
		}{
			"no position":       {stateWith("0"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "1", TriggerPrice: "140"}},
			"same side":         {stateWith("-250"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "1", TriggerPrice: "140"}},
			"larger than held":  {stateWith("250"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "3", TriggerPrice: "140"}},
			"no trigger":        {stateWith("250"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "1"}},
			"with take-profit":  {stateWith("250"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "1", TriggerPrice: "140", TakeProfit: "200"}},
			"fractional lots":   {stateWith("250"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "0.001", TriggerPrice: "140"}},
			"slippage over max": {stateWith("250"), venue.PlaceOrderRequest{Side: venue.Sell, Size: "1", TriggerPrice: "140", Slippage: "0.5"}},
		} {
			c, fs, _ := newStopClient(t, f, tc.state, echo(f))
			tc.req.Account, tc.req.Symbol, tc.req.Type = f.authority, "SOL", venue.StopOrder
			_, err := c.PlaceOrder(ctx, tc.req)
			assert.ErrorIs(t, err, venue.ErrInvalidOrder, name)
			assert.Zero(t, fs.calls, name)
		}
	})

	t.Run("anything but the requested stop is never signed", func(t *testing.T) {
		f := newFixture(t)
		order := rawIxJSON(testProgramID, []string{testProgramID, "Log", "Glob", f.authority, f.childPDA}, 3, append(discPlaceMarketOrder[:], 2, 0, 0))
		sl := testLeg{direction: triggerLess, side: sideAsk, ticks: 14000, exec: 13860}
		for name, reply := range map[string]string{
			"other trigger":   `[` + conditionalIxJSON(f, false, sizeLots(100), testLeg{direction: triggerLess, side: sideAsk, ticks: 13000, exec: 12870}) + `]`,
			"extra leg":       `[` + conditionalIxJSON(f, false, sizeLots(100), sl, testLeg{direction: triggerGreater, side: sideAsk, ticks: 20000, kind: legKindLimit}) + `]`,
			"other size":      `[` + conditionalIxJSON(f, false, sizeLots(250), sl) + `]`,
			"two stops":       `[` + conditionalIxJSON(f, false, sizeLots(100), sl) + `,` + conditionalIxJSON(f, false, sizeLots(100), sl) + `]`,
			"order alongside": `[` + conditionalIxJSON(f, false, sizeLots(100), sl) + `,` + order + `]`,
			"none":            `[` + ixJSON(solana.ComputeBudgetProgram, f.authority) + `]`,
		} {
			c, fs, _ := newStopClient(t, f, stateWith("250"), func(map[string]any) string { return reply })
			_, err := c.PlaceOrder(ctx, venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Sell, Type: venue.StopOrder, Size: "1", TriggerPrice: "140"})
			assert.ErrorIs(t, err, venue.ErrUpstream, name)
			assert.Zero(t, fs.calls, name)
		}
		other, _, _ := newStopClient(t, f, `{"authority":"x","traderPdaIndex":0,"slot":1,"snapshot":{"subaccounts":[{"subaccountIndex":4,"collateral":"1","positions":[{"symbol":"SOL","basePositionLots":"250","entryPriceUsd":"150"}]}]}}`, echo(f))
		_, err := other.PlaceOrder(ctx, venue.PlaceOrderRequest{Account: f.authority, Symbol: "SOL", Side: venue.Sell, Type: venue.StopOrder, Size: "1", TriggerPrice: "140"})
		assert.ErrorIs(t, err, venue.ErrUpstream)
	})
}

// TestCapabilities checks Phoenix offers stops and cancels but no order modify.
func TestCapabilities(t *testing.T) {
	c := newTestClient(t).Capabilities()
	assert.Equal(t, []venue.OrderType{venue.LimitOrder, venue.MarketOrder, venue.StopOrder}, c.OrderTypes)
	assert.True(t, c.CancelOrder)
	assert.True(t, c.CancelAll)
	assert.False(t, c.ModifyOrder)
	assert.False(t, c.Claim)
	var _ venue.Describer = (*Client)(nil)
}
