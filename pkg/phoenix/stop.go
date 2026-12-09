// Stop orders on Phoenix: a trigger order that closes an open position, built by /v1/ix/place-position-conditional-order
// as one place_position_conditional_order (conditional_order.rs) with a single stop-loss leg. The leg is priced in ticks
// here and checked leg by leg before signing, as bracket legs are.

package phoenix

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// positionConditionalPath builds a trigger order on an open position; it answers with a bare list of instructions.
const positionConditionalPath = "/v1/ix/place-position-conditional-order"

// placeStop places a stop that closes part of an open position once the price crosses TriggerPrice: a sell stop under a long, a buy stop over a short.
func (c *Client) placeStop(ctx context.Context, req venue.PlaceOrderRequest) (venue.OrderResult, error) {
	if req.Account == "" || req.Symbol == "" {
		return venue.OrderResult{}, fmt.Errorf("%w: account and symbol required", venue.ErrInvalidOrder)
	}
	if _, err := toSide(req.Side); err != nil {
		return venue.OrderResult{}, err
	}
	if req.TakeProfit != "" || req.StopLoss != "" {
		return venue.OrderResult{}, fmt.Errorf("%w: a stop order carries no take-profit or stop-loss", venue.ErrInvalidOrder)
	}
	size, err := parsePositive("size", req.Size)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("%w: phoenix solana client", venue.ErrNotConfigured)
	}
	m, err := c.MarketConfig(ctx, req.Symbol)
	if err != nil {
		return venue.OrderResult{}, err
	}
	lots, err := baseLots(size, m)
	if err != nil {
		return venue.OrderResult{}, err
	}
	leg, err := c.stopLeg(req, m)
	if err != nil {
		return venue.OrderResult{}, err
	}
	sub, err := c.stopSubaccount(ctx, req, lots)
	if err != nil {
		return venue.OrderResult{}, err
	}
	want := orderExpectation{side: sideBid, baseLots: lots, orderbook: m.MarketPubkey, stopLoss: leg}
	if req.Side == venue.Buy {
		want.side = sideAsk
	}
	body := positionConditionalBody{
		Authority:             req.Account,
		TraderPDAIndex:        c.cfg.TraderPDAIndex,
		TraderSubaccountIndex: sub,
		IsIsolated:            sub != crossMarginSubaccount,
		Symbol:                baseSymbol(req.Symbol),
		NumBaseLots:           lots,
	}
	body.GreaterTrigger, body.LessTrigger = want.triggerRequests()
	var res []apiInstruction
	if err := c.post(ctx, positionConditionalPath, body, &res); err != nil {
		return venue.OrderResult{}, err
	}
	ixs, err := c.toInstructions(req.Account, res)
	if err != nil {
		return venue.OrderResult{}, err
	}
	pdas, err := newTraderPDAs(req.Account, c.cfg.ProgramID, c.cfg.TraderPDAIndex)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.verifyStop(req.Account, ixs, want, pdas.at(sub)); err != nil {
		return venue.OrderResult{}, err
	}
	ctx = signer.WithTrade(ctx, signer.PerpOrder(baseSymbol(req.Symbol), "", "", true))
	return c.send(ctx, req.Account, ixs, c.policy(req.Account), venue.OrderResult{
		Venue:    venue.Phoenix,
		Symbol:   baseSymbol(req.Symbol),
		ClientID: req.ClientID,
		Status:   statusSubmitted,
	})
}

