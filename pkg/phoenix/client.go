// Package phoenix is the client for the Phoenix perpetuals exchange on Solana. It reads markets, leverage tiers and
// accounts from Phoenix's API and checks every instruction Phoenix builds against the request before the Solana client
// signs and sends it; slippage, compute unit price, SOL spend and leverage are capped by its settings.
package phoenix

import (
	"context"
	"net/http"
	"sync"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// instructionSender is anything that can sign and send a list of Solana instructions for a wallet, alone or through a co-signing relay.
type instructionSender interface {
	SendInstructions(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy) (string, error)
	SendInstructionsVia(ctx context.Context, feePayer string, ixs []solana.Instruction, policy solana.Policy, relay solana.Relay) (string, error)
}

// Client talks to the Phoenix perpetuals exchange: it reads market and account data and places orders.
type Client struct {
	cfg  Config
	base string
	http *http.Client
	sol  instructionSender
	log  *zap.Logger

	arenaOnce sync.Once
	arenas    map[string]map[string]bool
}

// New builds a Phoenix client from its settings, the shared HTTP setup and an optional Solana client.
func New(cfg Config, h venue.HTTP, sol *solana.Client, log *zap.Logger) (*Client, error) {
	base, httpClient, err := h.Client("phoenix api", cfg.APIURL, cfg.APIFallbackURLs)
	if err != nil {
		return nil, err
	}
	c := &Client{cfg: cfg, base: base, http: httpClient, log: log.With(zap.String("venue", string(venue.Phoenix)))}
	if sol != nil {
		c.sol = sol
	}
	return c, nil
}

// Name returns the venue name for Phoenix.
func (c *Client) Name() venue.Name { return venue.Phoenix }

// This line makes the build fail if Client stops meeting the shared venue interface.
var _ venue.Client = (*Client)(nil)
