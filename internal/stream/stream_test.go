package stream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// TestMain fails the package if any test leaves a goroutine running.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// fakeVenue is a venue whose ticker, order book and open orders are served from memory and counted.
type fakeVenue struct {
	venue.Client
	price     atomic.Int64
	tickers   atomic.Int64
	sequence  atomic.Uint64
	bookSides []venue.Level
}

// Name returns the fake venue's name.
func (f *fakeVenue) Name() venue.Name { return "fake" }

// Ticker returns the current price, stamped with the time of the call, or not found for the symbol MISSING.
func (f *fakeVenue) Ticker(_ context.Context, symbol string) (venue.Ticker, error) {
	f.tickers.Add(1)
	if symbol == "MISSING" {
		return venue.Ticker{}, venue.ErrNotFound
	}
	return venue.Ticker{Venue: "fake", Symbol: symbol, Last: strconv.FormatInt(f.price.Load(), 10), Time: time.Now()}, nil
}

// OrderBook returns the stored levels with a sequence number that changes on every call.
func (f *fakeVenue) OrderBook(_ context.Context, symbol string, _ int) (venue.OrderBook, error) {
	return venue.OrderBook{Venue: "fake", Symbol: symbol, Bids: f.bookSides, Asks: f.bookSides, Sequence: f.sequence.Add(1), Time: time.Now()}, nil
}

// OpenOrders returns one open order for the account.
func (f *fakeVenue) OpenOrders(_ context.Context, account string) ([]venue.Order, error) {
	return []venue.Order{{Venue: "fake", Symbol: "BTC", OrderID: "o-" + account, Side: venue.Buy, Type: venue.LimitOrder, Size: "1", Status: venue.StatusOpen}}, nil
}

// Candles returns one bar in the requested interval.
func (f *fakeVenue) Candles(_ context.Context, req venue.CandleRequest) ([]venue.Candle, error) {
	return []venue.Candle{{Venue: "fake", Symbol: req.Symbol, Interval: req.Interval, Close: "1", Start: time.Unix(1700000000, 0).UTC()}}, nil
}

// fakePrincipal is a signed-in caller with a fixed id, scopes and owned accounts.
type fakePrincipal struct {
	id       string
	scopes   []string
	accounts []string
}

// Principal returns the caller's id.
func (p fakePrincipal) Principal() string { return p.id }

// Allow refuses a scope the caller does not hold.
func (p fakePrincipal) Allow(scope string) error {
	if slices.Contains(p.scopes, scope) {
		return nil
	}
	return httperror.New(http.StatusForbidden, "insufficient_scope", "this key lacks "+scope)
}

// Authorize refuses an account the caller does not own.
func (p fakePrincipal) Authorize(_ context.Context, account string) error {
	if slices.Contains(p.accounts, account) {
		return nil
	}
	return httperror.Forbidden("not your account")
}

// tokens maps each test token to the caller it signs in as.
var tokens = map[string]fakePrincipal{
	"market-key": {id: "apikey|1", scopes: []string{apikey.ScopeMarketsRead}},
	"trader-key": {id: "apikey|2", scopes: []string{apikey.ScopeMarketsRead, apikey.ScopeTradingRead}, accounts: []string{"0xabc"}},
}

// principalKey is where the fake header guard saves the caller on the gin context.
const principalKey = "principal"

// testAuth signs callers in from the tokens table, by header or by first message.
func testAuth() Auth {
	return Auth{
		Guard: func(c *gin.Context) {
			token, ok := auth.ExtractBearer(c.Request)
			p, known := tokens[token]
			if !ok || !known {
				httperror.Write(c, httperror.Unauthorized("unauthorized"))
				return
			}
			c.Set(principalKey, p)
		},
		From: func(c *gin.Context) (Principal, bool) {
			v, ok := c.Get(principalKey)
			if !ok {
				return nil, false
			}
			p, ok := v.(fakePrincipal)
			return p, ok
		},
		Verify: func(_ context.Context, req apikey.Request) (Principal, error) {
			p, ok := tokens[req.Token]
			if !ok {
				return nil, httperror.Unauthorized("invalid api key")
			}
			return p, nil
		},
	}
}

