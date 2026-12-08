package world

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	sgo "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Random token, ledger and Lander co-signer addresses used by the fake World backend.
var (
	testYes    = sgo.NewWallet().PublicKey().String()
	testNo     = sgo.NewWallet().PublicKey().String()
	testLedger = sgo.NewWallet().PublicKey().String()
	testLander = sgo.NewWallet().PublicKey().String()
)

// fakeWorld is a stand-in World backend and Lander that records the last order request and the last transaction sent.
type fakeWorld struct {
	t            *testing.T
	orderTx      string
	lastOrder    http.Header
	lastQuery    map[string]string
	orderBody    map[string]any
	landerHeader http.Header
	landerBody   map[string]any
	landerReply  func(w http.ResponseWriter, sig string)
	positions    []any
	posQuery     url.Values
	posHeader    http.Header
}

// handler serves fake market list pages and order replies.
func (f *fakeWorld) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(f.t, "active", r.URL.Query().Get("status"))
		assert.Equal(f.t, "all", r.URL.Query().Get("kind"))
		assert.Equal(f.t, "200", r.URL.Query().Get("limit"))
		writeJSON(w, map[string]any{"events": []any{map[string]any{"ticker": "EV-BTC", "title": "Crypto Up or Down"}}, "cursor": nil})
	})
	mux.HandleFunc("/api/v1/markets", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(f.t, "https://world.xyz", r.Header.Get("Origin"))
		assert.Equal(f.t, "active", r.URL.Query().Get("status"))
		assert.Equal(f.t, "200", r.URL.Query().Get("limit"))
		cash := testCash
		switch r.URL.Query().Get("cursor") {
		case "":
			writeJSON(w, map[string]any{
				"markets": []any{map[string]any{
					"id": "mkt-1", "eventTicker": "EV-BTC", "title": "BTC Up", "status": "active",
					"yesBid": 0.24, "yesAsk": "0.26", "noBid": 0.73, "noAsk": 0.77,
					"volume24hFp": 1234500000, "openInterestFp": 99000000,
					"accounts": map[string]any{cash: map[string]any{"marketLedger": testLedger, "yesMint": testYes, "noMint": testNo, "isInitialized": true}},
				}},
				"cursor": "page2",
			})
		case "page2":
			writeJSON(w, map[string]any{
				"markets": []any{map[string]any{
					"id": "mkt-2", "eventTicker": "EV-ETH", "title": "ETH Up", "yesBid": 0.5, "yesAsk": 0.52,
					"openTime": 1784505600, "closeTime": 1863561600,
					"accounts": map[string]any{cash: map[string]any{"marketLedger": "Ledger222", "yesMint": "Y2", "noMint": "N2", "isInitialized": false}},
				}},
				"cursor": nil,
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/api/v1/positions", func(w http.ResponseWriter, r *http.Request) {
		f.posQuery, f.posHeader = r.URL.Query(), r.Header
		writeJSON(w, map[string]any{"positions": f.positions})
	})
	mux.HandleFunc("/order", func(w http.ResponseWriter, r *http.Request) {
		f.lastOrder = r.Header
		f.lastQuery = map[string]string{}
		for k := range r.URL.Query() {
			f.lastQuery[k] = r.URL.Query().Get(k)
		}
		if r.URL.Query().Get("outputMint") == "Y2" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"msg":"Route not found","code":"route_not_found"}`)
			return
		}
		if f.orderBody != nil {
			writeJSON(w, f.orderBody)
			return
		}
		writeJSON(w, map[string]any{
			"inputMint": r.URL.Query().Get("inputMint"), "outputMint": r.URL.Query().Get("outputMint"),
			"inAmount": r.URL.Query().Get("amount"), "outAmount": "14218261", "priceImpactPct": "0.01",
			"platformFee": map[string]any{"amount": "306570", "feeBps": 216},
			"transaction": f.orderTx, "lastValidBlockHeight": 279632475,
		})
	})
	mux.HandleFunc("POST /{$}", func(w http.ResponseWriter, r *http.Request) {
		f.landerHeader = r.Header
		f.landerBody = map[string]any{}
		if !assert.NoError(f.t, json.NewDecoder(r.Body).Decode(&f.landerBody)) {
			return
		}
		params, _ := f.landerBody["params"].([]any)
		if !assert.Len(f.t, params, 2) {
			return
		}
		encoded, _ := params[0].(string)
		raw, _ := base64.StdEncoding.DecodeString(encoded)
		tx, err := sgo.TransactionFromBytes(raw)
		if !assert.NoError(f.t, err) || !assert.NotEmpty(f.t, tx.Signatures) {
			return
		}
		sig := tx.Signatures[0].String()
		if f.landerReply != nil {
			f.landerReply(w, sig)
			return
		}
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": 1, "result": sig})
	})
	return mux
}

// writeJSON writes v as a JSON reply.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// defaults is the World config built only from its default values.
var defaults = func() Config {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{}})
	if err != nil {
		panic(err)
	}
	return cfg
}()

// Default CASH, prediction program and DFlow program addresses used in tests.
var (
	testCash    = defaults.CashMint
	testPredict = defaults.PredictProgramID
	testDFlow   = defaults.DFlowProgramID
)

// testConfig returns a config with an API key and a pinned Lander co-signer that points every World backend at the given URL.
func testConfig(url string) Config {
	cfg := defaults
	cfg.MarketsURL, cfg.PublicMarketsURL, cfg.OrderURL, cfg.LanderURL = url, url, url, url
	cfg.MarketsFallbackURLs, cfg.OrderFallbackURLs = nil, nil
	cfg.APIKey = "test-key"
	cfg.LanderSigners = []string{testLander}
	cfg.CatalogTTL = time.Minute
	cfg.Timeout = 5 * time.Second
	return cfg
}

// newClient creates a World client that talks to the given test server.
func newClient(t *testing.T, srv *httptest.Server, sol *solana.Client) *Client {
	c, err := New(testConfig(srv.URL), venue.HTTP{Base: srv.Client().Transport}, sol, discardLogger())
	require.NoError(t, err)
	return c
}

// discardLogger returns a logger that throws away all output.
func discardLogger() *zap.Logger { return zap.NewNop() }

// newTestClient starts a fake World backend and returns a client for it.
func newTestClient(t *testing.T) (*Client, *fakeWorld) {
	f := &fakeWorld{t: t}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return newClient(t, srv, nil), f
}

// testMarketsPaginatesAndSplitsOutcomes checks that all pages are read and each market becomes YES and NO.
func testMarketsPaginatesAndSplitsOutcomes(t *testing.T) {
	c, _ := newTestClient(t)
	ms, err := c.Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 4)
	assert.Equal(t, "mkt-1:YES", ms[0].Symbol)
	assert.Equal(t, "mkt-1:NO", ms[1].Symbol)
	assert.Equal(t, venue.Prediction, ms[0].Kind)
	assert.Equal(t, testYes, ms[0].Extra["yesMint"])
	assert.Equal(t, testNo, ms[1].Extra["mint"])
	assert.Equal(t, testLedger, ms[0].Extra["marketLedger"])
	assert.Equal(t, "false", ms[3].Extra["isInitialized"])
}

// testTickerAndOrderBook checks ticker and order book prices and unknown symbols.
func testTickerAndOrderBook(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	tk, err := c.Ticker(ctx, "mkt-1:NO")
	require.NoError(t, err)
	assert.Equal(t, "0.73", tk.BestBid)
	assert.Equal(t, "0.77", tk.BestAsk)
	assert.Equal(t, "0.75", tk.Mark)
	assert.Equal(t, "1234.5", tk.Volume24h)

	ob, err := c.OrderBook(ctx, "mkt-1:YES", 10)
	require.NoError(t, err)
	assert.Equal(t, []venue.Level{{Price: "0.24"}}, ob.Bids)
	assert.Equal(t, []venue.Level{{Price: "0.26"}}, ob.Asks)

	_, err = c.Ticker(ctx, "mkt-9:YES")
	assert.ErrorIs(t, err, venue.ErrNotFound)
	_, err = c.Ticker(ctx, "mkt-1")
	assert.ErrorIs(t, err, venue.ErrNotFound)
	_, err = c.Trades(ctx, "mkt-1:YES", 10)
	assert.ErrorIs(t, err, venue.ErrUnsupported)
}

// testQuoteBuyAndSell checks the request sent and the quote returned for buys and sells.
func testQuoteBuyAndSell(t *testing.T) {
	c, f := newTestClient(t)
	ctx := context.Background()
	q, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "3.531378"})
	require.NoError(t, err)
	assert.Equal(t, testCash, f.lastQuery["inputMint"])
	assert.Equal(t, testYes, f.lastQuery["outputMint"])
	assert.Equal(t, "3531378", f.lastQuery["amount"])
	assert.Equal(t, "200", f.lastQuery["slippageBps"])
	assert.Equal(t, "true", f.lastQuery["dynamicComputeUnitLimit"])
	assert.Equal(t, "https://world.xyz", f.lastOrder.Get("Origin"))
	assert.Equal(t, "test-key", f.lastOrder.Get(venue.APIKeyHeader))
	assert.Equal(t, "14.218261", q.OutAmount)
	assert.Equal(t, "0.24836919", q.Price)
	assert.Equal(t, "0.30657", q.Fee)
	assert.Equal(t, "0.01", q.PriceImpact)

	_, err = c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:NO", Side: venue.Sell, Size: "1", Slippage: "0.005"})
	require.NoError(t, err)
	assert.Equal(t, testNo, f.lastQuery["inputMint"])
	assert.Equal(t, testCash, f.lastQuery["outputMint"])
	assert.Equal(t, "50", f.lastQuery["slippageBps"])

	_, err = c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-2:YES", Side: venue.Buy, Size: "1"})
	assert.ErrorIs(t, err, venue.ErrNotFound)
	_, err = c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "0.0000001"})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// testPlaceOrderRejections checks that limit orders, missing Solana setup and cancels are refused.
func testPlaceOrderRejections(t *testing.T) {
	c, _ := newTestClient(t)
	_, err := c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Type: venue.LimitOrder, Size: "1", Price: "0.2"})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	_, err = c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Type: venue.MarketOrder, Size: "1"})
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
	_, err = c.CancelOrder(context.Background(), venue.CancelOrderRequest{})
	assert.ErrorIs(t, err, venue.ErrUnsupported)
}

// buildTx creates an encoded test transaction paid for by the given address.
func buildTx(t *testing.T, payer sgo.PublicKey, extra ...sgo.PublicKey) string {
	accts := []*sgo.AccountMeta{sgo.Meta(payer).SIGNER().WRITE()}
	for _, k := range extra {
		accts = append(accts, sgo.Meta(k).WRITE())
	}
	ix := sgo.NewInstruction(sgo.MustPublicKeyFromBase58("DF1ow4tspfHX9JwWJsAb9epbkA8hmpSEAtxXy1V27QBH"), accts, []byte{1})
	tx, err := sgo.NewTransaction([]sgo.Instruction{ix}, sgo.Hash{}, sgo.TransactionPayer(payer))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

// newCatalogClient creates a World client whose market list is served by the given test handler and whose event list is empty.
func newCatalogClient(t *testing.T, h http.HandlerFunc) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events" {
			writeJSON(w, map[string]any{"events": []any{}})
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return newClient(t, srv, nil)
}

// market returns a fake market listing with the given ID.
func market(id string) map[string]any {
	return map[string]any{"id": id, "accounts": map[string]any{testCash: map[string]any{"marketLedger": testLedger, "yesMint": testYes, "noMint": testNo}}}
}

// testCatalogBreaksCursorLoops checks that paging stops when a cursor repeats.
func testCatalogBreaksCursorLoops(t *testing.T) {
	var hits atomic.Int32
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		next := map[string]string{"": "A", "A": "B", "B": "A"}[r.URL.Query().Get("cursor")]
		writeJSON(w, map[string]any{"markets": []any{market("m-" + next)}, "nextCursor": next})
	})
	_, err := c.catalog(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int32(3), hits.Load())
}

// testCatalogPageCap checks that paging stops at the page limit with an error.
func testCatalogPageCap(t *testing.T) {
	var hits atomic.Int32
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		writeJSON(w, map[string]any{"markets": []any{market(fmt.Sprint(n))}, "nextCursor": fmt.Sprint(n)})
	})
	_, err := c.catalog(context.Background())
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Equal(t, int32(defaults.MaxCatalogPages), hits.Load())
}

// testCatalogMarketCap checks that loading stops with an error when there are too many markets.
func testCatalogMarketCap(t *testing.T) {
	page := make([]any, defaults.MaxCatalogMarkets/2+1)
	for i := range page {
		page[i] = map[string]any{"id": fmt.Sprint(i)}
	}
	var hits atomic.Int32
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		writeJSON(w, map[string]any{"markets": page, "nextCursor": fmt.Sprint(n)})
	})
	_, err := c.catalog(context.Background())
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Equal(t, int32(2), hits.Load())
}

// testCatalogBodyCap checks that an oversized reply is refused.
func testCatalogBodyCap(t *testing.T) {
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"markets":[],"pad":"`+strings.Repeat("x", defaults.MaxResponseBytes)+`"}`)
	})
	_, err := c.catalog(context.Background())
	assert.ErrorIs(t, err, venue.ErrUpstream)
}

