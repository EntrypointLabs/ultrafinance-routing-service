package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// restInfoFixtures holds the canned Hyperliquid replies the fake server returns for each kind of read request.
var restInfoFixtures = map[string]string{
	"metaAndAssetCtxs":       `[{"universe":[{"name":"BTC","szDecimals":5,"maxLeverage":40},{"name":"ETH","szDecimals":4,"maxLeverage":25}]},[{"funding":"0.0000125","openInterest":"100","prevDayPx":"60000","dayNtlVlm":"1000000","oraclePx":"61000","markPx":"61010","midPx":"61005","impactPxs":["61000","61010"]},{"funding":"0.00001","openInterest":"500","prevDayPx":"3000","dayNtlVlm":"500000","oraclePx":"3100","markPx":"3101","midPx":"3100.5","impactPxs":["3100","3101"]}]]`,
	"spotMetaAndAssetCtxs":   `[{"universe":[{"name":"PURR/USDC","tokens":[1,0],"index":0,"isCanonical":true},{"name":"@1","tokens":[2,0],"index":1,"isCanonical":false}],"tokens":[{"name":"USDC","szDecimals":8,"weiDecimals":8,"index":0},{"name":"PURR","szDecimals":0,"weiDecimals":5,"index":1},{"name":"HYPE","szDecimals":2,"weiDecimals":8,"index":2}]},[{"coin":"PURR/USDC","dayNtlVlm":"10","markPx":"0.2","midPx":"0.2","prevDayPx":"0.19"},{"coin":"@1","dayNtlVlm":"20","markPx":"30","midPx":"30.1","prevDayPx":"29"}]]`,
	"l2Book":                 `{"coin":"ETH","time":1700000000000,"levels":[[{"px":"3100","sz":"1","n":1},{"px":"3099","sz":"2","n":1}],[{"px":"3101","sz":"1","n":1},{"px":"3102","sz":"5","n":2}]]}`,
	"recentTrades":           `[{"coin":"ETH","side":"B","px":"3100","sz":"0.1","time":1700000000000,"hash":"0x","tid":42}]`,
	"candleSnapshot":         `[{"t":1700000060000,"T":1700000119999,"s":"ETH","i":"1m","o":"2","c":"3","h":"4","l":"1","v":"10","n":3},{"t":1700000000000,"T":1700000059999,"s":"ETH","i":"1m","o":"1","c":"2","h":"3","l":"1","v":"5","n":2}]`,
	"clearinghouseState":     `{"marginSummary":{"accountValue":"1000.5","totalMarginUsed":"100"},"withdrawable":"900","assetPositions":[{"type":"oneWay","position":{"coin":"ETH","szi":"-0.5","entryPx":"3000","positionValue":"1550","unrealizedPnl":"-50","liquidationPx":"4000","marginUsed":"100","leverage":{"type":"cross","value":10}}}],"time":1700000000000}`,
	"spotClearinghouseState": `{"balances":[{"coin":"USDC","token":0,"total":"50","hold":"10","entryNtl":"0"}]}`,
	"frontendOpenOrders":     `[{"coin":"ETH","side":"A","limitPx":"3200","sz":"0.3","oid":7,"timestamp":1700000000000,"origSz":"0.5","cloid":null,"reduceOnly":false,"orderType":"Limit","tif":"Gtc"},{"coin":"@1","side":"B","limitPx":"25","sz":"1","oid":8,"timestamp":1700000000000,"origSz":"1","reduceOnly":false,"orderType":"Limit","tif":"Alo"}]`,
	"historicalOrders":       `[{"order":{"coin":"BTC","side":"B","limitPx":"60000","sz":"0","oid":5,"timestamp":1700000000000,"origSz":"0.01","tif":"Ioc","orderType":"Market"},"status":"filled","statusTimestamp":1700000000001}]`,
	"userFills":              `[{"coin":"PURR/USDC","px":"0.2","sz":"100","side":"A","time":1700000000000,"oid":9,"tid":10,"fee":"0.01"}]`,
	"allMids":                `{"ETH":"3100.5","BTC":"61005"}`,
	"userFees":               `{"userCrossRate":"0.00045","userAddRate":"0.00015","userSpotCrossRate":"0.0007","userSpotAddRate":"0.0004"}`,
	"activeAssetData":        `{"user":"0xabc","coin":"ETH","leverage":{"type":"isolated","value":20},"maxTradeSzs":["1","1"],"availableToTrade":["1","1"]}`,
	"perpDexs":               `[null,{"name":"xyz","fullName":"XYZ"}]`,
	"perpCategories":         `[["xyz:TSLA","stock"],["BTC","crypto"]]`,
	"metaAndAssetCtxs:xyz":   `[{"universe":[{"name":"xyz:TSLA","szDecimals":3,"maxLeverage":10,"marginMode":"strictIsolated","onlyIsolated":true}],"collateralToken":0},[{"funding":"0.00001","openInterest":"10","prevDayPx":"350","dayNtlVlm":"20000","oraclePx":"356","markPx":"356.2","midPx":"356.1","impactPxs":["356","356.2"]}]]`,
	"clearinghouseState:xyz": `{"marginSummary":{"accountValue":"0","totalMarginUsed":"0"},"withdrawable":"0","assetPositions":[{"type":"oneWay","position":{"coin":"xyz:TSLA","szi":"2","entryPx":"350","positionValue":"712","unrealizedPnl":"12","liquidationPx":"200","marginUsed":"71","leverage":{"type":"isolated","value":10}}}],"time":1700000000000}`,
	"frontendOpenOrders:xyz": `[{"coin":"xyz:TSLA","side":"A","limitPx":"340","sz":"1","oid":91,"timestamp":1700000000000,"origSz":"1","cloid":null,"reduceOnly":true,"orderType":"Stop Market","tif":null,"isTrigger":true,"triggerPx":"345"}]`,
	"allMids:xyz":            `{"xyz:TSLA":"356.1"}`,
}

// restFake is a fake Hyperliquid server that records the requests it receives.
type restFake struct {
	t         *testing.T
	mu        sync.Mutex
	exchange  []map[string]any
	infoCalls map[string]int
	l2Bodies  []map[string]any
	respond   func(w http.ResponseWriter, action map[string]any)
}

// defaultExchange answers fake trade requests with a typical success, or a partly rejected cancel.
func defaultExchange(w http.ResponseWriter, action map[string]any) {
	switch action["type"] {
	case "order":
		statuses := []string{`{"resting":{"oid":77}}`}
		for range len(action["orders"].([]any)) - 1 {
			statuses = append(statuses, `"waitingForTrigger"`)
		}
		_, _ = io.WriteString(w, `{"status":"ok","response":{"type":"order","data":{"statuses":[`+strings.Join(statuses, ",")+`]}}}`)
	case "cancel":
		statuses := []string{`"success"`, `{"error":"already filled"}`}
		for range len(action["cancels"].([]any)) - 2 {
			statuses = append(statuses, `"success"`)
		}
		_, _ = io.WriteString(w, `{"status":"ok","response":{"type":"cancel","data":{"statuses":[`+strings.Join(statuses, ",")+`]}}}`)
	case "batchModify":
		_, _ = io.WriteString(w, `{"status":"ok","response":{"type":"order","data":{"statuses":[{"resting":{"oid":92}}]}}}`)
	default:
		_, _ = io.WriteString(w, `{"status":"ok","response":{"type":"default"}}`)
	}
}

