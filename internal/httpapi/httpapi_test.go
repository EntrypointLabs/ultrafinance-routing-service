package httpapi_test

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/config"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/httpapi"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/keyauth"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/spend"
	"github.com/EntrypointLabs/ultrafinance-routing-service/internal/testdb"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/vendoring"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/wallet"
)

// Test names for the token audience, the user issuer and the trusted and untrusted services.
const (
	testAudience   = "ultrafinance-routing-service"
	userIssuer     = "https://auth.example"
	trustedService = "trusted-svc"
	untrustedSvc   = "untrusted-svc"
)

// TestMain puts the web framework in test mode before running the tests.
func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	m.Run()
}

// authFixture holds token signers for test users and services, plus the verifier that checks them.
type authFixture struct {
	users     *auth.Signer
	otherAud  *auth.Signer
	trusted   *auth.Signer
	untrusted *auth.Signer
	verifier  *auth.Verifier
}

// newSeed returns a random signing key seed encoded as base64.
func newSeed(t *testing.T) string {
	t.Helper()
	seed := make([]byte, 32)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(seed)
}

// serveJWKS starts a test server that publishes the signer's public keys and returns its URL.
func serveJWKS(t *testing.T, s *auth.Signer) string {
	t.Helper()
	srv := httptest.NewServer(s.JWKSHandler())
	t.Cleanup(srv.Close)
	return srv.URL + auth.JWKSPath
}

// newAuthFixture creates test signers, publishes their keys and builds a verifier that trusts them.
func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	userSeed := newSeed(t)
	users, err := auth.NewSigner("auth", userSeed, "user-1", auth.WithUserTokens(userIssuer, time.Hour, testAudience))
	require.NoError(t, err)
	otherAud, err := auth.NewSigner("auth", userSeed, "user-1", auth.WithUserTokens(userIssuer, time.Hour, "some-other-service"))
	require.NoError(t, err)
	trusted, err := auth.NewSigner(trustedService, newSeed(t), "trusted-1")
	require.NoError(t, err)
	untrusted, err := auth.NewSigner(untrustedSvc, newSeed(t), "untrusted-1")
	require.NoError(t, err)

	cfg := config.Auth{
		Audience:    testAudience,
		UserIssuer:  userIssuer,
		UserJWKSURL: serveJWKS(t, users),
		ServiceIssuers: map[string]string{
			trustedService: serveJWKS(t, trusted),
			untrustedSvc:   serveJWKS(t, untrusted),
		},
		TrustedServiceIssuers: []string{trustedService},
	}
	require.NoError(t, cfg.Validate())
	fetcher, err := auth.NewJWKSFetcher(cfg.Issuers()...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fetcher.Close()) })
	require.NoError(t, fetcher.FetchOnStartup(context.Background()))
	return &authFixture{
		users:     users,
		otherAud:  otherAud,
		trusted:   trusted,
		untrusted: untrusted,
		verifier:  auth.NewVerifier(fetcher, auth.WithClockSkew(time.Second)),
	}
}

// userToken creates a login token for a user who owns the given wallets.
func (f *authFixture) userToken(t *testing.T, subject string, wallets ...string) string {
	t.Helper()
	tok, err := f.users.UserToken(subject, wallets)
	require.NoError(t, err)
	return tok
}

// serviceToken creates a login token for a backend service.
func serviceToken(t *testing.T, s *auth.Signer) string {
	t.Helper()
	tok, err := s.ServiceToken(testAudience)
	require.NoError(t, err)
	return tok
}

// serverOpts holds optional settings for a test server; wrap, when set, serves its venue in place of the fake one, and clients replaces both.
type serverOpts struct {
	clients map[venue.Name]venue.Client
	keys    *keyauth.Authenticator
	cfg     httpapi.Config
	store   middleware.IdempotencyStore
	rates   middleware.RateLimitStore
	log     *zap.Logger
	rps     float64
	burst   int
	wrap    func(*fakeClient) venue.Client
}

// testServer is a running test API server with its login fixture and default token.
type testServer struct {
	*httptest.Server
	auth  *authFixture
	token string
}

// newServer starts a test API server with default settings.
func newServer(t *testing.T, fc *fakeClient) *testServer {
	t.Helper()
	return newServerWith(t, fc, serverOpts{})
}

// newServerWith starts a test API server backed by the fake venue, filling in any missing settings.
func newServerWith(t *testing.T, fc *fakeClient, o serverOpts) *testServer {
	t.Helper()
	o.log = cmp.Or(o.log, zap.NewNop())
	engine, err := httpapi.NewEngine(o.log, httpapi.EngineConfig{GzipThreshold: middleware.DefaultGzipThreshold})
	require.NoError(t, err)
	if o.store == nil {
		o.store = middleware.NewMemoryIdempotencyStore(1000)
	}
	o.cfg.RequestTimeout = cmp.Or(o.cfg.RequestTimeout, time.Minute)
	o.cfg.WriteTimeout = cmp.Or(o.cfg.WriteTimeout, time.Minute)
	o.cfg.DefaultDepth = cmp.Or(o.cfg.DefaultDepth, 20)
	o.cfg.MaxDepth = cmp.Or(o.cfg.MaxDepth, 500)
	o.cfg.DefaultLimit = cmp.Or(o.cfg.DefaultLimit, 100)
	o.cfg.MaxLimit = cmp.Or(o.cfg.MaxLimit, 1000)
	o.cfg.MaxBodyBytes = cmp.Or(o.cfg.MaxBodyBytes, 1<<20)
	o.cfg.CandleLookback = cmp.Or(o.cfg.CandleLookback, 24*time.Hour)
	fx := newAuthFixture(t)
	guards := httpapi.NewGuards(fx.verifier, httpapi.GuardConfig{
		Keys:             o.keys,
		Audience:         testAudience,
		RateLimitRPS:     cmp.Or(o.rps, 1000),
		RateLimitBurst:   cmp.Or(o.burst, 1000),
		IdempotencyTTL:   time.Hour,
		IdempotencyStore: o.store,
		RateLimitStore:   o.rates,
	})
	o.cfg.RouteTimeout = cmp.Or(o.cfg.RouteTimeout, 5*time.Second)
	o.cfg.MaxBookAge = cmp.Or(o.cfg.MaxBookAge, 15*time.Second)
	if o.clients == nil {
		var vc venue.Client = fc
		if o.wrap != nil {
			vc = o.wrap(fc)
		}
		o.clients = map[venue.Name]venue.Client{fc.name: vc}
	}
	httpapi.New(o.clients, o.log, o.cfg).Register(engine, guards)
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	return &testServer{Server: srv, auth: fx, token: fx.userToken(t, "user-a", "acct1", "a")}
}

// do sends a request as the default test user and returns the response and body.
func do(t *testing.T, srv *testServer, method, path, key, body string) (*http.Response, string) {
	t.Helper()
	return doAs(t, srv, srv.token, method, path, key, body)
}

// doAs sends a request with the given token and returns the response and body.
func doAs(t *testing.T, srv *testServer, token, method, path, key, body string) (*http.Response, string) {
	t.Helper()
	return doCtx(t, context.Background(), srv, token, method, path, key, body)
}

// doCtx sends a request with the given context and token and returns the response and body.
func doCtx(t *testing.T, ctx context.Context, srv *testServer, token, method, path, key, body string) (*http.Response, string) {
	t.Helper()
	req := newRequest(t, ctx, srv, token, method, path, key, body)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(b)
}

// newRequest builds a request with an optional request key and login token.
func newRequest(t *testing.T, ctx context.Context, srv *testServer, token, method, path, key, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	if key != "" {
		req.Header.Set(middleware.IdempotencyKeyHeader, key)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

// fakeClient is a stand-in venue that records what it was asked and returns preset answers.
type fakeClient struct {
	name       venue.Name
	err        error
	markets    []venue.Market
	gotSymbol  string
	gotDepth   int
	placed     atomic.Int32
	release    chan struct{}
	status     string
	cancelled  []venue.OrderResult
	accounts   atomic.Int32
	collateral atomic.Int32

	priced   atomic.Int32
	swap     bool
	spendErr error

	kind        venue.MarketKind
	maxLeverage string
	assetClass  string
	marketReads atomic.Int32

	mu          sync.Mutex
	gotClientID string
	placeCtxErr error
	hasDeadline bool
}

// placeSeen returns the order ID, deadline flag and context error seen by the last placed order.
func (f *fakeClient) placeSeen() (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotClientID, f.hasDeadline, f.placeCtxErr
}

// Name returns the fake venue's name.
func (f *fakeClient) Name() venue.Name { return f.name }

// Markets returns the preset markets, or a single default market.
func (f *fakeClient) Markets(context.Context) ([]venue.Market, error) {
	if f.markets != nil {
		return f.markets, f.err
	}
	return []venue.Market{{Venue: f.name, Symbol: "BTC-USD"}}, f.err
}

// Market counts the read, records the symbol asked for and returns a market with that symbol and the preset kind, highest leverage and venue asset class.
func (f *fakeClient) Market(_ context.Context, s string) (venue.Market, error) {
	f.marketReads.Add(1)
	f.gotSymbol = s
	m := venue.Market{Venue: f.name, Symbol: s, Kind: f.kind, MaxLeverage: f.maxLeverage}
	if f.assetClass != "" {
		m.Extra = map[string]string{venue.ExtraAssetClass: f.assetClass}
	}
	return m, f.err
}

// OrderBook records the symbol and depth asked for and returns a one-level book.
func (f *fakeClient) OrderBook(_ context.Context, s string, d int) (venue.OrderBook, error) {
	f.gotSymbol, f.gotDepth = s, d
	return venue.OrderBook{Venue: f.name, Symbol: s, Bids: []venue.Level{{Price: "1.5", Size: "2"}}}, f.err
}

// Trades returns no trades and the preset error.
func (f *fakeClient) Trades(context.Context, string, int) ([]venue.Trade, error) { return nil, f.err }

// Candles returns three hourly candles newest first, or the preset error.
func (f *fakeClient) Candles(context.Context, venue.CandleRequest) ([]venue.Candle, error) {
	if f.err != nil {
		return nil, f.err
	}
	at := time.Unix(1700000000, 0).UTC()
	return []venue.Candle{{Start: at.Add(2 * time.Hour)}, {Start: at.Add(time.Hour)}, {Start: at}}, nil
}

// Ticker returns a ticker for the given symbol.
func (f *fakeClient) Ticker(_ context.Context, s string) (venue.Ticker, error) {
	return venue.Ticker{Symbol: s}, f.err
}

// AccountState counts the call and returns an empty state for the account.
func (f *fakeClient) AccountState(_ context.Context, a string) (venue.AccountState, error) {
	f.accounts.Add(1)
	return venue.AccountState{Account: a}, f.err
}

// OpenOrders counts the call and returns no orders.
func (f *fakeClient) OpenOrders(context.Context, string) ([]venue.Order, error) {
	f.accounts.Add(1)
	return nil, f.err
}

// OrderHistory counts the call and returns no orders.
func (f *fakeClient) OrderHistory(context.Context, string, int) ([]venue.Order, error) {
	f.accounts.Add(1)
	return nil, f.err
}

// Fills counts the call and returns no fills.
func (f *fakeClient) Fills(context.Context, string, int) ([]venue.Fill, error) {
	f.accounts.Add(1)
	return nil, f.err
}

// Quote counts the call and returns a quote for the order's symbol.
func (f *fakeClient) Quote(_ context.Context, r venue.PlaceOrderRequest) (venue.Quote, error) {
	f.accounts.Add(1)
	return venue.Quote{Symbol: r.Symbol}, f.err
}

// SpendUSD counts the call and prices the order like a swap venue when swap is set, else at its size times its price, and a reduce-only order at nothing.
func (f *fakeClient) SpendUSD(_ context.Context, r venue.PlaceOrderRequest) (string, error) {
	f.priced.Add(1)
	if f.spendErr != nil {
		return "", f.spendErr
	}
	if r.ReduceOnly {
		return "0", nil
	}
	if f.swap || r.Price == "" {
		return venue.SwapSpend(r), nil
	}
	size, _ := new(big.Rat).SetString(r.Size)
	price, _ := new(big.Rat).SetString(r.Price)
	return size.Mul(size, price).FloatString(8), nil
}

// PlaceOrder counts the order, waits to be released if asked, records what it saw and returns a result.
func (f *fakeClient) PlaceOrder(ctx context.Context, r venue.PlaceOrderRequest) (venue.OrderResult, error) {
	f.accounts.Add(1)
	n := f.placed.Add(1)
	if f.release != nil {
		<-f.release
	}
	_, deadline := ctx.Deadline()
	f.mu.Lock()
	f.gotClientID, f.placeCtxErr, f.hasDeadline = r.ClientID, ctx.Err(), deadline
	f.mu.Unlock()
	status := venue.StatusOpen
	if f.status != "" {
		status = f.status
	}
	return venue.OrderResult{Venue: f.name, Symbol: r.Symbol, OrderID: string(rune('0' + n)), ClientID: r.ClientID, Status: status}, f.err
}

// CancelOrder counts the call and returns a cancelled result.
func (f *fakeClient) CancelOrder(_ context.Context, r venue.CancelOrderRequest) (venue.OrderResult, error) {
	f.accounts.Add(1)
	return venue.OrderResult{OrderID: r.OrderID, Status: "cancelled"}, f.err
}

// CancelAll counts the call and returns the preset cancelled orders.
func (f *fakeClient) CancelAll(context.Context, string, string) ([]venue.OrderResult, error) {
	f.accounts.Add(1)
	return f.cancelled, f.err
}

// Register counts the call and answers as if the trader account was created.
func (f *fakeClient) Register(_ context.Context, a string) (venue.OrderResult, error) {
	f.collateral.Add(1)
	return venue.OrderResult{Venue: f.name, Status: "submitted", TxID: "reg-" + a}, f.err
}

// Deposit counts the call and answers as if the deposit was sent.
func (f *fakeClient) Deposit(_ context.Context, a, amount string) (venue.OrderResult, error) {
	f.collateral.Add(1)
	return venue.OrderResult{Venue: f.name, Symbol: "USDC", Status: "submitted", TxID: "dep-" + a + "-" + amount}, f.err
}

// Withdraw counts the call and answers as if the withdrawal was sent.
func (f *fakeClient) Withdraw(_ context.Context, a, amount string) (venue.OrderResult, error) {
	f.collateral.Add(1)
	return venue.OrderResult{Venue: f.name, Symbol: "USDC", Status: "submitted", TxID: "wd-" + a + "-" + amount}, f.err
}

// TestCollateralRoutes checks register, deposit and withdraw need a key, are authorized per account, validate and replay.
func TestCollateralRoutes(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServer(t, fc)
	for _, path := range []string{"/v1/phoenix/accounts/acct1/deposit", "/v1/phoenix/accounts/acct1/withdraw", "/v1/phoenix/accounts/acct1/register"} {
		body := `{"amount":"12.5"}`
		if strings.HasSuffix(path, "register") {
			body = ""
		}
		before := fc.collateral.Load()
		resp, _ := do(t, srv, http.MethodPost, path, "", body)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, path)

		resp, first := do(t, srv, http.MethodPost, path, "k-"+path, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.Contains(t, first, "submitted")
		resp, again := do(t, srv, http.MethodPost, path, "k-"+path, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, path)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader), path)
		assert.Equal(t, first, again)
		assert.Equal(t, before+1, fc.collateral.Load(), path)

		other := strings.Replace(path, "acct1", "someone-else", 1)
		resp, _ = do(t, srv, http.MethodPost, other, "k-other-"+path, body)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, path)
	}
	for _, body := range []string{`{"amount":"0"}`, `{"amount":"-1"}`, `{"amount":"abc"}`, `{}`, `{"amount":"1","extra":1}`} {
		before := fc.collateral.Load()
		resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/accounts/acct1/deposit", "k-bad-"+body, body)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
		assert.Equal(t, before, fc.collateral.Load(), body)
	}
}

// orderBody is a valid limit order used across the tests.
const orderBody = `{"account":"acct1","symbol":"BTC-USD","side":"buy","type":"limit","size":"0.5","price":"100.25"}`

