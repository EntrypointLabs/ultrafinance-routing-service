// Package wallet has the wallet service sign customers' Hyperliquid actions and Solana transactions with their wallets.
// This file holds the shared client and the Hyperliquid half: it keeps the business and customer behind an account and
// the builder fee for builderTTL, sends the packed action and nonce with a hyperliquid:sign token, resends the same body
// on a network error or 5xx after a doubling pause capped at maxRetryWait (the wallet replays the stored signature),
// checks the signature recovers to the account, and turns every refusal into a venue error.

package wallet

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/worker"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the scopes the routing service's token carries, and the wallet's refusal code and headers for leverage.
const (
	ScopeRead            = "wallet:read"
	ScopeHyperliquidSign = "hyperliquid:sign"
	ScopeSolanaSign      = "solana:sign"
	codeLeverageAboveCap = "leverage_above_cap"
	headerLeverageAsset  = "X-Leverage-Asset"
	headerLeverageCap    = "X-Leverage-Cap"
	codeBuilderFee       = "builder_fee_mismatch"
	headerBuilderAddress = "X-Builder-Address"
	headerBuilderFee     = "X-Builder-Fee"
	maxReplyBytes        = 1 << 20
	builderTTL           = 30 * time.Second
	maxRetryWait         = 5 * time.Second
)

// Config holds where the wallet service is, the audience its tokens need, and how long and how often to try.
type Config struct {
	URL      string        `env:"WALLET_URL"`
	Audience string        `env:"WALLET_AUDIENCE" envDefault:"ultrafinance-wallet-service"`
	Timeout  time.Duration `env:"WALLET_TIMEOUT" envDefault:"10s"`
	Retries  int           `env:"WALLET_RETRIES" envDefault:"2"`
	Backoff  time.Duration `env:"WALLET_RETRY_BACKOFF" envDefault:"200ms"`
}

// Validate checks the wallet settings when a wallet URL is set; without one, Hyperliquid and Solana writes are not configured.
func (c Config) Validate() error {
	if c.URL == "" {
		return nil
	}
	var errs []error
	u, err := url.Parse(c.URL)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		errs = append(errs, errors.New("WALLET_URL must be a plain https URL"))
	} else if u.Scheme != "https" && (u.Scheme != "http" || !isLocal(u.Hostname())) {
		errs = append(errs, errors.New("WALLET_URL must be https, or http on localhost"))
	}
	if c.Audience == "" {
		errs = append(errs, errors.New("WALLET_AUDIENCE must not be empty"))
	}
	if c.Timeout <= 0 || c.Backoff <= 0 {
		errs = append(errs, errors.New("WALLET_TIMEOUT and WALLET_RETRY_BACKOFF must be positive"))
	}
	if c.Retries < 0 || c.Retries > 5 {
		errs = append(errs, errors.New("WALLET_RETRIES must be between 0 and 5"))
	}
	return errors.Join(errs...)
}

// isLocal reports whether host is this machine.
func isLocal(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// Client names each account's builder fee to the Hyperliquid client, which reads it through signer.BuilderSource.
var _ signer.BuilderSource = (*Client)(nil)

// customer is the business and customer behind one account, as the wallet service's lookups name them.
type customer struct {
	AppID      int    `json:"app_id"`
	CustomerID string `json:"customer_id"`
}

// signPath returns the wallet service route that signs for this customer on the given chain.
func (o customer) signPath(chain string) string {
	return "/internal/v1/apps/" + strconv.Itoa(o.AppID) + "/customers/" + url.PathEscape(o.CustomerID) + "/" + chain + "/sign"
}

// valid reports whether the lookup named a business and a customer.
func (o customer) valid() error {
	if o.AppID < 1 || o.CustomerID == "" {
		return fmt.Errorf("%w: wallet returned no customer for the account", venue.ErrUpstream)
	}
	return nil
}

// route says which chain a wallet call is for and what a 409 from it means.
type route struct {
	chain    string
	conflict error
}

// These are the two chains the wallet service signs for.
var (
	hyperliquidRoute = route{chain: "Hyperliquid", conflict: signer.ErrNonceReused}
	solanaRoute      = route{chain: "Solana", conflict: venue.ErrRejected}
)

// owner is the business and customer behind one Hyperliquid account, and the builder fee its orders carry.
type owner struct {
	customer
	Builder *struct {
		Address string `json:"address"`
		Fee     int    `json:"fee"`
	} `json:"builder"`
}

// cachedBuilder is an account's builder fee and when it was read.
type cachedBuilder struct {
	fee *signer.BuilderFee
	at  time.Time
}

// signView is the wallet's reply to a sign request.
type signView struct {
	Account   string `json:"account"`
	Type      string `json:"type"`
	Nonce     int64  `json:"nonce"`
	Signature struct {
		R string `json:"r"`
		S string `json:"s"`
		V int    `json:"v"`
	} `json:"signature"`
}

// errorView is the error body the wallet service answers with.
type errorView struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Client calls the wallet service to have customers' Hyperliquid actions and Solana transactions signed.
type Client struct {
	base     string
	http     *http.Client
	retries  int
	backoff  time.Duration
	accounts sync.Map
	builders sync.Map
	solana   sync.Map
}

// New returns a client that authenticates with service tokens from tokens; base may be nil for the default transport.
func New(cfg Config, tokens *auth.Signer, base http.RoundTripper) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.URL == "" || tokens == nil {
		return nil, fmt.Errorf("%w: wallet service URL and service signing key are required", signer.ErrNotConfigured)
	}
	return &Client{
		base:    strings.TrimRight(cfg.URL, "/"),
		http:    &http.Client{Timeout: cfg.Timeout, Transport: auth.Transport(tokens, cfg.Audience, base, ScopeRead, ScopeHyperliquidSign, ScopeSolanaSign)},
		retries: cfg.Retries,
		backoff: cfg.Backoff,
	}, nil
}