// testCatalogIgnoresNonCashAccounts checks that markets without CASH addresses cannot be traded.
func testCatalogIgnoresNonCashAccounts(t *testing.T) {
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"markets": []any{map[string]any{"id": "m", "accounts": map[string]any{"OTHER": map[string]any{"marketLedger": testLedger, "yesMint": testYes, "noMint": testNo}}}}})
	})
	m, err := c.Market(context.Background(), "m:YES")
	require.NoError(t, err)
	assert.Empty(t, m.Extra["mint"])
	assert.Empty(t, m.Extra["marketLedger"])
	_, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "m:YES", Side: venue.Buy, Size: "1"})
	assert.ErrorIs(t, err, venue.ErrNotFound)
}

// testCatalogSingleLoadAndStaleDuringRefresh checks that callers share one download and get the old list while it refreshes.
func testCatalogSingleLoadAndStaleDuringRefresh(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})
	block := atomic.Bool{}
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if block.Load() {
			<-gate
		}
		writeJSON(w, map[string]any{"markets": []any{market(fmt.Sprint("gen-", n))}})
	})
	ctx := context.Background()

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			cat, err := c.catalog(ctx)
			assert.NoError(t, err)
			assert.NotNil(t, cat)
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), hits.Load())

	stale, err := c.catalog(ctx)
	require.NoError(t, err)
	c.cat.Expire()
	block.Store(true)

	for range 5 {
		got, err := c.catalog(ctx)
		require.NoError(t, err)
		assert.Same(t, stale, got)
	}
	close(gate)
	require.Eventually(t, func() bool {
		got, err := c.catalog(ctx)
		return err == nil && got != stale
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(2), hits.Load())
}