// TestReadRoutes checks the read routes, path decoding and bad input handling.
func TestReadRoutes(t *testing.T) {
	fc := &fakeClient{name: venue.Hyperliquid}
	srv := newServer(t, fc)

	resp, body := do(t, srv, http.MethodGet, "/healthz", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"status":"ok"`)

	resp, body = do(t, srv, http.MethodGet, "/v1/venues", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "hyperliquid")

	resp, _ = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/xyz%3ATSLA", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "xyz:TSLA", fc.gotSymbol)

	resp, _ = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/a%2Fb", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "a/b", fc.gotSymbol)

	resp, _ = do(t, srv, http.MethodGet, "/v1/venues/", "", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodPut, "/v1/hyperliquid/markets", "", "")
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)

	resp, body = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/BTC-USD/orderbook?depth=5", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 5, fc.gotDepth)
	assert.Contains(t, body, `"price":"1.5"`)

	resp, _ = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/BTC/orderbook?depth=abc", "", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/BTC/candles", "", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/BTC/candles?interval=1m&from=1700000000&to=1700003600", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	resp, body = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/BTC/candles?interval=1h&limit=2", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	var candles []venue.Candle
	require.NoError(t, json.Unmarshal([]byte(body), &candles))
	require.Len(t, candles, 2)
	assert.True(t, candles[0].Start.Before(candles[1].Start))
	assert.Equal(t, time.Unix(1700000000, 0).Add(2*time.Hour).UTC(), candles[1].Start)

	resp, _ = do(t, srv, http.MethodGet, "/v1/hyperliquid/markets/BTC/candles?interval=1h&limit=0", "", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodGet, "/v1/nope/markets", "", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

// decodeError reads an error reply body into a struct.
func decodeError(t *testing.T, body string) httperror.Response {
	t.Helper()
	var got httperror.Response
	require.NoError(t, json.Unmarshal([]byte(body), &got), body)
	return got
}

// testErrorMapping checks that each venue error becomes the right status and error code.
func testErrorMapping(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{name: "not found", err: venue.ErrNotFound, status: http.StatusNotFound, code: httperror.CodeNotFound},
		{name: "invalid order", err: venue.ErrInvalidOrder, status: http.StatusBadRequest, code: httperror.CodeBadRequest},
		{name: "unsupported", err: venue.ErrUnsupported, status: http.StatusNotImplemented, code: httpapi.CodeUnsupported},
		{name: "venue not configured", err: venue.ErrNotConfigured, status: http.StatusServiceUnavailable, code: httpapi.CodeNotConfigured},
		{name: "signer not configured", err: fmt.Errorf("x: %w", signer.ErrNotConfigured), status: http.StatusServiceUnavailable, code: httpapi.CodeNotConfigured},
		{name: "upstream", err: fmt.Errorf("x: %w", venue.ErrUpstream), status: http.StatusBadGateway, code: httpapi.CodeUpstream},
		{name: "venue rate limit", err: venue.NewAPIError(venue.Jupiter, http.StatusTooManyRequests, "", false), status: http.StatusTooManyRequests, code: middleware.CodeRateLimited},
		{name: "rejected", err: fmt.Errorf("x: %w", venue.ErrRejected), status: http.StatusUnprocessableEntity, code: httpapi.CodeRejected},
		{name: "unconfirmed", err: fmt.Errorf("x: %w", venue.ErrUnconfirmed), status: http.StatusAccepted, code: middleware.CodeOutcomeUnknown},
		{name: "unauthenticated", err: fmt.Errorf("x: %w", auth.ErrUnauthenticated), status: http.StatusUnauthorized, code: httperror.CodeUnauthorized},
		{name: "forbidden", err: fmt.Errorf("x: %w", auth.ErrForbidden), status: http.StatusForbidden, code: httperror.CodeForbidden},
		{name: "unknown", err: errors.New("boom"), status: http.StatusInternalServerError, code: httperror.CodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, &fakeClient{name: venue.World, err: tt.err})
			resp, body := do(t, srv, http.MethodGet, "/v1/world/markets/BTC/ticker", "", "")
			assert.Equal(t, tt.status, resp.StatusCode)
			got := decodeError(t, body)
			assert.Equal(t, tt.code, got.Error.Code)
			assert.NotEmpty(t, got.Error.Message)
			assert.Equal(t, resp.Header.Get(middleware.RequestIDHeader), got.RequestID)
			if tt.status == http.StatusTooManyRequests {
				assert.Equal(t, "5", resp.Header.Get("Retry-After"))
			}
		})
	}
}

// testPlainErrorMessages checks that client error messages drop the "venue: " and "auth: " package prefixes wherever they appear.
func testPlainErrorMessages(t *testing.T) {
	tests := []struct {
		name string
		err  error
		path string
		want string
	}{
		{name: "missing market", err: fmt.Errorf("%w: world market \"BTC\"", venue.ErrNotFound), path: "/v1/world/markets/BTC/ticker", want: `not found: world market "BTC"`},
		{name: "wrapped", err: fmt.Errorf("jupiter: size: %w: simulation failed", venue.ErrRejected), path: "/v1/world/markets/BTC/ticker", want: "jupiter: size: rejected by venue: simulation failed"},
		{name: "forbidden", err: auth.ErrForbidden, path: "/v1/world/markets/BTC/ticker", want: "forbidden"},
		{name: "unknown venue", err: nil, path: "/v1/nowhere/markets/BTC/ticker", want: "not found: unknown venue nowhere"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newServer(t, &fakeClient{name: venue.World, err: tt.err})
			_, body := do(t, srv, http.MethodGet, tt.path, "", "")
			assert.Equal(t, tt.want, decodeError(t, body).Error.Message)
		})
	}
}

// testWritesRequireKeyAndValidate checks that writes need a request key and valid input.
func testWritesRequireKeyAndValidate(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Phoenix})
	resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "", orderBody)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k-bad", `{"account":"a","symbol":"S","side":"buy","type":"limit","size":"1"}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodDelete, "/v1/phoenix/orders", "k-cancel", `{"account":"a","symbol":"S"}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, body := do(t, srv, http.MethodDelete, "/v1/phoenix/orders", "k-cancel2", `{"account":"a","symbol":"S","orderId":"9"}`)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "cancelled")

	resp, _ = do(t, srv, http.MethodDelete, "/v1/phoenix/accounts/a/orders?symbol=S", "k-all", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// testIdempotentMismatch checks that reusing a key with a different body is refused.
func testIdempotentMismatch(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Phoenix})
	resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", strings.Replace(orderBody, "0.5", "0.6", 1))
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
}

// testIdempotentConcurrent checks that a second request with the same key is refused while the first is running.
func testIdempotentConcurrent(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix, release: make(chan struct{})}
	srv := newServer(t, fc)
	var wg sync.WaitGroup
	var first *http.Response
	wg.Go(func() { first, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody) })
	require.Eventually(t, func() bool { return fc.placed.Load() == 1 }, time.Second, 5*time.Millisecond)
	resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Equal(t, httperror.CodeConflict, decodeError(t, body).Error.Code)
	close(fc.release)
	wg.Wait()
	assert.Equal(t, http.StatusOK, first.StatusCode)
	assert.EqualValues(t, 1, fc.placed.Load())
}

// testServerErrorsReleaseKey checks that a server error lets the same key be retried.
func testServerErrorsReleaseKey(t *testing.T) {
	for _, err := range []error{venue.ErrUpstream, venue.ErrUnsupported, signer.ErrNotConfigured, errors.New("boom")} {
		fc := &fakeClient{name: venue.Phoenix, err: err}
		srv := newServer(t, fc)
		resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		require.GreaterOrEqual(t, resp.StatusCode, http.StatusInternalServerError)
		fc.err = nil
		resp, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		assert.Equal(t, http.StatusOK, resp.StatusCode, err.Error())
		assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader))
		assert.EqualValues(t, 2, fc.placed.Load())
	}
}

// testUnconfirmedLocksKeyAsUnknown checks that an unknown order outcome is saved so retries do not resend it.
func testUnconfirmedLocksKeyAsUnknown(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix, err: fmt.Errorf("send via https://rpc.example/?api-key=SECRET: %w", venue.ErrUnconfirmed)}
	srv := newServer(t, fc)
	resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	require.Equal(t, http.StatusAccepted, resp.StatusCode)
	got := decodeError(t, body)
	assert.Equal(t, middleware.CodeOutcomeUnknown, got.Error.Code)
	assert.NotEmpty(t, got.Error.Message)
	assert.Equal(t, resp.Header.Get(middleware.RequestIDHeader), got.RequestID)
	assert.NotContains(t, body, "SECRET")

	fc.err = nil
	resp, body2 := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
	assert.Equal(t, body, body2)
	assert.EqualValues(t, 1, fc.placed.Load())
}

// testPendingResultIsCached checks that a pending order reply is saved and replayed.
func testPendingResultIsCached(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix, status: venue.StatusPending}
	srv := newServer(t, fc)
	resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"status":"pending"`)
	resp, body2 := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
	assert.Equal(t, body, body2)
	assert.EqualValues(t, 1, fc.placed.Load())
}

// testRejectedIsCached checks that a rejected order reply is saved and replayed.
func testRejectedIsCached(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix, err: fmt.Errorf("insufficient margin: %w", venue.ErrRejected)}
	srv := newServer(t, fc)
	resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Contains(t, body, "insufficient margin")
	fc.err = nil
	resp, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
	assert.EqualValues(t, 1, fc.placed.Load())
}

// testTransientRefusalCheckedAgain checks a refusal resting on state that can change is not stored, so the same key runs again and places the order once it clears, and that order is then replayed without a third run.
func testTransientRefusalCheckedAgain(t *testing.T) {
	for _, refused := range []venue.Refusal{
		{Status: http.StatusLocked, Code: "signing_paused", Message: "trading is paused for this business", Transient: true},
		{Status: http.StatusUnprocessableEntity, Code: "daily_turnover_exceeded", Message: "the order would pass the daily turnover", Transient: true},
		{Status: http.StatusUnprocessableEntity, Code: "builder_missing", Message: "no builder wallet is active", Transient: true},
		{Status: http.StatusUnprocessableEntity, Code: venue.CodeInsufficientFunds, Message: "the account does not hold enough to place this order", Transient: true},
	} {
		fc := &fakeClient{name: venue.Phoenix, err: fmt.Errorf("signing: %w", refused)}
		srv := newServer(t, fc)
		resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		require.Equal(t, refused.Status, resp.StatusCode, refused.Code)
		assert.Contains(t, body, `"code":"`+refused.Code+`"`)
		assert.Equal(t, "true", resp.Header.Get(httperror.TransientHeader), refused.Code)
		fc.err = nil
		resp, first := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, refused.Code)
		assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader), refused.Code)
		resp, again := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader), refused.Code)
		assert.Equal(t, first, again, refused.Code)
		assert.EqualValues(t, 2, fc.placed.Load(), refused.Code)
	}
}

// testRefusalKeepsItsCode checks a coded refusal reaches the caller with its own status, code and message, a 503 included, and never the generic rejected text.
func testRefusalKeepsItsCode(t *testing.T) {
	for _, want := range []venue.Refusal{
		{Status: http.StatusUnprocessableEntity, Code: "builder_missing", Message: "no builder wallet is active"},
		{Status: http.StatusLocked, Code: "signing_paused", Message: "trading is paused for this business"},
		{Status: http.StatusUnprocessableEntity, Code: venue.CodeInsufficientFunds, Message: "the account does not hold enough to place this order"},
		{Status: http.StatusServiceUnavailable, Code: httpapi.CodeNotConfigured, Message: "the platform wallets for this chain are not set up"},
	} {
		srv := newServer(t, &fakeClient{name: venue.Phoenix, err: fmt.Errorf("signing: %w", want)})
		resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k-"+want.Code, orderBody)
		require.Equal(t, want.Status, resp.StatusCode, want.Code)
		assert.Contains(t, body, `"code":"`+want.Code+`"`)
		assert.Contains(t, body, `"message":"`+want.Message+`"`)
		assert.NotContains(t, body, "rejected by venue")
	}
}

// testServerErrorRedacted checks that server error details are logged but hidden from the caller.
func testServerErrorRedacted(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	secret := "https://rpc.example/?api-key=SECRET"
	fc := &fakeClient{name: venue.World, err: fmt.Errorf("rpc %s returned <html>: %w", secret, venue.ErrUpstream)}
	srv := newServerWith(t, fc, serverOpts{log: zap.New(core)})
	for _, call := range []struct{ name, method, path, key, body string }{
		{"read", http.MethodGet, "/v1/world/markets/BTC/ticker", "", ""},
		{"write", http.MethodPost, "/v1/world/orders", "k1", orderBody},
	} {
		t.Run(call.name, func(t *testing.T) {
			resp, body := do(t, srv, call.method, call.path, call.key, call.body)
			require.Equal(t, http.StatusBadGateway, resp.StatusCode)
			assert.NotContains(t, body, "SECRET")
			assert.NotContains(t, body, "html")
			got := decodeError(t, body)
			assert.Equal(t, http.StatusText(http.StatusBadGateway), got.Error.Message)
			assert.Equal(t, httpapi.CodeUpstream, got.Error.Code)
			rid := resp.Header.Get(middleware.RequestIDHeader)
			require.NotEmpty(t, rid)
			assert.Equal(t, rid, got.RequestID)
			failed := logs.FilterMessage("request failed").FilterField(logger.RequestIDField(rid)).All()
			require.Len(t, failed, 1)
			assert.Contains(t, failed[0].ContextMap()["error"], "SECRET")
		})
	}
}

// testValidationFailureNotStored checks that a bad request does not use up its request key.
func testValidationFailureNotStored(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServer(t, fc)
	bad := strings.Replace(orderBody, `"0.5"`, `"1e5"`, 1)
	resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", bad)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader))
}

// testStoreFullRejects checks that new writes are refused when the request key store is full.
func testStoreFullRejects(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServerWith(t, fc, serverOpts{store: middleware.NewMemoryIdempotencyStore(1)})
	resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k2", orderBody)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, http.StatusText(http.StatusServiceUnavailable), decodeError(t, body).Error.Message)
	resp, _ = do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
	assert.EqualValues(t, 1, fc.placed.Load())
}

// testQuoteNeedsNoKey checks that quotes work without a request key and are never replayed.
func testQuoteNeedsNoKey(t *testing.T) {
	srv := newServerWith(t, &fakeClient{name: venue.Phoenix}, serverOpts{store: middleware.NewMemoryIdempotencyStore(1)})
	for range 3 {
		resp, body := do(t, srv, http.MethodPost, "/v1/phoenix/quote", "", orderBody)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body, "BTC-USD")
		assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader))
	}
}

