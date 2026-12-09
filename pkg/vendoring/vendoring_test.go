package vendoring

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// liveKey is the API key token the tests send.
const liveKey = "uf_sk_live_abc.secret"

// fakeVendoring stands in for the vendoring service: it checks the service token and answers with the scripted reply.
type fakeVendoring struct {
	calls atomic.Int32
	reply atomic.Value
	got   atomic.Value
}

// newSigner returns a service token signer for the routing service with a fresh key.
func newSigner(t *testing.T) *auth.Signer {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	s, err := auth.NewSigner("ultrafinance-routing-service", base64.StdEncoding.EncodeToString(seed), "k1")
	require.NoError(t, err)
	return s
}

// setup starts a fake vendoring that trusts only tokens holding vendoring:read from the returned client's signer.
func setup(t *testing.T) (*Client, *fakeVendoring) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	tokens := newSigner(t)
	keys := httptest.NewServer(tokens.JWKSHandler())
	t.Cleanup(keys.Close)
	fetcher, err := auth.NewJWKSFetcher(auth.Issuer{Name: "ultrafinance-routing-service", JWKSURL: keys.URL + auth.JWKSPath, Kind: auth.Service})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fetcher.Close() })
	require.NoError(t, fetcher.FetchOnStartup(context.Background()))

	f := &fakeVendoring{}
	engine := gin.New()
	engine.POST(verifyPath, auth.RequireServiceJWT(auth.NewVerifier(fetcher), "ultrafinance-vendoring-service", ScopeRead), func(c *gin.Context) {
		f.calls.Add(1)
		var body verifyRequest
		require.NoError(t, c.ShouldBindJSON(&body))
		f.got.Store(body)
		f.reply.Load().(func(*gin.Context))(c)
	})
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)
	client, err := New(Config{URL: srv.URL, Audience: "ultrafinance-vendoring-service", Timeout: 5 * time.Second}, tokens, nil)
	require.NoError(t, err)
	return client, f
}

// answer returns a scripted reply with the given status and JSON body.
func answer(status int, body any) func(*gin.Context) {
	return func(c *gin.Context) { c.JSON(status, body) }
}

