// Tests for the Jupiter prediction market client against a fake Prediction Market API served by httptest and a fake
// Solana client: the catalog and its YES/NO split, fresh prices, the order book, quotes, the order checks and Policy,
// account reads, unsupported calls and config validation.

package jupiterpm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/caarlos0/env/v11"
	sgo "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/jupiter"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// testKey is the API key the fake API expects on every request.
const testKey = "pm-test-key"

// fakePM is a stand-in Prediction Market API that records what it was sent.
type fakePM struct {
	t             *testing.T
	mu            sync.Mutex
	tx            string
	markets       map[string]map[string]any
	paused        bool
	positions     []any
	morePositions bool
	orders        []any
	mutateOrder   func(reply map[string]any)
	orderError    string
	orderBody     map[string]any
	keys          []string
	eventQueries  []string
	positionQuery string
	claimOwner    string
}

// openMarket builds a market reply for an open market with the given YES and NO prices in micro USD.
func openMarket(id string, buyYes, sellYes, buyNo, sellNo int) map[string]any {
	return map[string]any{
		"marketId": id, "provider": "polymarket", "title": "Lula", "status": "open", "result": nil,
		"openTime": 1764011239, "closeTime": 1798779600,
		"pricing": map[string]any{"buyYesPriceUsd": buyYes, "sellYesPriceUsd": sellYes, "buyNoPriceUsd": buyNo, "sellNoPriceUsd": sellNo, "volume": 100},
	}
}

// newFake returns a fake API with one open market, one resolved market and one market outside the catalog.
func newFake(t *testing.T) *fakePM {
	resolved := openMarket("POLY-2", 0, 0, 0, 0)
	resolved["status"], resolved["result"] = "closed", "yes"
	outside := openMarket("POLY-9", 500000, 490000, 510000, 500000)
	outside["eventId"] = "E9"
	return &fakePM{t: t, markets: map[string]map[string]any{
		"POLY-1": openMarket("POLY-1", 760000, 750000, 250000, 240000),
		"POLY-2": resolved,
		"POLY-3": openMarket("POLY-3", 100000, 90000, 910000, 900000),
		"POLY-9": outside,
	}}
}

// writeJSON writes v as a JSON reply with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handler serves the fake API's routes.
func (f *fakePM) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /events", f.events)
	mux.HandleFunc("GET /events/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"eventId": r.PathValue("id"), "metadata": map[string]any{"title": "Outside Event"}})
	})
	mux.HandleFunc("GET /markets/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, ok := f.markets[r.PathValue("id")]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"type": "invalid_request_error", "message": "Market not found", "code": "market_not_found"})
			return
		}
		writeJSON(w, http.StatusOK, m)
	})
	mux.HandleFunc("GET /orderbook/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"yes": [][]any{{74, 10}, {75, 5}}, "no": [][]any{{23, 7}, {24, 3.5}},
			"yes_dollars": [][]any{{"0.7400", 10}, {"0.7500", 5}}, "no_dollars": [][]any{{"0.2300", 7}, {"0.2400", 3.5}},
		})
	})
	mux.HandleFunc("GET /trading-status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"trading_active": !f.paused})
	})
	mux.HandleFunc("POST /orders", f.createOrder)
	mux.HandleFunc("GET /positions", func(w http.ResponseWriter, r *http.Request) {
		f.positionQuery = r.URL.RawQuery
		writeJSON(w, http.StatusOK, map[string]any{"data": f.positions, "pagination": map[string]any{"start": 0, "end": 1, "hasNext": f.morePositions}})
	})
	mux.HandleFunc("POST /positions/{pk}/claim", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		require.NoError(f.t, json.NewDecoder(r.Body).Decode(&body))
		f.claimOwner = body["ownerPubkey"]
		writeJSON(w, http.StatusOK, map[string]any{"transaction": f.tx, "txMeta": map[string]any{"blockhash": "h", "lastValidBlockHeight": 77},
			"position": map[string]any{"positionPubkey": r.PathValue("pk"), "ownerPubkey": body["ownerPubkey"], "contractsMicro": "3000000", "payoutAmountUsd": "3000000"}})
	})
	mux.HandleFunc("GET /orders", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"data": f.orders, "pagination": map[string]any{"hasNext": false}})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.keys = append(f.keys, r.Header.Get(venue.APIKeyHeader))
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	})
}