// handler answers fake read requests from the canned replies and records trade requests.
func (f *restFake) handler(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	require.NoError(f.t, json.Unmarshal(body, &req))
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/info":
		typ := req["type"].(string)
		f.infoCalls[typ]++
		if dex, _ := req["dex"].(string); dex != "" {
			typ += ":" + dex
		}
		if typ == "l2Book" {
			f.l2Bodies = append(f.l2Bodies, req)
		}
		fixture, ok := restInfoFixtures[typ]
		require.True(f.t, ok, typ)
		_, _ = io.WriteString(w, fixture)
	case "/exchange":
		f.exchange = append(f.exchange, req)
		f.respond(w, req["action"].(map[string]any))
	default:
		http.NotFound(w, r)
	}
}

// rewriteTransport is a test connection that sends every request to one local test server.
type rewriteTransport struct {
	target *url.URL
	next   http.RoundTripper
}

// RoundTrip sends the request to the local test server instead of its real address.
func (rt rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = rt.target.Scheme, rt.target.Host
	return rt.next.RoundTrip(r)
}

// hostTransport is a test connection that redirects each fake host name to a local test server.
type hostTransport struct {
	targets map[string]*url.URL
	next    http.RoundTripper
}

// RoundTrip sends the request to the test server mapped to its host name.
func (rt hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	target := rt.targets[r.URL.Host]
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
	return rt.next.RoundTrip(r)
}

// defaults holds the Hyperliquid settings built only from their default values.
var defaults = func() Config {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{}})
	if err != nil {
		panic(err)
	}
	return cfg
}()

// mainnetHost and testnetHost are the default Hyperliquid mainnet and testnet host names.
var (
	mainnetHost = defaults.MainnetHosts[0]
	testnetHost = defaults.TestnetHosts[0]
)

// keySigner is a test signer that signs with a fixed private key held in memory, as the customer's wallet would.
type keySigner struct{ key []byte }

// SignHyperliquid signs the request's typed data with the test key and splits the signature into r, s and v.
func (k keySigner) SignHyperliquid(_ context.Context, req signer.HyperliquidRequest) (signer.HyperliquidSignature, error) {
	var td apitypes.TypedData
	if err := json.Unmarshal(req.TypedData, &td); err != nil {
		return signer.HyperliquidSignature{}, err
	}
	digest, _, err := apitypes.TypedDataAndHash(td)
	if err != nil {
		return signer.HyperliquidSignature{}, err
	}
	priv, err := crypto.ToECDSA(k.key)
	if err != nil {
		return signer.HyperliquidSignature{}, err
	}
	sig, err := crypto.Sign(digest, priv)
	if err != nil {
		return signer.HyperliquidSignature{}, err
	}
	return signer.HyperliquidSignature{R: hexutil.Encode(sig[:32]), S: hexutil.Encode(sig[32:64]), V: int(sig[64]) + 27}, nil
}

// scriptedSigner answers sign requests with the queued errors first, then signs with the test key, and records nonces.
type scriptedSigner struct {
	keySigner
	mu     sync.Mutex
	errs   []error
	nonces []int64
}

// SignHyperliquid returns the next queued error, or a real signature once none are left.
func (s *scriptedSigner) SignHyperliquid(ctx context.Context, req signer.HyperliquidRequest) (signer.HyperliquidSignature, error) {
	s.mu.Lock()
	s.nonces = append(s.nonces, req.Nonce)
	var err error
	if len(s.errs) > 0 {
		err, s.errs = s.errs[0], s.errs[1:]
	}
	s.mu.Unlock()
	if err != nil {
		return signer.HyperliquidSignature{}, err
	}
	return s.keySigner.SignHyperliquid(ctx, req)
}

// testKey is the private key the test signers sign with.
var testKey = hexutil.MustDecode("0x0123456789012345678901234567890123456789012345678901234567890123")

// newRESTClientWith builds a client wired to a fresh fake server, applying any setting changes first.
func newRESTClientWith(t *testing.T, opts ...func(*Config)) (*Client, *restFake, *httptest.Server) {
	return newRESTClientSigned(t, keySigner{key: testKey}, opts...)
}

// newRESTClientSigned builds a client wired to a fresh fake server that signs with s.
func newRESTClientSigned(t *testing.T, s signer.Hyperliquid, opts ...func(*Config)) (*Client, *restFake, *httptest.Server) {
	f := &restFake{t: t, infoCalls: map[string]int{}, respond: defaultExchange}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	require.NoError(t, err)
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs = "https://"+testnetHost, nil
	for _, opt := range opts {
		opt(&cfg)
	}
	h := venue.HTTP{Base: rewriteTransport{target: target, next: srv.Client().Transport}}
	c, err := New(cfg, h, s, zap.NewNop())
	require.NoError(t, err)
	return c, f, srv
}

// newRESTClient builds a client wired to a fresh fake server with default settings.
func newRESTClient(t *testing.T) (*Client, *restFake) {
	c, f, _ := newRESTClientWith(t)
	return c, f
}

// orderReq returns a sample limit buy order for ETH, with any changes applied.
func orderReq(mods ...func(*venue.PlaceOrderRequest)) venue.PlaceOrderRequest {
	r := venue.PlaceOrderRequest{Account: "0xabc", Symbol: "ETH", Side: venue.Buy, Type: venue.LimitOrder, Size: "0.5", Price: "3100.5"}
	for _, m := range mods {
		m(&r)
	}
	return r
}

// respondWith returns a fake trade reply that always sends back the given body.
func respondWith(body string) func(http.ResponseWriter, map[string]any) {
	return func(w http.ResponseWriter, _ map[string]any) { _, _ = io.WriteString(w, body) }
}

// withEndpoints returns default settings with the given main and backup Hyperliquid addresses.
func withEndpoints(primary string, fallbacks ...string) Config {
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs = primary, fallbacks
	return cfg
}

// productionOrderAction returns a sample order request used to compare our signing with the official Python SDK.
func productionOrderAction() orderAction {
	return orderAction{
		Type: "order",
		Orders: []orderWire{{
			Asset:     4,
			IsBuy:     true,
			Price:     "1670.1",
			Size:      "0.0147",
			OrderType: orderTypeWire{Limit: &limitWire{Tif: "Ioc"}},
		}},
		Grouping: "na",
	}
}

