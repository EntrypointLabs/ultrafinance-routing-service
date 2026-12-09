// Package keyauth signs callers in with a business API key next to the existing login tokens. A bearer token that
// apikey.KeyIDOf recognises is checked by the vendoring service and cached; any other goes to the JWT guard unchanged.
// Caller holds either kind, gives the rate limit and idempotency principal, checks a key's permissions and that an
// account belongs to one of its business's customers. Every doubt refuses the request: nothing fails open.
package keyauth

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/vendoring"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/wallet"
)

// These are the error codes callers see, how long answers are cached, the cache size, the principal prefix of a key,
// the live mode and the longest account worth asking about.
const (
	CodeInvalidAPIKey     = vendoring.CodeInvalidAPIKey
	CodeInsufficientScope = "insufficient_scope"
	CodeTestKeyReadOnly   = "test_key_read_only"
	CodeAuthUnavailable   = "auth_unavailable"
	PrincipalPrefix       = "apikey|"
	keyPassTTL            = 30 * time.Second
	keyRefusalTTL         = 5 * time.Second
	ownerPassTTL          = 30 * time.Second
	ownerRefusalTTL       = 10 * time.Second
	maxCacheEntries       = 10_000
	modeLive              = "live"
	maxAccountLen         = 128
)

// Key is what the vendoring service says about an accepted API key.
type Key = vendoring.Key

// KeyVerifier checks an API key, as the vendoring client does: a *httperror.Error below 500 is a refusal, any other
// error means no answer.
type KeyVerifier interface {
	Verify(ctx context.Context, req apikey.Request) (Key, error)
}

// Account is what the wallet service says about the customer behind an account: their tier, country and trading policy.
type Account = wallet.Account

// AccountOwners tells whether an address is a wallet of one of an app's customers and what that customer may trade, as the wallet client does.
type AccountOwners interface {
	AccountOf(ctx context.Context, appID int, address string) (Account, bool, error)
}

// ownerResult is a cached ownership check: the customer behind the account, or that it is not the app's.
type ownerResult struct {
	account Account
	owned   bool
}

// callerKey is the private key a signed-in API key caller is saved under on a request.
type callerKey struct{}

// keyResult is a cached key check: the key, or the refusal.
type keyResult struct {
	key     *Key
	refused *httperror.Error
}

// Authenticator checks API keys and account ownership, caching both answers.
type Authenticator struct {
	keys     KeyVerifier
	owners   AccountOwners
	log      *zap.Logger
	verified *ttlCache[keyResult]
	owned    *ttlCache[ownerResult]
}

// New returns an authenticator; a nil keys answers every API key 503 and a nil owners every key's account check 503.
func New(keys KeyVerifier, owners AccountOwners, log *zap.Logger) *Authenticator {
	return &Authenticator{
		keys:     keys,
		owners:   owners,
		log:      cmp.Or(log, zap.NewNop()),
		verified: newTTLCache[keyResult](maxCacheEntries),
		owned:    newTTLCache[ownerResult](maxCacheEntries),
	}
}

// Caller is who is calling: a login token caller with Claims set, or an API key caller with Key set.
type Caller struct {
	Claims *auth.Claims
	Key    *Key
	owners *Authenticator
}

// IsAPIKey reports whether the caller signed in with an API key.
func (c Caller) IsAPIKey() bool {
	return c.Key != nil
}

// Principal names the caller for rate limits and idempotency: apikey|<app_id> for a key, issuer|subject for a token.
func (c Caller) Principal() string {
	switch {
	case c.Key != nil:
		return PrincipalPrefix + strconv.Itoa(c.Key.AppID)
	case c.Claims != nil:
		return c.Claims.Issuer + "|" + c.Claims.Subject
	}
	return ""
}

// Allow checks an API key may use a route needing scope: a test key may not write and the key must hold the scope.
// Login token callers pass, as they always have.
func (c Caller) Allow(scope string) error {
	switch {
	case c.Key == nil && c.Claims != nil:
		return nil
	case c.Key == nil:
		return httperror.Unauthorized("unauthorized")
	case strings.HasSuffix(scope, ":write") && !live(c.Key):
		return httperror.New(http.StatusForbidden, CodeTestKeyReadOnly, "test keys may read but not write")
	case scope == "" || !slices.Contains(c.Key.Scopes, scope):
		return httperror.New(http.StatusForbidden, CodeInsufficientScope, "this key lacks the "+scope+" permission")
	}
	return nil
}

// Authorize checks the caller may act on account: a token caller by its own wallets, a key caller only on wallets of
// its own business's customers. It returns auth.ErrForbidden when not, and a 503 when ownership cannot be checked.
func (c Caller) Authorize(ctx context.Context, account string) error {
	switch {
	case c.Key != nil:
		_, err := c.owners.account(ctx, c.Key.AppID, account)
		return err
	case c.Claims != nil && c.Claims.CanActOn(account):
		return nil
	}
	return auth.ErrForbidden
}

// Account returns the customer behind an account of the key's own business with their tier, country and trading policy, from the same cached answer Authorize uses; it refuses as Authorize does, and a caller without a key has none.
func (c Caller) Account(ctx context.Context, account string) (Account, error) {
	if c.Key == nil {
		return Account{}, auth.ErrForbidden
	}
	return c.owners.account(ctx, c.Key.AppID, account)
}

// live reports whether a key is a live key; anything that is not clearly live counts as a test key.
func live(k *Key) bool {
	return k.Mode == modeLive && !strings.Contains(k.KeyID, "_test_")
}