// events serves two pages of events: the first with an open and a resolved market, the second with one more market.
func (f *fakePM) events(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.eventQueries = append(f.eventQueries, r.URL.RawQuery)
	f.mu.Unlock()
	if r.URL.Query().Get("start") == "0" {
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []any{map[string]any{
				"eventId": "E1", "category": "politics", "metadata": map[string]any{"title": "Brazil Election"},
				"markets": []any{f.markets["POLY-1"], f.markets["POLY-2"], map[string]any{"marketId": "BAD:ID"}},
			}},
			"pagination": map[string]any{"start": 0, "end": 1, "hasNext": true},
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data":       []any{map[string]any{"eventId": "E2", "metadata": map[string]any{"title": "Lula"}, "markets": []any{f.markets["POLY-3"]}}},
		"pagination": map[string]any{"start": 1, "end": 2, "hasNext": false},
	})
}

// createOrder records the order body and echoes it back as Jupiter does, letting a test change the reply.
func (f *fakePM) createOrder(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	require.NoError(f.t, json.NewDecoder(r.Body).Decode(&body))
	f.orderBody = body
	if f.orderError != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"type": "invalid_request_error", "message": "upstream text", "code": f.orderError})
		return
	}
	marketID, _ := body["marketId"].(string)
	position, _ := body["positionPubkey"].(string)
	if position != "" {
		marketID = "POLY-1"
	} else {
		position = "PosBuy"
	}
	reply := map[string]any{
		"transaction":     f.tx,
		"txMeta":          map[string]any{"blockhash": "x", "lastValidBlockHeight": 456750031},
		"requiredSigners": []any{body["ownerPubkey"]},
		"executionModel":  nil,
		"order": map[string]any{
			"orderPubkey": "Ord1", "userPubkey": body["ownerPubkey"], "marketId": marketID, "positionPubkey": position,
			"isBuy": body["isBuy"], "isYes": body["isYes"], "contractsMicro": "6570000",
			"maxBuyPriceUsd": "760000", "minSellPriceUsd": "750000", "estimatedTotalFeeUsd": "120000",
		},
	}
	if f.mutateOrder != nil {
		f.mutateOrder(reply)
	}
	writeJSON(w, http.StatusOK, reply)
}

// fakeSol is a stand-in Solana client that records the transaction and rules it was given.
type fakeSol struct {
	sig      string
	err      error
	calls    int
	tx       []byte
	policy   solana.Policy
	balances []solana.TokenBalance
	program  string
}

// SendSerialized records the transaction and rules and returns the preset signature and error.
func (f *fakeSol) SendSerialized(_ context.Context, _ string, tx []byte, p solana.Policy) (string, error) {
	f.calls++
	f.tx, f.policy = tx, p
	return f.sig, f.err
}

// TokenBalances records the token program asked about and returns the preset balances.
func (f *fakeSol) TokenBalances(_ context.Context, _ string, program string) ([]solana.TokenBalance, error) {
	f.program = program
	return f.balances, nil
}

// defaults is the config built only from its default values.
var defaults = func() Config {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{}})
	if err != nil {
		panic(err)
	}
	return cfg
}()

// testEnv holds a client wired to the fake API and a fake Solana client, and a test user.
type testEnv struct {
	c    *Client
	f    *fakePM
	sol  *fakeSol
	user string
}

// newEnv starts a fake API and returns a client for it with one catalog event per page and a fake Solana client.
func newEnv(t *testing.T) testEnv {
	f := newFake(t)
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs, cfg.APIKey = srv.URL, nil, testKey
	cfg.CatalogPageEvents, cfg.MaxCatalogEvents = 1, 5
	c, err := New(cfg, venue.HTTP{Base: srv.Client().Transport}, nil, zap.NewNop())
	require.NoError(t, err)
	user := sgo.NewWallet().PublicKey()
	f.tx = buildTx(t, user, sgo.MustPublicKeyFromBase58(defaults.Authority))
	s := &fakeSol{sig: "sig-1"}
	c.sol = s
	return testEnv{c: c, f: f, sol: s, user: user.String()}
}