// TestEndToEnd walks the main flow: read markets, read the account, place a signed order, then cancel everything.
func TestEndToEnd(t *testing.T) {
	c, f := newRESTClient(t)
	ctx := context.Background()
	acct := "0x0000000000000000000000000000000000000001"

	t.Run("market data", func(t *testing.T) {
		markets, err := c.Markets(ctx)
		require.NoError(t, err)
		require.Len(t, markets, 5)
		tsla, err := c.Market(ctx, "xyz:TSLA")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"asset": "110000", "assetClass": "stocks", "coin": "xyz:TSLA", "dex": "xyz", "marginMode": "isolated", "szDecimals": "3", "venueStatus": "active"}, tsla.Extra)
		require.Equal(t, "TSLA", tsla.Base)
		hype, err := c.Market(ctx, "HYPE/USDC")
		require.NoError(t, err)
		require.Equal(t, venue.Spot, hype.Kind)
		require.Equal(t, "10001", hype.Extra["asset"])
		require.Equal(t, "@1", hype.Extra["coin"])
		eth, err := c.Market(ctx, "ETH")
		require.NoError(t, err)
		require.Equal(t, "1", eth.Extra["asset"])
		require.Equal(t, "0.0001", eth.LotSize)
		_, err = c.Market(ctx, "NOPE")
		require.ErrorIs(t, err, venue.ErrNotFound)

		book, err := c.OrderBook(ctx, "ETH", 1)
		require.NoError(t, err)
		require.Equal(t, []venue.Level{{Price: "3100", Size: "1"}}, book.Bids)
		require.Equal(t, []venue.Level{{Price: "3101", Size: "1"}}, book.Asks)

		mid, err := c.Mid(ctx, "ETH")
		require.NoError(t, err)
		require.Equal(t, "6201/2", mid.RatString())
		_, err = c.Mid(ctx, "NOPE")
		require.ErrorIs(t, err, venue.ErrNotFound)

		tk, err := c.Ticker(ctx, "ETH")
		require.NoError(t, err)
		require.Equal(t, "3101", tk.Mark)
		require.Equal(t, "3100", tk.BestBid)
		require.Equal(t, "0.00001", tk.FundingRate)

		trades, err := c.Trades(ctx, "ETH", 10)
		require.NoError(t, err)
		require.Equal(t, venue.Buy, trades[0].Side)
		require.Equal(t, "42", trades[0].ID)

		candles, err := c.Candles(ctx, venue.CandleRequest{Symbol: "ETH", Interval: "1m"})
		require.NoError(t, err)
		require.Len(t, candles, 2)
		require.Equal(t, "1", candles[0].Open)
		require.Equal(t, time.UnixMilli(1700000000000).UTC(), candles[0].Start)

		q, err := c.Quote(ctx, venue.PlaceOrderRequest{Symbol: "ETH", Side: venue.Buy, Size: "2"})
		require.NoError(t, err)
		require.Equal(t, "3101.5", q.Price)
	})

	t.Run("account", func(t *testing.T) {
		st, err := c.AccountState(ctx, acct)
		require.NoError(t, err)
		require.Equal(t, "1000.5", st.Equity)
		require.Equal(t, venue.Sell, st.Positions[0].Side)
		require.Equal(t, "0.5", st.Positions[0].Size)
		require.Equal(t, "3100", st.Positions[0].MarkPrice)
		require.Equal(t, "40", st.Balances[0].Available)

		open, err := c.OpenOrders(ctx, acct)
		require.NoError(t, err)
		require.Len(t, open, 3)
		require.Equal(t, "0.2", open[0].Filled)
		require.Equal(t, "HYPE/USDC", open[1].Symbol)
		require.Equal(t, venue.ALO, open[1].TIF)
		require.Equal(t, venue.StopOrder, open[2].Type)
		require.Equal(t, "345", open[2].TriggerPrice)

		hist, err := c.OrderHistory(ctx, acct, 10)
		require.NoError(t, err)
		require.Equal(t, venue.MarketOrder, hist[0].Type)
		require.Equal(t, "filled", hist[0].Status)

		fills, err := c.Fills(ctx, acct, 10)
		require.NoError(t, err)
		require.Equal(t, "PURR/USDC", fills[0].Symbol)
		require.Equal(t, venue.Sell, fills[0].Side)
	})

	t.Run("place order builds signed action", func(t *testing.T) {
		require.Empty(t, f.exchange)
		res, err := c.PlaceOrder(ctx, venue.PlaceOrderRequest{Account: "0xabc", Symbol: "ETH", Side: venue.Buy, Type: venue.MarketOrder, Size: "0.1235", TakeProfit: "3500", StopLoss: "2900", ClientID: "0x00000000000000000000000000000001"})
		require.NoError(t, err)
		require.Equal(t, "77", res.OrderID)
		require.Equal(t, "open", res.Status)
		require.Len(t, f.exchange, 1)
		req := f.exchange[0]
		action := req["action"].(map[string]any)
		require.Equal(t, "normalTpsl", action["grouping"])
		orders := action["orders"].([]any)
		require.Len(t, orders, 3)
		main := orders[0].(map[string]any)
		require.Equal(t, "3193.5", main["p"])
		require.Equal(t, "0.1235", main["s"])
		require.Equal(t, "0x00000000000000000000000000000001", main["c"])
		require.Equal(t, map[string]any{"limit": map[string]any{"tif": "Ioc"}}, main["t"])
		tp := orders[1].(map[string]any)
		require.Equal(t, false, tp["b"])
		require.Equal(t, true, tp["r"])
		require.Equal(t, "3395", tp["p"])
		require.Equal(t, "3500", tp["t"].(map[string]any)["trigger"].(map[string]any)["triggerPx"])
		require.Equal(t, "tp", tp["t"].(map[string]any)["trigger"].(map[string]any)["tpsl"])
		sig := req["signature"].(map[string]any)
		require.Len(t, sig["r"], 66)
		require.Nil(t, req["vaultAddress"])
	})

	t.Run("cancel all", func(t *testing.T) {
		c, f := newRESTClient(t)
		res, err := c.CancelAll(context.Background(), "0xabc", "")
		require.ErrorIs(t, err, venue.ErrRejected)
		require.ErrorContains(t, err, "cancel oid 8: already filled")
		require.Len(t, res, 3)
		require.Equal(t, venue.StatusCancelled, res[0].Status)
		require.Equal(t, venue.StatusRejected, res[1].Status)
		cancels := f.exchange[0]["action"].(map[string]any)["cancels"].([]any)
		require.Equal(t, map[string]any{"a": float64(1), "o": float64(7)}, cancels[0])
		require.Equal(t, map[string]any{"a": float64(10001), "o": float64(8)}, cancels[1])
		require.Equal(t, map[string]any{"a": float64(110000), "o": float64(91)}, cancels[2])
	})
}