// CallerFrom returns the caller saved on the request by the API key check or the login token guard.
func CallerFrom(c *gin.Context) (Caller, bool) {
	if v, ok := c.Get(callerKey{}); ok {
		caller, ok := v.(Caller)
		return caller, ok && caller.Key != nil
	}
	if claims, ok := auth.ClaimsFrom(c); ok {
		return Caller{Claims: claims}, true
	}
	return Caller{}, false
}

// Principal returns the signed-in caller's principal, or "" when nobody signed in.
func Principal(c *gin.Context) string {
	caller, _ := CallerFrom(c)
	return caller.Principal()
}

// Authorize checks the signed-in caller may act on account.
func Authorize(c *gin.Context, account string) error {
	caller, ok := CallerFrom(c)
	if !ok {
		return auth.ErrForbidden
	}
	return caller.Authorize(c.Request.Context(), account)
}

// RequireScope lets a request through only when its caller may use a route needing scope.
func RequireScope(scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		caller, ok := CallerFrom(c)
		if !ok {
			httperror.Write(c, httperror.Unauthorized("unauthorized"))
			return
		}
		if err := caller.Allow(scope); err != nil {
			writeError(c, err)
			return
		}
		c.Next()
	}
}

// Middleware checks an API key bearer token with the vendoring service and hands any other request to jwt.
func (a *Authenticator) Middleware(jwt gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		token, ok := auth.ExtractBearer(c.Request)
		if _, isKey := apikey.KeyIDOf(token); !ok || !isKey {
			jwt(c)
			return
		}
		req, _ := apikey.FromHTTP(c.Request, c.ClientIP())
		caller, err := a.VerifyToken(c.Request.Context(), req)
		if err != nil {
			a.logger().Info("api key refused", zap.Error(err), zap.String("method", c.Request.Method), zap.String("path", c.Request.URL.Path))
			writeError(c, err)
			return
		}
		c.Set(callerKey{}, caller)
		c.Next()
	}
}

// VerifyToken checks the API key in req, using the cache, and returns its caller. Refusals are 401 invalid_api_key or
// 403 ip_not_allowed / origin_not_allowed; when the vendoring service gives no clear answer it is 503 auth_unavailable.
func (a *Authenticator) VerifyToken(ctx context.Context, req apikey.Request) (Caller, error) {
	if _, ok := apikey.KeyIDOf(req.Token); !ok {
		return Caller{}, httperror.New(http.StatusUnauthorized, CodeInvalidAPIKey, "invalid API key")
	}
	if a == nil || a.keys == nil {
		return Caller{}, unavailable(nil)
	}
	id := verifyCacheKey(req)
	if r, ok := a.verified.get(id); ok {
		return a.result(r)
	}
	k, err := a.keys.Verify(ctx, req)
	if he, ok := errors.AsType[*httperror.Error](err); ok && he.Status < http.StatusInternalServerError {
		a.verified.put(id, keyResult{refused: he}, keyRefusalTTL)
		return Caller{}, he
	}
	if err != nil {
		a.log.Error("api key check unavailable; refusing the request", zap.Error(err))
		return Caller{}, unavailable(err)
	}
	if k.Kind == apikey.KindPublishable {
		k.Scopes = slices.DeleteFunc(slices.Clone(k.Scopes), func(s string) bool { return !slices.Contains(apikey.ReadScopes, s) })
	}
	r := keyResult{key: &k}
	a.verified.put(id, r, keyPassTTL)
	return a.result(r)
}

// result turns a key check into a caller or its refusal.
func (a *Authenticator) result(r keyResult) (Caller, error) {
	if r.refused != nil {
		return Caller{}, r.refused
	}
	return Caller{Key: r.key, owners: a}, nil
}

// account returns the customer of app appID behind account, using the cache, or auth.ErrForbidden when it is not theirs.
func (a *Authenticator) account(ctx context.Context, appID int, account string) (Account, error) {
	if account == "" || len(account) > maxAccountLen {
		return Account{}, auth.ErrForbidden
	}
	if a == nil || a.owners == nil {
		return Account{}, unavailable(nil)
	}
	id := strconv.Itoa(appID) + "|" + account
	r, hit := a.owned.get(id)
	if !hit {
		acct, owned, err := a.owners.AccountOf(ctx, appID, account)
		if err != nil {
			a.log.Error("account ownership check unavailable; refusing the request", zap.Error(err), zap.Int("app_id", appID))
			return Account{}, unavailable(err)
		}
		r = ownerResult{account: acct, owned: owned}
		ttl := ownerRefusalTTL
		if owned {
			ttl = ownerPassTTL
		}
		a.owned.put(id, r, ttl)
	}
	if !r.owned {
		return Account{}, auth.ErrForbidden
	}
	return r.account, nil
}

// logger returns the authenticator's logger, or a no-op one on a nil authenticator.
func (a *Authenticator) logger() *zap.Logger {
	if a == nil {
		return zap.NewNop()
	}
	return a.log
}

// verifyCacheKey hashes everything a key check depends on, so cached answers never hold the token itself.
func verifyCacheKey(req apikey.Request) string {
	sum := sha256.Sum256([]byte(req.Token + "\x00" + req.IP + "\x00" + req.Origin + "\x00" + req.BundleID))
	return string(sum[:])
}

// unavailable is the 503 sent when a key or account cannot be checked.
func unavailable(err error) *httperror.Error {
	return httperror.New(http.StatusServiceUnavailable, CodeAuthUnavailable, "API key check unavailable").Wrap(err)
}

// writeError sends err as the JSON error reply, asking for a bearer token on a 401.
func writeError(c *gin.Context, err error) {
	he, ok := errors.AsType[*httperror.Error](err)
	if !ok {
		he = httperror.Forbidden("forbidden")
	}
	if he.Status == http.StatusUnauthorized {
		c.Header("WWW-Authenticate", "Bearer")
	}
	httperror.Write(c, he)
}