// testDeterministicClientID checks that the order ID comes from the request key unless one is given.
func testDeterministicClientID(t *testing.T) {
	fc := &fakeClient{name: venue.Hyperliquid}
	srv := newServer(t, fc)
	resp, body := do(t, srv, http.MethodPost, "/v1/hyperliquid/orders", "abc", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sum := sha256.Sum256([]byte("abc"))
	want := "0x" + hex.EncodeToString(sum[:16])
	got, _, _ := fc.placeSeen()
	assert.Equal(t, want, got)
	assert.Equal(t, want, httpapi.ClientIDFromKey("abc"))
	assert.Len(t, got, 34)
	assert.Contains(t, body, want)

	explicit := strings.Replace(orderBody, `"price"`, `"clientId":"0x0000000000000000000000000000abcd","price"`, 1)
	resp, _ = do(t, srv, http.MethodPost, "/v1/hyperliquid/orders", "def", explicit)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	got, _, _ = fc.placeSeen()
	assert.Equal(t, "0x0000000000000000000000000000abcd", got)
}

// testWritesExemptFromRequestTimeout checks that writes use their own longer time limit.
func testWritesExemptFromRequestTimeout(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix, release: make(chan struct{})}
	srv := newServerWith(t, fc, serverOpts{cfg: httpapi.Config{RequestTimeout: 10 * time.Millisecond, WriteTimeout: time.Minute}})
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(fc.release)
	}()
	resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	_, deadline, ctxErr := fc.placeSeen()
	assert.NoError(t, ctxErr)
	assert.True(t, deadline)

	resp, _ = do(t, srv, http.MethodGet, "/v1/phoenix/markets/BTC/ticker", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// testWriteSurvivesClientDisconnect checks that an order finishes even if the caller hangs up.
func testWriteSurvivesClientDisconnect(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix, release: make(chan struct{})}
	srv := newServer(t, fc)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	req := newRequest(t, ctx, srv, srv.token, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	require.Eventually(t, func() bool { return fc.placed.Load() == 1 }, time.Second, 5*time.Millisecond)
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
	time.Sleep(20 * time.Millisecond)
	close(fc.release)
	require.Eventually(t, func() bool {
		resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		return resp.StatusCode == http.StatusOK
	}, time.Second, 10*time.Millisecond)
	_, _, ctxErr := fc.placeSeen()
	assert.NoError(t, ctxErr)
	assert.EqualValues(t, 1, fc.placed.Load())
}

// testCancelAllPartial checks the reply when only some cancels succeed.
func testCancelAllPartial(t *testing.T) {
	fc := &fakeClient{
		name: venue.Hyperliquid,
		cancelled: []venue.OrderResult{
			{Venue: venue.Hyperliquid, Symbol: "BTC", OrderID: "1", Status: venue.StatusCancelled},
			{Venue: venue.Hyperliquid, Symbol: "ETH", OrderID: "2", Status: venue.StatusRejected},
		},
		err: errors.Join(
			fmt.Errorf("oid 2: already filled: %w", venue.ErrRejected),
			fmt.Errorf("rpc https://x/?key=SECRET: %w", venue.ErrUpstream),
		),
	}
	srv := newServer(t, fc)
	resp, body := do(t, srv, http.MethodDelete, "/v1/hyperliquid/accounts/a/orders", "k1", "")
	require.Equal(t, http.StatusMultiStatus, resp.StatusCode)
	assert.NotContains(t, body, "SECRET")
	var got httpapi.PartialResponse
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Len(t, got.Results, 2)
	require.Len(t, got.Errors, 2)
	assert.Equal(t, http.StatusUnprocessableEntity, got.Errors[0].Status)
	assert.Equal(t, httpapi.CodeRejected, got.Errors[0].Error.Code)
	assert.Contains(t, got.Errors[0].Error.Message, "already filled")
	assert.Equal(t, httpapi.LegError{Status: http.StatusBadGateway, Error: httperror.Body{Code: httpapi.CodeUpstream, Message: http.StatusText(http.StatusBadGateway)}}, got.Errors[1])
	assert.Equal(t, resp.Header.Get(middleware.RequestIDHeader), got.RequestID)

	fc.cancelled = nil
	resp, _ = do(t, srv, http.MethodDelete, "/v1/hyperliquid/accounts/a/orders", "k2", "")
	assert.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
}

// testDecimalValidation checks which number formats are accepted for order sizes.
func testDecimalValidation(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Phoenix})
	cases := map[string]int{
		"0.5":                    http.StatusOK,
		"12345678901234567890":   http.StatusOK,
		"1.123456789012345678":   http.StatusOK,
		"123456789012345678901":  http.StatusBadRequest,
		"1.1234567890123456789":  http.StatusBadRequest,
		"1e5":                    http.StatusBadRequest,
		"1/2":                    http.StatusBadRequest,
		"-1":                     http.StatusBadRequest,
		"+1":                     http.StatusBadRequest,
		".5":                     http.StatusBadRequest,
		"5.":                     http.StatusBadRequest,
		"0":                      http.StatusBadRequest,
		"0.000":                  http.StatusBadRequest,
		" 1":                     http.StatusBadRequest,
		strings.Repeat("9", 500): http.StatusBadRequest,
	}
	for size, want := range cases {
		body := strings.Replace(orderBody, `"0.5"`, strconv.Quote(size), 1)
		resp, _ := do(t, srv, http.MethodPost, "/v1/phoenix/quote", "", body)
		assert.Equal(t, want, resp.StatusCode, size)
	}
}

// call describes one API request used in a table of tests.
type call struct {
	name, method, path, key, body string
}

// accountCalls lists every route that acts on the given account.
func accountCalls(account string) []call {
	order := `{"account":"` + account + `","symbol":"BTC-USD","side":"buy","type":"limit","size":"0.5","price":"100.25"}`
	cancel := `{"account":"` + account + `","symbol":"BTC-USD","orderId":"9"}`
	return []call{
		{"account state", http.MethodGet, "/v1/phoenix/accounts/" + account, "", ""},
		{"open orders", http.MethodGet, "/v1/phoenix/accounts/" + account + "/orders", "", ""},
		{"order history", http.MethodGet, "/v1/phoenix/accounts/" + account + "/orders/history", "", ""},
		{"fills", http.MethodGet, "/v1/phoenix/accounts/" + account + "/fills", "", ""},
		{"quote", http.MethodPost, "/v1/phoenix/quote", "", order},
		{"place order", http.MethodPost, "/v1/phoenix/orders", "place-" + account, order},
		{"cancel order", http.MethodDelete, "/v1/phoenix/orders", "cancel-" + account, cancel},
		{"cancel all", http.MethodDelete, "/v1/phoenix/accounts/" + account + "/orders", "all-" + account, ""},
	}
}

// testAuthentication checks that requests without a valid token are refused and never reach the venue.
func testAuthentication(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServer(t, fc)
	wrongAudience, err := srv.auth.otherAud.UserToken("user-a", []string{"acct1"})
	require.NoError(t, err)
	tests := []struct {
		name  string
		token string
	}{
		{name: "no token", token: ""},
		{name: "wrong audience", token: wrongAudience},
		{name: "garbage token", token: "not.a.jwt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, c := range append(accountCalls("acct1"), call{"markets", http.MethodGet, "/v1/phoenix/markets", "", ""}, call{"venues", http.MethodGet, "/v1/venues", "", ""}) {
				resp, _ := doAs(t, srv, tt.token, c.method, c.path, c.key, c.body)
				assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, c.name)
			}
		})
	}
	assert.Zero(t, fc.accounts.Load())
}

// testHealthzNeedsNoToken checks that the health check works without logging in.
func testHealthzNeedsNoToken(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Phoenix})
	resp, body := doAs(t, srv, "", http.MethodGet, "/healthz", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"status":"ok"`)
}

// degradedRates is a rate limit store answering from its fallback, as the counter store does while Redis is down.
type degradedRates struct {
	middleware.RateLimitStore
}

// Degraded reports that the business Redis is down.
func (degradedRates) Degraded() bool {
	return true
}

// brokenRates is a rate limit store whose Redis and Postgres are both unreachable.
type brokenRates struct{}

// Take always fails.
func (brokenRates) Take(context.Context, string, float64, int) (time.Duration, error) {
	return 0, errors.New("redis and postgres down")
}

// testHealthzDegradedAndClosed checks the health check reads degraded while the business Redis is down, and that a
// rate limit store that cannot answer refuses requests with 503 instead of letting them through.
func testHealthzDegradedAndClosed(t *testing.T) {
	srv := newServerWith(t, &fakeClient{name: venue.Phoenix}, serverOpts{rates: degradedRates{middleware.NewMemoryRateLimitStore(10, time.Minute)}})
	resp, body := doAs(t, srv, "", http.MethodGet, "/healthz", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"status":"degraded"`)

	srv = newServerWith(t, &fakeClient{name: venue.Phoenix}, serverOpts{rates: brokenRates{}})
	resp, _ = doAs(t, srv, "", http.MethodGet, "/healthz", "", "")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodGet, "/v1/phoenix/markets", "", "")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// testAuthorization checks which callers may act on which accounts.
func testAuthorization(t *testing.T) {
	tests := []struct {
		name    string
		token   func(t *testing.T, srv *testServer) string
		account string
		status  int
	}{
		{
			name:    "user on own wallet",
			token:   func(t *testing.T, srv *testServer) string { return srv.auth.userToken(t, "user-a", "acct1") },
			account: "acct1",
			status:  http.StatusOK,
		},
		{
			name:    "user on another wallet",
			token:   func(t *testing.T, srv *testServer) string { return srv.auth.userToken(t, "user-a", "acct1") },
			account: "acct2",
			status:  http.StatusForbidden,
		},
		{
			name:    "user without wallets",
			token:   func(t *testing.T, srv *testServer) string { return srv.auth.userToken(t, "user-b") },
			account: "acct1",
			status:  http.StatusForbidden,
		},
		{
			name:    "trusted service on any account",
			token:   func(t *testing.T, srv *testServer) string { return serviceToken(t, srv.auth.trusted) },
			account: "anyone",
			status:  http.StatusOK,
		},
		{
			name:    "untrusted service",
			token:   func(t *testing.T, srv *testServer) string { return serviceToken(t, srv.auth.untrusted) },
			account: "acct1",
			status:  http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := &fakeClient{name: venue.Phoenix}
			srv := newServer(t, fc)
			token := tt.token(t, srv)
			calls := accountCalls(tt.account)
			for _, c := range calls {
				resp, body := doAs(t, srv, token, c.method, c.path, c.key, c.body)
				require.Equal(t, tt.status, resp.StatusCode, c.name+": "+body)
				if tt.status == http.StatusForbidden {
					assert.Equal(t, httperror.CodeForbidden, decodeError(t, body).Error.Code, c.name)
				}
			}
			if tt.status == http.StatusForbidden {
				assert.Zero(t, fc.accounts.Load(), "venue must not be called")
			} else {
				assert.EqualValues(t, len(calls), fc.accounts.Load())
			}
		})
	}
}

// testMarketDataNeedsAuthenticationOnly checks that any logged-in caller can read market data.
func testMarketDataNeedsAuthenticationOnly(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Phoenix})
	tokens := map[string]string{
		"user without wallets": srv.auth.userToken(t, "user-b"),
		"untrusted service":    serviceToken(t, srv.auth.untrusted),
	}
	for name, token := range tokens {
		t.Run(name, func(t *testing.T) {
			for _, path := range []string{"/v1/venues", "/v1/phoenix/markets", "/v1/phoenix/markets/BTC", "/v1/phoenix/markets/BTC/orderbook", "/v1/phoenix/markets/BTC/trades", "/v1/phoenix/markets/BTC/ticker", "/v1/phoenix/markets/BTC/candles?interval=1m"} {
				resp, _ := doAs(t, srv, token, http.MethodGet, path, "", "")
				assert.Equal(t, http.StatusOK, resp.StatusCode, path)
			}
		})
	}
}

// testIdempotencyScopedPerPrincipal checks that two callers using the same request key do not share replies.
func testIdempotencyScopedPerPrincipal(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServer(t, fc)
	alice := srv.auth.userToken(t, "alice", "acct1")
	bob := srv.auth.userToken(t, "bob", "acct1")

	resp, _ := doAs(t, srv, alice, http.MethodPost, "/v1/phoenix/orders", "shared", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = doAs(t, srv, bob, http.MethodPost, "/v1/phoenix/orders", "shared", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader))
	assert.EqualValues(t, 2, fc.placed.Load())

	resp, _ = doAs(t, srv, alice, http.MethodPost, "/v1/phoenix/orders", "shared", orderBody)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
	assert.EqualValues(t, 2, fc.placed.Load())
}

