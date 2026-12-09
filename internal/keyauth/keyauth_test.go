package keyauth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/stretchr/testify/require"
)

// stubKeys answers every key check with the same key or error and counts the checks.
type stubKeys struct {
	key   Key
	err   error
	calls atomic.Int32
}

// Verify returns the stub's key or error.
func (s *stubKeys) Verify(context.Context, apikey.Request) (Key, error) {
	s.calls.Add(1)
	return s.key, s.err
}

// stubOwners says app 12 owns acct1 and errors when told to.
type stubOwners struct {
	err   error
	calls atomic.Int32
}

// AccountOf names a tier 2 customer in NG behind app 12's acct1 and nobody behind any other account.
func (s *stubOwners) AccountOf(_ context.Context, appID int, address string) (Account, bool, error) {
	s.calls.Add(1)
	if appID != 12 || address != "acct1" {
		return Account{}, false, s.err
	}
	return Account{CustomerID: "c1", Tier: 2, Country: "NG"}, true, s.err
}

// requireCode checks err is an API error with the given status and code.
func requireCode(t *testing.T, err error, status int, code string) {
	t.Helper()
	he, ok := errors.AsType[*httperror.Error](err)
	require.True(t, ok, "%v", err)
	require.Equal(t, status, he.Status)
	require.Equal(t, code, he.Code)
}

// TestAllow checks a test key may never write, a key needs the scope, and login token callers pass as before.
func TestAllow(t *testing.T) {
	all := []string{apikey.ScopeMarketsRead, apikey.ScopeTradingRead, apikey.ScopeTradingWrite}
	liveKey := Caller{Key: &Key{KeyID: "uf_sk_live_a", AppID: 12, Mode: "live", Scopes: all}}
	testKey := Caller{Key: &Key{KeyID: "uf_sk_test_a", AppID: 12, Mode: "test", Scopes: all}}
	oddKey := Caller{Key: &Key{KeyID: "uf_sk_test_a", AppID: 12, Mode: "live", Scopes: all}}
	readKey := Caller{Key: &Key{KeyID: "uf_pk_live_a", AppID: 12, Mode: "live", Scopes: []string{apikey.ScopeMarketsRead}}}

	require.NoError(t, liveKey.Allow(apikey.ScopeTradingWrite))
	require.NoError(t, testKey.Allow(apikey.ScopeTradingRead))
	requireCode(t, testKey.Allow(apikey.ScopeTradingWrite), http.StatusForbidden, CodeTestKeyReadOnly)
	requireCode(t, oddKey.Allow(apikey.ScopeTradingWrite), http.StatusForbidden, CodeTestKeyReadOnly)
	requireCode(t, readKey.Allow(apikey.ScopeTradingRead), http.StatusForbidden, CodeInsufficientScope)
	requireCode(t, readKey.Allow(""), http.StatusForbidden, CodeInsufficientScope)
	require.NoError(t, Caller{Claims: &auth.Claims{Subject: "u"}}.Allow(apikey.ScopeTradingWrite))
	requireCode(t, Caller{}.Allow(apikey.ScopeMarketsRead), http.StatusUnauthorized, httperror.CodeUnauthorized)

	require.Equal(t, "apikey|12", liveKey.Principal())
	require.Equal(t, "iss|sub", Caller{Claims: &auth.Claims{Issuer: "iss", Subject: "sub"}}.Principal())
	require.Empty(t, Caller{}.Principal())
}