// buildTx creates an encoded transaction paid for by payer and also signed by cosigner.
func buildTx(t *testing.T, payer, cosigner sgo.PublicKey) string {
	ix := sgo.NewInstruction(sgo.MustPublicKeyFromBase58(defaults.ProgramID), []*sgo.AccountMeta{sgo.Meta(payer).SIGNER().WRITE(), sgo.Meta(cosigner).SIGNER()}, []byte{1})
	tx, err := sgo.NewTransaction([]sgo.Instruction{ix}, sgo.Hash{}, sgo.TransactionPayer(payer))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

// order builds a market order of the given side and size on POLY-1's YES outcome for the test user.
func (e testEnv) order(side venue.Side, size string) venue.PlaceOrderRequest {
	return venue.PlaceOrderRequest{Account: e.user, Symbol: "POLY-1:YES", Side: side, Type: venue.MarketOrder, Size: size, ClientID: "cid"}
}

// TestMarketData checks the catalog, market lookups, ticker and order book.
func TestMarketData(t *testing.T) {
	t.Run("catalog splits outcomes across pages", testCatalog)
	t.Run("market outside catalog", testMarketOutsideCatalog)
	t.Run("ticker", testTicker)
	t.Run("order book", testOrderBook)
	t.Run("bad symbols", testBadSymbols)
}

// testCatalog checks every page is read with the busiest Polymarket events first and each market becomes YES and NO.
func testCatalog(t *testing.T) {
	e := newEnv(t)
	ms, err := e.c.Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 6)
	assert.Equal(t, []string{"POLY-1:YES", "POLY-1:NO", "POLY-2:YES", "POLY-2:NO", "POLY-3:YES", "POLY-3:NO"}, []string{ms[0].Symbol, ms[1].Symbol, ms[2].Symbol, ms[3].Symbol, ms[4].Symbol, ms[5].Symbol})
	yes := ms[0]
	assert.Equal(t, venue.JupiterPM, yes.Venue)
	assert.Equal(t, venue.Prediction, yes.Kind)
	assert.Equal(t, "USDC", yes.Quote)
	assert.Equal(t, "YES", yes.Base)
	assert.Equal(t, venue.MarketActive, yes.Status)
	assert.Equal(t, "Brazil Election: Lula", yes.Title)
	assert.Equal(t, "Brazil Election", yes.Extra["eventTitle"])
	assert.Equal(t, "E1", yes.Extra["eventId"])
	assert.Equal(t, "Lula", yes.Extra["marketTitle"])
	assert.Equal(t, int64(1798779600), yes.ClosesAt.Unix())
	assert.Equal(t, int64(1764011239), yes.ListedAt.Unix())
	assert.Nil(t, yes.Volume24hUSD)
	assert.Equal(t, venue.MarketResolved, ms[2].Status)
	assert.Equal(t, "yes", ms[2].Extra["result"])
	assert.Equal(t, "Lula", ms[4].Title)
	require.Len(t, e.f.eventQueries, 2)
	assert.Equal(t, "end=1&includeMarkets=true&provider=polymarket&sortBy=volume&sortDirection=desc&start=0", e.f.eventQueries[0])
	assert.NotContains(t, e.f.keys, "")
	assert.Contains(t, e.f.keys, testKey)

	m, err := e.c.Market(context.Background(), "POLY-1:NO")
	require.NoError(t, err)
	assert.Equal(t, "NO", m.Extra["outcome"])
	assert.Len(t, e.f.eventQueries, 2)
}

// testMarketOutsideCatalog checks a market the catalog does not hold is read on demand with its event's title.
func testMarketOutsideCatalog(t *testing.T) {
	e := newEnv(t)
	m, err := e.c.Market(context.Background(), "POLY-9:YES")
	require.NoError(t, err)
	assert.Equal(t, "Outside Event: Lula", m.Title)
	assert.Equal(t, "Outside Event", m.Extra["eventTitle"])
	assert.Equal(t, "E9", m.Extra["eventId"])

	_, err = e.c.Market(context.Background(), "POLY-404:YES")
	require.ErrorIs(t, err, venue.ErrNotFound)
	assert.Contains(t, err.Error(), "market_not_found")
}

// testTicker checks the fresh prices of each outcome, with a zero price shown as none.
func testTicker(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tk, err := e.c.Ticker(ctx, "POLY-1:YES")
	require.NoError(t, err)
	assert.Equal(t, "0.75", tk.BestBid)
	assert.Equal(t, "0.76", tk.BestAsk)
	assert.Equal(t, "0.755", tk.Mark)
	tk, err = e.c.Ticker(ctx, "POLY-1:NO")
	require.NoError(t, err)
	assert.Equal(t, "0.24", tk.BestBid)
	assert.Equal(t, "0.25", tk.BestAsk)
	tk, err = e.c.Ticker(ctx, "POLY-2:YES")
	require.NoError(t, err)
	assert.Empty(t, tk.BestBid)
	assert.Empty(t, tk.Mark)
}