// testCatalogFirstLoadHonoursContext checks that waiting for the first load stops when the caller gives up.
func testCatalogFirstLoadHonoursContext(t *testing.T) {
	gate := make(chan struct{})
	c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
		<-gate
		writeJSON(w, map[string]any{"markets": []any{}})
	})
	t.Cleanup(func() { close(gate) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := c.catalog(ctx)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// fakeSol is a stand-in Solana client that records the transaction, rules and relay it was given.
type fakeSol struct {
	sig      string
	err      error
	calls    int
	tx       []byte
	policy   solana.Policy
	relay    solana.Relay
	balances []solana.TokenBalance
}

// SendSerializedVia records the transaction, rules and relay and returns the preset signature and error.
func (f *fakeSol) SendSerializedVia(_ context.Context, _ string, tx []byte, p solana.Policy, relay solana.Relay) (string, error) {
	f.calls++
	f.tx, f.policy, f.relay = tx, p, relay
	return f.sig, f.err
}

// TokenBalances returns the preset balances.
func (f *fakeSol) TokenBalances(context.Context, string, string) ([]solana.TokenBalance, error) {
	return f.balances, nil
}

// fakeReader is a stand-in account reader that returns preset data.
type fakeReader struct {
	data  []byte
	owner string
	err   error
}

// AccountData returns the preset account data, owner and error.
func (f fakeReader) AccountData(context.Context, string) ([]byte, string, error) {
	return f.data, f.owner, f.err
}

// marketData builds fake on-chain market account bytes with the given token addresses.
func marketData(cash, yes, no string) []byte {
	b := make([]byte, marketAccountSize)
	copy(b, marketDiscriminator)
	copy(b[marketCashOffset:], sgo.MustPublicKeyFromBase58(cash).Bytes())
	copy(b[marketYesOffset:], sgo.MustPublicKeyFromBase58(yes).Bytes())
	copy(b[marketNoOffset:], sgo.MustPublicKeyFromBase58(no).Bytes())
	return b
}

// tradeEnv holds a client wired to fake backends and a test user for trading tests.
type tradeEnv struct {
	c    *Client
	f    *fakeWorld
	sol  *fakeSol
	user string
}

// newTradeEnv sets up a client with a fake World backend, a fake Solana client and valid market data.
func newTradeEnv(t *testing.T) tradeEnv {
	c, f := newTestClient(t)
	user := sgo.NewWallet().PublicKey()
	f.orderTx = buildTx(t, user)
	s := &fakeSol{sig: "sig-1"}
	c.sol = s
	c.accounts = fakeReader{data: marketData(testCash, testYes, testNo), owner: testPredict}
	return tradeEnv{c: c, f: f, sol: s, user: user.String()}
}

// order builds a market order of a fixed size for the test user.
func (e tradeEnv) order(side venue.Side, symbol string) venue.PlaceOrderRequest {
	return venue.PlaceOrderRequest{Account: e.user, Symbol: symbol, Side: side, Type: venue.MarketOrder, Size: "3.531378", ClientID: "cid"}
}

// testPlaceOrderPolicy checks the safety rules sent with buy and sell orders, with balance changes in raw base units.
func testPlaceOrderPolicy(t *testing.T) {
	e := newTradeEnv(t)
	res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
	require.NoError(t, err)
	assert.Equal(t, venue.StatusFilled, res.Status)
	assert.Equal(t, "sig-1", res.TxID)
	assert.Empty(t, res.Filled)
	assert.Empty(t, res.FilledAvg)
	p := e.sol.policy
	assert.ElementsMatch(t, []string{testDFlow, testPredict, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram}, p.AllowedPrograms)
	assert.Equal(t, []string{e.user}, p.AllowedSigners)
	assert.Equal(t, uint64(2_000_000), p.MaxComputeUnitPrice)
	assert.Equal(t, uint64(50_000_000), p.MaxSOLSpend)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: testYes, MinDelta: "13933895"},
		{Owner: e.user, Mint: testCash, MaxDecrease: "3531378"},
	}, p.Expect)
	assert.Equal(t, uint64(279632475), p.LastValidBlockHeight)
	assert.NotNil(t, e.sol.relay, "orders go to Lander, never straight to our RPC")

	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "mkt-1:NO"))
	require.NoError(t, err)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: testCash, MinDelta: "13933895"},
		{Owner: e.user, Mint: testNo, MaxDecrease: "3531378"},
	}, e.sol.policy.Expect)
}

