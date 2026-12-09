// Claims on Jupiter prediction markets: POST /positions/{positionPubkey}/claim builds the transaction that pays a
// winning position's payout once its market has resolved. Only a position GET /positions marks claimable is claimed;
// the transaction may only call the prediction programs and may move no token out of the account before it is signed.

package jupiterpm

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// claimResponse is the reply of POST /positions/{positionPubkey}/claim: the transaction to sign, its last valid block height and the payout in micro USD.
type claimResponse struct {
	Transaction string  `json:"transaction"`
	TxMeta      *txMeta `json:"txMeta"`
	Position    struct {
		PositionPubkey  string    `json:"positionPubkey"`
		OwnerPubkey     string    `json:"ownerPubkey"`
		ContractsMicro  venue.Num `json:"contractsMicro"`
		PayoutAmountUsd venue.Num `json:"payoutAmountUsd"`
	} `json:"position"`
}

// claimable finds the account's position on the symbol's outcome that Jupiter marks ready to claim.
func (c *Client) claimable(ctx context.Context, account, symbol string) (position, error) {
	ps, err := c.positions(ctx, account, nil)
	if err != nil {
		return position{}, err
	}
	for _, p := range ps {
		if p.symbol() != symbol {
			continue
		}
		if p.Claimed {
			return position{}, fmt.Errorf("jupiter pm: the %s payout was already claimed: %w", symbol, venue.ErrRejected)
		}
		if !p.Claimable {
			return position{}, fmt.Errorf("jupiter pm: the %s position has no payout to claim yet: %w", symbol, venue.ErrRejected)
		}
		return p, nil
	}
	return position{}, fmt.Errorf("jupiter pm: no %s position: %w", symbol, venue.ErrNotFound)
}

// Claim pays out the account's winning position on a resolved market: it has Jupiter build the claim, checks it belongs to the account and moves no token out, and sends it to Solana as a sell of the outcome with no USDC spent.
func (c *Client) Claim(ctx context.Context, req venue.ClaimRequest) (venue.OrderResult, error) {
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: solana client: %w", venue.ErrNotConfigured)
	}
	if _, err := solana.ParseKey(req.Account); err != nil {
		return venue.OrderResult{}, err
	}
	p, err := c.claimable(ctx, req.Account, req.Symbol)
	if err != nil {
		return venue.OrderResult{}, err
	}
	var resp claimResponse
	if err := c.call(ctx, http.MethodPost, "/positions/"+url.PathEscape(p.Pubkey)+"/claim", nil, map[string]string{"ownerPubkey": req.Account}, &resp); err != nil {
		return venue.OrderResult{}, err
	}
	if resp.Position.PositionPubkey != p.Pubkey || resp.Position.OwnerPubkey != req.Account {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: claim names another position or owner: %w", venue.ErrUpstream)
	}
	raw, err := solana.DecodeUnsigned(resp.Transaction, req.Account)
	if err != nil {
		return venue.OrderResult{}, fmt.Errorf("jupiter pm: %w", err)
	}
	policy := solana.Policy{
		AllowedPrograms:     []string{c.cfg.ProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram},
		AllowedSigners:      []string{req.Account, c.cfg.Authority},
		MaxComputeUnitPrice: c.cfg.MaxComputeUnitPrice,
		MaxSOLSpend:         c.cfg.MaxSOLSpendLamports,
	}
	if resp.TxMeta != nil {
		policy.LastValidBlockHeight = resp.TxMeta.LastValidBlockHeight
	}
	ctx = signer.WithTrade(ctx, signer.Swap(req.Symbol, "0"))
	sig, err := c.sol.SendSerialized(ctx, req.Account, raw, policy)
	res, err := solana.SwapOutcome(venue.OrderResult{Venue: venue.JupiterPM, Symbol: req.Symbol, Filled: micro(resp.Position.ContractsMicro), FilledAvg: "1"}, sig, err)
	res.OrderID = p.Pubkey
	if err != nil {
		return res, fmt.Errorf("jupiter pm: %w", err)
	}
	return res, nil
}

// This line stops the build if Client no longer pays out resolved positions.
var _ venue.Claimer = (*Client)(nil)