// testOrderBook checks bids come best first and asks are the other side's bids at one dollar less their price.
func testOrderBook(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	ob, err := e.c.OrderBook(ctx, "POLY-1:YES", 0)
	require.NoError(t, err)
	assert.Equal(t, []venue.Level{{Price: "0.75", Size: "5"}, {Price: "0.74", Size: "10"}}, ob.Bids)
	assert.Equal(t, []venue.Level{{Price: "0.76", Size: "3.5"}, {Price: "0.77", Size: "7"}}, ob.Asks)
	ob, err = e.c.OrderBook(ctx, "POLY-1:NO", 1)
	require.NoError(t, err)
	assert.Equal(t, []venue.Level{{Price: "0.24", Size: "3.5"}}, ob.Bids)
	assert.Equal(t, []venue.Level{{Price: "0.25", Size: "5"}}, ob.Asks)
}

// testBadSymbols checks symbols without a market id or a YES or NO outcome are not found.
func testBadSymbols(t *testing.T) {
	e := newEnv(t)
	for _, symbol := range []string{"POLY-1", "POLY-1:MAYBE", ":YES", "POLY-1:YES:NO"} {
		_, err := e.c.Ticker(context.Background(), symbol)
		assert.ErrorIs(t, err, venue.ErrNotFound, symbol)
	}
}

// TestQuote checks the order Jupiter is asked to build and the quote returned for buys and sells.
func TestQuote(t *testing.T) {
	t.Run("buy", testQuoteBuy)
	t.Run("sell", testQuoteSell)
	t.Run("sell without position", testSellWithoutPosition)
	t.Run("refusals", testQuoteRefusals)
	t.Run("jupiter refusals", testJupiterRefusals)
}

// testJupiterRefusals checks an order Jupiter will not build answers with this service's own code and message, never Jupiter's.
func testJupiterRefusals(t *testing.T) {
	for upstream, want := range map[string]string{"INSUFFICIENT_FUNDS": venue.CodeInsufficientFunds, "create_order_failed": venue.CodeRejected, "swap_preparation_failed": venue.CodeRejected} {
		e := newEnv(t)
		e.f.orderError = upstream
		_, err := e.c.Quote(context.Background(), e.order(venue.Buy, "5"))
		var refused venue.Refusal
		require.ErrorAs(t, err, &refused, upstream)
		assert.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		assert.Equal(t, want, refused.Code)
		assert.NotContains(t, err.Error(), upstream)
		assert.NotContains(t, err.Error(), "http 400")
	}
}

// testQuoteBuy checks a buy deposits its size in USDC and quotes the contracts Jupiter expects at the ask.
func testQuoteBuy(t *testing.T) {
	e := newEnv(t)
	q, err := e.c.Quote(context.Background(), e.order(venue.Buy, "5"))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"ownerPubkey": e.user, "marketId": "POLY-1", "isYes": true, "isBuy": true, "depositAmount": "5000000", "depositMint": jupiter.USDCMint}, e.f.orderBody)
	assert.Equal(t, venue.Quote{Venue: venue.JupiterPM, Symbol: "POLY-1:YES", Side: venue.Buy, InAmount: "5", OutAmount: "6.57", Price: "0.76", Fee: "0.12"}, q)
	assert.Zero(t, e.sol.calls)
}

// testQuoteSell checks a sell names the account's position and its size in micro contracts, and pays the bid less the fee.
func testQuoteSell(t *testing.T) {
	e := newEnv(t)
	e.f.positions = []any{map[string]any{"pubkey": "Pos1", "marketId": "POLY-1", "isYes": true, "contractsMicro": "21160000"}}
	q, err := e.c.Quote(context.Background(), e.order(venue.Sell, "10"))
	require.NoError(t, err)
	assert.Contains(t, e.f.positionQuery, "marketId=POLY-1")
	assert.Contains(t, e.f.positionQuery, "isYes=true")
	assert.Equal(t, map[string]any{"ownerPubkey": e.user, "positionPubkey": "Pos1", "isYes": true, "isBuy": false, "contractsMicro": "10000000"}, e.f.orderBody)
	assert.Equal(t, venue.Quote{Venue: venue.JupiterPM, Symbol: "POLY-1:YES", Side: venue.Sell, InAmount: "10", OutAmount: "7.38", Price: "0.75", Fee: "0.12"}, q)
}