// testConfig returns settings with short intervals so tests run quickly.
func testConfig() Config {
	return Config{
		TickerInterval:       10 * time.Millisecond,
		OrderBookInterval:    10 * time.Millisecond,
		TradesInterval:       10 * time.Millisecond,
		CandlesInterval:      10 * time.Millisecond,
		AccountInterval:      10 * time.Millisecond,
		CandleLookback:       time.Hour,
		CallTimeout:          time.Second,
		AuthTimeout:          2 * time.Second,
		PingInterval:         time.Second,
		WriteTimeout:         2 * time.Second,
		ReadLimit:            4096,
		SendBuffer:           16,
		MaxSubscriptions:     50,
		MaxConnsPerPrincipal: 10,
		MaxConnections:       100,
	}
}

// harness is a running hub behind a test HTTP server, with its fake venue and captured warnings.
type harness struct {
	hub   *Hub
	venue *fakeVenue
	url   string
	logs  *observer.ObservedLogs
}

// newHarness starts a hub beside a venue route, as the service mounts it, and closes both when the test ends.
func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	require.NoError(t, cfg.Validate())
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zapcore.WarnLevel)
	fv := &fakeVenue{}
	fv.price.Store(100)
	h := New(cfg, Deps{Clients: map[venue.Name]venue.Client{"fake": fv}, Auth: testAuth(), Depth: 20, Limit: 100, Log: zap.New(core)})
	e := gin.New()
	e.GET("/v1/:venue/markets", func(c *gin.Context) { c.Status(http.StatusOK) })
	e.GET(Path, h.Handler)
	srv := httptest.NewServer(e)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, h.Close(ctx))
		srv.Close()
	})
	return &harness{hub: h, venue: fv, url: "ws" + strings.TrimPrefix(srv.URL, "http") + Path, logs: logs}
}

// dial opens a client connection, signing in with the header when token is not empty.
func (hs *harness) dial(t *testing.T, token string) *websocket.Conn {
	t.Helper()
	ws, err := hs.tryDial(t, token)
	require.NoError(t, err)
	return ws
}

// tryDial opens a client connection and returns the dial error instead of failing.
func (hs *harness) tryDial(t *testing.T, token string) (*websocket.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	ws, resp, err := websocket.Dial(ctx, hs.url, &websocket.DialOptions{HTTPHeader: header})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return nil, errors.Join(err, errors.New("status "+strconv.Itoa(statusOf(resp))))
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws, nil
}

// statusOf returns the HTTP status of a dial reply, or 0 without one.
func statusOf(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

// pollers returns how many shared pollers are running.
func (hs *harness) pollers() int {
	hs.hub.mu.Lock()
	defer hs.hub.mu.Unlock()
	return len(hs.hub.pollers)
}

// connections returns how many connections the hub is serving.
func (hs *harness) connections() int {
	hs.hub.mu.Lock()
	defer hs.hub.mu.Unlock()
	return len(hs.hub.clients)
}

// send writes one client frame.
func send(t *testing.T, ws *websocket.Conn, m ClientMessage) {
	t.Helper()
	b, err := json.Marshal(m)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, ws.Write(ctx, websocket.MessageText, b))
}