// TestSigning checks action hashing, signatures, order IDs and request numbers that Hyperliquid relies on.
func TestSigning(t *testing.T) {
	t.Run("action hash matches python sdk", func(t *testing.T) {
		packed, err := PackAction(productionOrderAction())
		require.NoError(t, err)
		hash := PackedActionHash(packed, "", 1677777606040)
		require.Equal(t, "0x0fcbeda5ae3c4950a548021552a4fea2226858c4453571bf3f24ba017eac2908", hexutil.Encode(hash))
	})

	t.Run("signed l1 action recovers signer", func(t *testing.T) {
		key := hexutil.MustDecode("0x0123456789012345678901234567890123456789012345678901234567890123")
		priv, err := crypto.ToECDSA(key)
		require.NoError(t, err)
		c := &Client{cfg: defaults, mainnet: true, signer: keySigner{key: key}}
		sig, err := c.signL1Action(context.Background(), "0x", productionOrderAction(), 1677777606040)
		require.NoError(t, err)
		require.Contains(t, []int{27, 28}, sig.V)

		packed, err := PackAction(productionOrderAction())
		require.NoError(t, err)
		payload, err := PhantomAgentTypedData(PackedActionHash(packed, "", 1677777606040), true)
		require.NoError(t, err)
		var td apitypes.TypedData
		require.NoError(t, json.Unmarshal(payload, &td))
		require.Equal(t, "a", td.Message["source"])
		digest, _, err := apitypes.TypedDataAndHash(td)
		require.NoError(t, err)
		raw := append(append(hexutil.MustDecode(sig.R), hexutil.MustDecode(sig.S)...), byte(sig.V-27))
		pub, err := crypto.SigToPub(digest, raw)
		require.NoError(t, err)
		require.Equal(t, crypto.PubkeyToAddress(priv.PublicKey), crypto.PubkeyToAddress(*pub))
	})

	t.Run("client ids map to cloids", func(t *testing.T) {
		require.Equal(t, "0x00000000000000000000000000000001", toCloid("0x00000000000000000000000000000001"))
		require.Equal(t, "0x1f2e3d4c5b6a79881f2e3d4c5b6a7988", toCloid("1f2e3d4c-5b6a-7988-1f2e-3d4c5b6a7988"))
		require.Len(t, toCloid("my-order"), 34)
		require.Empty(t, toCloid(""))
	})

	t.Run("no cloid when client id empty", func(t *testing.T) {
		c, f := newRESTClient(t)
		res, err := c.PlaceOrder(context.Background(), orderReq())
		require.NoError(t, err)
		require.Empty(t, res.ClientID)
		_, has := f.exchange[0]["action"].(map[string]any)["orders"].([]any)[0].(map[string]any)["c"]
		require.False(t, has)
	})

	t.Run("nonce strictly increasing per client", func(t *testing.T) {
		c, _ := newRESTClient(t)
		other, _ := newRESTClient(t)
		var mu sync.Mutex
		seen := map[int64]bool{}
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				n := c.nextNonce()
				mu.Lock()
				seen[n] = true
				mu.Unlock()
			})
		}
		wg.Wait()
		require.Len(t, seen, 50)
		require.Positive(t, other.nextNonce())
	})
}

// TestInfoFailsOverAndExchangeDoesNot checks that read requests move to the backup address but trade requests are never retried there.
func TestInfoFailsOverAndExchangeDoesNot(t *testing.T) {
	var primaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(primary.Close)
	f := &restFake{t: t, infoCalls: map[string]int{}, respond: defaultExchange}
	fallback := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(fallback.Close)
	primaryURL, err := url.Parse(primary.URL)
	require.NoError(t, err)
	fallbackURL, err := url.Parse(fallback.URL)
	require.NoError(t, err)

	const privateHost = "hl.private.example"
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs = "https://"+privateHost, []string{"https://" + testnetHost}
	cfg.TestnetHosts = append([]string{privateHost}, cfg.TestnetHosts...)
	h := venue.HTTP{
		Base:     hostTransport{targets: map[string]*url.URL{privateHost: primaryURL, testnetHost: fallbackURL}, next: http.DefaultTransport},
		Cooldown: time.Nanosecond,
	}
	key := hexutil.MustDecode("0x0123456789012345678901234567890123456789012345678901234567890123")
	c, err := New(cfg, h, keySigner{key: key}, zap.NewNop())
	require.NoError(t, err)

	_, err = c.Markets(context.Background())
	require.NoError(t, err)
	require.Positive(t, primaryHits.Load())
	require.Positive(t, f.infoCalls["metaAndAssetCtxs"])

	before := primaryHits.Load()
	_, err = c.PlaceOrder(context.Background(), orderReq())
	require.ErrorIs(t, err, venue.ErrUnconfirmed)
	require.Equal(t, before+1, primaryHits.Load())
	require.Empty(t, f.exchange)
}

// TestKeyedEndpointNeverLeaksSecret checks that an API key in the Hyperliquid address never shows up in errors or logs.
func TestKeyedEndpointNeverLeaksSecret(t *testing.T) {
	f := &restFake{t: t, infoCalls: map[string]int{}, respond: defaultExchange}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api-key") != "SECRET" || !strings.HasPrefix(r.URL.Path, "/v2/key/") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.StripPrefix("/v2/key", http.HandlerFunc(f.handler)).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	require.NoError(t, err)
	core, logs := observer.New(zapcore.DebugLevel)
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs = "https://"+testnetHost+"/v2/key?api-key=SECRET", nil
	h := venue.HTTP{Base: rewriteTransport{target: target, next: srv.Client().Transport}}
	key := hexutil.MustDecode("0x0123456789012345678901234567890123456789012345678901234567890123")
	c, err := New(cfg, h, keySigner{key: key}, zap.New(core))
	require.NoError(t, err)

	_, err = c.Markets(context.Background())
	require.NoError(t, err)

	srv.Close()
	_, err = c.OrderBook(context.Background(), "BTC", 1)
	require.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), "SECRET")
	require.Positive(t, logs.Len())
	for _, entry := range logs.All() {
		fields := fmt.Sprint(entry.ContextMap())
		assert.NotContains(t, fields, "SECRET")
		assert.NotContains(t, fields, "/v2/key")
	}
}

// TestNetworkDerivedFromURL checks that mainnet or testnet is worked out from the addresses and bad addresses are refused.
func TestNetworkDerivedFromURL(t *testing.T) {
	require.NoError(t, defaults.Validate())
	mainnet, err := defaults.Mainnet()
	require.NoError(t, err)
	require.True(t, mainnet)

	for cfg, want := range map[*Config]bool{
		new(withEndpoints("https://" + mainnetHost)):                           true,
		new(withEndpoints("https://"+testnetHost+"/", "https://"+testnetHost)): false,
		new(withEndpoints("", "https://"+testnetHost)):                         false,
	} {
		require.NoError(t, cfg.Validate())
		mainnet, err := cfg.Mainnet()
		require.NoError(t, err)
		require.Equal(t, want, mainnet)
	}

	private := withEndpoints("https://hl.node.example", "https://"+mainnetHost)
	require.ErrorIs(t, private.Validate(), venue.ErrNotConfigured)
	private.MainnetHosts = append(private.MainnetHosts, "hl.node.example")
	require.NoError(t, private.Validate())

	keyed := withEndpoints("https://" + mainnetHost + "/v2/key?api-key=x")
	require.NoError(t, keyed.Validate())

	for _, cfg := range []Config{
		withEndpoints("https://example.com"),
		withEndpoints("http://" + mainnetHost),
		withEndpoints("https://" + mainnetHost + ".evil.io"),
		withEndpoints(""),
		withEndpoints("https://"+testnetHost, "https://"+mainnetHost),
	} {
		require.ErrorIs(t, cfg.Validate(), venue.ErrNotConfigured, cfg.APIURL)
		_, err := New(cfg, venue.HTTP{}, keySigner{}, zap.NewNop())
		require.ErrorIs(t, err, venue.ErrNotConfigured, cfg.APIURL)
	}
	bad := defaults
	bad.MaxSlippage = 1.5
	require.ErrorIs(t, bad.Validate(), venue.ErrNotConfigured)
}

