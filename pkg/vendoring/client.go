// Package vendoring asks the vendoring service whether a business API key may be used, with POST
// /internal/v1/api-keys/verify and this service's own token. A clear refusal comes back as the caller's 401 or 403;
// anything else, such as a network error, a 5xx or a refusal of our own token, is ErrUnavailable, so callers fail closed.
package vendoring

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the scope this service's token carries, the verify route, the code of a refused key and the reply limit.
const (
	ScopeRead         = "vendoring:read"
	verifyPath        = "/internal/v1/api-keys/verify"
	CodeInvalidAPIKey = "invalid_api_key"
	maxReplyBytes     = 64 << 10
)

var ErrUnavailable = errors.New("vendoring: api key check unavailable")

// Config holds where the vendoring service is, the audience its tokens need and how long one check may take.
type Config struct {
	URL      string        `env:"VENDORING_URL"`
	Audience string        `env:"VENDORING_AUDIENCE" envDefault:"ultrafinance-vendoring-service"`
	Timeout  time.Duration `env:"VENDORING_TIMEOUT" envDefault:"5s"`
}

// Validate checks the vendoring settings when a URL is set; without one, every API key is answered 503.
func (c Config) Validate() error {
	if c.URL == "" {
		return nil
	}
	var errs []error
	if err := venue.CheckServiceURL("VENDORING_URL", c.URL); err != nil {
		errs = append(errs, err)
	}
	if c.Audience == "" {
		errs = append(errs, errors.New("VENDORING_AUDIENCE must not be empty"))
	}
	if c.Timeout <= 0 {
		errs = append(errs, errors.New("VENDORING_TIMEOUT must be positive"))
	}
	return errors.Join(errs...)
}

// Key is what the vendoring service says about a key it accepted; an agent key also names its agent and, when the agent has them, its daily and per-order limits in USD, its highest leverage, the markets it may open orders in and the channel it may be used on.
type Key struct {
	KeyID                 string   `json:"key_id"`
	AppID                 int      `json:"app_id"`
	AppPublicID           string   `json:"app_public_id"`
	Kind                  string   `json:"kind"`
	Mode                  string   `json:"mode"`
	Scopes                []string `json:"scopes"`
	AgentID               string   `json:"agent_id,omitempty"`
	AgentSpendLimitUSDDay *string  `json:"agent_spend_limit_usd_day,omitempty"`
	AgentOrderLimitUSD    *string  `json:"agent_order_limit_usd,omitempty"`
	AgentMaxLeverage      *string  `json:"agent_max_leverage,omitempty"`
	AgentAllowedMarkets   []string `json:"agent_allowed_markets,omitempty"`
	AgentAccess           string   `json:"agent_access,omitempty"`
}

// verifyRequest is the body of a verify call.
type verifyRequest struct {
	Token    string `json:"token"`
	IP       string `json:"ip"`
	Origin   string `json:"origin"`
	BundleID string `json:"bundle_id"`
}

// errorView reads an error code sent either at the top level or inside an error object.
type errorView struct {
	Code  string          `json:"code"`
	Error json.RawMessage `json:"error"`
}

// Client calls the vendoring service to check API keys.
type Client struct {
	base string
	http *http.Client
}

// New returns a client that authenticates with service tokens from tokens; base may be nil for the default transport.
func New(cfg Config, tokens *auth.Signer, base http.RoundTripper) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.URL == "" || tokens == nil {
		return nil, errors.New("vendoring: VENDORING_URL and AUTH_SIGNING_KEY are required")
	}
	return &Client{
		base: strings.TrimRight(cfg.URL, "/"),
		http: &http.Client{Timeout: cfg.Timeout, Transport: auth.Transport(tokens, cfg.Audience, base, ScopeRead)},
	}, nil
}

// Verify asks the vendoring service about the key in req. It returns the key, a *httperror.Error for a key that is
// refused, or an error wrapping ErrUnavailable when no clear answer came back.
func (c *Client) Verify(ctx context.Context, req apikey.Request) (Key, error) {
	keyID, ok := apikey.KeyIDOf(req.Token)
	if !ok {
		return Key{}, httperror.New(http.StatusUnauthorized, CodeInvalidAPIKey, "invalid API key")
	}
	body, err := json.Marshal(verifyRequest{Token: req.Token, IP: req.IP, Origin: req.Origin, BundleID: req.BundleID})
	if err != nil {
		return Key{}, fmt.Errorf("%w: encode request: %w", ErrUnavailable, err)
	}
	status, data, err := c.send(ctx, body)
	if err != nil {
		return Key{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	switch status {
	case http.StatusOK:
		return decodeKey(data, keyID)
	case http.StatusUnauthorized, http.StatusForbidden:
		if refused := refusal(status, errorCode(data)); refused != nil {
			return Key{}, refused
		}
	}
	return Key{}, fmt.Errorf("%w: vendoring answered %d", ErrUnavailable, status)
}

// send posts one verify request and reads at most maxReplyBytes of the reply.
func (c *Client) send(ctx context.Context, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+verifyPath, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, venue.RedactURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, data, nil
}

// decodeKey reads an accepted key and checks it is complete, names its agent when it is an agent key, and is the key that was sent.
func decodeKey(data []byte, keyID string) (Key, error) {
	var k Key
	if err := json.Unmarshal(data, &k); err != nil {
		return Key{}, fmt.Errorf("%w: undecodable reply", ErrUnavailable)
	}
	if k.KeyID != keyID || k.AppID < 1 || (k.Mode != "live" && k.Mode != "test") {
		return Key{}, fmt.Errorf("%w: incomplete or mismatched key in reply", ErrUnavailable)
	}
	switch k.Kind {
	case apikey.KindAgent:
		if k.AgentID == "" {
			return Key{}, fmt.Errorf("%w: agent key without its agent in reply", ErrUnavailable)
		}
		return k, nil
	case apikey.KindSecret, apikey.KindPublishable:
		return k, nil
	}
	return Key{}, fmt.Errorf("%w: unknown key kind in reply", ErrUnavailable)
}

// errorCode returns the error code in a vendoring error reply, or "" when there is none.
func errorCode(data []byte) string {
	var e errorView
	if json.Unmarshal(data, &e) != nil {
		return ""
	}
	if e.Code != "" {
		return e.Code
	}
	var inner struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(e.Error, &inner) != nil {
		return ""
	}
	return inner.Code
}

// refusal turns a vendoring 401 or 403 about the caller's key into the caller's answer; nil means vendoring refused
// our own token instead, which is not the caller's fault.
func refusal(status int, code string) *httperror.Error {
	switch {
	case status == http.StatusUnauthorized && code == CodeInvalidAPIKey:
		return httperror.New(http.StatusUnauthorized, CodeInvalidAPIKey, "invalid API key")
	case status == http.StatusUnauthorized && code == apikey.CodeAgentExpired:
		return apikey.Refusal(apikey.ErrAgentExpired)
	case status == http.StatusForbidden && code == apikey.CodeIPNotAllowed:
		return apikey.Refusal(apikey.ErrIPNotAllowed)
	case status == http.StatusForbidden && code == apikey.CodeOriginNotAllowed:
		return apikey.Refusal(apikey.ErrOriginNotAllowed)
	}
	return nil
}