// testPlaceOrderRejectsForeignFeePayer checks that a missing transaction, or one paid by someone else, is refused.
func testPlaceOrderRejectsForeignFeePayer(t *testing.T) {
	e := newTradeEnv(t)
	e.f.orderTx = buildTx(t, sgo.NewWallet().PublicKey())
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	assert.Zero(t, e.sol.calls)

	e.f.orderTx = ""
	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Zero(t, e.sol.calls)
}

// testPlaceOrderRejectsMismatchedOrderResponse checks that an order reply that differs from the request is refused.
func testPlaceOrderRejectsMismatchedOrderResponse(t *testing.T) {
	e := newTradeEnv(t)
	base := map[string]any{"inputMint": testCash, "outputMint": testYes, "inAmount": "3531378", "outAmount": "14218261", "transaction": e.f.orderTx}
	for name, mut := range map[string]func(map[string]any){
		"output mint": func(m map[string]any) { m["outputMint"] = testNo },
		"input mint":  func(m map[string]any) { m["inputMint"] = testNo },
		"in amount":   func(m map[string]any) { m["inAmount"] = "9999999" },
	} {
		t.Run(name, func(t *testing.T) {
			body := map[string]any{}
			for k, v := range base {
				body[k] = v
			}
			mut(body)
			e.f.orderBody = body
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, e.sol.calls)
		})
	}
}

// testPlaceOrderChecksMarketPrice checks a quote paying out well under the market's ask for a buy, or bid for a sell,
// is refused, World's own fee is not counted against it, and a catalog past VENUE_PRICE_MAX_AGE fails closed.
func testPlaceOrderChecksMarketPrice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		side   venue.Side
		symbol string
		body   map[string]any
		ok     bool
	}{
		{name: "buy at the ask", side: venue.Buy, symbol: "mkt-1:YES", body: map[string]any{"outAmount": "13310579"}, ok: true},
		{name: "buy short of the ask", side: venue.Buy, symbol: "mkt-1:YES", body: map[string]any{"outAmount": "13310578"}},
		{name: "buy short of the ask until its fee", side: venue.Buy, symbol: "mkt-1:YES", body: map[string]any{"outAmount": "13000000", "platformFee": map[string]any{"amount": "310579", "feeBps": 233}}, ok: true},
		{name: "sell at the bid", side: venue.Sell, symbol: "mkt-1:NO", body: map[string]any{"outAmount": "2526349"}, ok: true},
		{name: "sell short of the bid", side: venue.Sell, symbol: "mkt-1:NO", body: map[string]any{"outAmount": "2526347"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTradeEnv(t)
			in, out := testCash, testYes
			if tc.side == venue.Sell {
				in, out = testNo, testCash
			}
			e.f.orderBody = map[string]any{"inputMint": in, "outputMint": out, "inAmount": "3531378", "transaction": e.f.orderTx}
			maps.Copy(e.f.orderBody, tc.body)
			_, quoteErr := e.c.Quote(context.Background(), e.order(tc.side, tc.symbol))
			_, err := e.c.PlaceOrder(context.Background(), e.order(tc.side, tc.symbol))
			if tc.ok {
				require.NoError(t, quoteErr)
				require.NoError(t, err)
				assert.Equal(t, 1, e.sol.calls)
				return
			}
			assert.ErrorIs(t, quoteErr, venue.ErrUpstream)
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, e.sol.calls)
		})
	}

	t.Run("stale market prices fail closed", func(t *testing.T) {
		e := newTradeEnv(t)
		_, err := e.c.Quote(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
		require.NoError(t, err)
		e.c.maxAge = time.Nanosecond
		_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
		assert.ErrorIs(t, err, venue.ErrUpstream)
		_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
		assert.ErrorIs(t, err, venue.ErrUpstream)
		assert.Zero(t, e.sol.calls)
		_, err = e.c.Ticker(context.Background(), "mkt-1:YES")
		assert.NoError(t, err, "market data still serves the cached catalog")
	})
}

// testPlaceOrderSendOutcomes checks the order status and error for each way sending can end.
func testPlaceOrderSendOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		sig     string
		err     error
		status  string
		wantErr error
	}{
		{"unconfirmed keeps signature", "sig-u", errors.Join(venue.ErrUnconfirmed, errors.New("timeout")), venue.StatusPending, nil},
		{"failed on chain", "sig-f", errors.Join(solana.ErrTxFailed, venue.ErrRejected), venue.StatusRejected, venue.ErrRejected},
		{"policy rejection", "", venue.ErrInvalidOrder, "", venue.ErrInvalidOrder},
		{"transport failure", "", errors.New("dial"), "", venue.ErrUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTradeEnv(t)
			e.sol.sig, e.sol.err = tc.sig, tc.err
			res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.status, res.Status)
			assert.Equal(t, tc.sig, res.TxID)
			assert.Empty(t, res.Filled)
			assert.Empty(t, res.FilledAvg)
		})
	}
}

// testPlaceOrderVerifiesMarketOnChain checks that orders stop when the on-chain market does not match.
func testPlaceOrderVerifiesMarketOnChain(t *testing.T) {
	other := sgo.NewWallet().PublicKey().String()
	good := marketData(testCash, testYes, testNo)
	badDisc := marketData(testCash, testYes, testNo)
	badDisc[0] ^= 0xff
	cases := []struct {
		name   string
		reader accountReader
		want   error
	}{
		{"no reader", nil, venue.ErrNotConfigured},
		{"read error", fakeReader{err: errors.New("rpc down")}, venue.ErrUpstream},
		{"closed market", fakeReader{owner: testPredict}, venue.ErrNotFound},
		{"wrong owner", fakeReader{data: good, owner: other}, venue.ErrUpstream},
		{"wrong size", fakeReader{data: good[:300], owner: testPredict}, venue.ErrUpstream},
		{"wrong discriminator", fakeReader{data: badDisc, owner: testPredict}, venue.ErrUpstream},
		{"wrong cash mint", fakeReader{data: marketData(other, testYes, testNo), owner: testPredict}, venue.ErrUpstream},
		{"wrong yes mint", fakeReader{data: marketData(testCash, other, testNo), owner: testPredict}, venue.ErrUpstream},
		{"wrong no mint", fakeReader{data: marketData(testCash, testYes, other), owner: testPredict}, venue.ErrUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTradeEnv(t)
			e.c.accounts = tc.reader
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
			assert.ErrorIs(t, err, tc.want)
			assert.Zero(t, e.sol.calls)
			assert.Nil(t, e.f.lastQuery)
		})
	}
}