// TestOrderValidation checks that unsafe or malformed orders are refused before anything is sent.
func TestOrderValidation(t *testing.T) {
	t.Run("missing price or bad side", func(t *testing.T) {
		c, f := newRESTClient(t)
		_, err := c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: "0xabc", Symbol: "ETH", Side: venue.Buy, Type: venue.LimitOrder, Size: "1"})
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.PlaceOrder(context.Background(), venue.PlaceOrderRequest{Account: "0xabc", Symbol: "ETH", Side: "up", Type: venue.LimitOrder, Size: "1", Price: "1"})
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		require.Empty(t, f.exchange)
	})

	t.Run("spend is the full position value", func(t *testing.T) {
		c, f := newRESTClient(t)
		ctx := context.Background()
		for _, tc := range []struct {
			name  string
			req   venue.PlaceOrderRequest
			spend string
		}{
			{"perp limit buy", orderReq(), "1550.25"},
			{"perp limit short", orderReq(func(r *venue.PlaceOrderRequest) { r.Side = venue.Sell }), "1550.25"},
			{"reduce only", orderReq(func(r *venue.PlaceOrderRequest) { r.ReduceOnly = true }), "0"},
			{"spot buy", orderReq(func(r *venue.PlaceOrderRequest) { r.Symbol, r.Size, r.Price = "PURR/USDC", "100", "0.2" }), "20"},
			{"spot sell", orderReq(func(r *venue.PlaceOrderRequest) {
				r.Symbol, r.Side, r.Size, r.Price = "PURR/USDC", venue.Sell, "100", "0.2"
			}), "0"},
		} {
			got, err := c.SpendUSD(ctx, tc.req)
			require.NoError(t, err, tc.name)
			require.Equal(t, tc.spend, got, tc.name)
		}
		market, err := c.SpendUSD(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Type, r.Price = venue.MarketOrder, "" }))
		require.NoError(t, err)
		worst, _ := new(big.Rat).SetString(market)
		require.Equal(t, 1, worst.Cmp(big.NewRat(155025, 100)), "a market buy counts at its worst price after slippage: "+market)
		_, err = c.SpendUSD(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Size = "0.12345" }))
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		require.Empty(t, f.exchange, "pricing an order never sends it")
	})

	t.Run("size must match lot", func(t *testing.T) {
		c, f := newRESTClient(t)
		for _, sz := range []string{"0.12345", "0.00001", "0", "-1"} {
			_, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.Size = sz }))
			require.ErrorIs(t, err, venue.ErrInvalidOrder, sz)
		}
		require.Empty(t, f.exchange)
		_, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.Size = "0.12340" }))
		require.NoError(t, err)
		require.Equal(t, "0.1234", f.exchange[0]["action"].(map[string]any)["orders"].([]any)[0].(map[string]any)["s"])
	})

	t.Run("numeric input bounded", func(t *testing.T) {
		c, f := newRESTClient(t)
		for _, sz := range []string{"0.000000000000000000000000000000001", "1e5", "1/3", "0x10", " ", "1.", ".5", "NaN"} {
			_, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.Size = sz }))
			require.ErrorIs(t, err, venue.ErrInvalidOrder, sz)
			_, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "ETH", Side: venue.Buy, Size: sz})
			require.ErrorIs(t, err, venue.ErrInvalidOrder, sz)
		}
		require.Empty(t, f.exchange)
	})

	t.Run("price rules", func(t *testing.T) {
		perp := asset{SzDecimals: 4}
		spot := asset{SzDecimals: 0, Spot: true}
		for _, tc := range []struct {
			px    string
			a     asset
			valid bool
		}{
			{"3100.5", perp, true},
			{"123456", perp, true},
			{"12345.6", perp, false},
			{"3100.12", perp, false},
			{"0.12", perp, true},
			{"0.123", perp, false},
			{"0.0012346", spot, true},
			{"0.00123456", spot, false},
			{"1.2345", spot, true},
			{"1.23456", spot, false},
		} {
			r, ok := new(big.Rat).SetString(tc.px)
			require.True(t, ok)
			require.Equal(t, tc.valid, validPrice(r, tc.a), tc.px)
		}
		r, _ := new(big.Rat).SetString("1.23456")
		require.Equal(t, "1.2345", ratString(roundPrice(r, asset{SzDecimals: 2}, false)))
		require.Equal(t, "1.2346", ratString(roundPrice(r, asset{SzDecimals: 2}, true)))
		r, _ = new(big.Rat).SetString("123456.7")
		require.Equal(t, "123457", ratString(roundPrice(r, perp, true)))

		c, f := newRESTClient(t)
		for _, px := range []string{"3100.12", "12345.6", "0"} {
			_, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.Price = px }))
			require.ErrorIs(t, err, venue.ErrInvalidOrder, px)
		}
		_, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.TakeProfit = "3500.123" }))
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		require.Empty(t, f.exchange)
	})

	t.Run("slippage capped", func(t *testing.T) {
		c, f := newRESTClient(t)
		market := func(s string) func(*venue.PlaceOrderRequest) {
			return func(r *venue.PlaceOrderRequest) { r.Type, r.Price, r.Slippage = venue.MarketOrder, "", s }
		}
		for _, s := range []string{"0.0301", "0.5", "-0.01", "1e-2"} {
			_, err := c.PlaceOrder(context.Background(), orderReq(market(s)))
			require.ErrorIs(t, err, venue.ErrInvalidOrder, s)
		}
		require.Empty(t, f.exchange)
		_, err := c.PlaceOrder(context.Background(), orderReq(market("0.03")))
		require.NoError(t, err)
		_, err = c.PlaceOrder(context.Background(), orderReq(market("0.01"), func(r *venue.PlaceOrderRequest) { r.Side = venue.Sell }))
		require.NoError(t, err)
		prices := []any{}
		for _, e := range f.exchange {
			prices = append(prices, e["action"].(map[string]any)["orders"].([]any)[0].(map[string]any)["p"])
		}
		require.Equal(t, []any{"3193.5", "3069.5"}, prices)

		strict, f2, _ := newRESTClientWith(t, func(c *Config) { c.MaxSlippage = 0.01 })
		_, err = strict.PlaceOrder(context.Background(), orderReq(market("0.02")))
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		require.Empty(t, f2.exchange)
	})

	t.Run("order leverage is set first, once, keeping the margin mode", func(t *testing.T) {
		c, f := newRESTClient(t)
		ctx := context.Background()
		for _, bad := range []string{"41", "0", "2.5"} {
			_, err := c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Symbol, r.Leverage = "BTC", bad }))
			require.ErrorIs(t, err, venue.ErrInvalidOrder, bad)
		}
		_, err := c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) {
			r.Symbol, r.Size, r.Price, r.Leverage = "PURR/USDC", "100", "0.2", "2"
		}))
		require.ErrorIs(t, err, venue.ErrUnsupported)
		require.Empty(t, f.exchange)

		_, err = c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Leverage = "20" }))
		require.NoError(t, err)
		require.Len(t, f.exchange, 1, "the account already has 20x, so only the order is sent")
		require.Equal(t, "order", f.exchange[0]["action"].(map[string]any)["type"])

		_, err = c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Leverage = "5" }))
		require.NoError(t, err)
		require.Len(t, f.exchange, 3)
		require.Equal(t, map[string]any{"type": "updateLeverage", "asset": float64(1), "isCross": false, "leverage": float64(5)}, f.exchange[1]["action"])
		require.Equal(t, "order", f.exchange[2]["action"].(map[string]any)["type"])

		f.respond = respondWith(`{"status":"ok","response":{"type":"order"}}`)
		_, err = c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Leverage = "5" }))
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.ErrorContains(t, err, "the order was not sent")
		require.Len(t, f.exchange, 4)

		require.ErrorIs(t, c.UpdateLeverage(ctx, "0xabc", "BTC", 41, false), venue.ErrInvalidOrder)
		require.ErrorIs(t, c.UpdateLeverage(ctx, "0xabc", "HYPE/USDC", 2, false), venue.ErrUnsupported)
	})

	t.Run("stop orders wait for their trigger", func(t *testing.T) {
		c, f := newRESTClient(t)
		ctx := context.Background()
		_, err := c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) { r.Type, r.Price = venue.StopOrder, "" }))
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) {
			r.Type, r.Price, r.TriggerPrice, r.StopLoss = venue.StopOrder, "", "3000", "2900"
		}))
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		require.Empty(t, f.exchange)

		_, err = c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) {
			r.Side, r.Type, r.Price, r.TriggerPrice, r.ReduceOnly = venue.Sell, venue.StopOrder, "", "3000", true
		}))
		require.NoError(t, err)
		action := f.exchange[0]["action"].(map[string]any)
		require.Equal(t, "na", action["grouping"])
		o := action["orders"].([]any)[0].(map[string]any)
		require.Equal(t, true, o["r"])
		require.Equal(t, "2910", o["p"])
		require.Equal(t, map[string]any{"trigger": map[string]any{"isMarket": true, "triggerPx": "3000", "tpsl": "sl"}}, o["t"])

		_, err = c.PlaceOrder(ctx, orderReq(func(r *venue.PlaceOrderRequest) {
			r.Type, r.Price, r.TriggerPrice = venue.StopOrder, "3210", "3200"
		}))
		require.NoError(t, err)
		o = f.exchange[1]["action"].(map[string]any)["orders"].([]any)[0].(map[string]any)
		require.Equal(t, "3210", o["p"])
		require.Equal(t, map[string]any{"trigger": map[string]any{"isMarket": false, "triggerPx": "3200", "tpsl": "sl"}}, o["t"])
	})

	t.Run("modify replaces an open order in place", func(t *testing.T) {
		c, f := newRESTClient(t)
		ctx := context.Background()
		_, err := c.ModifyOrder(ctx, venue.ModifyOrderRequest{Account: "0xabc", Symbol: "ETH", OrderID: "7"}, nil)
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		_, err = c.ModifyOrder(ctx, venue.ModifyOrderRequest{Account: "0xabc", Symbol: "ETH", OrderID: "999", Price: "3150"}, nil)
		require.ErrorIs(t, err, venue.ErrNotFound)
		_, err = c.ModifyOrder(ctx, venue.ModifyOrderRequest{Account: "0xabc", Symbol: "ETH", OrderID: "7", TriggerPrice: "3150"}, nil)
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		require.Empty(t, f.exchange)

		var amended []venue.PlaceOrderRequest
		refuse := errors.New("refused by policy")
		admit := func(err error) venue.AdmitFunc {
			return func(r venue.PlaceOrderRequest) error {
				amended = append(amended, r)
				return err
			}
		}
		_, err = c.ModifyOrder(ctx, venue.ModifyOrderRequest{Account: "0xabc", Symbol: "ETH", OrderID: "7", Size: "2", Price: "3150"}, admit(refuse))
		require.ErrorIs(t, err, refuse)
		require.Empty(t, f.exchange, "a change admit refuses is never sent")
		require.Equal(t, []venue.PlaceOrderRequest{{Account: "0xabc", Symbol: "ETH", Side: venue.Sell, Type: venue.LimitOrder, Size: "2", Price: "3150", TIF: venue.GTC}}, amended)

		res, err := c.ModifyOrder(ctx, venue.ModifyOrderRequest{Account: "0xabc", Symbol: "ETH", OrderID: "7", Price: "3150"}, admit(nil))
		require.NoError(t, err)
		require.Equal(t, "92", res.OrderID)
		require.Equal(t, map[string]any{"type": "batchModify", "modifies": []any{map[string]any{"oid": float64(7), "order": map[string]any{
			"a": float64(1), "b": false, "p": "3150", "s": "0.3", "r": false, "t": map[string]any{"limit": map[string]any{"tif": "Gtc"}},
		}}}}, f.exchange[0]["action"])
		require.Equal(t, venue.PlaceOrderRequest{Account: "0xabc", Symbol: "ETH", Side: venue.Sell, Type: venue.LimitOrder, Size: "0.3", Price: "3150", TIF: venue.GTC}, amended[1])

		_, err = c.ModifyOrder(ctx, venue.ModifyOrderRequest{Account: "0xabc", Symbol: "xyz:TSLA", OrderID: "91", TriggerPrice: "330"}, admit(nil))
		require.NoError(t, err)
		o := f.exchange[1]["action"].(map[string]any)["modifies"].([]any)[0].(map[string]any)["order"].(map[string]any)
		require.Equal(t, float64(110000), o["a"])
		require.Equal(t, map[string]any{"trigger": map[string]any{"isMarket": true, "triggerPx": "330", "tpsl": "sl"}}, o["t"])
		require.Equal(t, venue.StopOrder, amended[2].Type)
		require.Equal(t, "330", amended[2].TriggerPrice)
		require.Empty(t, amended[2].Price, "a stop market keeps no limit price, as a new stop market order names none")
	})

	t.Run("quote exact and deep book", func(t *testing.T) {
		c, f := newRESTClient(t)
		q, err := c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "ETH", Side: venue.Sell, Size: "3"})
		require.NoError(t, err)
		require.Equal(t, "3099.333333333333333333", q.Price)
		require.Equal(t, "9298", q.OutAmount)
		require.Equal(t, "3", q.InAmount)
		_, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "ETH", Side: venue.Buy, Size: "6.0001"})
		require.ErrorIs(t, err, venue.ErrInvalidOrder)
		q, err = c.Quote(context.Background(), venue.PlaceOrderRequest{Symbol: "ETH", Side: venue.Buy, Size: "6"})
		require.NoError(t, err)
		require.Equal(t, "18611", q.InAmount)
		body := f.l2Bodies[len(f.l2Bodies)-1]
		v, ok := body["nSigFigs"]
		require.True(t, ok)
		require.Nil(t, v)
	})
}