// TestVerify checks an accepted key, an agent key with its agent and spend limit included, is decoded and checked, refusals become the caller's 401 or 403, and every other answer is ErrUnavailable.
func TestVerify(t *testing.T) {
	ctx := context.Background()
	c, f := setup(t)
	req := apikey.Request{Token: liveKey, IP: "203.0.113.7", Origin: "https://app.example"}
	good := gin.H{"key_id": "uf_sk_live_abc", "app_id": 12, "app_public_id": "app_x", "kind": "secret", "mode": "live", "scopes": []string{"markets:read"}}

	f.reply.Store(answer(http.StatusOK, good))
	k, err := c.Verify(ctx, req)
	require.NoError(t, err)
	require.Equal(t, Key{KeyID: "uf_sk_live_abc", AppID: 12, AppPublicID: "app_x", Kind: "secret", Mode: "live", Scopes: []string{"markets:read"}}, k)
	require.Equal(t, verifyRequest{Token: liveKey, IP: "203.0.113.7", Origin: "https://app.example"}, f.got.Load())

	limit := "250.50"
	f.reply.Store(answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_abc", "app_id": 12, "app_public_id": "app_x", "kind": "agent", "mode": "live", "scopes": []string{"trading:write"}, "agent_id": "agent-1", "agent_spend_limit_usd_day": limit}))
	k, err = c.Verify(ctx, req)
	require.NoError(t, err)
	require.Equal(t, Key{KeyID: "uf_sk_live_abc", AppID: 12, AppPublicID: "app_x", Kind: "agent", Mode: "live", Scopes: []string{"trading:write"}, AgentID: "agent-1", AgentSpendLimitUSDDay: &limit}, k)

	order, leverage := "50", "5"
	f.reply.Store(answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_abc", "app_id": 12, "kind": "agent", "mode": "live", "agent_id": "agent-1", "agent_order_limit_usd": order, "agent_max_leverage": leverage, "agent_allowed_markets": []string{"BTC-PERP"}, "agent_access": apikey.AgentAccessMCP}))
	k, err = c.Verify(ctx, req)
	require.NoError(t, err)
	require.Equal(t, Key{KeyID: "uf_sk_live_abc", AppID: 12, Kind: "agent", Mode: "live", AgentID: "agent-1", AgentOrderLimitUSD: &order, AgentMaxLeverage: &leverage, AgentAllowedMarkets: []string{"BTC-PERP"}, AgentAccess: apikey.AgentAccessMCP}, k)

	refusals := map[string]struct {
		reply  func(*gin.Context)
		status int
		code   string
	}{
		"unknown key":     {answer(http.StatusUnauthorized, gin.H{"code": CodeInvalidAPIKey}), http.StatusUnauthorized, CodeInvalidAPIKey},
		"nested code":     {answer(http.StatusUnauthorized, gin.H{"error": gin.H{"code": CodeInvalidAPIKey}}), http.StatusUnauthorized, CodeInvalidAPIKey},
		"agent expired":   {answer(http.StatusUnauthorized, gin.H{"error": gin.H{"code": apikey.CodeAgentExpired}}), http.StatusUnauthorized, apikey.CodeAgentExpired},
		"address refused": {answer(http.StatusForbidden, gin.H{"error": gin.H{"code": apikey.CodeIPNotAllowed}}), http.StatusForbidden, apikey.CodeIPNotAllowed},
		"website refused": {answer(http.StatusForbidden, gin.H{"code": apikey.CodeOriginNotAllowed}), http.StatusForbidden, apikey.CodeOriginNotAllowed},
	}
	for name, tt := range refusals {
		f.reply.Store(tt.reply)
		_, err := c.Verify(ctx, req)
		he, ok := errors.AsType[*httperror.Error](err)
		require.True(t, ok, name)
		require.Equal(t, tt.status, he.Status, name)
		require.Equal(t, tt.code, he.Code, name)
	}

	broken := map[string]func(*gin.Context){
		"server error":        answer(http.StatusInternalServerError, gin.H{}),
		"our token refused":   answer(http.StatusUnauthorized, gin.H{"error": "unauthorized"}),
		"plain forbidden":     answer(http.StatusForbidden, gin.H{"error": gin.H{"code": "forbidden"}}),
		"other key":           answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_zzz", "app_id": 12, "kind": "secret", "mode": "live"}),
		"no app":              answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_abc", "kind": "secret", "mode": "live"}),
		"unknown mode":        answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_abc", "app_id": 12, "kind": "secret", "mode": "sandbox"}),
		"unknown kind":        answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_abc", "app_id": 12, "kind": "root", "mode": "live"}),
		"undecodable answer":  func(c *gin.Context) { c.String(http.StatusOK, "{") },
		"agent without agent": answer(http.StatusOK, gin.H{"key_id": "uf_sk_live_abc", "app_id": 12, "kind": "agent", "mode": "live"}),
	}
	for name, reply := range broken {
		f.reply.Store(reply)
		_, err := c.Verify(ctx, req)
		require.ErrorIs(t, err, ErrUnavailable, name)
	}

	before := f.calls.Load()
	_, err = c.Verify(ctx, apikey.Request{Token: "eyJhbGciOi.jwt.token"})
	he, ok := errors.AsType[*httperror.Error](err)
	require.True(t, ok)
	require.Equal(t, http.StatusUnauthorized, he.Status)
	require.Equal(t, before, f.calls.Load(), "a token that is not a key is never sent")

	untrusted, err := New(Config{URL: c.base, Audience: "ultrafinance-vendoring-service", Timeout: time.Second}, newSigner(t), nil)
	require.NoError(t, err)
	_, err = untrusted.Verify(ctx, req)
	require.ErrorIs(t, err, ErrUnavailable, "vendoring refusing our token is not the caller's fault")
}

// TestVerifyDown checks a vendoring service that cannot be reached is ErrUnavailable.
func TestVerifyDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c, err := New(Config{URL: srv.URL, Audience: "a", Timeout: time.Second}, newSigner(t), nil)
	require.NoError(t, err)
	_, err = c.Verify(context.Background(), apikey.Request{Token: liveKey})
	require.ErrorIs(t, err, ErrUnavailable)
}

// TestConfig checks the vendoring settings are optional when unset and refused when unsafe.
func TestConfig(t *testing.T) {
	require.NoError(t, Config{}.Validate())
	ok := Config{URL: "https://vendoring.internal", Audience: "v", Timeout: time.Second}
	require.NoError(t, ok.Validate())
	for _, bad := range []Config{
		{URL: "http://vendoring.internal", Audience: "v", Timeout: time.Second},
		{URL: "https://vendoring.internal?x=1", Audience: "v", Timeout: time.Second},
		{URL: "https://vendoring.internal", Timeout: time.Second},
		{URL: "https://vendoring.internal", Audience: "v"},
	} {
		require.Error(t, bad.Validate(), bad.URL)
	}
	require.NoError(t, Config{URL: "http://localhost:8081", Audience: "v", Timeout: time.Second}.Validate())
	_, err := New(ok, nil, nil)
	require.Error(t, err)
}