// testSlippageCapAndRounding checks slippage rounding and the slippage cap.
func testSlippageCapAndRounding(t *testing.T) {
	c, f := newTestClient(t)
	ctx := context.Background()
	for in, want := range map[string]string{"0.00295": "30", "0.00294": "29", "0.0000499": "0", "0.03": "300"} {
		_, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "1", Slippage: in})
		require.NoError(t, err, in)
		assert.Equal(t, want, f.lastQuery["slippageBps"], in)
	}
	for _, in := range []string{"0.0301", "0.5", "-0.01", "1", "abc"} {
		_, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "1", Slippage: in})
		assert.ErrorIs(t, err, venue.ErrInvalidOrder, in)
	}
	c.cfg.SlippageBps = 500
	_, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "1"})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// testNumericInputLengthBound checks that overly long numbers are refused before any request is sent.
func testNumericInputLengthBound(t *testing.T) {
	c, f := newTestClient(t)
	long := "0." + strings.Repeat("0", 31) + "1"
	_, err := c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "1" + strings.Repeat("0", 32)})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	_, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "1", Slippage: long})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	assert.Nil(t, f.lastQuery)
}

// testSizeSemantics checks that buy size is CASH to spend and sell size is tokens to sell.
func testSizeSemantics(t *testing.T) {
	c, _ := newTestClient(t)
	ctx := context.Background()
	_, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "1", Price: "0.25"})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)

	buy, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Buy, Size: "3.531378"})
	require.NoError(t, err)
	assert.Equal(t, "3.531378", buy.InAmount)
	assert.Equal(t, "14.218261", buy.OutAmount)

	sell, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "mkt-1:YES", Side: venue.Sell, Size: "2"})
	require.NoError(t, err)
	assert.Equal(t, "2", sell.InAmount)
	assert.Equal(t, "14.218261", sell.OutAmount)
}

// testUpstreamErrorsAreRedacted checks that backend error messages are hidden and only safe codes kept.
func testUpstreamErrorsAreRedacted(t *testing.T) {
	c, f := newTestClient(t)
	f.orderBody = nil
	_, err := c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "mkt-2:YES", Side: venue.Buy, Size: "1"})
	require.ErrorIs(t, err, venue.ErrNotFound)
	assert.Equal(t, "world: http 400: route_not_found", err.Error())
	assert.NotContains(t, err.Error(), "Route not found")

	e := newAPIError(502, []byte(`{"code":"<script>secret token abc</script>","msg":"internal detail"}`))
	assert.Equal(t, "world: http 502", e.Error())
	assert.ErrorIs(t, e, venue.ErrUpstream)
}

// testNewWiresSolanaAccountReader checks that New uses the Solana client to read market accounts.
func testNewWiresSolanaAccountReader(t *testing.T) {
	var methods sync.Map
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		methods.Store(req.Method, true)
		if req.Method != "getAccountInfo" {
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -32000, "message": "unavailable"}})
			return
		}
		data := base64.StdEncoding.EncodeToString(marketData(testCash, testYes, testNo))
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
			"context": map[string]any{"slot": 1},
			"value":   map[string]any{"lamports": 1, "owner": testPredict, "data": []string{data, "base64"}},
		}})
	}))
	t.Cleanup(rpc.Close)
	solCfg, err := env.ParseAsWithOptions[solana.Config](env.Options{Environment: map[string]string{}})
	require.NoError(t, err)
	sol := solana.New(solCfg, rpc.URL, rpc.Client(), nil)

	f := &fakeWorld{t: t}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	user := sgo.NewWallet().PublicKey()
	f.orderTx = buildTx(t, user)
	c := newClient(t, srv, sol)
	require.NotNil(t, c.accounts)

	_, err = c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: user.String(), Symbol: "mkt-1:YES", Side: venue.Buy, Type: venue.MarketOrder, Size: "1"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, venue.ErrNotConfigured)
	_, read := methods.Load("getAccountInfo")
	assert.True(t, read)
	_, sent := methods.Load("sendTransaction")
	assert.False(t, sent)
}

// testKeyedEndpointNeverLeaksSecret checks that an API key in the URL never shows up in errors.
func testKeyedEndpointNeverLeaksSecret(t *testing.T) {
	f := &fakeWorld{t: t}
	inner := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api-key") != "SECRET" || !strings.HasPrefix(r.URL.Path, "/v2/key/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.StripPrefix("/v2/key", inner).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	keyed := srv.URL + "/v2/key?api-key=SECRET"
	c, err := New(testConfig(keyed), venue.HTTP{}, nil, discardLogger())
	require.NoError(t, err)
	ms, err := c.Markets(context.Background())
	require.NoError(t, err)
	assert.NotEmpty(t, ms)

	srv.Close()
	c, err = New(testConfig(keyed), venue.HTTP{}, nil, discardLogger())
	require.NoError(t, err)
	_, err = c.Markets(context.Background())
	require.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), "SECRET")
	assert.NotContains(t, err.Error(), "/v2/key")
}

// TestEndToEnd reads World markets, prices a bet and places it under the safety checks.
func TestEndToEnd(t *testing.T) {
	t.Run("read paginated markets", testMarketsPaginatesAndSplitsOutcomes)
	t.Run("read ticker and order book", testTickerAndOrderBook)
	t.Run("quote buy and sell", testQuoteBuyAndSell)
	t.Run("place order under policy", testPlaceOrderPolicy)
}

// TestCatalog checks that loading the market list stays bounded and ignores bad data.
func TestCatalog(t *testing.T) {
	t.Run("breaks cursor loops", testCatalogBreaksCursorLoops)
	t.Run("page cap", testCatalogPageCap)
	t.Run("market cap", testCatalogMarketCap)
	t.Run("body cap", testCatalogBodyCap)
	t.Run("ignores non cash accounts", testCatalogIgnoresNonCashAccounts)
	t.Run("single load and stale during refresh", testCatalogSingleLoadAndStaleDuringRefresh)
	t.Run("first load honours context", testCatalogFirstLoadHonoursContext)
}