// testSellWithoutPosition checks a sell is refused when the account holds no position in the outcome.
func testSellWithoutPosition(t *testing.T) {
	e := newEnv(t)
	e.f.positions = []any{map[string]any{"pubkey": "PosNo", "marketId": "POLY-1", "isYes": false, "contractsMicro": "1"}}
	_, err := e.c.Quote(context.Background(), e.order(venue.Sell, "1"))
	require.ErrorIs(t, err, venue.ErrInvalidOrder)
	assert.Nil(t, e.f.orderBody)
}

// testQuoteRefusals checks every way a request or Jupiter's reply is refused.
func testQuoteRefusals(t *testing.T) {
	cases := []struct {
		name   string
		req    func(e testEnv) venue.PlaceOrderRequest
		mutate func(reply map[string]any)
		want   error
	}{
		{"bad account", func(e testEnv) venue.PlaceOrderRequest { r := e.order(venue.Buy, "5"); r.Account = "nope"; return r }, nil, venue.ErrInvalidOrder},
		{"limit price set", func(e testEnv) venue.PlaceOrderRequest { r := e.order(venue.Buy, "5"); r.Price = "0.5"; return r }, nil, venue.ErrInvalidOrder},
		{"too many decimals", func(e testEnv) venue.PlaceOrderRequest { return e.order(venue.Buy, "5.0000001") }, nil, venue.ErrInvalidOrder},
		{"bad side", func(e testEnv) venue.PlaceOrderRequest { return e.order("hold", "5") }, nil, venue.ErrInvalidOrder},
		{"resolved market", func(e testEnv) venue.PlaceOrderRequest {
			r := e.order(venue.Buy, "5")
			r.Symbol = "POLY-2:YES"
			return r
		}, nil, venue.ErrInvalidOrder},
		{"reply for another market", nil, func(r map[string]any) { r["order"].(map[string]any)["marketId"] = "POLY-3" }, venue.ErrUpstream},
		{"reply for another account", nil, func(r map[string]any) { r["order"].(map[string]any)["userPubkey"] = "someone" }, venue.ErrUpstream},
		{"reply on the other side", nil, func(r map[string]any) { r["order"].(map[string]any)["isYes"] = false }, venue.ErrUpstream},
		{"extra required signer", nil, func(r map[string]any) { r["requiredSigners"] = []any{"someone"} }, venue.ErrUpstream},
		{"forecast swap", nil, func(r map[string]any) { r["executionModel"] = "atomic_swap" }, venue.ErrUnsupported},
		{"fill price too far above ask", nil, func(r map[string]any) { r["order"].(map[string]any)["maxBuyPriceUsd"] = "790000" }, ErrSlippageExceeded},
		{"no limit price", nil, func(r map[string]any) { r["order"].(map[string]any)["maxBuyPriceUsd"] = nil }, venue.ErrUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			req := e.order(venue.Buy, "5")
			if tc.req != nil {
				req = tc.req(e)
			}
			e.f.mutateOrder = tc.mutate
			_, err := e.c.Quote(context.Background(), req)
			assert.ErrorIs(t, err, tc.want)
		})
	}
}

// TestPlaceOrder checks orders are sent under the Policy and reported open, and refused when anything is off.
func TestPlaceOrder(t *testing.T) {
	t.Run("buy policy", testPlaceBuyPolicy)
	t.Run("sell policy", testPlaceSellPolicy)
	t.Run("slippage cap", testSlippageCap)
	t.Run("refusals", testPlaceRefusals)
	t.Run("send outcomes", testSendOutcomes)
}

// testPlaceBuyPolicy checks a buy allows only the prediction programs and signers and spends at most its size in USDC.
func testPlaceBuyPolicy(t *testing.T) {
	e := newEnv(t)
	res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "5"))
	require.NoError(t, err)
	assert.Equal(t, venue.OrderResult{Venue: venue.JupiterPM, Symbol: "POLY-1:YES", OrderID: "Ord1", ClientID: "cid", Status: venue.StatusOpen, TxID: "sig-1"}, res)
	p := e.sol.policy
	assert.Equal(t, []string{defaults.ProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram}, p.AllowedPrograms)
	assert.Equal(t, []string{e.user, defaults.Authority}, p.AllowedSigners)
	assert.Equal(t, []solana.BalanceChange{{Owner: e.user, Mint: jupiter.USDCMint, MaxDecrease: "5000000"}}, p.Expect)
	assert.Equal(t, uint64(456750031), p.LastValidBlockHeight)
	assert.Equal(t, uint64(2_000_000), p.MaxComputeUnitPrice)
	assert.Equal(t, uint64(50_000_000), p.MaxSOLSpend)
	want, err := base64.StdEncoding.DecodeString(e.f.tx)
	require.NoError(t, err)
	assert.Equal(t, want, e.sol.tx)
}