// TestOrderOutcomes checks how accepted, rejected, unclear and failed trade replies are reported without leaking details.
func TestOrderOutcomes(t *testing.T) {
	t.Run("tpsl child rejected keeps parent", func(t *testing.T) {
		c, f := newRESTClient(t)
		f.respond = respondWith(`{"status":"ok","response":{"type":"order","data":{"statuses":[{"resting":{"oid":77}},{"error":"Invalid TP/SL price."},"waitingForTrigger"]}}}`)
		res, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.TakeProfit, r.StopLoss = "3500", "2900" }))
		require.ErrorIs(t, err, venue.ErrRejected)
		require.ErrorContains(t, err, "takeProfit: Invalid TP/SL price.")
		require.ErrorContains(t, err, "oid 77")
		require.NotContains(t, err.Error(), "stopLoss")
		require.Equal(t, "77", res.OrderID)
		require.Equal(t, venue.StatusOpen, res.Status)
	})

	t.Run("parent rejected", func(t *testing.T) {
		c, f := newRESTClient(t)
		f.respond = respondWith(`{"status":"ok","response":{"type":"order","data":{"statuses":[{"error":"Insufficient margin"}]}}}`)
		res, err := c.PlaceOrder(context.Background(), orderReq())
		require.ErrorIs(t, err, venue.ErrRejected)
		require.ErrorContains(t, err, "order: Insufficient margin")
		require.Equal(t, venue.StatusRejected, res.Status)
	})

	t.Run("tpsl all placed", func(t *testing.T) {
		c, f := newRESTClient(t)
		f.respond = respondWith(`{"status":"ok","response":{"type":"order","data":{"statuses":[{"filled":{"oid":5,"totalSz":"0.5","avgPx":"3100"}},"waitingForFill","waitingForTrigger"]}}}`)
		res, err := c.PlaceOrder(context.Background(), orderReq(func(r *venue.PlaceOrderRequest) { r.TakeProfit, r.StopLoss = "3500", "2900" }))
		require.NoError(t, err)
		require.Equal(t, venue.StatusFilled, res.Status)
		require.Equal(t, "0.5", res.Filled)
	})

	t.Run("exchange response classification", func(t *testing.T) {
		cases := map[string]struct {
			respond func(http.ResponseWriter, map[string]any)
			want    error
			msg     string
		}{
			"unexpected type":  {respondWith(`{"status":"ok","response":{"type":"weird"}}`), venue.ErrUnconfirmed, ""},
			"missing statuses": {respondWith(`{"status":"ok","response":{"type":"order","data":{"statuses":[]}}}`), venue.ErrUnconfirmed, ""},
			"undecodable":      {respondWith(`not json`), venue.ErrUnconfirmed, ""},
			"unknown status":   {respondWith(`{"status":"what","response":"x"}`), venue.ErrUnconfirmed, ""},
			"unknown leg":      {respondWith(`{"status":"ok","response":{"type":"order","data":{"statuses":["mystery"]}}}`), venue.ErrUnconfirmed, ""},
			"exchange err":     {respondWith(`{"status":"err","response":"User or API Wallet does not exist."}`), venue.ErrRejected, "User or API Wallet does not exist."},
			"http 500 redacted": {func(w http.ResponseWriter, _ map[string]any) {
				http.Error(w, "secret upstream body", http.StatusInternalServerError)
			}, venue.ErrUnconfirmed, "status 500"},
			"dropped connection": {func(w http.ResponseWriter, _ map[string]any) {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}, venue.ErrUnconfirmed, "after send"},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				c, f := newRESTClient(t)
				f.respond = tc.respond
				_, err := c.PlaceOrder(context.Background(), orderReq())
				require.ErrorIs(t, err, tc.want)
				if tc.msg != "" {
					require.ErrorContains(t, err, tc.msg)
				}
				require.NotContains(t, err.Error(), "secret")
				require.NotContains(t, err.Error(), "127.0.0.1")
				require.NotContains(t, err.Error(), testnetHost)
			})
		}
	})

	t.Run("transport error before send is upstream", func(t *testing.T) {
		c, _, srv := newRESTClientWith(t)
		_, err := c.Markets(context.Background())
		require.NoError(t, err)
		srv.Close()
		_, err = c.PlaceOrder(context.Background(), orderReq())
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.NotErrorIs(t, err, venue.ErrUnconfirmed)
		require.NotContains(t, err.Error(), "127.0.0.1")
	})

	t.Run("info errors redacted", func(t *testing.T) {
		c, f := newRESTClient(t)
		restInfoFixtures["userFills"] = `{"oops": "secret body"`
		t.Cleanup(func() {
			restInfoFixtures["userFills"] = `[{"coin":"PURR/USDC","px":"0.2","sz":"100","side":"A","time":1700000000000,"oid":9,"tid":10,"fee":"0.01"}]`
		})
		_, err := c.Fills(context.Background(), "0xabc", 1)
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.NotContains(t, err.Error(), "secret")
		require.Empty(t, f.exchange)
	})
}