// TestPlaceOrderSafety checks that a bet is refused whenever the transaction or market looks wrong.
func TestPlaceOrderSafety(t *testing.T) {
	t.Run("rejections", testPlaceOrderRejections)
	t.Run("rejects foreign fee payer", testPlaceOrderRejectsForeignFeePayer)
	t.Run("rejects mismatched order response", testPlaceOrderRejectsMismatchedOrderResponse)
	t.Run("checks market price", testPlaceOrderChecksMarketPrice)
	t.Run("verifies market on chain", testPlaceOrderVerifiesMarketOnChain)
	t.Run("new wires solana account reader", testNewWiresSolanaAccountReader)
	t.Run("send outcomes", testPlaceOrderSendOutcomes)
}

// TestOrderInputs checks that order sizes, prices and slippage are read and limited correctly.
func TestOrderInputs(t *testing.T) {
	t.Run("slippage cap and rounding", testSlippageCapAndRounding)
	t.Run("numeric input length bound", testNumericInputLengthBound)
	t.Run("size semantics", testSizeSemantics)
}

// TestRedaction checks that World errors never reveal API keys or raw responses.
func TestRedaction(t *testing.T) {
	t.Run("keyed endpoint never leaks secret", testKeyedEndpointNeverLeaksSecret)
	t.Run("upstream errors are redacted", testUpstreamErrorsAreRedacted)
	t.Run("api key header sent only when set", testAPIKeyHeaderSentOnlyWhenSet)
	t.Run("key only goes to official hosts", testKeyOnlyGoesToOfficialHosts)
}

// testAPIKeyHeaderSentOnlyWhenSet checks keyed requests carry x-api-key and skip the public proxy, and keyless markets reads use the proxy with no key.
func testAPIKeyHeaderSentOnlyWhenSet(t *testing.T) {
	for _, key := range []string{"world-key", ""} {
		var official, public []string
		record := func(to *[]string) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				v, ok := r.Header[http.CanonicalHeaderKey(venue.APIKeyHeader)]
				*to = append(*to, fmt.Sprint(ok, v))
				writeJSON(w, map[string]any{})
			}))
		}
		officialSrv, publicSrv := record(&official), record(&public)
		cfg := testConfig(officialSrv.URL)
		cfg.PublicMarketsURL = publicSrv.URL
		cfg.APIKey = key
		c, err := New(cfg, venue.HTTP{}, nil, discardLogger())
		require.NoError(t, err)
		var out map[string]any
		require.NoError(t, c.getJSON(context.Background(), c.markets, "/api/v1/markets", nil, &out))
		require.NoError(t, c.getJSON(context.Background(), c.orders, "/order", nil, &out))
		officialSrv.Close()
		publicSrv.Close()
		if key != "" {
			assert.Equal(t, []string{"true [world-key]", "true [world-key]"}, official)
			assert.Empty(t, public)
			continue
		}
		assert.Equal(t, []string{"false []"}, official)
		assert.Equal(t, []string{"false []"}, public)
	}
}

// testKeyOnlyGoesToOfficialHosts checks Validate refuses a keyed config with any World URL off world.xyz and accepts the defaults.
func testKeyOnlyGoesToOfficialHosts(t *testing.T) {
	assert.Equal(t, "https://api.world.xyz", defaults.MarketsURL)
	assert.Empty(t, defaults.MarketsFallbackURLs)
	require.NoError(t, defaults.Validate())
	keyed := defaults
	keyed.APIKey = "k"
	require.NoError(t, keyed.Validate())
	for name, set := range map[string]func(*Config){
		"markets proxy":    func(c *Config) { c.MarketsURL = defaults.PublicMarketsURL },
		"markets fallback": func(c *Config) { c.MarketsFallbackURLs = []string{"https://markets-api-proxy.world-xyz.workers.dev"} },
		"order lookalike":  func(c *Config) { c.OrderURL = "https://quote-api.world.xyz.evil.example" },
		"lander http":      func(c *Config) { c.LanderURL = "http://lander.world.xyz" },
	} {
		cfg := keyed
		set(&cfg)
		assert.ErrorIs(t, cfg.Validate(), venue.ErrNotConfigured, name)
		cfg.APIKey = ""
		assert.NoError(t, cfg.Validate(), name)
	}
}

// TestMarketMetricsAndStatus checks listings carry 24h volume and open interest in contracts and in dollars estimated at each outcome's mid, dollar figures as null without a mid or contracts, liquidity and a missing listing time as null, and World lifecycle statuses mapped onto the shared ones.
func TestMarketMetricsAndStatus(t *testing.T) {
	c, _ := newTestClient(t)
	ms, err := c.Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 4)
	btc := ms[0]
	assert.Equal(t, venue.MarketActive, btc.Status)
	require.NotNil(t, btc.Volume24hContracts)
	assert.Equal(t, "1234.5", *btc.Volume24hContracts)
	require.NotNil(t, btc.OpenInterestContracts)
	assert.Equal(t, "99", *btc.OpenInterestContracts)
	require.NotNil(t, btc.Volume24hUSD)
	assert.Equal(t, "308.63", *btc.Volume24hUSD)
	require.NotNil(t, btc.OpenInterestUSD)
	assert.Equal(t, "24.75", *btc.OpenInterestUSD)
	assert.Equal(t, "true", btc.Extra["usdEstimated"])
	btcNo := ms[1]
	require.NotNil(t, btcNo.Volume24hUSD)
	assert.Equal(t, "925.88", *btcNo.Volume24hUSD)
	require.NotNil(t, btcNo.OpenInterestUSD)
	assert.Equal(t, "74.25", *btcNo.OpenInterestUSD)
	assert.Nil(t, btc.LiquidityUSD)
	assert.Nil(t, btc.ListedAt)
	eth := ms[2]
	assert.Nil(t, eth.Volume24hContracts)
	assert.Nil(t, eth.Volume24hUSD)
	assert.Nil(t, eth.OpenInterestUSD)
	assert.NotContains(t, eth.Extra, "usdEstimated")
	ethNo := ms[3]
	assert.Nil(t, ethNo.Volume24hUSD)

	noMid := toMarket(outcomeRef{market: catalogMarket{ID: "m", Volume24hFp: "10", OpenInterestFp: "5", YesBid: "0.4"}, outcome: OutcomeYes})
	assert.Nil(t, noMid.Volume24hUSD)
	assert.Nil(t, noMid.OpenInterestUSD)
	assert.NotContains(t, noMid.Extra, "usdEstimated")
	assert.Equal(t, venue.MarketClosed, eth.Status)
	assert.Equal(t, "", eth.Extra["venueStatus"])

	for raw, want := range map[string]string{
		"active": venue.MarketActive, "initialized": venue.MarketClosed, "inactive": venue.MarketClosed, "closed": venue.MarketClosed,
		"determined": venue.MarketResolved, "disputed": venue.MarketResolved, "amended": venue.MarketResolved, "finalized": venue.MarketResolved,
	} {
		assert.Equal(t, want, marketStatus(raw), raw)
	}
}