// next reads the next server frame.
func next(t *testing.T, ws *websocket.Conn) ServerMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := ws.Read(ctx)
	require.NoError(t, err)
	var m ServerMessage
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// closeStatus reads until the server closes the socket and returns the close code it sent.
func closeStatus(t *testing.T, ws *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

// tickerOf decodes the data of a ticker frame.
func tickerOf(t *testing.T, m ServerMessage) venue.Ticker {
	t.Helper()
	require.Equal(t, ChannelTicker, m.Type)
	var tk venue.Ticker
	require.NoError(t, json.Unmarshal(m.Data, &tk))
	return tk
}

// tickerSub is a subscribe request for the fake venue's ticker of symbol.
func tickerSub(id, symbol string) ClientMessage {
	return ClientMessage{Op: opSubscribe, ID: id, Channel: ChannelTicker, Venue: "fake", Symbol: symbol}
}

// TestSubscribeUnsubscribe checks a subscription gets its snapshot, then frames only on change, and ends cleanly.
func TestSubscribeUnsubscribe(t *testing.T) {
	hs := newHarness(t, testConfig())
	ws := hs.dial(t, "trader-key")

	send(t, ws, tickerSub("1", "BTC"))
	assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
	first := next(t, ws)
	assert.Equal(t, "fake", first.Venue)
	assert.Equal(t, "BTC", first.Symbol)
	assert.Empty(t, first.Account)
	assert.Positive(t, first.TS)
	assert.Equal(t, "100", tickerOf(t, first).Last)

	time.Sleep(100 * time.Millisecond)
	send(t, ws, ClientMessage{Op: opPing})
	assert.Equal(t, ServerMessage{Type: typePong}, next(t, ws), "an unchanged ticker sends nothing even though its time moves")

	hs.venue.price.Store(101)
	assert.Equal(t, "101", tickerOf(t, next(t, ws)).Last)

	send(t, ws, ClientMessage{Op: opUnsubscribe, ID: "2", Channel: ChannelTicker, Venue: "fake", Symbol: "BTC"})
	for m := next(t, ws); m.Type != typeUnsubscribed; m = next(t, ws) {
		require.Equal(t, ChannelTicker, m.Type)
	}
	assert.Eventually(t, func() bool { return hs.pollers() == 0 }, 2*time.Second, 5*time.Millisecond)

	send(t, ws, ClientMessage{Op: opUnsubscribe, ID: "3", Channel: ChannelTicker, Venue: "fake", Symbol: "BTC"})
	assert.Equal(t, ServerMessage{Type: typeUnsubscribed, ID: "3"}, next(t, ws), "unsubscribing twice still succeeds")

	tests := []struct {
		name string
		msg  ClientMessage
		code string
	}{
		{name: "unknown channel", msg: ClientMessage{Op: opSubscribe, ID: "4", Channel: "news", Venue: "fake", Symbol: "BTC"}, code: httperror.CodeBadRequest},
		{name: "unknown venue", msg: ClientMessage{Op: opSubscribe, ID: "5", Channel: ChannelTicker, Venue: "nowhere", Symbol: "BTC"}, code: httperror.CodeNotFound},
		{name: "missing symbol", msg: ClientMessage{Op: opSubscribe, ID: "6", Channel: ChannelTicker, Venue: "fake"}, code: httperror.CodeBadRequest},
		{name: "candles without interval", msg: ClientMessage{Op: opSubscribe, ID: "7", Channel: ChannelCandles, Venue: "fake", Symbol: "BTC"}, code: httperror.CodeBadRequest},
		{name: "unknown op", msg: ClientMessage{Op: "shout", ID: "8"}, code: httperror.CodeBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			send(t, ws, tt.msg)
			m := next(t, ws)
			assert.Equal(t, typeError, m.Type)
			assert.Equal(t, tt.msg.ID, m.ID)
			assert.Equal(t, tt.code, m.Code)
		})
	}
}

// TestCandleFramesCarryInterval checks a candles data frame names the interval it was subscribed with.
func TestCandleFramesCarryInterval(t *testing.T) {
	hs := newHarness(t, testConfig())
	ws := hs.dial(t, "market-key")
	send(t, ws, ClientMessage{Op: opSubscribe, ID: "1", Channel: ChannelCandles, Venue: "fake", Symbol: "BTC", Interval: "1h"})
	assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
	m := next(t, ws)
	assert.Equal(t, ChannelCandles, m.Type)
	assert.Equal(t, "BTC", m.Symbol)
	assert.Equal(t, "1h", m.Interval)
}

// TestPermanentPollError checks a venue error retrying cannot fix is sent to the subscriber, naming the symbol, and stops the poller.
func TestPermanentPollError(t *testing.T) {
	hs := newHarness(t, testConfig())
	ws := hs.dial(t, "market-key")
	send(t, ws, tickerSub("1", "MISSING"))
	assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
	m := next(t, ws)
	assert.Equal(t, typeError, m.Type)
	assert.Equal(t, "1", m.ID)
	assert.Equal(t, httperror.CodeNotFound, m.Code)
	assert.Equal(t, "symbol MISSING was not found on fake", m.Message)
	assert.Equal(t, "MISSING", m.Symbol)
	assert.Equal(t, "fake", m.Venue)
	assert.Eventually(t, func() bool { return hs.pollers() == 0 }, 2*time.Second, 5*time.Millisecond)
}

// TestSharedPoller checks two clients on the same subscription share one poller and both get its frames.
func TestSharedPoller(t *testing.T) {
	hs := newHarness(t, testConfig())
	a := hs.dial(t, "market-key")
	b := hs.dial(t, "trader-key")
	for _, ws := range []*websocket.Conn{a, b} {
		send(t, ws, tickerSub("1", "BTC"))
		assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
		assert.Equal(t, "100", tickerOf(t, next(t, ws)).Last)
	}
	assert.Equal(t, 1, hs.pollers())

	hs.venue.price.Store(102)
	for _, ws := range []*websocket.Conn{a, b} {
		assert.Equal(t, "102", tickerOf(t, next(t, ws)).Last)
	}

	send(t, b, tickerSub("2", "ETH"))
	assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "2"}, next(t, b))
	assert.Equal(t, 2, hs.pollers())
}