// TestWalletRefusals checks a reused nonce is retried once at a new nonce, and an account above the business's
// leverage cap is lowered to the cap, keeping its margin mode, before the order is signed again.
func TestWalletRefusals(t *testing.T) {
	ctx := context.Background()

	t.Run("a nonce the wallet saw for another action is replaced once", func(t *testing.T) {
		s := &scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{signer.ErrNonceReused}}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.NoError(t, err)
		require.Len(t, s.nonces, 2)
		require.Greater(t, s.nonces[1], s.nonces[0])
		require.Len(t, f.exchange, 1)
		require.EqualValues(t, s.nonces[1], f.exchange[0]["nonce"])
	})

	t.Run("a second reused nonce gives up without sending", func(t *testing.T) {
		s := &scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{signer.ErrNonceReused, signer.ErrNonceReused}}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.Empty(t, f.exchange)
	})

	t.Run("leverage above the cap is lowered, then the order goes through", func(t *testing.T) {
		above := signer.LeverageAboveCapError{Asset: 1, Cap: 5, Message: "lower it first"}
		s := &scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{above}}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.NoError(t, err)
		require.Equal(t, 1, f.infoCalls["activeAssetData"])
		require.Len(t, f.exchange, 2)
		lev := f.exchange[0]["action"].(map[string]any)
		require.Equal(t, map[string]any{"type": "updateLeverage", "asset": float64(1), "isCross": false, "leverage": float64(5)}, lev)
		require.Equal(t, "order", f.exchange[1]["action"].(map[string]any)["type"])
	})

	t.Run("still above the cap after lowering is a rejection", func(t *testing.T) {
		above := signer.LeverageAboveCapError{Asset: 1, Cap: 5, Message: "lower it first"}
		s := &scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{above, nil, above}}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.ErrorIs(t, err, venue.ErrRejected)
		require.Len(t, f.exchange, 1, "only the leverage change was sent")
	})

	t.Run("a cap below one is a rejection", func(t *testing.T) {
		s := &scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{signer.LeverageAboveCapError{Asset: 1, Cap: 0}}}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.ErrorIs(t, err, venue.ErrRejected)
		require.Empty(t, f.exchange)
	})

	t.Run("no signer configured", func(t *testing.T) {
		c, f, _ := newRESTClientSigned(t, signer.Unconfigured{})
		_, err := c.PlaceOrder(ctx, orderReq())
		require.ErrorIs(t, err, signer.ErrNotConfigured)
		require.Empty(t, f.exchange)
	})
}

// builderSigner is a scripted signer that also names the builder fee an account's orders carry.
type builderSigner struct {
	scriptedSigner
	fee *signer.BuilderFee
}