// testRateLimitKeyedByPrincipal checks that each caller has their own request limit.
func testRateLimitKeyedByPrincipal(t *testing.T) {
	srv := newServerWith(t, &fakeClient{name: venue.Phoenix}, serverOpts{rps: 0.001, burst: 1})
	alice := srv.auth.userToken(t, "alice")
	bob := srv.auth.userToken(t, "bob")

	resp, _ := doAs(t, srv, alice, http.MethodGet, "/v1/venues", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, body := doAs(t, srv, alice, http.MethodGet, "/v1/venues", "", "")
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, middleware.CodeRateLimited, decodeError(t, body).Error.Code)
	assert.NotEmpty(t, resp.Header.Get("Retry-After"))

	resp, _ = doAs(t, srv, bob, http.MethodGet, "/v1/venues", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

// testIdempotencyKeyBoundToRequestPath checks that a request key cannot be reused for a different URL.
func testIdempotencyKeyBoundToRequestPath(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServer(t, fc)
	resp, _ := do(t, srv, http.MethodDelete, "/v1/phoenix/accounts/acct1/orders", "k1", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodDelete, "/v1/phoenix/accounts/a/orders", "k1", "")
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodDelete, "/v1/phoenix/accounts/acct1/orders?symbol=BTC", "k1", "")
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.EqualValues(t, 1, fc.accounts.Load())
}

// TestEndToEnd signs a user in, reads market data, places an order on their own wallet, retries it safely and cancels it.
func TestEndToEnd(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newServer(t, fc)
	token := srv.auth.userToken(t, "user-e2e", "acct1")
	var placed venue.OrderResult
	var placedBody string

	t.Run("authenticated market data", func(t *testing.T) {
		resp, body := doAs(t, srv, "", http.MethodGet, "/v1/phoenix/markets", "", "")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, body)

		resp, body = doAs(t, srv, token, http.MethodGet, "/v1/venues", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Contains(t, body, "phoenix")

		resp, body = doAs(t, srv, token, http.MethodGet, "/v1/phoenix/markets", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Contains(t, body, "BTC-USD")

		resp, body = doAs(t, srv, token, http.MethodGet, "/v1/phoenix/markets/BTC-USD/orderbook?depth=5", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Equal(t, "BTC-USD", fc.gotSymbol)
		assert.Equal(t, 5, fc.gotDepth)
		assert.Contains(t, body, `"price":"1.5"`)
		assert.Zero(t, fc.accounts.Load())
	})

	t.Run("place order on own wallet", func(t *testing.T) {
		resp, body := doAs(t, srv, token, http.MethodPost, "/v1/phoenix/orders", "e2e-place", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader))
		require.NoError(t, json.Unmarshal([]byte(body), &placed))
		assert.Equal(t, venue.StatusOpen, placed.Status)
		assert.Equal(t, "BTC-USD", placed.Symbol)
		assert.NotEmpty(t, placed.OrderID)
		assert.Equal(t, httpapi.ClientIDFromKey("e2e-place"), placed.ClientID)
		gotClientID, _, _ := fc.placeSeen()
		assert.Equal(t, placed.ClientID, gotClientID)
		assert.EqualValues(t, 1, fc.placed.Load())
		placedBody = body

		resp, body = doAs(t, srv, token, http.MethodPost, "/v1/phoenix/orders", "e2e-other", strings.Replace(orderBody, "acct1", "acct2", 1))
		require.Equal(t, http.StatusForbidden, resp.StatusCode, body)
		assert.EqualValues(t, 1, fc.placed.Load())
	})

	t.Run("idempotent replay", func(t *testing.T) {
		resp, body := doAs(t, srv, token, http.MethodPost, "/v1/phoenix/orders", "e2e-place", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
		assert.Equal(t, placedBody, body)
		assert.EqualValues(t, 1, fc.placed.Load())
	})

	t.Run("cancel", func(t *testing.T) {
		require.NotEmpty(t, placed.OrderID)
		cancel := `{"account":"acct1","symbol":"BTC-USD","orderId":"` + placed.OrderID + `"}`
		resp, body := doAs(t, srv, token, http.MethodDelete, "/v1/phoenix/orders", "e2e-cancel", cancel)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		var got venue.OrderResult
		require.NoError(t, json.Unmarshal([]byte(body), &got))
		assert.Equal(t, placed.OrderID, got.OrderID)
		assert.Equal(t, "cancelled", got.Status)

		resp, again := doAs(t, srv, token, http.MethodDelete, "/v1/phoenix/orders", "e2e-cancel", cancel)
		require.Equal(t, http.StatusOK, resp.StatusCode, again)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
		assert.Equal(t, body, again)
	})
}

// TestAuth checks that every route needs a valid token and that users can only touch their own wallets.
func TestAuth(t *testing.T) {
	t.Run("authentication", testAuthentication)
	t.Run("healthz needs no token", testHealthzNeedsNoToken)
	t.Run("healthz degraded and rate limit closed", testHealthzDegradedAndClosed)
	t.Run("authorization", testAuthorization)
	t.Run("market data needs authentication only", testMarketDataNeedsAuthenticationOnly)
	t.Run("rate limit keyed by principal", testRateLimitKeyedByPrincipal)
}

// TestIdempotency checks that retrying a write with the same key never runs it twice.
func TestIdempotency(t *testing.T) {
	t.Run("scoped per principal", testIdempotencyScopedPerPrincipal)
	t.Run("key bound to request path", testIdempotencyKeyBoundToRequestPath)
	t.Run("mismatch", testIdempotentMismatch)
	t.Run("in flight", testIdempotentConcurrent)
	t.Run("server errors release key", testServerErrorsReleaseKey)
	t.Run("unconfirmed locks key as unknown", testUnconfirmedLocksKeyAsUnknown)
	t.Run("pending result cached", testPendingResultIsCached)
	t.Run("rejected cached", testRejectedIsCached)
	t.Run("a coded refusal keeps its code", testRefusalKeepsItsCode)
	t.Run("a transient refusal is checked again", testTransientRefusalCheckedAgain)
	t.Run("validation failure not stored", testValidationFailureNotStored)
	t.Run("store full rejects", testStoreFullRejects)
	t.Run("quote needs no key", testQuoteNeedsNoKey)
	t.Run("deterministic client id", testDeterministicClientID)
}

// TestWrites checks that orders and cancels are validated and finish even if the caller goes away.
func TestWrites(t *testing.T) {
	t.Run("require key and validate", testWritesRequireKeyAndValidate)
	t.Run("decimal validation", testDecimalValidation)
	t.Run("exempt from request timeout", testWritesExemptFromRequestTimeout)
	t.Run("survive client disconnect", testWriteSurvivesClientDisconnect)
	t.Run("cancel all partial", testCancelAllPartial)
}

// TestErrors checks that errors become the right status codes without leaking internal details.
func TestErrors(t *testing.T) {
	t.Run("mapping", testErrorMapping)
	t.Run("plain messages", testPlainErrorMessages)
	t.Run("server error redacted", testServerErrorRedacted)
}

// TestDocs checks that the API reference page and its spec are served without a token.
func TestDocs(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Phoenix})
	resp, body := doAs(t, srv, "", http.MethodGet, "/docs", "", "")
	assert.Equal(t, http.StatusOK, resp.StatusCode, body)
	resp, body = doAs(t, srv, "", http.MethodGet, "/docs/openapi.json", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.True(t, json.Valid([]byte(body)))
	assert.Contains(t, body, `"/v1/{venue}/orders"`)
	assert.Contains(t, body, `"/healthz"`)
}

// TestJWKS checks the service token public keys are published only when the service signs its own tokens.
func TestJWKS(t *testing.T) {
	without := newServer(t, &fakeClient{name: venue.Hyperliquid})
	resp, err := http.Get(without.URL + auth.JWKSPath)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusNotFound, resp.StatusCode)

	tokens, err := auth.NewSigner("ultrafinance-routing-service", newSeed(t), "k1")
	require.NoError(t, err)
	with := newServerWith(t, &fakeClient{name: venue.Hyperliquid}, serverOpts{cfg: httpapi.Config{JWKS: tokens.JWKSHandler()}})
	resp, err = http.Get(with.URL + auth.JWKSPath)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var keys struct {
		Keys []map[string]any `json:"keys"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&keys))
	require.Len(t, keys.Keys, 1)
	require.Equal(t, "k1", keys.Keys[0]["kid"])
}

// TestMarketListing checks a service token holding only a read scope can read the whole market list sorted by symbol with null figures kept, and can page through it with limit and the X-Next-Cursor header.
func TestMarketListing(t *testing.T) {
	vol := "1000.5"
	fc := &fakeClient{name: venue.Jupiter, markets: []venue.Market{
		{Venue: venue.Jupiter, Symbol: "SOL/USDC", Status: venue.MarketActive, Volume24hUSD: &vol},
		{Venue: venue.Jupiter, Symbol: "AAPLx/USDC", Status: venue.MarketActive},
		{Venue: venue.Jupiter, Symbol: "JUP/USDC", Status: venue.MarketClosed},
	}}
	srv := newServer(t, fc)
	tok, err := srv.auth.trusted.ServiceTokenWithScopes(testAudience, "markets:read")
	require.NoError(t, err)

	symbols := func(body string) []string {
		var ms []venue.Market
		require.NoError(t, json.Unmarshal([]byte(body), &ms))
		out := make([]string, len(ms))
		for i, m := range ms {
			out[i] = m.Symbol
		}
		return out
	}
	resp, body := doAs(t, srv, tok, http.MethodGet, "/v1/jupiter/markets", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, []string{"AAPLx/USDC", "JUP/USDC", "SOL/USDC"}, symbols(body))
	assert.Empty(t, resp.Header.Get(httpapi.NextCursorHeader))
	assert.Contains(t, body, `"volume24hUsd":"1000.5"`)
	assert.Contains(t, body, `"liquidityUsd":null`)
	assert.Contains(t, body, `"status":"closed"`)

	resp, body = doAs(t, srv, tok, http.MethodGet, "/v1/jupiter/markets?limit=2", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, []string{"AAPLx/USDC", "JUP/USDC"}, symbols(body))
	next := resp.Header.Get(httpapi.NextCursorHeader)
	assert.Equal(t, "JUP/USDC", next)

	resp, body = doAs(t, srv, tok, http.MethodGet, "/v1/jupiter/markets?limit=2&cursor="+strings.ReplaceAll(next, "/", "%2F"), "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, []string{"SOL/USDC"}, symbols(body))
	assert.Empty(t, resp.Header.Get(httpapi.NextCursorHeader))

	resp, _ = doAs(t, srv, tok, http.MethodGet, "/v1/jupiter/markets?limit=0", "", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// TestMarketListingBeforeFirstLoad checks a venue whose live market list has not loaded answers 503 market_data_unavailable instead of a partial list, and the full list once it loads.
func TestMarketListingBeforeFirstLoad(t *testing.T) {
	fc := &fakeClient{name: venue.Jupiter, markets: []venue.Market{
		{Venue: venue.Jupiter, Symbol: "SOL/USDC", Status: venue.MarketActive},
		{Venue: venue.Jupiter, Symbol: "AAPLx/USDC", Status: venue.MarketActive},
		{Venue: venue.Jupiter, Symbol: "TK1/USDC", Status: venue.MarketActive},
	}}
	fc.err = fmt.Errorf("jupiter: live token catalog has not loaded yet: %w", venue.ErrMarketDataUnavailable)
	srv := newServer(t, fc)
	tok, err := srv.auth.trusted.ServiceTokenWithScopes(testAudience, "markets:read")
	require.NoError(t, err)

	resp, body := doAs(t, srv, tok, http.MethodGet, "/v1/jupiter/markets", "", "")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, body)
	var refused httperror.Response
	require.NoError(t, json.Unmarshal([]byte(body), &refused))
	assert.Equal(t, httpapi.CodeMarketDataUnavailable, refused.Error.Code)
	assert.Contains(t, refused.Error.Message, "not loaded yet")

	fc.err = nil
	resp, body = doAs(t, srv, tok, http.MethodGet, "/v1/jupiter/markets", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var ms []venue.Market
	require.NoError(t, json.Unmarshal([]byte(body), &ms))
	assert.Len(t, ms, 3)
}

// API key tokens the key tests send: live keys of app 12 with every trading permission, a live key of app 12 with
// market data only, a test key of app 12, a live key of app 13, and a key the fake vendoring has never issued.
const (
	liveKey     = "uf_sk_live_good.secret"
	secondKey   = "uf_sk_live_two.secret"
	readOnlyKey = "uf_sk_live_ro.secret"
	testKey     = "uf_sk_test_t.secret"
	otherAppKey = "uf_sk_live_other.secret"
	unknownKey  = "uf_sk_live_nope.secret"
	agentKey    = "uf_ak_live_bot.secret"
	freeAgent   = "uf_ak_live_free.secret"
	zeroAgent   = "uf_ak_live_zero.secret"
)

// These are agent keys with an allowance beyond a daily limit: one for MCP only, one for the REST API only, one that may open orders in ETH-USD alone, one held to 5x leverage and one with a 50 USD per-order and 100 USD daily limit.
const (
	mcpAgent      = "uf_ak_live_mcp.secret"
	apiAgent      = "uf_ak_live_api.secret"
	marketAgent   = "uf_ak_live_market.secret"
	leverageAgent = "uf_ak_live_lev.secret"
	orderAgent    = "uf_ak_live_order.secret"
	orderAgentID  = "0193f6a2-0000-7000-8000-000000000004"
	otherAgentID  = "0193f6a2-0000-7000-8000-000000000005"
)

// These are the agents behind the agent keys: one with a 100 USD daily limit, one with none and one with a zero limit.
const (
	limitedAgentID = "0193f6a2-0000-7000-8000-000000000001"
	freeAgentID    = "0193f6a2-0000-7000-8000-000000000002"
	zeroAgentID    = "0193f6a2-0000-7000-8000-000000000003"
)

// keyFakes are stand-ins for the vendoring and wallet services that count their calls and can be taken down; the wallet answers acct1 as an older wallet does, without a trading policy, and the other accounts of app 12 with theirs.
type keyFakes struct {
	verifies   atomic.Int32
	ownerships atomic.Int32
	down       atomic.Bool
}

// newKeyFakes starts fake vendoring and wallet services and returns an authenticator using the real clients for them.
func newKeyFakes(t *testing.T) (*keyFakes, *keyauth.Authenticator) {
	t.Helper()
	f := &keyFakes{}
	all := []string{apikey.ScopeMarketsRead, apikey.ScopeTradingRead, apikey.ScopeTradingWrite}
	keys := map[string]gin.H{
		liveKey:     {"key_id": "uf_sk_live_good", "app_id": 12, "kind": "secret", "mode": "live", "scopes": all},
		secondKey:   {"key_id": "uf_sk_live_two", "app_id": 12, "kind": "secret", "mode": "live", "scopes": all},
		readOnlyKey: {"key_id": "uf_sk_live_ro", "app_id": 12, "kind": "secret", "mode": "live", "scopes": []string{apikey.ScopeMarketsRead}},
		testKey:     {"key_id": "uf_sk_test_t", "app_id": 12, "kind": "secret", "mode": "test", "scopes": all},
		otherAppKey: {"key_id": "uf_sk_live_other", "app_id": 13, "kind": "secret", "mode": "live", "scopes": all},
		agentKey:    {"key_id": "uf_ak_live_bot", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": limitedAgentID, "agent_spend_limit_usd_day": "100.00"},
		freeAgent:   {"key_id": "uf_ak_live_free", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": freeAgentID},
		zeroAgent:   {"key_id": "uf_ak_live_zero", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": zeroAgentID, "agent_spend_limit_usd_day": "0.00"},

		mcpAgent:      {"key_id": "uf_ak_live_mcp", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": otherAgentID, "agent_access": apikey.AgentAccessMCP},
		apiAgent:      {"key_id": "uf_ak_live_api", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": otherAgentID, "agent_access": apikey.AgentAccessAPI},
		marketAgent:   {"key_id": "uf_ak_live_market", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": otherAgentID, "agent_access": apikey.AgentAccessBoth, "agent_allowed_markets": []string{"eth-usd"}},
		leverageAgent: {"key_id": "uf_ak_live_lev", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": otherAgentID, "agent_access": apikey.AgentAccessBoth, "agent_max_leverage": "5"},
		orderAgent:    {"key_id": "uf_ak_live_order", "app_id": 12, "kind": "agent", "mode": "live", "scopes": all, "agent_id": orderAgentID, "agent_access": apikey.AgentAccessBoth, "agent_order_limit_usd": "50", "agent_spend_limit_usd_day": "100"},
	}
	open := gin.H{"spot_enabled": true, "perps_enabled": true, "max_leverage": nil, "blocked": ""}
	accounts := map[string]gin.H{
		"acct1":        nil,
		"noperps":      {"spot_enabled": true, "perps_enabled": false, "blocked": ""},
		"nospot":       {"spot_enabled": false, "perps_enabled": true, "blocked": ""},
		"blocked":      {"spot_enabled": true, "perps_enabled": true, "blocked": "all"},
		"perpsblocked": {"spot_enabled": true, "perps_enabled": true, "blocked": "perps"},
		"pinned":       {"spot_enabled": true, "perps_enabled": true, "blocked": "", "venue_pins": gin.H{"perps": "hyperliquid", "spot": "jupiter"}},
		"0xpinned":     {"spot_enabled": true, "perps_enabled": true, "blocked": "", "venue_pins": gin.H{"perps": "hyperliquid"}},
		"SoLpinned":    {"spot_enabled": true, "perps_enabled": true, "blocked": "", "venue_pins": gin.H{"perps": "hyperliquid"}},
		"capped":       {"spot_enabled": true, "perps_enabled": true, "blocked": "", "max_leverage": "20", "leverage_caps": gin.H{"crypto": "10", "stocks": "3"}},
		"open":         open,
	}
	engine := gin.New()
	engine.POST("/internal/v1/api-keys/verify", func(c *gin.Context) {
		f.verifies.Add(1)
		if f.down.Load() {
			c.JSON(http.StatusInternalServerError, gin.H{})
			return
		}
		var body struct {
			Token string `json:"token"`
		}
		require.NoError(t, c.ShouldBindJSON(&body))
		if k, ok := keys[body.Token]; ok {
			c.JSON(http.StatusOK, k)
			return
		}
		c.JSON(http.StatusUnauthorized, gin.H{"code": keyauth.CodeInvalidAPIKey})
	})
	engine.GET("/internal/v1/apps/:app_id/accounts/:address", func(c *gin.Context) {
		f.ownerships.Add(1)
		switch {
		case f.down.Load():
			c.JSON(http.StatusInternalServerError, gin.H{})
			return
		case c.Param("app_id") != "12":
			c.JSON(http.StatusNotFound, gin.H{"code": "account_not_found"})
			return
		}
		trading, ok := accounts[c.Param("address")]
		switch {
		case !ok:
			c.JSON(http.StatusNotFound, gin.H{"code": "account_not_found"})
		case trading == nil:
			c.JSON(http.StatusOK, gin.H{"customer_id": "c1", "address": c.Param("address")})
		default:
			c.JSON(http.StatusOK, gin.H{"customer_id": "c1", "address": c.Param("address"), "tier": 1, "country": "NG", "trading": trading})
		}
	})
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	tokens, err := auth.NewSigner("ultrafinance-routing-service", newSeed(t), "k1")
	require.NoError(t, err)
	verifier, err := vendoring.New(vendoring.Config{URL: srv.URL, Audience: "ultrafinance-vendoring-service", Timeout: 5 * time.Second}, tokens, nil)
	require.NoError(t, err)
	owners, err := wallet.New(wallet.Config{URL: srv.URL, Audience: "ultrafinance-wallet-service", Timeout: 5 * time.Second, Backoff: time.Millisecond}, tokens, nil)
	require.NoError(t, err)
	return f, keyauth.New(verifier, owners, zap.NewNop())
}

// requireCode checks a reply's status and error code.
func requireCode(t *testing.T, resp *http.Response, body string, status int, code string) {
	t.Helper()
	require.Equal(t, status, resp.StatusCode, body)
	require.Equal(t, code, decodeError(t, body).Error.Code, body)
}

// TestAPIKeys checks business API keys sign in through the vendoring service, need the right permission per route,
// may not write in test mode, act only on their own business's customers, are cached, fail closed while vendoring is
// down, are counted as apikey|<app_id>, and that login tokens work exactly as before beside them.
func TestAPIKeys(t *testing.T) {
	newKeyServer := func(t *testing.T) (*testServer, *fakeClient, *keyFakes) {
		f, keys := newKeyFakes(t)
		fc := &fakeClient{name: venue.Phoenix}
		return newServerWith(t, fc, serverOpts{keys: keys}), fc, f
	}

	t.Run("valid key", func(t *testing.T) {
		srv, fc, _ := newKeyServer(t)
		for _, path := range []string{"/v1/venues", "/v1/phoenix/markets", "/v1/phoenix/markets/BTC/ticker", "/v1/phoenix/accounts/acct1", "/v1/phoenix/accounts/acct1/fills"} {
			resp, body := doAs(t, srv, liveKey, http.MethodGet, path, "", "")
			require.Equal(t, http.StatusOK, resp.StatusCode, path+": "+body)
		}
		resp, body := doAs(t, srv, liveKey, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.EqualValues(t, 1, fc.placed.Load())
	})

	t.Run("refused keys", func(t *testing.T) {
		srv, fc, _ := newKeyServer(t)
		resp, body := doAs(t, srv, unknownKey, http.MethodGet, "/v1/phoenix/markets", "", "")
		requireCode(t, resp, body, http.StatusUnauthorized, keyauth.CodeInvalidAPIKey)
		assert.Equal(t, "Bearer", resp.Header.Get("WWW-Authenticate"))

		resp, body = doAs(t, srv, readOnlyKey, http.MethodGet, "/v1/phoenix/markets", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		resp, body = doAs(t, srv, readOnlyKey, http.MethodGet, "/v1/phoenix/accounts/acct1", "", "")
		requireCode(t, resp, body, http.StatusForbidden, keyauth.CodeInsufficientScope)
		resp, body = doAs(t, srv, readOnlyKey, http.MethodPost, "/v1/phoenix/orders", "k1", orderBody)
		requireCode(t, resp, body, http.StatusForbidden, keyauth.CodeInsufficientScope)

		resp, body = doAs(t, srv, testKey, http.MethodGet, "/v1/phoenix/accounts/acct1", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		for _, c := range []call{
			{"place order", http.MethodPost, "/v1/phoenix/orders", "t1", orderBody},
			{"cancel all", http.MethodDelete, "/v1/phoenix/accounts/acct1/orders", "t2", ""},
			{"deposit", http.MethodPost, "/v1/phoenix/accounts/acct1/deposit", "t3", `{"amount":"1"}`},
		} {
			resp, body = doAs(t, srv, testKey, c.method, c.path, c.key, c.body)
			requireCode(t, resp, body, http.StatusForbidden, keyauth.CodeTestKeyReadOnly)
		}
		assert.Zero(t, fc.placed.Load())
		assert.Zero(t, fc.collateral.Load())
		assert.EqualValues(t, 1, fc.accounts.Load(), "only the test key's read reached the venue")
	})

	t.Run("foreign account", func(t *testing.T) {
		srv, fc, _ := newKeyServer(t)
		for _, c := range accountCalls("acct2") {
			resp, body := doAs(t, srv, liveKey, c.method, c.path, c.key, c.body)
			requireCode(t, resp, body, http.StatusForbidden, httperror.CodeForbidden)
		}
		resp, body := doAs(t, srv, otherAppKey, http.MethodGet, "/v1/phoenix/accounts/acct1", "", "")
		requireCode(t, resp, body, http.StatusForbidden, httperror.CodeForbidden)
		assert.Zero(t, fc.accounts.Load())
		assert.Zero(t, fc.placed.Load())
	})

	t.Run("cache hit", func(t *testing.T) {
		srv, _, f := newKeyServer(t)
		for range 3 {
			resp, body := doAs(t, srv, liveKey, http.MethodGet, "/v1/phoenix/accounts/acct1", "", "")
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			resp, body = doAs(t, srv, unknownKey, http.MethodGet, "/v1/venues", "", "")
			requireCode(t, resp, body, http.StatusUnauthorized, keyauth.CodeInvalidAPIKey)
			resp, body = doAs(t, srv, liveKey, http.MethodGet, "/v1/phoenix/accounts/acct2", "", "")
			requireCode(t, resp, body, http.StatusForbidden, httperror.CodeForbidden)
		}
		assert.EqualValues(t, 2, f.verifies.Load(), "one check per key, pass or refusal")
		assert.EqualValues(t, 2, f.ownerships.Load(), "one check per account, pass or refusal")

		f.down.Store(true)
		resp, body := doAs(t, srv, liveKey, http.MethodGet, "/v1/phoenix/accounts/acct1", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, "a cached pass outlives a short outage: "+body)
	})

	t.Run("vendoring down fails closed", func(t *testing.T) {
		srv, fc, f := newKeyServer(t)
		f.down.Store(true)
		for _, c := range append(accountCalls("acct1"), call{"markets", http.MethodGet, "/v1/phoenix/markets", "", ""}) {
			resp, body := doAs(t, srv, liveKey, c.method, c.path, c.key, c.body)
			requireCode(t, resp, body, http.StatusServiceUnavailable, keyauth.CodeAuthUnavailable)
		}
		assert.Zero(t, fc.accounts.Load())
		assert.Zero(t, fc.placed.Load())

		f.down.Store(false)
		resp, body := doAs(t, srv, liveKey, http.MethodGet, "/v1/phoenix/markets", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, "an outage is never cached: "+body)
		f.down.Store(true)
		resp, body = doAs(t, srv, liveKey, http.MethodGet, "/v1/phoenix/accounts/acct1", "", "")
		requireCode(t, resp, body, http.StatusServiceUnavailable, keyauth.CodeAuthUnavailable)
		assert.Zero(t, fc.accounts.Load(), "the wallet being down refuses the account too")
	})

	t.Run("no vendoring configured", func(t *testing.T) {
		srv := newServerWith(t, &fakeClient{name: venue.Phoenix}, serverOpts{keys: keyauth.New(nil, nil, nil)})
		resp, body := doAs(t, srv, liveKey, http.MethodGet, "/v1/venues", "", "")
		requireCode(t, resp, body, http.StatusServiceUnavailable, keyauth.CodeAuthUnavailable)
		srv = newServer(t, &fakeClient{name: venue.Phoenix})
		resp, body = doAs(t, srv, liveKey, http.MethodGet, "/v1/venues", "", "")
		requireCode(t, resp, body, http.StatusServiceUnavailable, keyauth.CodeAuthUnavailable)
	})

	t.Run("principal is the app", func(t *testing.T) {
		srv, fc, _ := newKeyServer(t)
		resp, body := doAs(t, srv, liveKey, http.MethodPost, "/v1/phoenix/orders", "shared", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		resp, body = doAs(t, srv, secondKey, http.MethodPost, "/v1/phoenix/orders", "shared", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader), "two keys of one app share apikey|12")
		resp, body = doAs(t, srv, srv.token, http.MethodPost, "/v1/phoenix/orders", "shared", orderBody)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Empty(t, resp.Header.Get(middleware.IdempotencyReplayedHeader))
		assert.EqualValues(t, 2, fc.placed.Load())
	})

	t.Run("jwt still works", func(t *testing.T) {
		srv, fc, f := newKeyServer(t)
		for _, c := range accountCalls("acct1") {
			resp, body := do(t, srv, c.method, c.path, c.key, c.body)
			require.Equal(t, http.StatusOK, resp.StatusCode, c.name+": "+body)
		}
		resp, body := do(t, srv, http.MethodGet, "/v1/phoenix/accounts/acct2", "", "")
		requireCode(t, resp, body, http.StatusForbidden, httperror.CodeForbidden)
		resp, _ = doAs(t, srv, "not.a.jwt", http.MethodGet, "/v1/venues", "", "")
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		assert.EqualValues(t, len(accountCalls("acct1")), fc.accounts.Load())
		assert.Zero(t, f.verifies.Load(), "login tokens never reach vendoring")
		assert.Zero(t, f.ownerships.Load())
	})
}

// TestBrowserCORS checks that any website passes the GET preflight and that only publishable key replies carry CORS headers.
func TestBrowserCORS(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.World})
	send := func(method, token string, headers ...string) *http.Response {
		req, err := http.NewRequest(method, srv.URL+"/v1/world/markets", nil)
		require.NoError(t, err)
		req.Header.Set("Origin", "https://shop.example")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return resp
	}

	pre := send(http.MethodOptions, "", "Access-Control-Request-Method", http.MethodGet, "Access-Control-Request-Headers", "authorization")
	assert.Equal(t, http.StatusNoContent, pre.StatusCode)
	assert.Equal(t, "https://shop.example", pre.Header.Get("Access-Control-Allow-Origin"))
	assert.Equal(t, http.MethodGet, pre.Header.Get("Access-Control-Allow-Methods"))

	assert.Equal(t, "https://shop.example", send(http.MethodGet, "uf_pk_live_abc").Header.Get("Access-Control-Allow-Origin"))
	assert.Empty(t, send(http.MethodGet, "uf_sk_live_abc.secret").Header.Get("Access-Control-Allow-Origin"))
	assert.Empty(t, send(http.MethodGet, srv.token).Header.Get("Access-Control-Allow-Origin"))
}

// orderOf returns an order body for acct1 with the given side, size and price; an empty price makes it a market order.
func orderOf(side, size, price string) string {
	if price == "" {
		return `{"account":"acct1","symbol":"BTC-USD","side":"` + side + `","type":"market","size":"` + size + `"}`
	}
	return `{"account":"acct1","symbol":"BTC-USD","side":"` + side + `","type":"limit","size":"` + size + `","price":"` + price + `","leverage":"10"}`
}

// TestAgentDailyLimit checks an agent key's orders are counted against its agent's daily limit: orders past it are refused with what is left, retries count once, certain failures are given back, unknown outcomes stay counted, concurrent orders never pass the limit, leverage never shrinks what counts, swap sells count nothing, and callers that are not agents with a limit are never priced.
func TestAgentDailyLimit(t *testing.T) {
	newLimitServer := func(t *testing.T, fc *fakeClient) *testServer {
		_, keys := newKeyFakes(t)
		return newServerWith(t, fc, serverOpts{keys: keys, cfg: httpapi.Config{Spending: spend.New(testdb.New(t).DB, 0, nil)}})
	}

	t.Run("refused past the limit with what is left", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix}
		srv := newLimitServer(t, fc)
		for _, key := range []string{"o1", "o2"} {
			resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", key, orderOf("buy", "0.4", "100"))
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
		}
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "o3", orderOf("buy", "0.4", "100"))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		assert.Contains(t, decodeError(t, body).Error.Message, "only 20.00 USD of the agent's 100.00 USD daily limit is left")
		assert.EqualValues(t, 2, fc.placed.Load())

		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "o4", orderOf("buy", "0.2", "100"))
		require.Equal(t, http.StatusOK, resp.StatusCode, "an order that uses exactly what is left goes through: "+body)
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "o5", orderOf("buy", "0.0001", "100"))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		assert.EqualValues(t, 3, fc.placed.Load())
	})

	t.Run("full position value counts whatever the leverage", func(t *testing.T) {
		fc := &fakeClient{name: venue.Hyperliquid}
		srv := newLimitServer(t, fc)
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/hyperliquid/orders", "perp", orderOf("sell", "1", "100.01"))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		assert.Contains(t, decodeError(t, body).Error.Message, "needs 100.01 USD")
		assert.Zero(t, fc.placed.Load(), "10 USD of margin at 10x counts as the 100.01 USD position")
	})

	t.Run("idempotent retry counts once", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix}
		srv := newLimitServer(t, fc)
		for range 3 {
			resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "same", orderOf("buy", "0.6", "100"))
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
		}
		assert.EqualValues(t, 1, fc.placed.Load())

		fc.err = errors.New("signer exploded")
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "unclear", orderOf("buy", "0.3", "100"))
		require.Equal(t, http.StatusInternalServerError, resp.StatusCode, body)
		fc.err = nil
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "unclear", orderOf("buy", "0.3", "100"))
		require.Equal(t, http.StatusOK, resp.StatusCode, "a retry after an internal error runs again but counts once: "+body)
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "rest", orderOf("buy", "0.1", "100"))
		require.Equal(t, http.StatusOK, resp.StatusCode, "60 + 30 + 10 fits the 100 USD limit: "+body)
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "over", orderOf("buy", "0.0001", "100"))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
	})

	t.Run("certain failures are given back and unknown outcomes stay counted", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix}
		srv := newLimitServer(t, fc)
		for i, err := range []error{venue.ErrRejected, venue.ErrUpstream, venue.ErrNotFound, venue.ErrUnsupported} {
			fc.err = err
			resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "fail"+strconv.Itoa(i), orderOf("buy", "0.9", "100"))
			require.GreaterOrEqual(t, resp.StatusCode, http.StatusBadRequest, body)
		}
		fc.err = venue.ErrUnconfirmed
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "unknown", orderOf("buy", "0.9", "100"))
		require.Equal(t, http.StatusAccepted, resp.StatusCode, body)
		fc.err = nil
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "next", orderOf("buy", "0.2", "100"))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		assert.Contains(t, decodeError(t, body).Error.Message, "only 10.00 USD", "only the unknown outcome still counts")
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "last", orderOf("buy", "0.1", "100"))
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
	})

	t.Run("concurrent orders never pass the limit", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix}
		srv := newLimitServer(t, fc)
		var ok, refused atomic.Int32
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Go(func() {
				req := newRequest(t, context.Background(), srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "c"+strconv.Itoa(i), orderOf("buy", "0.3", "100"))
				resp, err := http.DefaultClient.Do(req)
				if !assert.NoError(t, err) {
					return
				}
				_ = resp.Body.Close()
				switch resp.StatusCode {
				case http.StatusOK:
					ok.Add(1)
				case http.StatusForbidden:
					refused.Add(1)
				}
			})
		}
		wg.Wait()
		assert.EqualValues(t, 3, ok.Load())
		assert.EqualValues(t, 9, refused.Load())
		assert.EqualValues(t, 3, fc.placed.Load())
	})

	t.Run("prediction market buys count their size and sells nothing", func(t *testing.T) {
		fc := &fakeClient{name: venue.JupiterPM, swap: true}
		srv := newLimitServer(t, fc)
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/jupiter_pm/orders", "yes", orderOf("buy", "100", ""))
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/jupiter_pm/orders", "more", orderOf("buy", "1", ""))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		resp, body = doAs(t, srv, agentKey, http.MethodPost, "/v1/jupiter_pm/orders", "exit", orderOf("sell", "500", ""))
		require.Equal(t, http.StatusOK, resp.StatusCode, "selling shares spends nothing, even at the limit: "+body)
		resp, body = doAs(t, srv, zeroAgent, http.MethodPost, "/v1/jupiter_pm/orders", "zero-buy", orderOf("buy", "1", ""))
		requireCode(t, resp, body, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		resp, body = doAs(t, srv, zeroAgent, http.MethodPost, "/v1/jupiter_pm/orders", "zero-sell", orderOf("sell", "1", ""))
		require.Equal(t, http.StatusOK, resp.StatusCode, "a zero limit blocks spending, not selling: "+body)
		assert.EqualValues(t, 3, fc.placed.Load())
	})

	t.Run("other callers are never priced", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix}
		srv := newLimitServer(t, fc)
		large := orderOf("buy", "1000", "1000")
		for i, token := range []string{liveKey, freeAgent, srv.token} {
			resp, body := doAs(t, srv, token, http.MethodPost, "/v1/phoenix/orders", "free"+strconv.Itoa(i), large)
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
		}
		assert.Zero(t, fc.priced.Load())
		assert.EqualValues(t, 3, fc.placed.Load())
	})

	t.Run("pricing failure places nothing", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, spendErr: venue.ErrNotFound}
		srv := newLimitServer(t, fc)
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "unpriced", orderOf("buy", "0.1", "100"))
		require.Equal(t, http.StatusNotFound, resp.StatusCode, body)
		assert.Zero(t, fc.placed.Load())
	})

	t.Run("no store refuses limited agents only", func(t *testing.T) {
		_, keys := newKeyFakes(t)
		fc := &fakeClient{name: venue.Phoenix}
		srv := newServerWith(t, fc, serverOpts{keys: keys})
		resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "x1", orderOf("buy", "0.1", "100"))
		requireCode(t, resp, body, http.StatusServiceUnavailable, httpapi.CodeNotConfigured)
		resp, body = doAs(t, srv, freeAgent, http.MethodPost, "/v1/phoenix/orders", "x2", orderOf("buy", "0.1", "100"))
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.EqualValues(t, 1, fc.placed.Load())
	})
}

// routeVenue is a stand-in venue for routed orders with a preset market, book, account and quote, recording what it placed.
type routeVenue struct {
	*fakeClient
	kind     venue.MarketKind
	lot      string
	asks     []venue.Level
	bids     []venue.Level
	bookAge  time.Duration
	state    venue.AccountState
	stateErr error
	quote    venue.Quote
	placeErr error
	placedMu sync.Mutex
	orders   []venue.PlaceOrderRequest
}

// Market returns an active market of the preset kind and lot size.
func (r *routeVenue) Market(_ context.Context, s string) (venue.Market, error) {
	return venue.Market{Venue: r.name, Symbol: s, Kind: r.kind, Status: "active", LotSize: r.lot}, nil
}

// OrderBook returns the preset book, as old as bookAge.
func (r *routeVenue) OrderBook(_ context.Context, s string, _ int) (venue.OrderBook, error) {
	return venue.OrderBook{Venue: r.name, Symbol: s, Asks: r.asks, Bids: r.bids, Time: time.Now().Add(-r.bookAge)}, nil
}

// AccountState returns the preset account for any address.
func (r *routeVenue) AccountState(_ context.Context, a string) (venue.AccountState, error) {
	st := r.state
	st.Account = a
	return st, r.stateErr
}

// Quote returns the preset quote.
func (r *routeVenue) Quote(context.Context, venue.PlaceOrderRequest) (venue.Quote, error) {
	return r.quote, nil
}

// PlaceOrder records the order and answers with the preset error or a filled result.
func (r *routeVenue) PlaceOrder(_ context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	r.placedMu.Lock()
	defer r.placedMu.Unlock()
	r.orders = append(r.orders, req)
	return venue.OrderResult{Venue: r.name, Symbol: req.Symbol, OrderID: "o1", ClientID: req.ClientID, Status: venue.StatusFilled}, r.placeErr
}

// placedOrders returns the orders placed so far.
func (r *routeVenue) placedOrders() []venue.PlaceOrderRequest {
	r.placedMu.Lock()
	defer r.placedMu.Unlock()
	return append([]venue.PlaceOrderRequest(nil), r.orders...)
}

// bookVenue is a routeVenue whose quotes leave fees out, so it names them.
type bookVenue struct {
	*routeVenue
	fees venue.FeeRates
}

// Fees returns the preset fee rates.
func (b *bookVenue) Fees(context.Context, string, string) (venue.FeeRates, error) {
	return b.fees, nil
}

// funded is a perp account with free collateral and no positions.
var funded = venue.AccountState{Withdrawable: "1000", Balances: []venue.Balance{{Asset: "USDC", Total: "500", Available: "500"}}}

// perpVenue builds a book venue for a BTC perp with one ask and one bid level.
func perpVenue(name venue.Name, ask, bid string, fees venue.FeeRates) *bookVenue {
	return &bookVenue{routeVenue: &routeVenue{
		fakeClient: &fakeClient{name: name},
		kind:       venue.Perp,
		asks:       []venue.Level{{Price: ask, Size: "10"}},
		bids:       []venue.Level{{Price: bid, Size: "10"}},
		state:      funded,
	}, fees: fees}
}

// newRouteServer starts a test server with the given venues and a user who owns one EVM and one Solana wallet.
func newRouteServer(t *testing.T, clients ...venue.Client) (*testServer, string) {
	t.Helper()
	m := map[venue.Name]venue.Client{}
	for _, c := range clients {
		m[c.Name()] = c
	}
	srv := newServerWith(t, &fakeClient{name: venue.World}, serverOpts{clients: m})
	return srv, srv.auth.userToken(t, "router", "0xabc", "SoLaccount")
}

// routeBody is a routed order body for the given instrument, side and size from both of the test user's wallets.
func routeBody(instrument, side, size string) string {
	return `{"instrument":"` + instrument + `","accounts":["0xabc","SoLaccount"],"side":"` + side + `","size":"` + size + `","slippage":"0.01"}`
}

// TestRouteQuote checks a routed quote prices every venue with its fees, names the best and says why others were left out.
func TestRouteQuote(t *testing.T) {
	hl := perpVenue(venue.Hyperliquid, "100.00", "99.90", venue.FeeRates{Venue: "0.00045", App: "0.001"})
	phx := perpVenue(venue.Phoenix, "100.05", "99.95", venue.FeeRates{Venue: "0.00035", App: "0"})
	srv, token := newRouteServer(t, hl, phx)

	resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", routeBody("BTC-PERP", "buy", "1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var q struct {
		Venue   string `json:"venue"`
		Symbol  string `json:"symbol"`
		Options []struct {
			Venue, Status, Price, AllInPrice, Account string
			Best                                      bool
		} `json:"options"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &q))
	assert.Equal(t, "phoenix", q.Venue)
	assert.Equal(t, "BTC", q.Symbol)
	require.Len(t, q.Options, 2)
	assert.Equal(t, "100.145", q.Options[0].AllInPrice)
	assert.Equal(t, "0xabc", q.Options[0].Account)
	assert.Equal(t, "100.0850175", q.Options[1].AllInPrice)
	assert.Equal(t, "SoLaccount", q.Options[1].Account)
	assert.True(t, q.Options[1].Best)
	assert.Empty(t, hl.placedOrders())
	assert.Empty(t, phx.placedOrders())

	t.Run("a sell picks the best bid after fees", func(t *testing.T) {
		resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", routeBody("BTC-PERP", "sell", "1"))
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Contains(t, body, `"venue":"phoenix","symbol":"BTC"`)
	})

	t.Run("an unknown instrument, a spot sell and bad input are refused", func(t *testing.T) {
		for _, b := range []string{
			routeBody("TSLA-PERP", "buy", "1"),
			routeBody("SOL/USDC", "sell", "1"),
			routeBody("BTC-PERP", "hold", "1"),
			routeBody("BTC-PERP", "buy", "-1"),
			`{"instrument":"BTC-PERP","accounts":[],"side":"buy","size":"1"}`,
			`{"instrument":"BTC-PERP","accounts":["0xabc"],"side":"buy","size":"1","leverage":"5"}`,
		} {
			resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", b)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, b+" "+body)
		}
	})

	t.Run("an account the caller does not own is refused before any venue is asked", func(t *testing.T) {
		other := srv.auth.userToken(t, "other", "0xabc")
		resp, body := doAs(t, srv, other, http.MethodPost, "/v1/route/quote", "", routeBody("BTC-PERP", "buy", "1"))
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, body)
	})

	t.Run("instruments are listed", func(t *testing.T) {
		resp, body := doAs(t, srv, token, http.MethodGet, "/v1/route/instruments", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Contains(t, body, `"id":"BTC-PERP"`)
		assert.Contains(t, body, `"id":"SOL/USDC"`)
	})

	t.Run("venue routes still work beside the routed ones", func(t *testing.T) {
		resp, body := doAs(t, srv, token, http.MethodGet, "/v1/phoenix/markets/BTC", "", "")
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
	})
}