// signedTx builds a transaction paid for by payer, with cosigners as further required signers, and fills every signature slot with a made-up signature.
func signedTx(t *testing.T, payer sgo.PublicKey, cosigners ...sgo.PublicKey) []byte {
	accts := []*sgo.AccountMeta{sgo.Meta(payer).SIGNER().WRITE()}
	for _, k := range cosigners {
		accts = append(accts, sgo.Meta(k).SIGNER())
	}
	ix := sgo.NewInstruction(sgo.MustPublicKeyFromBase58(testDFlow), accts, []byte{1})
	tx, err := sgo.NewTransaction([]sgo.Instruction{ix}, sgo.Hash{}, sgo.TransactionPayer(payer))
	require.NoError(t, err)
	for i := range int(tx.Message.Header.NumRequiredSignatures) {
		var sig sgo.Signature
		sig[0] = byte(i + 1)
		tx.Signatures = append(tx.Signatures, sig)
	}
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// testNoKeyFailsClosed checks that without WORLD_API_KEY quotes and orders fail as not configured before any order
// request, while the public catalog, ticker and order book still work and cancels stay unsupported.
func testNoKeyFailsClosed(t *testing.T) {
	e := newTradeEnv(t)
	e.c.cfg.APIKey = ""
	ctx := context.Background()
	_, err := e.c.Quote(ctx, e.order(venue.Buy, "mkt-1:YES"))
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "mkt-1:YES"))
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
	assert.Nil(t, e.f.lastQuery)
	assert.Zero(t, e.sol.calls)

	ms, err := e.c.Markets(ctx)
	require.NoError(t, err)
	assert.Len(t, ms, 4)
	_, err = e.c.Ticker(ctx, "mkt-1:YES")
	require.NoError(t, err)
	_, err = e.c.OrderBook(ctx, "mkt-1:YES", 1)
	require.NoError(t, err)
	_, err = e.c.CancelOrder(ctx, venue.CancelOrderRequest{})
	assert.ErrorIs(t, err, venue.ErrUnsupported)
}