// SignHyperliquid has the customer behind req.Account sign the action and checks the signature is theirs.
func (c *Client) SignHyperliquid(ctx context.Context, req signer.HyperliquidRequest) (signer.HyperliquidSignature, error) {
	o, err := c.owner(ctx, req.Account)
	if err != nil {
		return signer.HyperliquidSignature{}, err
	}
	body, err := json.Marshal(map[string]any{"action": base64.StdEncoding.EncodeToString(req.Action), "nonce": req.Nonce})
	if err != nil {
		return signer.HyperliquidSignature{}, fmt.Errorf("wallet: encode sign request: %w", err)
	}
	var out signView
	if err := c.call(ctx, hyperliquidRoute, http.MethodPost, o.signPath("hyperliquid"), body, &out); err != nil {
		var mismatch signer.BuilderFeeMismatchError
		if errors.As(err, &mismatch) {
			c.builders.Store(strings.ToLower(req.Account), cachedBuilder{fee: mismatch.Want, at: time.Now()})
		}
		return signer.HyperliquidSignature{}, err
	}
	sig := signer.HyperliquidSignature{R: out.Signature.R, S: out.Signature.S, V: out.Signature.V}
	if !strings.EqualFold(out.Account, req.Account) || out.Nonce != req.Nonce {
		return signer.HyperliquidSignature{}, fmt.Errorf("%w: wallet signed for another account or nonce", venue.ErrUpstream)
	}
	if err := verify(req.TypedData, sig, req.Account); err != nil {
		return signer.HyperliquidSignature{}, err
	}
	return sig, nil
}

// owner returns the business and customer behind account, asking the wallet service the first time.
func (c *Client) owner(ctx context.Context, account string) (owner, error) {
	if o, ok := c.accounts.Load(strings.ToLower(account)); ok {
		return o.(owner), nil
	}
	return c.lookup(ctx, account)
}

// BuilderFor returns the builder fee account's orders carry, reading it from the wallet service once it is older than builderTTL.
func (c *Client) BuilderFor(ctx context.Context, account string) (*signer.BuilderFee, error) {
	if b, ok := c.builders.Load(strings.ToLower(account)); ok && time.Since(b.(cachedBuilder).at) < builderTTL {
		return b.(cachedBuilder).fee, nil
	}
	if _, err := c.lookup(ctx, account); err != nil {
		return nil, err
	}
	b, _ := c.builders.Load(strings.ToLower(account))
	return b.(cachedBuilder).fee, nil
}

// lookup asks the wallet service for the business, customer and builder fee behind account and keeps them.
func (c *Client) lookup(ctx context.Context, account string) (owner, error) {
	key := strings.ToLower(account)
	var o owner
	if err := c.call(ctx, hyperliquidRoute, http.MethodGet, "/internal/v1/hyperliquid/accounts/"+url.PathEscape(account), nil, &o); err != nil {
		return owner{}, err
	}
	if err := o.valid(); err != nil {
		return owner{}, err
	}
	var fee *signer.BuilderFee
	if o.Builder != nil {
		fee = &signer.BuilderFee{Address: o.Builder.Address, Fee: o.Builder.Fee}
	}
	c.accounts.Store(key, o)
	c.builders.Store(key, cachedBuilder{fee: fee, at: time.Now()})
	return o, nil
}