// TestRouteEligibility checks venues the customer cannot use are left out with a code and never chosen.
func TestRouteEligibility(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(hl, phx *bookVenue)
		venue  string
		codes  []string
	}{
		{name: "no collateral on the cheaper venue", mutate: func(hl, _ *bookVenue) { hl.state = venue.AccountState{Withdrawable: "0"} }, venue: "phoenix", codes: []string{"no_collateral"}},
		{name: "no account on a venue", mutate: func(_, phx *bookVenue) { phx.stateErr = venue.ErrNotFound }, venue: "hyperliquid", codes: []string{"no_account"}},
		{name: "a stale book", mutate: func(hl, _ *bookVenue) { hl.bookAge = time.Minute }, venue: "phoenix", codes: []string{"stale_book"}},
		{name: "a book too thin for the size", mutate: func(hl, _ *bookVenue) { hl.asks = []venue.Level{{Price: "90", Size: "0.5"}} }, venue: "phoenix", codes: []string{"insufficient_liquidity"}},
		{name: "a venue that fails to answer", mutate: func(hl, _ *bookVenue) { hl.stateErr = venue.ErrUpstream }, venue: "phoenix", codes: []string{"venue_unavailable"}},
		{name: "a position keeps the order on its venue", mutate: func(_, phx *bookVenue) {
			phx.state = venue.AccountState{Withdrawable: "10", Positions: []venue.Position{{Symbol: "BTC", Size: "0.2"}}}
		}, venue: "phoenix", codes: []string{"position_on_other_venue"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hl := perpVenue(venue.Hyperliquid, "99.00", "98.90", venue.FeeRates{Venue: "0.00045", App: "0"})
			phx := perpVenue(venue.Phoenix, "100.00", "99.90", venue.FeeRates{Venue: "0.00035", App: "0"})
			tc.mutate(hl, phx)
			srv, token := newRouteServer(t, hl, phx)
			resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", routeBody("BTC-PERP", "buy", "1"))
			require.Equal(t, http.StatusOK, resp.StatusCode, body)
			assert.Contains(t, body, `"venue":"`+tc.venue+`","symbol":"BTC","options"`)
			for _, code := range tc.codes {
				assert.Contains(t, body, `"code":"`+code+`"`)
			}
		})
	}

	t.Run("a venue that is not connected is left out", func(t *testing.T) {
		phx := perpVenue(venue.Phoenix, "100.00", "99.90", venue.FeeRates{Venue: "0.00035", App: "0"})
		srv, token := newRouteServer(t, phx)
		_, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", routeBody("BTC-PERP", "buy", "1"))
		assert.Contains(t, body, `"code":"venue_unavailable"`)
		assert.Contains(t, body, `"venue":"phoenix","symbol":"BTC","options"`)
	})

	t.Run("no wallet on a venue's chain leaves it out", func(t *testing.T) {
		hl := perpVenue(venue.Hyperliquid, "99.00", "98.90", venue.FeeRates{Venue: "0.00045", App: "0"})
		phx := perpVenue(venue.Phoenix, "100.00", "99.90", venue.FeeRates{Venue: "0.00035", App: "0"})
		srv, token := newRouteServer(t, hl, phx)
		_, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", `{"instrument":"BTC-PERP","accounts":["SoLaccount"],"side":"buy","size":"1"}`)
		assert.Contains(t, body, `"venue":"hyperliquid","symbol":"BTC","status":"excluded","code":"no_account"`)
		assert.Contains(t, body, `"venue":"phoenix","symbol":"BTC","options"`)
	})
}