// testPlaceSellPolicy checks a sell lets no token of the account shrink.
func testPlaceSellPolicy(t *testing.T) {
	e := newEnv(t)
	e.f.positions = []any{map[string]any{"pubkey": "Pos1", "marketId": "POLY-1", "isYes": true, "contractsMicro": "21160000"}}
	res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "10"))
	require.NoError(t, err)
	assert.Equal(t, venue.StatusOpen, res.Status)
	assert.Empty(t, e.sol.policy.Expect)
	assert.Equal(t, []string{e.user, defaults.Authority}, e.sol.policy.AllowedSigners)
}

// testSlippageCap checks fill prices just inside the 300 bps cap are sent and those just outside are refused unsent.
func testSlippageCap(t *testing.T) {
	cases := []struct {
		name  string
		side  venue.Side
		field string
		price string
		want  error
	}{
		{"buy within cap", venue.Buy, "maxBuyPriceUsd", "782000", nil},
		{"buy past cap", venue.Buy, "maxBuyPriceUsd", "783000", ErrSlippageExceeded},
		{"sell within cap", venue.Sell, "minSellPriceUsd", "728000", nil},
		{"sell past cap", venue.Sell, "minSellPriceUsd", "727000", ErrSlippageExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.f.positions = []any{map[string]any{"pubkey": "Pos1", "marketId": "POLY-1", "isYes": true}}
			e.f.mutateOrder = func(r map[string]any) { r["order"].(map[string]any)[tc.field] = tc.price }
			_, err := e.c.PlaceOrder(context.Background(), e.order(tc.side, "10"))
			if tc.want == nil {
				require.NoError(t, err)
				assert.Equal(t, 1, e.sol.calls)
				return
			}
			require.ErrorIs(t, err, tc.want)
			assert.ErrorIs(t, err, venue.ErrRejected)
			assert.Zero(t, e.sol.calls)
		})
	}
}

// testPlaceRefusals checks limit orders, a missing Solana client, paused trading and a foreign fee payer are refused before sending.
func testPlaceRefusals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	limit := e.order(venue.Buy, "5")
	limit.Type = venue.LimitOrder
	_, err := e.c.PlaceOrder(ctx, limit)
	require.ErrorIs(t, err, venue.ErrInvalidOrder)

	e.f.paused = true
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "5"))
	require.ErrorIs(t, err, venue.ErrRejected)
	e.f.paused = false

	e.f.tx = buildTx(t, sgo.NewWallet().PublicKey(), sgo.MustPublicKeyFromBase58(defaults.Authority))
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "5"))
	require.ErrorIs(t, err, venue.ErrInvalidOrder)

	e.c.sol = nil
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "5"))
	require.ErrorIs(t, err, venue.ErrNotConfigured)
	assert.Zero(t, e.sol.calls)
}

// testSendOutcomes checks the order status and error for each way sending can end.
func testSendOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		sig     string
		err     error
		status  string
		wantErr error
	}{
		{"confirmed opens the order", "sig-c", nil, venue.StatusOpen, nil},
		{"unconfirmed keeps signature", "sig-u", errors.Join(venue.ErrUnconfirmed, errors.New("timeout")), venue.StatusPending, nil},
		{"failed on chain", "sig-f", solana.ErrTxFailed, venue.StatusRejected, venue.ErrRejected},
		{"policy rejection", "", venue.ErrInvalidOrder, "", venue.ErrInvalidOrder},
		{"transport failure", "", errors.New("dial"), "", venue.ErrUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.sol.sig, e.sol.err = tc.sig, tc.err
			res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "5"))
			if tc.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, "Ord1", res.OrderID)
			} else {
				assert.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.status, res.Status)
			assert.Equal(t, tc.sig, res.TxID)
		})
	}
}

// TestAccount checks balances, positions and open orders.
func TestAccount(t *testing.T) {
	t.Run("state", testAccountState)
	t.Run("too many positions", testTooManyPositions)
	t.Run("open orders", testOpenOrders)
}