// stopLeg prices a stop's one leg in ticks, executing as a limit at Price when set and otherwise as an IOC the order's slippage past the trigger.
func (c *Client) stopLeg(req venue.PlaceOrderRequest, m MarketConfig) (*triggerOrder, error) {
	direction := byte(triggerLess)
	if req.Side == venue.Buy {
		direction = triggerGreater
	}
	if strings.TrimSpace(req.TriggerPrice) == "" {
		return nil, fmt.Errorf("%w: a stop order needs a triggerPrice", venue.ErrInvalidOrder)
	}
	var slip *big.Rat
	if req.Price == "" {
		var err error
		if slip, err = c.slippage(req.Slippage); err != nil {
			return nil, err
		}
	}
	leg, err := bracketLeg(req.TriggerPrice, direction, req.Side, slip, m)
	if err != nil || req.Price == "" {
		return leg, err
	}
	limit, err := parsePositive("price", req.Price)
	if err != nil {
		return nil, err
	}
	exact, err := exactTicks(limit, m)
	if err != nil {
		return nil, err
	}
	if leg.executionTicks, err = boundTicks(exact, new(big.Rat), req.Side, m); err != nil {
		return nil, err
	}
	return leg, nil
}

// stopSubaccount finds the one subaccount whose position this stop closes, and refuses a stop larger than that position.
func (c *Client) stopSubaccount(ctx context.Context, req venue.PlaceOrderRequest, lots uint64) (int, error) {
	state, err := c.traderState(ctx, req.Account)
	if err != nil {
		return 0, err
	}
	found := []int{}
	var held uint64
	for _, sa := range state.Snapshot.Subaccounts {
		for _, p := range sa.Positions {
			if baseSymbol(p.Symbol) != baseSymbol(req.Symbol) {
				continue
			}
			short := strings.HasPrefix(p.BasePositionLots, "-")
			n, err := strconv.ParseUint(strings.TrimPrefix(p.BasePositionLots, "-"), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("%w: phoenix position size %q is not a whole number of lots", venue.ErrUpstream, p.BasePositionLots)
			}
			if n == 0 || short != (req.Side == venue.Buy) {
				continue
			}
			found, held = append(found, sa.SubaccountIndex), n
		}
	}
	switch {
	case len(found) == 0:
		return 0, fmt.Errorf("%w: no open %s position for a %s stop to close", venue.ErrInvalidOrder, baseSymbol(req.Symbol), req.Side)
	case len(found) > 1:
		return 0, fmt.Errorf("%w: %d subaccounts hold a %s position this stop could close", venue.ErrInvalidOrder, len(found), baseSymbol(req.Symbol))
	case found[0] < 0 || found[0] > 255:
		return 0, fmt.Errorf("%w: phoenix subaccount index %d is out of range", venue.ErrUpstream, found[0])
	case lots > held:
		return 0, fmt.Errorf("%w: stop size %d lots exceeds the %d lot position", venue.ErrInvalidOrder, lots, held)
	}
	return found[0], nil
}

// verifyStop refuses Phoenix's transaction unless it holds one place_position_conditional_order with exactly our leg on the position's trader account, and nothing else but account creation.
func (c *Client) verifyStop(authority string, ixs []solana.Instruction, want orderExpectation, trader string) error {
	pdas, err := newTraderPDAs(authority, c.cfg.ProgramID, c.cfg.TraderPDAIndex)
	if err != nil {
		return err
	}
	placed := 0
	legs := map[byte]int{}
	for i, ix := range ixs {
		if ix.ProgramID != c.cfg.ProgramID {
			continue
		}
		if len(ix.Data) < 8 {
			return refuse(i, "has no instruction tag")
		}
		switch [8]byte(ix.Data[:8]) {
		case discPlacePositionConditional:
			placed++
			if err := checkConditional(i, ix, false, want, pdas, authority, legs); err != nil {
				return err
			}
			if ix.Accounts[4].Pubkey != trader {
				return refuse(i, "places the stop on another trader account")
			}
		case discCreateConditionalOrders:
		default:
			return refuse(i, "is not an instruction a stop order may carry")
		}
	}
	if placed != 1 {
		return fmt.Errorf("%w: phoenix transaction has %d stop instructions, want 1", venue.ErrUpstream, placed)
	}
	if _, sl := want.legDirections(); legs[sl] != 1 {
		return fmt.Errorf("%w: phoenix transaction places the stop %d times, want 1", venue.ErrUpstream, legs[sl])
	}
	return nil
}
