// Package jupiterpm is the Jupiter prediction market venue. Client wires the Prediction Market API, the cached event
// catalog and the Solana client; HTTP calls go through the shared venue endpoint, which adds x-api-key when JUPITER_API_KEY
// is set, caps the reply at JUPITER_PM_MAX_RESPONSE_BYTES and turns an error reply into a venue error with a safe code.
package jupiterpm

import (
	"context"
	"encoding/json"
	"net/url"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// solanaAPI is the part of the Solana client used to send transactions and read token balances.
type solanaAPI interface {
	SendSerialized(ctx context.Context, account string, unsignedTx []byte, policy solana.Policy) (string, error)
	TokenBalances(ctx context.Context, owner string, programID string) ([]solana.TokenBalance, error)
}

// Client talks to Jupiter's Prediction Market API and the Solana network, and reads fills the platform booked.
type Client struct {
	venue.Recorded
	cfg Config
	api venue.Endpoint
	sol solanaAPI
	log *zap.Logger
	cat *venue.Cache[*catalog]
}

// New creates a Jupiter prediction market client with an optional Solana client.
func New(cfg Config, h venue.HTTP, sol *solana.Client, log *zap.Logger) (*Client, error) {
	c := &Client{Recorded: venue.Recorded{Venue: venue.JupiterPM}, cfg: cfg, log: log.With(zap.String("venue", string(venue.JupiterPM)))}
	c.cat = venue.NewCache(cfg.CatalogTTL, c.loadCatalog, func(err error) {
		c.log.Warn("jupiter pm catalog refresh failed, serving stale", zap.Error(err))
	})
	base, hc, err := h.Client("jupiter pm api", cfg.APIURL, cfg.APIFallbackURLs)
	if err != nil {
		return nil, err
	}
	c.api = venue.Endpoint{Base: base, HTTP: hc, Key: cfg.APIKey, MaxBytes: cfg.MaxResponseBytes}
	if sol != nil {
		c.sol = sol
	}
	return c, nil
}

// Name returns the venue name for Jupiter prediction markets.
func (c *Client) Name() venue.Name { return venue.JupiterPM }

// call sends a request to the Prediction Market API, with an optional JSON body, and decodes the JSON reply into out.
func (c *Client) call(ctx context.Context, method, path string, q url.Values, in, out any) error {
	return c.api.CallJSON(ctx, venue.JupiterPM, c.cfg.Timeout, method, path, q, in, out, newAPIError)
}

// newAPIError builds an error from a Prediction Market API reply, keeping its code only if it looks safe.
func newAPIError(status int, body []byte) error {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(body, &e)
	return venue.NewAPIError(venue.JupiterPM, status, e.Code, false)
}

// micro turns a micro USD or micro contract amount into a decimal, or empty when it is missing or not a number.
func micro(raw venue.Num) string {
	return venue.FromUnits(string(raw), microDecimals)
}

// price turns a micro USD price into a decimal, or empty when it is missing or zero, which Jupiter sends for no price.
func price(raw venue.Num) string {
	if p := micro(raw); p != "0" {
		return p
	}
	return ""
}

// This line stops the build if Client no longer matches the venue client interface.
var _ venue.Client = (*Client)(nil)

// Capabilities says Jupiter prediction markets take market orders, list pending orders, pay out resolved positions and serve the fills the platform booked; Jupiter offers no cancel.
func (c *Client) Capabilities() venue.Capabilities {
	caps := venue.SwapCapabilities()
	caps.OpenOrders, caps.Claim = true, true
	return caps
}