// TestPollerStopsWhenLastSubscriberLeaves checks a poller keeps running while anyone listens and stops after the last.
func TestPollerStopsWhenLastSubscriberLeaves(t *testing.T) {
	hs := newHarness(t, testConfig())
	a := hs.dial(t, "market-key")
	b := hs.dial(t, "market-key")
	for _, ws := range []*websocket.Conn{a, b} {
		send(t, ws, tickerSub("1", "BTC"))
		assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
	}

	send(t, a, ClientMessage{Op: opUnsubscribe, ID: "2", Channel: ChannelTicker, Venue: "fake", Symbol: "BTC"})
	for m := next(t, a); m.Type != typeUnsubscribed; m = next(t, a) {
		require.Equal(t, ChannelTicker, m.Type)
	}
	assert.Equal(t, 1, hs.pollers(), "the other client still listens")

	require.NoError(t, b.Close(websocket.StatusNormalClosure, ""))
	assert.Eventually(t, func() bool { return hs.pollers() == 0 && hs.connections() == 1 }, 2*time.Second, 5*time.Millisecond)

	time.Sleep(30 * time.Millisecond)
	calls := hs.venue.tickers.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, calls, hs.venue.tickers.Load(), "the venue is no longer polled")
}

// TestFirstMessageAuth checks signing in with the first message, a bad token, a frame before signing in and the timeout.
func TestFirstMessageAuth(t *testing.T) {
	t.Run("signs in", func(t *testing.T) {
		hs := newHarness(t, testConfig())
		ws := hs.dial(t, "")
		send(t, ws, ClientMessage{Op: opAuth, Token: "market-key"})
		send(t, ws, tickerSub("1", "BTC"))
		assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
		assert.Equal(t, "100", tickerOf(t, next(t, ws)).Last)
	})

	tests := []struct {
		name string
		msg  ClientMessage
		code string
	}{
		{name: "bad token", msg: ClientMessage{Op: opAuth, ID: "a", Token: "stolen"}, code: httperror.CodeUnauthorized},
		{name: "subscribe first", msg: tickerSub("a", "BTC"), code: httperror.CodeUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hs := newHarness(t, testConfig())
			ws := hs.dial(t, "")
			send(t, ws, tt.msg)
			m := next(t, ws)
			assert.Equal(t, typeError, m.Type)
			assert.Equal(t, "a", m.ID)
			assert.Equal(t, tt.code, m.Code)
			assert.Equal(t, websocket.StatusPolicyViolation, closeStatus(t, ws))
		})
	}

	t.Run("times out", func(t *testing.T) {
		cfg := testConfig()
		cfg.AuthTimeout = 100 * time.Millisecond
		hs := newHarness(t, cfg)
		ws := hs.dial(t, "")
		m := next(t, ws)
		assert.Equal(t, typeError, m.Type)
		assert.Equal(t, CodeAuthTimeout, m.Code)
		assert.Equal(t, websocket.StatusPolicyViolation, closeStatus(t, ws))
		assert.Eventually(t, func() bool { return hs.connections() == 0 }, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("header refused", func(t *testing.T) {
		hs := newHarness(t, testConfig())
		_, err := hs.tryDial(t, "stolen")
		require.ErrorContains(t, err, "status 401")
	})
}

// TestForbiddenChannel checks account channels need trading:read and an account the caller owns.
func TestForbiddenChannel(t *testing.T) {
	hs := newHarness(t, testConfig())
	tests := []struct {
		name    string
		token   string
		account string
		code    string
	}{
		{name: "market key on an account channel", token: "market-key", account: "0xabc", code: "insufficient_scope"},
		{name: "someone else's account", token: "trader-key", account: "0xother", code: httperror.CodeForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := hs.dial(t, tt.token)
			send(t, ws, ClientMessage{Op: opSubscribe, ID: "1", Channel: ChannelOrders, Venue: "fake", Account: tt.account})
			m := next(t, ws)
			assert.Equal(t, typeError, m.Type)
			assert.Equal(t, "1", m.ID)
			assert.Equal(t, tt.code, m.Code)
		})
	}

	t.Run("own account", func(t *testing.T) {
		ws := hs.dial(t, "trader-key")
		send(t, ws, ClientMessage{Op: opSubscribe, ID: "1", Channel: ChannelOrders, Venue: "fake", Account: "0xabc"})
		assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))
		m := next(t, ws)
		assert.Equal(t, ChannelOrders, m.Type)
		assert.Equal(t, "0xabc", m.Account)
		assert.Empty(t, m.Symbol)
		var orders []venue.Order
		require.NoError(t, json.Unmarshal(m.Data, &orders))
		require.Len(t, orders, 1)
		assert.Equal(t, "o-0xabc", orders[0].OrderID)
	})
}