// TestRouteOrder checks a routed order is placed once on the chosen venue with that venue's symbol, through the same path as venue orders.
func TestRouteOrder(t *testing.T) {
	hl := perpVenue(venue.Hyperliquid, "100.00", "99.90", venue.FeeRates{Venue: "0.00045", App: "0.001"})
	phx := perpVenue(venue.Phoenix, "100.05", "99.95", venue.FeeRates{Venue: "0.00035", App: "0"})
	srv, token := newRouteServer(t, hl, phx)

	resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/orders", "", routeBody("BTC-PERP", "buy", "0.5"))
	require.Equal(t, http.StatusBadRequest, resp.StatusCode, body)

	resp, body = doAs(t, srv, token, http.MethodPost, "/v1/route/orders", "route-1", routeBody("BTC-PERP", "buy", "0.5"))
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, "phoenix", resp.Header.Get(httpapi.VenueHeader))
	assert.Contains(t, body, `"order":{"venue":"phoenix","symbol":"BTC","orderId":"o1"`)
	placed := phx.placedOrders()
	require.Len(t, placed, 1)
	assert.Equal(t, venue.PlaceOrderRequest{
		Account: "SoLaccount", Symbol: "BTC", Side: venue.Buy, Type: venue.MarketOrder, Size: "0.5", Slippage: "0.01",
		ClientID: httpapi.ClientIDFromKey("route-1"),
	}, placed[0])
	assert.Empty(t, hl.placedOrders())

	t.Run("a retry with the same key replays without routing again", func(t *testing.T) {
		phx.asks = []venue.Level{{Price: "200", Size: "10"}}
		resp, again := doAs(t, srv, token, http.MethodPost, "/v1/route/orders", "route-1", routeBody("BTC-PERP", "buy", "0.5"))
		require.Equal(t, http.StatusOK, resp.StatusCode, again)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader))
		assert.JSONEq(t, body, again)
		assert.Len(t, phx.placedOrders(), 1)
		assert.Empty(t, hl.placedOrders())
	})

	t.Run("no eligible venue places nothing", func(t *testing.T) {
		hl.state, phx.state = venue.AccountState{Withdrawable: "0"}, venue.AccountState{Withdrawable: "0"}
		defer func() { hl.state, phx.state = funded, funded }()
		resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/orders", "route-2", routeBody("BTC-PERP", "buy", "0.5"))
		require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode, body)
		assert.Equal(t, httpapi.CodeNoEligibleVenue, decodeError(t, body).Error.Code)
		assert.Contains(t, body, "hyperliquid: the customer has no free collateral on this venue")
		assert.Len(t, phx.placedOrders(), 1)
	})

	t.Run("the chosen venue's refusal passes through and names the venue", func(t *testing.T) {
		phx.asks = []venue.Level{{Price: "100.05", Size: "10"}}
		phx.placeErr = venue.Refusal{Status: http.StatusLocked, Code: "signing_paused", Message: "trading is paused for this business"}
		defer func() { phx.placeErr = nil }()
		resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/orders", "route-3", routeBody("BTC-PERP", "buy", "0.5"))
		require.Equal(t, http.StatusLocked, resp.StatusCode, body)
		assert.Equal(t, "phoenix", resp.Header.Get(httpapi.VenueHeader))
		assert.Equal(t, "signing_paused", decodeError(t, body).Error.Code)
		assert.Empty(t, hl.placedOrders())
	})
}

// TestRouteSpotBuy checks a spot buy spends USDC: Jupiter's quote is taken as all-in and Hyperliquid's book buys whole lots.
func TestRouteSpotBuy(t *testing.T) {
	jup := &routeVenue{
		fakeClient: &fakeClient{name: venue.Jupiter},
		kind:       venue.Spot,
		state:      funded,
		quote:      venue.Quote{Venue: venue.Jupiter, Symbol: "SOL/USDC", Side: venue.Buy, InAmount: "100", OutAmount: "0.99", Price: "101.0101010101", FeeBps: 10},
	}
	hl := &bookVenue{routeVenue: &routeVenue{
		fakeClient: &fakeClient{name: venue.Hyperliquid},
		kind:       venue.Spot,
		lot:        "0.001",
		asks:       []venue.Level{{Price: "100", Size: "0.5"}, {Price: "100.5", Size: "5"}},
		state:      funded,
	}, fees: venue.FeeRates{Venue: "0.0007", App: "0.001"}}
	srv, token := newRouteServer(t, jup, hl)

	resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/orders", "spot-1", routeBody("SOL/USDC", "buy", "100"))
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, "hyperliquid", resp.Header.Get(httpapi.VenueHeader))
	assert.Contains(t, body, `"venue":"jupiter","symbol":"SOL/USDC","account":"SoLaccount","status":"quoted","size":"100","price":"101.0101010101","venueFeeRate":"0","appFeeRate":"0.001","feesInPrice":true,"allInPrice":"101.0101010101"`)
	placed := hl.placedOrders()
	require.Len(t, placed, 1)
	assert.Equal(t, "USOL/USDC", placed[0].Symbol)
	assert.Equal(t, "0.997", placed[0].Size)
	assert.Equal(t, "0xabc", placed[0].Account)
	assert.Empty(t, jup.placedOrders())

	t.Run("too little USDC on a venue leaves it out", func(t *testing.T) {
		hl.state = venue.AccountState{Balances: []venue.Balance{{Asset: "USDC", Total: "50", Available: "50"}}}
		defer func() { hl.state = funded }()
		resp, body := doAs(t, srv, token, http.MethodPost, "/v1/route/quote", "", routeBody("SOL/USDC", "buy", "100"))
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Contains(t, body, `"code":"insufficient_balance"`)
		assert.Contains(t, body, `"venue":"jupiter","symbol":"SOL/USDC","options"`)
	})
}

// changingClient is a fake venue that also changes orders in place, pays out claims and reports its capabilities; its open order is a buy limit of 1 at 100, reduce-only when closing is set.
type changingClient struct {
	*fakeClient
	modified atomic.Int32
	claimed  atomic.Int32
	lastMod  venue.ModifyOrderRequest
	closing  bool
	amended  []venue.PlaceOrderRequest
}

