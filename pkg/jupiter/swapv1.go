// Deprecated Swap V1 (Metis) path, kept only as a short-lived fallback behind JUPITER_SWAP_API=v1 in case Swap V2
// misbehaves in production; it is to be removed once V2 has run cleanly on mainnet. GET /swap/v1/quote prices the
// swap and echoes the platform fee, and POST /swap/v1/swap turns that quote into a whole unsigned transaction. Every
// check on the quote and the transaction is the shared one in trading.go and route.go.

package jupiter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// swapV1 is Jupiter's Swap V1 quote and swap calls. Deprecated: Jupiter no longer maintains Swap V1; remove it once Swap V2 has run cleanly in production.
type swapV1 struct {
	c *Client
}

// priorityFee caps the priority fee Jupiter adds to a Swap V1 transaction.
type priorityFee struct {
	PriorityLevelWithMaxLamports struct {
		PriorityLevel string `json:"priorityLevel"`
		MaxLamports   uint64 `json:"maxLamports"`
	} `json:"priorityLevelWithMaxLamports"`
}

// swapRequest asks Swap V1 to turn a quote into a transaction for the user.
type swapRequest struct {
	QuoteResponse             json.RawMessage `json:"quoteResponse"`
	UserPublicKey             string          `json:"userPublicKey"`
	WrapAndUnwrapSol          bool            `json:"wrapAndUnwrapSol"`
	DynamicComputeUnitLimit   bool            `json:"dynamicComputeUnitLimit"`
	PrioritizationFeeLamports priorityFee     `json:"prioritizationFeeLamports"`
	FeeAccount                string          `json:"feeAccount,omitempty"`
}

// swapResponse is Swap V1's reply with the unsigned swap transaction.
type swapResponse struct {
	SwapTransaction      string `json:"swapTransaction"`
	LastValidBlockHeight uint64 `json:"lastValidBlockHeight"`
}

// echoesFee reports that a Swap V1 quote shows the platform fee it charges.
func (swapV1) echoesFee() bool { return true }

// quote asks Swap V1 for an exact-in quote limited to liquid intermediate tokens and keeps the raw reply for the swap call.
func (s swapV1) quote(ctx context.Context, p *swapPlan) error {
	q := p.quoteQuery()
	q.Set("swapMode", exactIn)
	q.Set("restrictIntermediateTokens", "true")
	if err := s.c.call(ctx, http.MethodGet, "/swap/v1/quote", q, nil, &p.raw); err != nil {
		return err
	}
	if err := json.Unmarshal(p.raw, &p.quote); err != nil {
		return fmt.Errorf("jupiter: decode quote: %w", venue.ErrUpstream)
	}
	return nil
}

// transaction has Swap V1 build the quoted swap for the user, paying our fee account when there is a fee, with Jupiter's priority fee capped at JUPITER_MAX_PRIORITY_FEE_LAMPORTS, and returns it with its last valid block height.
func (s swapV1) transaction(ctx context.Context, p swapPlan) ([]byte, uint64, error) {
	body := swapRequest{QuoteResponse: p.raw, UserPublicKey: p.account, DynamicComputeUnitLimit: true}
	if p.feeBps > 0 {
		body.FeeAccount = s.c.feeAccount
	}
	body.PrioritizationFeeLamports.PriorityLevelWithMaxLamports.PriorityLevel = priorityLevel
	body.PrioritizationFeeLamports.PriorityLevelWithMaxLamports.MaxLamports = s.c.cfg.MaxPriorityFee
	var swap swapResponse
	if err := s.c.call(ctx, http.MethodPost, "/swap/v1/swap", nil, body, &swap); err != nil {
		return nil, 0, err
	}
	raw, err := solana.DecodeUnsigned(swap.SwapTransaction, p.account)
	if err != nil {
		return nil, 0, fmt.Errorf("jupiter: %w", err)
	}
	return raw, swap.LastValidBlockHeight, nil
}