// testAccountState checks the USDC balance and the held positions, leaving out claimed and empty ones.
func testAccountState(t *testing.T) {
	e := newEnv(t)
	e.sol.balances = []solana.TokenBalance{{Mint: jupiter.USDCMint, Amount: "12500000"}, {Mint: "other", Amount: "1"}}
	e.f.positions = []any{
		map[string]any{"pubkey": "P1", "marketId": "POLY-1", "isYes": true, "contractsMicro": "13590000", "avgPriceUsd": "419999", "markPriceUsd": "750000", "pnlUsd": "-1250000", "claimable": true},
		map[string]any{"pubkey": "P2", "marketId": "POLY-3", "isYes": false, "contractsMicro": "5000000", "claimed": true},
		map[string]any{"pubkey": "P3", "marketId": "POLY-3", "isYes": true, "contractsMicro": "0"},
	}
	st, err := e.c.AccountState(context.Background(), e.user)
	require.NoError(t, err)
	assert.Equal(t, solana.TokenProgram, e.sol.program)
	assert.Equal(t, []venue.Balance{{Asset: "USDC", Total: "12.5", Available: "12.5"}}, st.Balances)
	assert.Equal(t, []venue.Position{{Venue: venue.JupiterPM, Symbol: "POLY-1:YES", Side: venue.Buy, Size: "13.59", EntryPrice: "0.419999", MarkPrice: "0.75", UnrealizedPnl: "-1.25", Claimable: true}}, st.Positions)
	assert.Contains(t, e.f.positionQuery, "ownerPubkey="+e.user)

	e.c.sol = nil
	_, err = e.c.AccountState(context.Background(), e.user)
	require.ErrorIs(t, err, venue.ErrNotConfigured)
}

// testTooManyPositions checks an account with more positions than the cap is refused rather than shown in part.
func testTooManyPositions(t *testing.T) {
	e := newEnv(t)
	e.c.cfg.MaxPositions = 1
	e.f.positions = []any{map[string]any{"pubkey": "P1", "marketId": "POLY-1", "isYes": true, "contractsMicro": "1"}}
	e.f.morePositions = true
	_, err := e.c.AccountState(context.Background(), e.user)
	require.ErrorIs(t, err, venue.ErrUpstream)
}

// testOpenOrders checks only orders still waiting for a fill are listed, at their limit price.
func testOpenOrders(t *testing.T) {
	e := newEnv(t)
	e.f.orders = []any{
		map[string]any{"pubkey": "O1", "marketId": "POLY-1", "status": "pending", "isYes": false, "isBuy": true, "contracts": "6", "contractsDecimal": "6.57", "maxBuyPriceUsd": "260000", "externalOrderId": "ext", "createdAt": 1796679193},
		map[string]any{"pubkey": "O2", "marketId": "POLY-1", "status": "filled", "isBuy": true},
	}
	os, err := e.c.OpenOrders(context.Background(), e.user)
	require.NoError(t, err)
	require.Len(t, os, 1)
	assert.Equal(t, venue.Order{Venue: venue.JupiterPM, Symbol: "POLY-1:NO", OrderID: "O1", ClientID: "ext", Side: venue.Buy, Type: venue.MarketOrder, Price: "0.26", Size: "6.57", Status: venue.StatusOpen, Time: os[0].Time}, os[0])
	assert.Equal(t, int64(1796679193), os[0].Time.Unix())
}

// TestUnsupported checks the calls Jupiter offers no endpoint for answer unsupported without calling it.
func TestUnsupported(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.c.CancelOrder(ctx, venue.CancelOrderRequest{Account: e.user, OrderID: "Ord1"})
	require.ErrorIs(t, err, venue.ErrUnsupported)
	_, err = e.c.CancelAll(ctx, e.user, "")
	require.ErrorIs(t, err, venue.ErrUnsupported)
	_, err = e.c.Trades(ctx, "POLY-1:YES", 10)
	require.ErrorIs(t, err, venue.ErrUnsupported)
	_, err = e.c.Candles(ctx, venue.CandleRequest{Symbol: "POLY-1:YES"})
	require.ErrorIs(t, err, venue.ErrUnsupported)
	_, err = e.c.OrderHistory(ctx, e.user, 10)
	require.ErrorIs(t, err, venue.ErrNotConfigured)
	_, err = e.c.Fills(ctx, e.user, 10)
	require.ErrorIs(t, err, venue.ErrNotConfigured)
	assert.Empty(t, e.f.keys)
	assert.Equal(t, venue.JupiterPM, e.c.Name())
}