// ModifyOrder records the open order as it would stand after the change, lets admit refuse it, then counts the change and answers as if the order was replaced.
func (f *changingClient) ModifyOrder(_ context.Context, r venue.ModifyOrderRequest, admit venue.AdmitFunc) (venue.OrderResult, error) {
	amended := venue.PlaceOrderRequest{Account: r.Account, Symbol: r.Symbol, Side: venue.Buy, Type: venue.LimitOrder, Size: cmp.Or(r.Size, "1"), Price: cmp.Or(r.Price, "100"), ReduceOnly: f.closing}
	f.amended = append(f.amended, amended)
	if err := admit(amended); err != nil {
		return venue.OrderResult{}, err
	}
	f.modified.Add(1)
	f.lastMod = r
	return venue.OrderResult{Venue: f.name, Symbol: r.Symbol, OrderID: r.OrderID, Status: venue.StatusOpen}, nil
}

// Claim counts the claim and answers as if the payout was sent.
func (f *changingClient) Claim(_ context.Context, r venue.ClaimRequest) (venue.OrderResult, error) {
	f.claimed.Add(1)
	return venue.OrderResult{Venue: f.name, Symbol: r.Symbol, Status: venue.StatusFilled}, nil
}

// Capabilities says the fake takes limit and stop orders and can change them.
func (f *changingClient) Capabilities() venue.Capabilities {
	return venue.Capabilities{OrderTypes: []venue.OrderType{venue.LimitOrder, venue.StopOrder}, ModifyOrder: true, Claim: true}
}