// TestLimits checks the per-connection subscription cap and the per-caller connection cap.
func TestLimits(t *testing.T) {
	cfg := testConfig()
	cfg.MaxSubscriptions = 2
	cfg.MaxConnsPerPrincipal = 1
	hs := newHarness(t, cfg)
	ws := hs.dial(t, "market-key")
	for i, sym := range []string{"BTC", "ETH"} {
		id := strconv.Itoa(i)
		send(t, ws, tickerSub(id, sym))
		assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: id}, next(t, ws))
		next(t, ws)
	}

	send(t, ws, tickerSub("3", "SOL"))
	m := next(t, ws)
	assert.Equal(t, typeError, m.Type)
	assert.Equal(t, CodeTooManySubscriptions, m.Code)

	send(t, ws, tickerSub("4", "BTC"))
	assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "4"}, next(t, ws), "subscribing again to an open subscription is not a new one")

	_, err := hs.tryDial(t, "market-key")
	require.ErrorContains(t, err, "status 429")

	late := hs.dial(t, "")
	send(t, late, ClientMessage{Op: opAuth, ID: "x", Token: "market-key"})
	m = next(t, late)
	assert.Equal(t, CodeTooManyConnections, m.Code)
	assert.Equal(t, websocket.StatusTryAgainLater, closeStatus(t, late))
}

// TestSlowConsumer checks a client that stops reading is disconnected instead of buffered without bound.
func TestSlowConsumer(t *testing.T) {
	cfg := testConfig()
	cfg.OrderBookInterval = time.Millisecond
	cfg.SendBuffer = 2
	cfg.PingInterval = time.Minute
	cfg.WriteTimeout = time.Minute
	hs := newHarness(t, cfg)
	levels := make([]venue.Level, 2000)
	for i := range levels {
		levels[i] = venue.Level{Price: strconv.Itoa(100000 + i), Size: "1.000000"}
	}
	hs.venue.bookSides = levels

	ws := hs.dial(t, "market-key")
	send(t, ws, ClientMessage{Op: opSubscribe, ID: "1", Channel: ChannelOrderBook, Venue: "fake", Symbol: "BTC"})

	assert.Eventually(t, func() bool { return hs.connections() == 0 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, 1, hs.logs.FilterMessage("slow consumer disconnected").Len())
	assert.Eventually(t, func() bool { return hs.pollers() == 0 }, 2*time.Second, 5*time.Millisecond)
	closeStatus(t, ws)
}

// TestClose checks closing the hub tells clients the server is going away, refuses new ones and stops every poller.
func TestClose(t *testing.T) {
	hs := newHarness(t, testConfig())
	ws := hs.dial(t, "market-key")
	send(t, ws, tickerSub("1", "BTC"))
	assert.Equal(t, ServerMessage{Type: typeSubscribed, ID: "1"}, next(t, ws))

	var wg sync.WaitGroup
	var status websocket.StatusCode
	wg.Go(func() { status = closeStatus(t, ws) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, hs.hub.Close(ctx))
	wg.Wait()
	assert.Equal(t, websocket.StatusGoingAway, status)
	assert.Zero(t, hs.pollers())

	_, err := hs.tryDial(t, "market-key")
	require.ErrorContains(t, err, "status 503")
}

// TestConfigValidate checks every setting must be positive.
func TestConfigValidate(t *testing.T) {
	require.NoError(t, testConfig().Validate())
	cfg := testConfig()
	cfg.MaxSubscriptions = 0
	cfg.PingInterval = -time.Second
	err := cfg.Validate()
	require.ErrorContains(t, err, "STREAM_MAX_SUBSCRIPTIONS")
	assert.ErrorContains(t, err, "STREAM_PING_INTERVAL")
}