// call sends one request, resending the same body on a network error or 5xx, and decodes a 2xx reply into out.
func (c *Client) call(ctx context.Context, r route, method, path string, body []byte, out any) error {
	var last error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return errors.Join(last, ctx.Err())
			case <-time.After(c.retryWait(attempt)):
			}
		}
		status, header, data, err := c.send(ctx, method, path, body)
		if err != nil {
			last = fmt.Errorf("%w: wallet service: %v", venue.ErrUpstream, err)
			continue
		}
		if status >= http.StatusOK && status < http.StatusMultipleChoices {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("%w: wallet service: undecodable reply", venue.ErrUpstream)
			}
			return nil
		}
		last = refusal(r, status, header, data)
		if status < http.StatusInternalServerError {
			return last
		}
	}
	return last
}

// retryWait returns the pause before the given retry: the configured backoff, doubled per retry after the first, at most maxRetryWait.
func (c *Client) retryWait(attempt int) time.Duration {
	return worker.Backoff(c.backoff, maxRetryWait, attempt)
}

// send makes one HTTP request and reads at most maxReplyBytes of the reply.
func (c *Client) send(ctx context.Context, method, path string, body []byte) (int, http.Header, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, venue.RedactURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, resp.Header, data, nil
}

// refusal turns a wallet service error reply on the given route into the error the venue client understands.
func refusal(r route, status int, header http.Header, data []byte) error {
	var e errorView
	_ = json.Unmarshal(data, &e)
	msg := e.Error.Message
	if msg == "" {
		msg = http.StatusText(status)
	}
	switch {
	case status == http.StatusConflict:
		return fmt.Errorf("%w: %s", r.conflict, msg)
	case status == http.StatusUnprocessableEntity && e.Error.Code == codeLeverageAboveCap:
		asset, errA := strconv.Atoi(header.Get(headerLeverageAsset))
		limit, errC := strconv.Atoi(header.Get(headerLeverageCap))
		if errA != nil || errC != nil {
			return fmt.Errorf("%w: %s", venue.ErrRejected, msg)
		}
		return signer.LeverageAboveCapError{Asset: asset, Cap: limit, Message: msg}
	case status == http.StatusUnprocessableEntity && e.Error.Code == codeBuilderFee:
		if header.Get(headerBuilderAddress) == "" {
			return signer.BuilderFeeMismatchError{Message: msg}
		}
		fee, err := strconv.Atoi(header.Get(headerBuilderFee))
		if err != nil || fee < 1 {
			return fmt.Errorf("%w: %s", venue.ErrUpstream, msg)
		}
		return signer.BuilderFeeMismatchError{Want: &signer.BuilderFee{Address: header.Get(headerBuilderAddress), Fee: fee}, Message: msg}
	case status == http.StatusUnprocessableEntity, status == http.StatusLocked:
		return fmt.Errorf("%w: refused by the business's rules: %s", venue.ErrRejected, msg)
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: account is not a customer account with a live %s wallet", venue.ErrRejected, r.chain)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("%w: wallet service signing rate limit, retry after %ss", venue.ErrUpstream, header.Get("Retry-After"))
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return fmt.Errorf("%w: wallet service refused our service token (%d)", signer.ErrNotConfigured, status)
	}
	return fmt.Errorf("%w: wallet service answered %d: %s", venue.ErrUpstream, status, msg)
}

// verify checks sig over typedData recovers to account, so a wrong wallet or network never reaches Hyperliquid.
func verify(typedData []byte, sig signer.HyperliquidSignature, account string) error {
	var td apitypes.TypedData
	if err := json.Unmarshal(typedData, &td); err != nil {
		return fmt.Errorf("wallet: decode typed data: %w", err)
	}
	digest, _, err := apitypes.TypedDataAndHash(td)
	if err != nil {
		return fmt.Errorf("wallet: hash typed data: %w", err)
	}
	r, errR := hexutil.Decode(sig.R)
	s, errS := hexutil.Decode(sig.S)
	if errR != nil || errS != nil || len(r) != 32 || len(s) != 32 || (sig.V != 27 && sig.V != 28) {
		return fmt.Errorf("%w: wallet returned a malformed signature", venue.ErrUpstream)
	}
	pub, err := crypto.SigToPub(digest, append(append(r, s...), byte(sig.V-27)))
	if err != nil || !strings.EqualFold(crypto.PubkeyToAddress(*pub).Hex(), account) {
		return fmt.Errorf("%w: wallet signature does not recover to the account", venue.ErrUpstream)
	}
	return nil
}

// This line makes the build fail if Client stops meeting the Hyperliquid signer contract.
var _ signer.Hyperliquid = (*Client)(nil)