// TestConfig checks the defaults are valid and bad addresses, limits and slippage are refused.
func TestConfig(t *testing.T) {
	require.NoError(t, defaults.Validate())
	assert.Equal(t, "https://api.jup.ag/prediction/v1", defaults.APIFallbackURLs[0])
	cases := []struct {
		name   string
		change func(c *Config)
	}{
		{"bad program", func(c *Config) { c.ProgramID = "nope" }},
		{"bad authority", func(c *Config) { c.Authority = "" }},
		{"no api url", func(c *Config) { c.APIFallbackURLs = nil }},
		{"zero catalog", func(c *Config) { c.MaxCatalogEvents = 0 }},
		{"slippage too high", func(c *Config) { c.MaxSlippageBps = venue.BpsDenom }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaults
			tc.change(&cfg)
			assert.ErrorIs(t, cfg.Validate(), venue.ErrNotConfigured)
		})
	}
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

// fixedFills is a fill source that returns one booked fill and records what it was asked for.
type fixedFills struct {
	venue   venue.Name
	account string
}

// RecordedFills records the venue and account and returns one filled buy.
func (f *fixedFills) RecordedFills(_ context.Context, v venue.Name, account string, _ int) ([]venue.Fill, error) {
	f.venue, f.account = v, account
	return []venue.Fill{{Venue: v, Symbol: "POLY-1:YES", OrderID: "Ord1", TradeID: "t1", Side: venue.Buy, Price: "0.75", Size: "4", Fee: "0.01"}}, nil
}

// TestRecordedHistory checks fills and order history come from the fills the platform booked for this venue.
func TestRecordedHistory(t *testing.T) {
	e := newEnv(t)
	src := &fixedFills{}
	e.c.Recorded.Source = src
	fills, err := e.c.Fills(context.Background(), e.user, 10)
	require.NoError(t, err)
	require.Len(t, fills, 1)
	assert.Equal(t, venue.JupiterPM, src.venue)
	assert.Equal(t, e.user, src.account)
	hist, err := e.c.OrderHistory(context.Background(), e.user, 10)
	require.NoError(t, err)
	assert.Equal(t, venue.Order{Venue: venue.JupiterPM, Symbol: "POLY-1:YES", OrderID: "Ord1", Side: venue.Buy, Type: venue.MarketOrder, Price: "0.75", Size: "4", Filled: "4", Status: venue.StatusFilled}, hist[0])
}

// TestClaim checks only a claimable position is claimed, and its transaction is sent with no token allowed to leave the account.
func TestClaim(t *testing.T) {
	ctx := context.Background()
	t.Run("claimable position is paid out", func(t *testing.T) {
		e := newEnv(t)
		e.f.positions = []any{map[string]any{"pubkey": "PosW", "marketId": "POLY-2", "isYes": true, "contractsMicro": "3000000", "claimable": true}}
		res, err := e.c.Claim(ctx, venue.ClaimRequest{Account: e.user, Symbol: "POLY-2:YES"})
		require.NoError(t, err)
		assert.Equal(t, venue.OrderResult{Venue: venue.JupiterPM, Symbol: "POLY-2:YES", OrderID: "PosW", Status: venue.StatusFilled, TxID: "sig-1", Filled: "3", FilledAvg: "1"}, res)
		assert.Equal(t, e.user, e.f.claimOwner)
		assert.Empty(t, e.sol.policy.Expect)
		assert.Equal(t, uint64(77), e.sol.policy.LastValidBlockHeight)
		assert.Equal(t, []string{defaults.ProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram}, e.sol.policy.AllowedPrograms)
	})
	t.Run("not ready, already claimed or not held is refused before signing", func(t *testing.T) {
		e := newEnv(t)
		e.f.positions = []any{
			map[string]any{"pubkey": "PosA", "marketId": "POLY-1", "isYes": true, "claimable": false},
			map[string]any{"pubkey": "PosB", "marketId": "POLY-2", "isYes": true, "claimed": true},
		}
		_, err := e.c.Claim(ctx, venue.ClaimRequest{Account: e.user, Symbol: "POLY-1:YES"})
		require.ErrorIs(t, err, venue.ErrRejected)
		_, err = e.c.Claim(ctx, venue.ClaimRequest{Account: e.user, Symbol: "POLY-2:YES"})
		require.ErrorIs(t, err, venue.ErrRejected)
		_, err = e.c.Claim(ctx, venue.ClaimRequest{Account: e.user, Symbol: "POLY-3:NO"})
		require.ErrorIs(t, err, venue.ErrNotFound)
		assert.Zero(t, e.sol.calls)
		assert.Empty(t, e.f.claimOwner)
	})
}