// TestChangeRoutes checks modify and claim validate, authorize, replay and answer 501 on a venue without them, and venues lists capabilities.
func TestChangeRoutes(t *testing.T) {
	cc := &changingClient{fakeClient: &fakeClient{name: venue.Hyperliquid}}
	srv := newServerWith(t, cc.fakeClient, serverOpts{wrap: func(*fakeClient) venue.Client { return cc }})
	plain := newServer(t, &fakeClient{name: venue.Phoenix})

	resp, body := do(t, srv, http.MethodGet, "/v1/venues", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"venues":["hyperliquid"],"capabilities":{"hyperliquid":{"orderTypes":["limit","stop"],"timeInForce":null,"leverage":false,"takeProfitStopLoss":false,"reduceOnly":false,"modifyOrder":true,"cancelOrder":false,"cancelAll":false,"openOrders":false,"orderHistory":false,"fills":false,"collateral":false,"claim":true}}}`, body)
	resp, body = do(t, plain, http.MethodGet, "/v1/venues", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"venues":["phoenix"],"capabilities":{}}`, body)

	mod := `{"account":"acct1","symbol":"BTC","orderId":"7","price":"101"}`
	for _, bad := range []string{`{"account":"acct1","symbol":"BTC","orderId":"7"}`, `{"account":"acct1","symbol":"BTC","price":"1"}`, `{"account":"acct1","symbol":"BTC","orderId":"7","size":"-1"}`} {
		resp, _ = do(t, srv, http.MethodPatch, "/v1/hyperliquid/orders", "k-"+bad, bad)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, bad)
	}
	resp, first := do(t, srv, http.MethodPatch, "/v1/hyperliquid/orders", "k-mod", mod)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	resp, again := do(t, srv, http.MethodPatch, "/v1/hyperliquid/orders", "k-mod", mod)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, first, again)
	assert.Equal(t, int32(1), cc.modified.Load())
	assert.Equal(t, "101", cc.lastMod.Price)
	resp, _ = do(t, srv, http.MethodPatch, "/v1/hyperliquid/orders", "k-other", strings.Replace(mod, "acct1", "someone-else", 1))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp, _ = do(t, plain, http.MethodPatch, "/v1/phoenix/orders", "k-mod", mod)
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)

	resp, _ = do(t, srv, http.MethodPost, "/v1/hyperliquid/accounts/acct1/claim", "k-claim-bad", `{}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodPost, "/v1/hyperliquid/accounts/acct1/claim", "k-claim", `{"symbol":"M1:YES"}`)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = do(t, srv, http.MethodPost, "/v1/hyperliquid/accounts/acct1/claim", "k-claim", `{"symbol":"M1:YES"}`)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, int32(1), cc.claimed.Load())
	resp, _ = do(t, srv, http.MethodPost, "/v1/hyperliquid/accounts/someone-else/claim", "k-claim-other", `{"symbol":"M1:YES"}`)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	resp, _ = do(t, plain, http.MethodPost, "/v1/phoenix/accounts/acct1/claim", "k-claim", `{"symbol":"M1:YES"}`)
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)
}

// TestStopOrderValidation checks a stop order needs a trigger price and only stop orders may carry one.
func TestStopOrderValidation(t *testing.T) {
	srv := newServer(t, &fakeClient{name: venue.Hyperliquid})
	for body, want := range map[string]int{
		`{"account":"acct1","symbol":"BTC","side":"sell","type":"stop","size":"1","triggerPrice":"90"}`:               http.StatusOK,
		`{"account":"acct1","symbol":"BTC","side":"sell","type":"stop","size":"1","triggerPrice":"90","price":"89"}`:  http.StatusOK,
		`{"account":"acct1","symbol":"BTC","side":"sell","type":"stop","size":"1"}`:                                   http.StatusBadRequest,
		`{"account":"acct1","symbol":"BTC","side":"sell","type":"stop","size":"1","triggerPrice":"0"}`:                http.StatusBadRequest,
		`{"account":"acct1","symbol":"BTC","side":"sell","type":"limit","size":"1","price":"90","triggerPrice":"90"}`: http.StatusBadRequest,
		`{"account":"acct1","symbol":"BTC","side":"sell","type":"trailing","size":"1"}`:                               http.StatusBadRequest,
	} {
		resp, _ := do(t, srv, http.MethodPost, "/v1/hyperliquid/quote", "", body)
		assert.Equal(t, want, resp.StatusCode, body)
	}
}

// defaultLeverageFake is a fake venue that sends an order naming no leverage at its own, as Phoenix does.
type defaultLeverageFake struct {
	*fakeClient
	leverage string
}

// DefaultLeverage returns the leverage the fake venue applies to an order that names none.
func (f defaultLeverageFake) DefaultLeverage() string { return f.leverage }

// orderFor returns a limit order body of 1 BTC-USD at 100 for the account, with extra JSON fields appended.
func orderFor(account, side, extra string) string {
	return `{"account":"` + account + `","symbol":"BTC-USD","side":"` + side + `","type":"limit","size":"1","price":"100"` + extra + `}`
}

// doChannel sends a request as doAs does, with the given X-UF-Channel-Token header.
func doChannel(t *testing.T, srv *testServer, token, channel, method, path, key, body string) (*http.Response, string) {
	t.Helper()
	req := newRequest(t, context.Background(), srv, token, method, path, key, body)
	req.Header.Set(httpapi.ChannelTokenHeader, channel)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(b)
}

// newStoreServer starts a test API server that signs API keys in through the fakes and counts agent spending in a fresh test database.
func newStoreServer(t *testing.T, fc *fakeClient, vc venue.Client) *testServer {
	t.Helper()
	_, keys := newKeyFakes(t)
	db := testdb.New(t).DB
	o := serverOpts{keys: keys, cfg: httpapi.Config{Spending: spend.New(db, 0, nil)}}
	if vc != nil {
		o.wrap = func(*fakeClient) venue.Client { return vc }
	}
	return newServerWith(t, fc, o)
}

// agentSpend reads what the given agents counted today with a service token.
func agentSpend(t *testing.T, srv *testServer, agentIDs ...string) httpapi.AgentSpendResponse {
	t.Helper()
	resp, body := doAs(t, srv, serviceToken(t, srv.auth.trusted), http.MethodGet, "/v1/internal/agent-spend?agent_id="+strings.Join(agentIDs, "&agent_id="), "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var out httpapi.AgentSpendResponse
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	return out
}

// TestTradingPolicy checks every trading policy and agent allowance refusal on both the quote and the order route: the agent's channel, its allowed markets, the tier's products, blocked countries, venue pins, leverage caps and the per-order limit. A refused order is never priced, counted or sent, orders that only close a position pass, and login tokens and customers without a policy are not checked.
func TestTradingPolicy(t *testing.T) {
	keyNo := 0
	place := func(t *testing.T, srv *testServer, fc *fakeClient, token, body string) (*http.Response, string) {
		t.Helper()
		keyNo++
		return doAs(t, srv, token, http.MethodPost, "/v1/"+string(fc.name)+"/orders", "policy-"+strconv.Itoa(keyNo), body)
	}
	refused := func(t *testing.T, srv *testServer, fc *fakeClient, token, body, code string) string {
		t.Helper()
		priced, placed, quoted := fc.priced.Load(), fc.placed.Load(), fc.accounts.Load()
		resp, out := doAs(t, srv, token, http.MethodPost, "/v1/"+string(fc.name)+"/quote", "", body)
		requireCode(t, resp, out, http.StatusForbidden, code)
		resp, out = place(t, srv, fc, token, body)
		requireCode(t, resp, out, http.StatusForbidden, code)
		assert.Equal(t, priced, fc.priced.Load(), "a refused order is never priced")
		assert.Equal(t, placed, fc.placed.Load(), "a refused order is never sent")
		assert.Equal(t, quoted, fc.accounts.Load(), "a refused quote never reaches the venue")
		return decodeError(t, out).Error.Message
	}
	allowed := func(t *testing.T, srv *testServer, fc *fakeClient, token, body string) {
		t.Helper()
		resp, out := doAs(t, srv, token, http.MethodPost, "/v1/"+string(fc.name)+"/quote", "", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		resp, out = place(t, srv, fc, token, body)
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
	}

	t.Run("agent channel", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		channel := serviceToken(t, srv.auth.trusted)
		body := orderFor("acct1", "buy", "")
		refused(t, srv, fc, mcpAgent, body, apikey.CodeAgentAccessDenied)
		refused(t, srv, fc, mcpAgent, orderFor("acct1", "sell", `,"reduceOnly":true`), apikey.CodeAgentAccessDenied)
		resp, out := doAs(t, srv, mcpAgent, http.MethodPatch, "/v1/phoenix/orders", "mcp-modify", `{"account":"acct1","symbol":"BTC","orderId":"7","price":"101"}`)
		requireCode(t, resp, out, http.StatusForbidden, apikey.CodeAgentAccessDenied)
		for _, bad := range []string{"not-a-token", srv.token, serviceToken(t, srv.auth.otherAud)} {
			resp, out := doChannel(t, srv, mcpAgent, bad, http.MethodPost, "/v1/phoenix/orders", "bad-"+strconv.Itoa(len(bad)), body)
			requireCode(t, resp, out, http.StatusForbidden, apikey.CodeAgentAccessDenied)
		}
		resp, out = doChannel(t, srv, mcpAgent, channel, http.MethodPost, "/v1/phoenix/quote", "", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		resp, out = doChannel(t, srv, mcpAgent, channel, http.MethodPost, "/v1/phoenix/orders", "mcp-1", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, out)

		allowed(t, srv, fc, apiAgent, body)
		resp, out = doChannel(t, srv, apiAgent, channel, http.MethodPost, "/v1/phoenix/quote", "", body)
		requireCode(t, resp, out, http.StatusForbidden, apikey.CodeAgentAccessDenied)
		resp, out = doChannel(t, srv, apiAgent, channel, http.MethodPost, "/v1/phoenix/orders", "api-1", body)
		requireCode(t, resp, out, http.StatusForbidden, apikey.CodeAgentAccessDenied)
		resp, out = doChannel(t, srv, liveKey, channel, http.MethodPost, "/v1/phoenix/orders", "secret-1", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "only agent keys are held to a channel: "+out)
		resp, out = doChannel(t, srv, freeAgent, channel, http.MethodPost, "/v1/phoenix/orders", "free-1", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "an agent whose reply names no access may use both: "+out)
		assert.EqualValues(t, 4, fc.placed.Load())
	})

	t.Run("agent allowed markets", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		msg := refused(t, srv, fc, marketAgent, orderFor("acct1", "buy", ""), httpapi.CodeAgentMarketNotAllowed)
		assert.Contains(t, msg, "BTC-USD")
		allowed(t, srv, fc, marketAgent, strings.Replace(orderFor("acct1", "buy", ""), "BTC-USD", "ETH-USD", 1))
		allowed(t, srv, fc, marketAgent, orderFor("acct1", "sell", `,"reduceOnly":true`))
		fc.kind = venue.Spot
		refused(t, srv, fc, marketAgent, orderFor("acct1", "buy", ""), httpapi.CodeAgentMarketNotAllowed)
		allowed(t, srv, fc, marketAgent, orderFor("acct1", "sell", ""))
	})

	t.Run("tier products", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		refused(t, srv, fc, liveKey, orderFor("noperps", "buy", ""), httpapi.CodeProductNotAllowedForTier)
		refused(t, srv, fc, liveKey, orderFor("noperps", "sell", ""), httpapi.CodeProductNotAllowedForTier)
		allowed(t, srv, fc, liveKey, orderFor("noperps", "sell", `,"reduceOnly":true`))
		allowed(t, srv, fc, liveKey, orderFor("nospot", "buy", ""))
		fc.kind = venue.Spot
		allowed(t, srv, fc, liveKey, orderFor("noperps", "buy", ""))
		refused(t, srv, fc, liveKey, orderFor("nospot", "buy", ""), httpapi.CodeProductNotAllowedForTier)
		allowed(t, srv, fc, liveKey, orderFor("nospot", "sell", ""))
		fc.kind = venue.Prediction
		allowed(t, srv, fc, liveKey, orderFor("nospot", "buy", ""))
	})

	t.Run("blocked countries", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		refused(t, srv, fc, liveKey, orderFor("blocked", "buy", ""), httpapi.CodeRegionBlocked)
		refused(t, srv, fc, liveKey, orderFor("perpsblocked", "buy", ""), httpapi.CodeRegionBlocked)
		allowed(t, srv, fc, liveKey, orderFor("blocked", "sell", `,"reduceOnly":true`))
		fc.kind = venue.Spot
		refused(t, srv, fc, liveKey, orderFor("blocked", "buy", ""), httpapi.CodeRegionBlocked)
		allowed(t, srv, fc, liveKey, orderFor("blocked", "sell", ""))
		allowed(t, srv, fc, liveKey, orderFor("perpsblocked", "buy", ""))
	})

	t.Run("venue pins", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		msg := refused(t, srv, fc, liveKey, orderFor("pinned", "buy", ""), httpapi.CodeVenuePinned)
		assert.Contains(t, msg, "hyperliquid")
		allowed(t, srv, fc, liveKey, orderFor("pinned", "sell", `,"reduceOnly":true`))
		fc.kind = venue.Spot
		msg = refused(t, srv, fc, liveKey, orderFor("pinned", "buy", ""), httpapi.CodeVenuePinned)
		assert.Contains(t, msg, "jupiter")
		fc.kind = venue.Prediction
		allowed(t, srv, fc, liveKey, orderFor("pinned", "buy", ""))

		on := &fakeClient{name: venue.Hyperliquid, kind: venue.Perp}
		allowed(t, newStoreServer(t, on, nil), on, liveKey, orderFor("pinned", "buy", ""))
	})

	t.Run("venue pins on routed orders", func(t *testing.T) {
		hl := perpVenue(venue.Hyperliquid, "100.00", "99.90", venue.FeeRates{Venue: "0.00045", App: "0.001"})
		phx := perpVenue(venue.Phoenix, "100.05", "99.95", venue.FeeRates{Venue: "0.00035", App: "0"})
		_, keys := newKeyFakes(t)
		db := testdb.New(t).DB
		clients := map[venue.Name]venue.Client{hl.Name(): hl, phx.Name(): phx}
		srv := newServerWith(t, &fakeClient{name: venue.World}, serverOpts{clients: clients, keys: keys, cfg: httpapi.Config{Spending: spend.New(db, 0, nil)}})
		body := `{"instrument":"BTC-PERP","accounts":["0xpinned","SoLpinned"],"side":"buy","size":"0.5","slippage":"0.01"}`

		resp, out := doAs(t, srv, liveKey, http.MethodPost, "/v1/route/quote", "", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		assert.Contains(t, out, `"venue":"hyperliquid","symbol":"BTC"`, "the pinned venue wins although the other is cheaper")
		assert.Contains(t, out, `"code":"venue_pinned"`)

		resp, out = doAs(t, srv, liveKey, http.MethodPost, "/v1/route/orders", "pin-route-1", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		assert.Equal(t, "hyperliquid", resp.Header.Get(httpapi.VenueHeader))
		assert.Len(t, hl.placedOrders(), 1)
		assert.Empty(t, phx.placedOrders())

		hl.state = venue.AccountState{Withdrawable: "0"}
		resp, out = doAs(t, srv, liveKey, http.MethodPost, "/v1/route/orders", "pin-route-2", body)
		requireCode(t, resp, out, http.StatusUnprocessableEntity, httpapi.CodeNoEligibleVenue)
		assert.Contains(t, out, "phoenix: the business pins perps orders to hyperliquid")
		assert.Empty(t, phx.placedOrders(), "a pinned venue that cannot take the order is never swapped for another")

		resp, out = doAs(t, srv, mcpAgent, http.MethodPost, "/v1/route/quote", "", body)
		requireCode(t, resp, out, http.StatusForbidden, apikey.CodeAgentAccessDenied)
		resp, out = doChannel(t, srv, mcpAgent, serviceToken(t, srv.auth.trusted), http.MethodPost, "/v1/route/quote", "", body)
		require.Equal(t, http.StatusOK, resp.StatusCode, "an MCP-only agent may route through the MCP channel: "+out)
	})

	t.Run("leverage caps", func(t *testing.T) {
		fc := &fakeClient{name: venue.Hyperliquid, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		msg := refused(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"11"`), httpapi.CodeLeverageCapExceeded)
		assert.Contains(t, msg, "would use 11x leverage but at most 10x")
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"10"`))
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", ""))
		allowed(t, srv, fc, liveKey, orderFor("capped", "sell", `,"reduceOnly":true,"leverage":"50"`))
		stock := strings.Replace(orderFor("capped", "buy", `,"leverage":"4"`), "BTC-USD", "AAPLx-USD", 1)
		refused(t, srv, fc, liveKey, stock, httpapi.CodeLeverageCapExceeded)
		forex := strings.Replace(orderFor("capped", "buy", `,"leverage":"20"`), "BTC-USD", "EUR-USD", 1)
		allowed(t, srv, fc, liveKey, forex)
		refused(t, srv, fc, liveKey, strings.Replace(forex, `"20"`, `"20.5"`, 1), httpapi.CodeLeverageCapExceeded)
		fc.maxLeverage = "5"
		msg = refused(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"8"`), httpapi.CodeLeverageCapExceeded)
		assert.Contains(t, msg, "at most 5x", "the cap is never above the venue's own")
		fc.kind, fc.maxLeverage = venue.Spot, ""
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"11"`))
	})

	t.Run("venue asset class picks the leverage cap", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp, assetClass: "equities"}
		srv := newStoreServer(t, fc, nil)
		msg := refused(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"4"`), httpapi.CodeLeverageCapExceeded)
		assert.Contains(t, msg, "at most 3x", "a market the venue calls equities is held to the stocks cap whatever its symbol")
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"3"`))
		fc.assetClass = ""
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"10"`))
		msg = refused(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"11"`), httpapi.CodeLeverageCapExceeded)
		assert.Contains(t, msg, "at most 10x", "without a venue class the symbol decides")
	})

	t.Run("venue default leverage", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, defaultLeverageFake{fakeClient: fc, leverage: "20"})
		msg := refused(t, srv, fc, liveKey, orderFor("capped", "buy", ""), httpapi.CodeLeverageCapExceeded)
		assert.Contains(t, msg, "would use 20x leverage but at most 10x")
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", `,"leverage":"10"`))
		allowed(t, srv, fc, liveKey, orderFor("capped", "sell", `,"reduceOnly":true`))
		fc.maxLeverage = "8"
		allowed(t, srv, fc, liveKey, orderFor("capped", "buy", ""))
		fc.maxLeverage = ""
		msg = refused(t, srv, fc, leverageAgent, orderFor("acct1", "buy", ""), httpapi.CodeAgentLeverageExceeded)
		assert.Contains(t, msg, "would use 20x leverage but this agent may use at most 5x")
		allowed(t, srv, fc, liveKey, orderFor("acct1", "buy", ""))
	})

	t.Run("agent leverage", func(t *testing.T) {
		fc := &fakeClient{name: venue.Hyperliquid, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		refused(t, srv, fc, leverageAgent, orderFor("acct1", "buy", `,"leverage":"6"`), httpapi.CodeAgentLeverageExceeded)
		allowed(t, srv, fc, leverageAgent, orderFor("acct1", "buy", `,"leverage":"5"`))
		allowed(t, srv, fc, leverageAgent, orderFor("acct1", "buy", ""))
		refused(t, srv, fc, leverageAgent, orderFor("capped", "buy", `,"leverage":"11"`), httpapi.CodeLeverageCapExceeded)
	})

	t.Run("agent per-order limit prices once and reserves nothing when refused", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, nil)
		over := orderOf("buy", "0.6", "100")
		resp, out := doAs(t, srv, orderAgent, http.MethodPost, "/v1/phoenix/quote", "", over)
		require.Equal(t, http.StatusOK, resp.StatusCode, "a quote moves nothing: "+out)
		resp, out = place(t, srv, fc, orderAgent, over)
		requireCode(t, resp, out, http.StatusForbidden, httpapi.CodeAgentOrderLimitExceeded)
		assert.Equal(t, "this order needs 60.00 USD but the agent may move at most 50.00 USD per order", decodeError(t, out).Error.Message)
		assert.EqualValues(t, 1, fc.priced.Load())
		assert.Zero(t, fc.placed.Load())
		assert.Empty(t, agentSpend(t, srv, orderAgentID).Items, "a refused order counts nothing against the day")

		for range 2 {
			resp, out = place(t, srv, fc, orderAgent, orderOf("buy", "0.5", "100"))
			require.Equal(t, http.StatusOK, resp.StatusCode, out)
		}
		assert.EqualValues(t, 3, fc.priced.Load(), "each order is priced once for both limits")
		assert.Equal(t, []httpapi.AgentSpend{{AgentID: orderAgentID, SpentUSD: "100.00"}}, agentSpend(t, srv, orderAgentID).Items)
		resp, out = place(t, srv, fc, orderAgent, orderOf("buy", "0.1", "100"))
		requireCode(t, resp, out, http.StatusForbidden, httpapi.CodeAgentDailyLimitExceeded)
		resp, out = place(t, srv, fc, orderAgent, orderFor("acct1", "sell", `,"reduceOnly":true`))
		require.Equal(t, http.StatusOK, resp.StatusCode, "a closing order spends nothing: "+out)
	})

	t.Run("login tokens and customers without a policy are not checked", func(t *testing.T) {
		fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
		srv := newStoreServer(t, fc, defaultLeverageFake{fakeClient: fc, leverage: "20"})
		user := srv.auth.userToken(t, "user-b", "capped", "blocked")
		allowed(t, srv, fc, user, orderFor("capped", "buy", `,"leverage":"100"`))
		allowed(t, srv, fc, user, orderFor("blocked", "buy", ""))
		allowed(t, srv, fc, liveKey, orderFor("acct1", "buy", `,"leverage":"100"`))
		allowed(t, srv, fc, liveKey, orderFor("open", "buy", `,"leverage":"100"`))
		allowed(t, srv, fc, freeAgent, orderFor("acct1", "buy", ""))
		assert.Zero(t, fc.marketReads.Load(), "an order nothing restricts needs no market read")
		assert.Zero(t, fc.priced.Load())
	})
}

// TestModifyPolicy checks an API key's order change passes the same trading policy and agent allowances as a new order, on the order as it would stand: the same 403 codes, kept for a replay rather than run again, nothing sent or counted when refused, and a change that only closes a position checked for the agent's channel alone.
func TestModifyPolicy(t *testing.T) {
	setup := func(t *testing.T) (*testServer, *changingClient) {
		t.Helper()
		cc := &changingClient{fakeClient: &fakeClient{name: venue.Phoenix, kind: venue.Perp}}
		return newStoreServer(t, cc.fakeClient, cc), cc
	}
	keyNo := 0
	modify := func(t *testing.T, srv *testServer, token, body string) (*http.Response, string) {
		t.Helper()
		keyNo++
		return doAs(t, srv, token, http.MethodPatch, "/v1/phoenix/orders", "modify-"+strconv.Itoa(keyNo), body)
	}
	change := func(account, symbol, fields string) string {
		return `{"account":"` + account + `","symbol":"` + symbol + `","orderId":"7"` + fields + `}`
	}

	t.Run("agent per-order limit", func(t *testing.T) {
		srv, cc := setup(t)
		over := change("acct1", "BTC-USD", `,"size":"0.6"`)
		resp, out := doAs(t, srv, orderAgent, http.MethodPatch, "/v1/phoenix/orders", "modify-over", over)
		requireCode(t, resp, out, http.StatusForbidden, httpapi.CodeAgentOrderLimitExceeded)
		assert.Equal(t, "this order needs 60.00 USD but the agent may move at most 50.00 USD per order", decodeError(t, out).Error.Message)
		assert.Empty(t, resp.Header.Get(httperror.TransientHeader), "a policy refusal is not transient")
		resp, again := doAs(t, srv, orderAgent, http.MethodPatch, "/v1/phoenix/orders", "modify-over", over)
		requireCode(t, resp, again, http.StatusForbidden, httpapi.CodeAgentOrderLimitExceeded)
		assert.Equal(t, "true", resp.Header.Get(middleware.IdempotencyReplayedHeader), "a policy refusal is stored and replayed")
		assert.Len(t, cc.amended, 1, "the replay never reaches the venue")
		resp, out = modify(t, srv, orderAgent, change("acct1", "BTC-USD", `,"price":"60"`))
		requireCode(t, resp, out, http.StatusForbidden, httpapi.CodeAgentOrderLimitExceeded)
		assert.Zero(t, cc.modified.Load(), "a refused change is never sent")
		assert.Empty(t, agentSpend(t, srv, orderAgentID).Items, "a change counts nothing against the day")

		resp, out = modify(t, srv, orderAgent, change("acct1", "BTC-USD", `,"size":"0.5"`))
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		assert.Equal(t, venue.PlaceOrderRequest{Account: "acct1", Symbol: "BTC-USD", Side: venue.Buy, Type: venue.LimitOrder, Size: "0.5", Price: "100"}, cc.amended[len(cc.amended)-1])
		assert.EqualValues(t, 1, cc.modified.Load())
		assert.Empty(t, agentSpend(t, srv, orderAgentID).Items, "an allowed change counts nothing against the day")
	})

	t.Run("agent allowances and customer policy", func(t *testing.T) {
		srv, cc := setup(t)
		for _, tc := range []struct {
			token, body, code string
		}{
			{marketAgent, change("acct1", "BTC-USD", `,"price":"101"`), httpapi.CodeAgentMarketNotAllowed},
			{mcpAgent, change("acct1", "BTC-USD", `,"price":"101"`), apikey.CodeAgentAccessDenied},
			{liveKey, change("noperps", "BTC-USD", `,"price":"101"`), httpapi.CodeProductNotAllowedForTier},
			{liveKey, change("blocked", "BTC-USD", `,"price":"101"`), httpapi.CodeRegionBlocked},
			{liveKey, change("pinned", "BTC-USD", `,"price":"101"`), httpapi.CodeVenuePinned},
		} {
			resp, out := modify(t, srv, tc.token, tc.body)
			requireCode(t, resp, out, http.StatusForbidden, tc.code)
		}
		assert.Zero(t, cc.modified.Load())
		resp, out := modify(t, srv, marketAgent, change("acct1", "ETH-USD", `,"price":"101"`))
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		resp, out = modify(t, srv, srv.token, change("acct1", "BTC-USD", `,"size":"1000"`))
		require.Equal(t, http.StatusOK, resp.StatusCode, "login tokens are not checked: "+out)
		assert.EqualValues(t, 2, cc.modified.Load())
	})

	t.Run("closing orders pass all but the channel", func(t *testing.T) {
		srv, cc := setup(t)
		cc.closing = true
		for _, token := range []string{marketAgent, orderAgent} {
			resp, out := modify(t, srv, token, change("acct1", "BTC-USD", `,"size":"5"`))
			require.Equal(t, http.StatusOK, resp.StatusCode, out)
		}
		resp, out := modify(t, srv, liveKey, change("blocked", "BTC-USD", `,"size":"5"`))
		require.Equal(t, http.StatusOK, resp.StatusCode, out)
		resp, out = modify(t, srv, mcpAgent, change("acct1", "BTC-USD", `,"size":"5"`))
		requireCode(t, resp, out, http.StatusForbidden, apikey.CodeAgentAccessDenied)
		assert.EqualValues(t, 3, cc.modified.Load())
	})
}

// TestCopyOfRefused checks an order that still sends the removed copyOf field is refused as an unknown field and never placed.
func TestCopyOfRefused(t *testing.T) {
	body := orderFor("acct1", "buy", `,"copyOf":{"traderId":"0193f6a2-0000-7000-8000-0000000000aa","leaderOrderId":"lead-1"}`)
	fc := &fakeClient{name: venue.Phoenix, kind: venue.Perp}
	srv := newStoreServer(t, fc, nil)
	resp, out := doAs(t, srv, liveKey, http.MethodPost, "/v1/phoenix/orders", "copy-1", body)
	requireCode(t, resp, out, http.StatusBadRequest, httperror.CodeBadRequest)
	assert.Contains(t, out, "copyOf")
	assert.Zero(t, fc.placed.Load())
}

// TestInternalReads checks the agent spend read answers service tokens only, validates its input, reports today's spending per agent with unknown agents left out, and answers 503 without its store; copied volume is no longer read here.
func TestInternalReads(t *testing.T) {
	fc := &fakeClient{name: venue.Phoenix}
	srv := newStoreServer(t, fc, nil)
	service := serviceToken(t, srv.auth.untrusted)
	resp, body := doAs(t, srv, agentKey, http.MethodPost, "/v1/phoenix/orders", "spend-1", orderOf("buy", "0.4", "100"))
	require.Equal(t, http.StatusOK, resp.StatusCode, body)

	got := agentSpend(t, srv, strings.ToUpper(limitedAgentID), freeAgentID)
	assert.Equal(t, time.Now().UTC().Format(time.DateOnly), got.Day)
	assert.Equal(t, []httpapi.AgentSpend{{AgentID: limitedAgentID, SpentUSD: "40.00"}}, got.Items)
	resp, body = doAs(t, srv, service, http.MethodGet, "/v1/internal/agent-spend", "", "")
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.JSONEq(t, `{"day":"`+got.Day+`","items":[]}`, body)

	for _, path := range []string{"/v1/internal/agent-spend?agent_id=" + limitedAgentID} {
		for name, token := range map[string]string{"api key": liveKey, "agent key": agentKey, "user token": srv.token} {
			resp, body = doAs(t, srv, token, http.MethodGet, path, "", "")
			require.Equal(t, http.StatusForbidden, resp.StatusCode, name+" "+path+": "+body)
		}
		resp, body = doAs(t, srv, "", http.MethodGet, path, "", "")
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode, body)
	}

	many := strings.Repeat("&agent_id="+limitedAgentID, 201)
	for _, bad := range []string{"/v1/internal/agent-spend?agent_id=bot-1", "/v1/internal/agent-spend?" + many[1:]} {
		resp, body = doAs(t, srv, service, http.MethodGet, bad, "", "")
		requireCode(t, resp, body, http.StatusBadRequest, httperror.CodeBadRequest)
	}
	resp, body = doAs(t, srv, service, http.MethodGet, "/v1/internal/copy-volume?app_id=12", "", "")
	require.Equal(t, http.StatusNotFound, resp.StatusCode, body)

	bare := newServer(t, fc)
	for _, path := range []string{"/v1/internal/agent-spend?agent_id=" + limitedAgentID} {
		resp, body = doAs(t, bare, serviceToken(t, bare.auth.trusted), http.MethodGet, path, "", "")
		requireCode(t, resp, body, http.StatusServiceUnavailable, httpapi.CodeNotConfigured)
	}
}