// BuilderFor returns the canned builder fee.
func (b *builderSigner) BuilderFor(context.Context, string) (*signer.BuilderFee, error) {
	return b.fee, nil
}

// TestBuilderFee checks orders carry the account's builder fee, a fee the wallet names instead is put on once, and
// other actions carry none.
func TestBuilderFee(t *testing.T) {
	ctx := context.Background()
	fee := &signer.BuilderFee{Address: "0x00000000000000000000000000000000000000B1", Fee: 50}
	builderOf := func(f *restFake, i int) any {
		return f.exchange[i]["action"].(map[string]any)["builder"]
	}

	t.Run("an order carries the account's builder fee", func(t *testing.T) {
		s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}}, fee: fee}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.NoError(t, err)
		require.Len(t, f.exchange, 1)
		require.Equal(t, map[string]any{"b": "0x00000000000000000000000000000000000000b1", "f": float64(50)}, builderOf(f, 0))
	})

	t.Run("no builder fee means no builder field", func(t *testing.T) {
		s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}}}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.NoError(t, err)
		require.NotContains(t, f.exchange[0]["action"], "builder")
	})

	t.Run("the fee the wallet names is put on once and the order goes through", func(t *testing.T) {
		want := &signer.BuilderFee{Address: fee.Address, Fee: 37}
		s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{signer.BuilderFeeMismatchError{Want: want}}}, fee: fee}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.NoError(t, err)
		require.Len(t, s.nonces, 2)
		require.Len(t, f.exchange, 1)
		require.Equal(t, float64(37), builderOf(f, 0).(map[string]any)["f"])
	})

	t.Run("the wallet asking for no builder takes it off", func(t *testing.T) {
		s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{signer.BuilderFeeMismatchError{}}}, fee: fee}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.NoError(t, err)
		require.NotContains(t, f.exchange[0]["action"], "builder")
	})

	t.Run("a second mismatch gives up without sending", func(t *testing.T) {
		mismatch := signer.BuilderFeeMismatchError{Want: fee}
		s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}, errs: []error{mismatch, mismatch}}, fee: fee}
		c, f, _ := newRESTClientSigned(t, s)
		_, err := c.PlaceOrder(ctx, orderReq())
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.Empty(t, f.exchange)
	})

	t.Run("an action that is not an order carries no builder", func(t *testing.T) {
		got, err := setBuilder(cancelAction{Type: "cancel"}, fee)
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.Nil(t, got)
		s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}}, fee: fee}
		c, _, _ := newRESTClientSigned(t, s)
		same, err := c.withBuilder(ctx, "0x01", cancelAction{Type: "cancel"})
		require.NoError(t, err)
		require.Equal(t, cancelAction{Type: "cancel"}, same)
	})
}

// TestFees checks a perp pays the account's perp taker rate, spot its spot rate, and both carry the builder fee in tenths of a basis point.
func TestFees(t *testing.T) {
	ctx := context.Background()
	s := &builderSigner{scriptedSigner: scriptedSigner{keySigner: keySigner{key: testKey}}, fee: &signer.BuilderFee{Address: "0x01", Fee: 50}}
	c, f, _ := newRESTClientSigned(t, s)
	perp, err := c.Fees(ctx, "0xabc", "BTC")
	require.NoError(t, err)
	require.Equal(t, venue.FeeRates{Venue: "0.00045", App: "0.0005"}, perp)
	spot, err := c.Fees(ctx, "0xabc", "PURR/USDC")
	require.NoError(t, err)
	require.Equal(t, venue.FeeRates{Venue: "0.0007", App: "0.0005"}, spot)
	require.Equal(t, 2, f.infoCalls["userFees"])
	plain, _ := newRESTClient(t)
	none, err := plain.Fees(ctx, "0xabc", "BTC")
	require.NoError(t, err)
	require.Equal(t, "0", none.App)
	_, err = plain.Fees(ctx, "0xabc", "NOPE")
	require.ErrorIs(t, err, venue.ErrNotFound)
}

// TestMarketMetricsAndStatus checks listings carry day volume and perp open interest in dollars from metaAndAssetCtxs, null figures when a market has no live context, and delisted markets mapped to closed.
func TestMarketMetricsAndStatus(t *testing.T) {
	c, _ := newRESTClient(t)
	markets, err := c.Markets(context.Background())
	require.NoError(t, err)
	bySymbol := map[string]venue.Market{}
	for _, m := range markets {
		bySymbol[m.Symbol] = m
	}
	eth := bySymbol["ETH"]
	require.NotNil(t, eth.Volume24hUSD)
	assert.Equal(t, "500000", *eth.Volume24hUSD)
	require.NotNil(t, eth.OpenInterestUSD)
	assert.Equal(t, "1550500", *eth.OpenInterestUSD)
	assert.Nil(t, eth.LiquidityUSD)
	assert.Nil(t, eth.ListedAt)
	assert.Equal(t, venue.MarketActive, eth.Status)
	hype := bySymbol["HYPE/USDC"]
	require.NotNil(t, hype.Volume24hUSD)
	assert.Equal(t, "20", *hype.Volume24hUSD)
	assert.Nil(t, hype.OpenInterestUSD)

	gone := toMarket(asset{Symbol: "OLD", Coin: "OLD", Base: "OLD", Quote: "USDC", Delisted: true}, snapshot{})
	assert.Equal(t, venue.MarketClosed, gone.Status)
	assert.Equal(t, "delisted", gone.Extra["venueStatus"])
	assert.Nil(t, gone.Volume24hUSD)
	assert.Nil(t, gone.OpenInterestUSD)
}

// TestTickersShareOneSnapshot checks back-to-back tickers fetch every market's live figures once and still read their own best bid and ask.
func TestTickersShareOneSnapshot(t *testing.T) {
	c, f := newRESTClient(t)
	for _, s := range []string{"ETH", "BTC", "HYPE/USDC"} {
		tk, err := c.Ticker(context.Background(), s)
		require.NoError(t, err)
		assert.NotEmpty(t, tk.Mark)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Equal(t, 2, f.infoCalls["metaAndAssetCtxs"], "the first dex and the one builder dex")
	assert.Equal(t, 1, f.infoCalls["perpDexs"])
	assert.Equal(t, 1, f.infoCalls["spotMetaAndAssetCtxs"])
	assert.Equal(t, 3, f.infoCalls["l2Book"])
}

// TestReadErrors checks a candle interval Hyperliquid does not offer is an invalid request, and a failed read is named by its status.
func TestReadErrors(t *testing.T) {
	c, _ := newRESTClient(t)
	_, err := c.Candles(context.Background(), venue.CandleRequest{Symbol: "ETH", Interval: "7q"})
	require.ErrorIs(t, err, venue.ErrInvalidOrder)

	for status, want := range map[int]error{
		0:                              venue.ErrUpstream,
		http.StatusBadRequest:          venue.ErrInvalidOrder,
		http.StatusUnprocessableEntity: venue.ErrInvalidOrder,
		http.StatusTooManyRequests:     venue.ErrRateLimited,
		http.StatusInternalServerError: venue.ErrUpstream,
		http.StatusServiceUnavailable:  venue.ErrUpstream,
	} {
		require.ErrorIs(t, readKind(status), want, status)
	}
}