// testKeyRefusedIsNotConfigured checks that World answering 401 or 403 is reported as missing configuration, not a bad request.
func testKeyRefusedIsNotConfigured(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c := newCatalogClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"unauthorized","msg":"missing x-api-key"}`)
			})
			_, err := c.Markets(context.Background())
			assert.ErrorIs(t, err, venue.ErrNotConfigured)
			assert.NotContains(t, err.Error(), "missing x-api-key")
		})
	}
}

// testPlaceOrderRequiresPinnedLanderSigners checks orders need WORLD_LANDER_SIGNERS and stop on any co-signer not pinned there.
func testPlaceOrderRequiresPinnedLanderSigners(t *testing.T) {
	lander := sgo.NewWallet().PublicKey()
	other := sgo.NewWallet().PublicKey()

	e := newTradeEnv(t)
	e.c.cfg.LanderSigners = nil
	e.f.orderTx = base64.StdEncoding.EncodeToString(signedTx(t, sgo.MustPublicKeyFromBase58(e.user), lander))
	_, err := e.c.Quote(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
	assert.Contains(t, err.Error(), "WORLD_LANDER_SIGNERS")
	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
	assert.Nil(t, e.f.lastQuery)
	assert.Zero(t, e.sol.calls)

	cases := []struct {
		name      string
		pinned    []string
		cosigners []sgo.PublicKey
		ok        bool
	}{
		{name: "pinned co-signer", pinned: []string{lander.String()}, cosigners: []sgo.PublicKey{lander}, ok: true},
		{name: "two pinned co-signers", pinned: []string{lander.String(), other.String()}, cosigners: []sgo.PublicKey{lander, other}, ok: true},
		{name: "co-signer not pinned", pinned: []string{lander.String()}, cosigners: []sgo.PublicKey{other}},
		{name: "one of two co-signers not pinned", pinned: []string{lander.String()}, cosigners: []sgo.PublicKey{lander, other}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTradeEnv(t)
			e.c.cfg.LanderSigners = tc.pinned
			e.f.orderTx = base64.StdEncoding.EncodeToString(signedTx(t, sgo.MustPublicKeyFromBase58(e.user), tc.cosigners...))
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "mkt-1:YES"))
			if !tc.ok {
				assert.ErrorIs(t, err, venue.ErrUpstream)
				assert.Zero(t, e.sol.calls)
				return
			}
			require.NoError(t, err)
			want := []string{e.user}
			for _, k := range tc.cosigners {
				want = append(want, k.String())
			}
			assert.ElementsMatch(t, want, e.sol.policy.AllowedSigners)
		})
	}
}

// testSendViaLander checks a signed transaction goes to Lander as sendTransaction with the API key and no preflight,
// that a refusal is an error, and that a lost reply still returns the signature so the transaction is watched.
func testSendViaLander(t *testing.T) {
	user := sgo.NewWallet().PublicKey()
	signed := signedTx(t, user, sgo.NewWallet().PublicKey())
	tx, err := sgo.TransactionFromBytes(signed)
	require.NoError(t, err)
	want := tx.Signatures[0].String()
	ctx := context.Background()

	e := newTradeEnv(t)
	got, err := e.c.sendViaLander(ctx, signed)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	assert.Equal(t, "test-key", e.f.landerHeader.Get(venue.APIKeyHeader))
	assert.Equal(t, "sendTransaction", e.f.landerBody["method"])
	opts := e.f.landerBody["params"].([]any)[1].(map[string]any)
	assert.Equal(t, "base64", opts["encoding"])
	assert.Equal(t, true, opts["skipPreflight"])

	for _, tc := range []struct {
		name  string
		reply func(w http.ResponseWriter, sig string)
		sig   string
		want  error
	}{
		{name: "rpc error is rejected", reply: func(w http.ResponseWriter, _ string) {
			writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": 1, "error": map[string]any{"code": -32002, "message": "secret detail"}})
		}, want: venue.ErrRejected},
		{name: "key refused is not configured", reply: func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusUnauthorized)
		}, want: venue.ErrNotConfigured},
		{name: "server error is upstream", reply: func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusInternalServerError)
		}, want: venue.ErrUpstream},
		{name: "lost reply keeps signature", reply: func(http.ResponseWriter, string) {
			panic(http.ErrAbortHandler)
		}, sig: want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newTradeEnv(t)
			e.f.landerReply = tc.reply
			got, err := e.c.sendViaLander(ctx, signed)
			assert.Equal(t, tc.sig, got)
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, tc.want)
			assert.NotContains(t, err.Error(), "secret detail")
		})
	}
}

// TestKeyAndLander checks how World behaves without its API key and how signed orders reach Lander.
func TestKeyAndLander(t *testing.T) {
	t.Run("no key fails closed", testNoKeyFailsClosed)
	t.Run("key refused is not configured", testKeyRefusedIsNotConfigured)
	t.Run("place order requires pinned lander signers", testPlaceOrderRequiresPinnedLanderSigners)
	t.Run("send via lander", testSendViaLander)
}

// TestEventsAndTimes checks markets carry their event's ticker and title, Unix-second open and close times, and are still listed when the event list fails.
func TestEventsAndTimes(t *testing.T) {
	c, _ := newTestClient(t)
	ms, err := c.Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 4)
	for _, m := range ms[:2] {
		assert.Equal(t, "EV-BTC", m.Extra["eventTicker"])
		assert.Equal(t, "Crypto Up or Down", m.Extra["eventTitle"])
	}
	eth := ms[2]
	assert.Equal(t, "EV-ETH", eth.Extra["eventTicker"])
	assert.NotContains(t, eth.Extra, "eventTitle")
	require.NotNil(t, eth.ListedAt)
	assert.Equal(t, time.Unix(1784505600, 0).UTC(), *eth.ListedAt)
	require.NotNil(t, eth.ClosesAt)
	assert.Equal(t, time.Unix(1863561600, 0).UTC(), *eth.ClosesAt)
	assert.Nil(t, ms[0].ClosesAt)

	f := &fakeWorld{t: t}
	inner := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/events" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ms, err = newClient(t, srv, nil).Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 4)
	assert.NotContains(t, ms[0].Extra, "eventTitle")
}

// testKeyedPositions checks keyed account state reads positions, resolved ones included, from GET /api/v1/positions.
func testKeyedPositions(t *testing.T) {
	e := newTradeEnv(t)
	e.sol.balances = []solana.TokenBalance{{Mint: testCash, Amount: "5000000"}, {Mint: testYes, Amount: "7000000"}}
	e.f.positions = []any{
		map[string]any{"marketTicker": "MKT-1", "outcome": "yes", "outcomeMint": testYes, "size": "2500000", "avgEntryPrice": "0.2", "markPrice": "0.25", "unrealizedPnlUsd": "125000", "status": "active"},
		map[string]any{"marketTicker": "OLD-MKT", "outcome": "no", "outcomeMint": "gone", "size": "1000000", "avgEntryPrice": "0.6", "markPrice": nil, "unrealizedPnlUsd": nil, "status": "determined"},
	}
	st, err := e.c.AccountState(context.Background(), e.user)
	require.NoError(t, err)
	assert.Equal(t, e.user, e.f.posQuery.Get("wallet"))
	assert.Equal(t, "test-key", e.f.posHeader.Get(venue.APIKeyHeader))
	assert.Equal(t, []venue.Balance{{Asset: "CASH", Total: "5", Available: "5"}}, st.Balances)
	assert.Equal(t, []venue.Position{
		{Venue: venue.World, Symbol: "mkt-1:YES", Side: venue.Buy, Size: "2.5", EntryPrice: "0.2", MarkPrice: "0.25", UnrealizedPnl: "0.125"},
		{Venue: venue.World, Symbol: "OLD-MKT:NO", Side: venue.Buy, Size: "1", EntryPrice: "0.6"},
	}, st.Positions)

	e.f.positions = []any{map[string]any{"marketTicker": "X", "outcome": "maybe", "size": "1"}}
	_, err = e.c.AccountState(context.Background(), e.user)
	assert.ErrorIs(t, err, venue.ErrUpstream)
}

// testChainPositions checks keyless account state reads positions from on-chain outcome tokens and never calls the positions API.
func testChainPositions(t *testing.T) {
	e := newTradeEnv(t)
	e.c.cfg.APIKey = ""
	e.sol.balances = []solana.TokenBalance{
		{Mint: testCash, Amount: "5000000", UIAmount: "5"},
		{Mint: testYes, Amount: "7000000"},
		{Mint: testNo, Amount: "0"},
		{Mint: sgo.NewWallet().PublicKey().String(), Amount: "9"},
	}
	st, err := e.c.AccountState(context.Background(), e.user)
	require.NoError(t, err)
	assert.Nil(t, e.f.posQuery)
	assert.Equal(t, []venue.Balance{{Asset: "CASH", Total: "5", Available: "5"}}, st.Balances)
	assert.Equal(t, []venue.Position{{Venue: venue.World, Symbol: "mkt-1:YES", Side: venue.Buy, Size: "7", MarkPrice: "0.24"}}, st.Positions)
}

// TestAccountState checks where World positions are read from with and without WORLD_API_KEY.
func TestAccountState(t *testing.T) {
	t.Run("keyed positions", testKeyedPositions)
	t.Run("chain positions", testChainPositions)
}

// TestSpendUSD checks a buy spends its size in USD and a sell of shares spends nothing.
func TestSpendUSD(t *testing.T) {
	c := &Client{}
	buy, err := c.SpendUSD(context.Background(), venue.PlaceOrderRequest{Side: venue.Buy, Size: "25"})
	require.NoError(t, err)
	require.Equal(t, "25", buy)
	sell, err := c.SpendUSD(context.Background(), venue.PlaceOrderRequest{Side: venue.Sell, Size: "40"})
	require.NoError(t, err)
	require.Equal(t, "0", sell)
}