// TestVerifyToken checks key answers are cached for both passes and refusals, outages are not cached, and a
// publishable key keeps only read permissions.
func TestVerifyToken(t *testing.T) {
	ctx := context.Background()
	keys := &stubKeys{key: Key{KeyID: "uf_pk_live_a", AppID: 12, Kind: apikey.KindPublishable, Mode: "live", Scopes: []string{apikey.ScopeMarketsRead, apikey.ScopeTradingWrite}}}
	a := New(keys, &stubOwners{}, nil)
	req := apikey.Request{Token: "uf_pk_live_a.s", IP: "203.0.113.7"}
	for range 3 {
		caller, err := a.VerifyToken(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []string{apikey.ScopeMarketsRead}, caller.Key.Scopes)
	}
	require.EqualValues(t, 1, keys.calls.Load())
	_, err := a.VerifyToken(ctx, apikey.Request{Token: req.Token, IP: "198.51.100.1"})
	require.NoError(t, err)
	require.EqualValues(t, 2, keys.calls.Load(), "another address is checked again")

	refused := &stubKeys{err: apikey.Refusal(apikey.ErrIPNotAllowed)}
	a = New(refused, nil, nil)
	for range 2 {
		_, err := a.VerifyToken(ctx, req)
		requireCode(t, err, http.StatusForbidden, apikey.CodeIPNotAllowed)
	}
	require.EqualValues(t, 1, refused.calls.Load())

	down := &stubKeys{err: errors.New("connection refused")}
	a = New(down, nil, nil)
	for range 2 {
		_, err := a.VerifyToken(ctx, req)
		requireCode(t, err, http.StatusServiceUnavailable, CodeAuthUnavailable)
	}
	require.EqualValues(t, 2, down.calls.Load())

	_, err = a.VerifyToken(ctx, apikey.Request{Token: "eyJ.jwt.token"})
	requireCode(t, err, http.StatusUnauthorized, CodeInvalidAPIKey)
	_, err = (*Authenticator)(nil).VerifyToken(ctx, req)
	requireCode(t, err, http.StatusServiceUnavailable, CodeAuthUnavailable)
}

// TestAuthorize checks a key acts only on its own app's customer wallets, answers are cached with the customer's
// facts, and an ownership outage or missing wallet service refuses rather than allows.
func TestAuthorize(t *testing.T) {
	ctx := context.Background()
	owners := &stubOwners{}
	a := New(&stubKeys{}, owners, nil)
	mine := Caller{Key: &Key{AppID: 12}, owners: a}
	other := Caller{Key: &Key{AppID: 13}, owners: a}
	for range 2 {
		require.NoError(t, mine.Authorize(ctx, "acct1"))
		require.ErrorIs(t, mine.Authorize(ctx, "acct2"), auth.ErrForbidden)
		require.ErrorIs(t, other.Authorize(ctx, "acct1"), auth.ErrForbidden)
	}
	require.EqualValues(t, 3, owners.calls.Load())
	require.ErrorIs(t, mine.Authorize(ctx, ""), auth.ErrForbidden)
	require.ErrorIs(t, mine.Authorize(ctx, string(make([]byte, maxAccountLen+1))), auth.ErrForbidden)
	require.EqualValues(t, 3, owners.calls.Load(), "empty and oversized accounts are never sent")

	acct, err := mine.Account(ctx, "acct1")
	require.NoError(t, err)
	require.Equal(t, Account{CustomerID: "c1", Tier: 2, Country: "NG"}, acct)
	_, err = mine.Account(ctx, "acct2")
	require.ErrorIs(t, err, auth.ErrForbidden)
	_, err = Caller{Claims: &auth.Claims{Subject: "u"}}.Account(ctx, "acct1")
	require.ErrorIs(t, err, auth.ErrForbidden, "only a key caller has an account of its business")
	require.EqualValues(t, 3, owners.calls.Load(), "the account's facts come from the cached ownership answer")

	owners.err = errors.New("wallet down")
	requireCode(t, mine.Authorize(ctx, "acct3"), http.StatusServiceUnavailable, CodeAuthUnavailable)
	requireCode(t, Caller{Key: &Key{AppID: 12}, owners: New(nil, nil, nil)}.Authorize(ctx, "acct1"), http.StatusServiceUnavailable, CodeAuthUnavailable)
	requireCode(t, Caller{Key: &Key{AppID: 12}}.Authorize(ctx, "acct1"), http.StatusServiceUnavailable, CodeAuthUnavailable)
	require.ErrorIs(t, Caller{}.Authorize(ctx, "acct1"), auth.ErrForbidden)
}

// TestCacheBounded checks the cache never holds more than its limit, drops expired entries and expires values.
func TestCacheBounded(t *testing.T) {
	c := newTTLCache[int](10)
	for i := range 100 {
		c.put(strconv.Itoa(i), i, time.Minute)
		require.LessOrEqual(t, len(c.items), 10)
	}
	v, ok := c.get("99")
	require.True(t, ok)
	require.Equal(t, 99, v)

	c.put("short", 1, -time.Second)
	_, ok = c.get("short")
	require.False(t, ok, "an expired value is not served")
}
