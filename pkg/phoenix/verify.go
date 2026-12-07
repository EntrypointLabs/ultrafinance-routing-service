// Checks the instructions Phoenix's API builds for an order or a cancel before anything is signed: it decodes the order
// packet (also inside a limit order with conditionals) and compares side, size, price bound, reduce-only and fill limits;
// a trigger leg is allowed only for a requested take-profit or stop-loss, once each, closing the order with exactly the
// size, trigger, order kind and execution ticks we sent; it caps target leverage, keeps collateral moves between the wallet's own trader
// accounts and refuses any other Phoenix instruction; a cancel may hold only the one requested conditional order cancel.

package phoenix

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// orderAccountsMin is the fewest accounts a place order instruction has: log group, market group, one index and buffer account, orderbook and spline.
const orderAccountsMin = 10

// withConditionalsAccountsMin is the fewest accounts create_place_limit_order_with_conditionals_ix in conditional_order.rs
// builds: program, log authority, global config, wallet, trader, perp asset map, one index and buffer account, then
// orderbook, spline, payer, conditional orders account and system program.
const withConditionalsAccountsMin = 13

// These are the orderKind strings a ConditionalTriggerRequest takes, from order_tickets.rs's order_kind_api_string.
const (
	orderKindIOC   = "ioc"
	orderKindLimit = "limit"
)

// These are the fewest accounts each conditional order instruction has in conditional_order.rs, with one trader index
// and one active trader buffer account.
const (
	attachedAccountsMin = 11
	positionAccountsMin = 13
)

// fullPosition is the size_percent of a position conditional order that closes the whole position.
const fullPosition = 100

// These are cancel_conditional_order's account count and data length (tag, index, two disable flags) in conditional_order.rs.
const (
	cancelAccounts = 7
	cancelDataLen  = 8 + 3
)

// orderExpectation is what the order instruction in Phoenix's transaction must say.
type orderExpectation struct {
	side           byte
	baseLots       uint64
	priceTicks     uint64
	market         bool
	postOnly       bool
	reduceOnly     bool
	maxLeverageBps uint64
	orderbook      string
	takeProfit     *triggerOrder
	stopLoss       *triggerOrder
}

// sideInstructions are the Phoenix instructions an isolated order may carry besides the order itself, from rise-public's tx_builder.
var sideInstructions = [][8]byte{
	discTransferCollateral,
	discTransferChildToParent,
	discSyncParentToChild,
	discRegisterTrader,
	discCreateConditionalOrders,
	discPlaceAttachedConditional,
	discPlacePositionConditional,
}

// collateralMoves are the side instructions that move collateral between two trader accounts named at accounts 4 and 5.
var collateralMoves = [][8]byte{discTransferCollateral, discTransferChildToParent, discSyncParentToChild}

// expectedOrder works out the lots, price bound in ticks and leverage cap the order instruction must match.
func (c *Client) expectedOrder(req venue.PlaceOrderRequest, body placeOrderBody, m MarketConfig) (orderExpectation, error) {
	want := orderExpectation{
		side:       sideBid,
		market:     req.Type == venue.MarketOrder,
		postOnly:   req.TIF == venue.ALO,
		reduceOnly: req.ReduceOnly,
		orderbook:  m.MarketPubkey,
	}
	if req.Side == venue.Sell {
		want.side = sideAsk
	}
	size, _ := new(big.Rat).SetString(body.Quantity.String())
	lots := new(big.Rat).Mul(size, pow10(m.BaseLotsDecimals))
	if !lots.IsInt() || !lots.Num().IsUint64() {
		return orderExpectation{}, fmt.Errorf("%w: size must be a whole number of %s lots", venue.ErrInvalidOrder, lotSize(m.BaseLotsDecimals))
	}
	want.baseLots = lots.Num().Uint64()
	lev, _ := new(big.Rat).SetString(body.TargetLeverage.String())
	want.maxLeverageBps = ceilUint(lev.Mul(lev, big.NewRat(leverageBpsPerX, 1)))
	if body.Price != nil {
		price, _ := new(big.Rat).SetString(body.Price.String())
		ticks, err := priceBoundTicks(price, new(big.Rat), req.Side, m)
		if err != nil {
			return orderExpectation{}, err
		}
		want.priceTicks = ticks
	}
	if req.TakeProfit == "" && req.StopLoss == "" {
		return want, nil
	}
	maxSlip, ok := parseDecimal(c.cfg.MaxSlippage)
	if !ok || maxSlip.Sign() <= 0 || maxSlip.Cmp(big.NewRat(1, 1)) >= 0 {
		return orderExpectation{}, fmt.Errorf("%w: phoenix max slippage must be in (0,1)", venue.ErrNotConfigured)
	}
	closing := venue.Sell
	if req.Side == venue.Sell {
		closing = venue.Buy
	}
	tp, sl := want.legDirections()
	var err error
	if want.takeProfit, err = bracketLeg(req.TakeProfit, tp, closing, nil, m); err != nil {
		return orderExpectation{}, err
	}
	if want.stopLoss, err = bracketLeg(req.StopLoss, sl, closing, maxSlip, m); err != nil {
		return orderExpectation{}, err
	}
	return want, nil
}

// bracketLeg works out the leg we send for a requested take-profit or stop-loss price, or nil when none was requested:
// its trigger rounded to a tick as order_price_to_ticks rounds the closing side, and, with slip, an IOC executing no
// further than slip past the trigger, else a limit executing at the trigger.
func bracketLeg(price string, direction byte, closing venue.Side, slip *big.Rat, m MarketConfig) (*triggerOrder, error) {
	if price == "" {
		return nil, nil
	}
	p, err := parsePositive("trigger price", price)
	if err != nil {
		return nil, err
	}
	exact, err := exactTicks(p, m)
	if err != nil {
		return nil, err
	}
	leg := triggerOrder{slot: direction, direction: direction, side: sideBid, kind: legKindLimit}
	if closing == venue.Sell {
		leg.side = sideAsk
	}
	if leg.triggerTicks, err = boundTicks(exact, new(big.Rat), closing, m); err != nil {
		return nil, err
	}
	leg.executionTicks = leg.triggerTicks
	if slip != nil {
		leg.kind = legKindIOC
		if leg.executionTicks, err = boundTicks(new(big.Rat).SetUint64(leg.triggerTicks), slip, closing, m); err != nil {
			return nil, err
		}
	}
	return &leg, nil
}

// triggerRequests renders the expected take-profit and stop-loss as the greater and less triggers sent to Phoenix.
func (w orderExpectation) triggerRequests() (greater, less *conditionalTrigger) {
	for _, leg := range []*triggerOrder{w.takeProfit, w.stopLoss} {
		if leg == nil {
			continue
		}
		t := &conditionalTrigger{Side: "bid", OrderKind: orderKindLimit, TriggerPriceInTicks: leg.triggerTicks, ExecutionPriceInTicks: leg.executionTicks}
		if leg.side == sideAsk {
			t.Side = "ask"
		}
		if leg.kind == legKindIOC {
			t.OrderKind = orderKindIOC
		}
		if leg.direction == triggerGreater {
			greater = t
		} else {
			less = t
		}
	}
	return greater, less
}

// ceilUint rounds a non-negative number up to a whole u64, saturating at the u64 maximum.
func ceilUint(r *big.Rat) uint64 {
	q, rem := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsUint64() {
		return ^uint64(0)
	}
	return q.Uint64()
}

// verifyOrder refuses Phoenix's transaction unless it holds exactly one order matching want and nothing unexpected.
func (c *Client) verifyOrder(authority string, ixs []solana.Instruction, want orderExpectation) error {
	pdas, err := newTraderPDAs(authority, c.cfg.ProgramID, c.cfg.TraderPDAIndex)
	if err != nil {
		return err
	}
	orders := 0
	legs := map[byte]int{}
	for i, ix := range ixs {
		if ix.ProgramID != c.cfg.ProgramID {
			continue
		}
		if len(ix.Data) < 8 {
			return refuse(i, "has no instruction tag")
		}
		disc := [8]byte(ix.Data[:8])
		switch {
		case disc == discPlaceMarketOrder || disc == discPlaceLimitOrder || disc == discPlaceLimitWithConditionals:
			orders++
			triggers, err := checkOrderInstruction(i, ix, disc, want, pdas, authority)
			if err != nil {
				return err
			}
			if err := checkLegs(i, triggers, want, legs); err != nil {
				return err
			}
		case disc == discPlaceAttachedConditional || disc == discPlacePositionConditional:
			if err := checkConditional(i, ix, disc == discPlaceAttachedConditional, want, pdas, authority, legs); err != nil {
				return err
			}
		case disc == discWithdrawToTargetLeverage:
			if len(ix.Data) != 16 {
				return refuse(i, "target leverage is malformed")
			}
			if bps := binary.LittleEndian.Uint64(ix.Data[8:]); bps > want.maxLeverageBps {
				return refuse(i, fmt.Sprintf("targets %d bps of leverage, max %d", bps, want.maxLeverageBps))
			}
		case slices.Contains(collateralMoves, disc):
			if err := checkOwnMove(i, ix, pdas, authority); err != nil {
				return err
			}
		case !slices.Contains(sideInstructions, disc):
			return refuse(i, "is not an instruction an order may carry")
		}
	}
	if orders != 1 {
		return fmt.Errorf("%w: phoenix transaction has %d order instructions, want 1", venue.ErrUpstream, orders)
	}
	tp, sl := want.legDirections()
	for _, leg := range []struct {
		name      string
		direction byte
		requested *triggerOrder
	}{{"take-profit", tp, want.takeProfit}, {"stop-loss", sl, want.stopLoss}} {
		if leg.requested != nil && legs[leg.direction] != 1 {
			return fmt.Errorf("%w: phoenix transaction places the requested %s %d times, want 1", venue.ErrUpstream, leg.name, legs[leg.direction])
		}
	}
	return nil
}

// legDirections returns the trigger direction of the order's take-profit and stop-loss: a long takes profit above its
// price and stops out below it, a short the other way round.
func (w orderExpectation) legDirections() (byte, byte) {
	if w.side == sideBid {
		return triggerGreater, triggerLess
	}
	return triggerLess, triggerGreater
}

// checkConditional decodes one conditional order instruction and refuses it unless it is signed for the authority's own
// trader account on the order's market, sizes a position one as the whole order or position, and its legs pass checkLegs.
func checkConditional(i int, ix solana.Instruction, attached bool, want orderExpectation, pdas *traderPDAs, authority string, legs map[byte]int) error {
	minAccounts, signerAt, traderAt := positionAccountsMin, 3, 4
	if attached {
		minAccounts, signerAt, traderAt = attachedAccountsMin, 4, 3
	}
	if len(ix.Accounts) < minAccounts {
		return refuse(i, "places a conditional order with too few accounts")
	}
	orderbook := ix.Accounts[len(ix.Accounts)-5]
	if attached {
		orderbook = ix.Accounts[5]
	}
	signer, trader := ix.Accounts[signerAt], ix.Accounts[traderAt]
	if !signer.IsSigner || signer.Pubkey != authority || !pdas.referenced([]accountMeta{{Pubkey: trader.Pubkey}}) {
		return refuse(i, "places a conditional order not signed for the authority's trader account")
	}
	if want.orderbook != "" && orderbook.Pubkey != want.orderbook {
		return refuse(i, "places a conditional order on another market")
	}
	c, err := decodeConditional(ix.Data[8:], attached)
	if err != nil {
		return refuse(i, err.Error())
	}
	if !attached && !(c.hasSizeLots && !c.hasSizePercent && c.sizeLots == want.baseLots) &&
		!(c.hasSizePercent && !c.hasSizeLots && c.sizePercent == fullPosition) {
		return refuse(i, "places a conditional order for another size")
	}
	return checkLegs(i, c.triggers, want, legs)
}

// checkLegs refuses any trigger leg that is not exactly a take-profit or stop-loss we sent: its slot, closing side,
// trigger, order kind and execution price in ticks; it counts each leg in legs by direction.
func checkLegs(i int, triggers []triggerOrder, want orderExpectation, legs map[byte]int) error {
	tp, _ := want.legDirections()
	for _, leg := range triggers {
		name, requested := "stop-loss", want.stopLoss
		if leg.direction == tp {
			name, requested = "take-profit", want.takeProfit
		}
		switch {
		case leg.direction != leg.slot:
			return refuse(i, "places a conditional leg in the wrong trigger slot")
		case requested == nil:
			return refuse(i, "places a "+name+" the request did not ask for")
		case leg.side != requested.side:
			return refuse(i, "places a "+name+" that does not close the order's side")
		case leg.triggerTicks != requested.triggerTicks:
			return refuse(i, fmt.Sprintf("places a %s at %d ticks, not the requested %d", name, leg.triggerTicks, requested.triggerTicks))
		case leg.kind != requested.kind || leg.executionTicks != requested.executionTicks:
			return refuse(i, fmt.Sprintf("places a %s executing as kind %d at %d ticks, not kind %d at %d", name, leg.kind, leg.executionTicks, requested.kind, requested.executionTicks))
		}
		legs[leg.direction]++
	}
	return nil
}

// checkOrderInstruction decodes one place order instruction, compares it with want and returns the trigger legs a
// limit order with conditionals carries, for checkLegs.
func checkOrderInstruction(i int, ix solana.Instruction, disc [8]byte, want orderExpectation, pdas *traderPDAs, authority string) ([]triggerOrder, error) {
	withLegs := disc == discPlaceLimitWithConditionals
	minAccounts, orderbookFromEnd := orderAccountsMin, 2
	if withLegs {
		minAccounts, orderbookFromEnd = withConditionalsAccountsMin, 5
	}
	if len(ix.Accounts) < minAccounts {
		return nil, refuse(i, "has too few accounts")
	}
	signer, trader := ix.Accounts[3], ix.Accounts[4]
	if !signer.IsSigner || signer.Pubkey != authority || !pdas.referenced([]accountMeta{{Pubkey: trader.Pubkey}}) {
		return nil, refuse(i, "is not signed for the authority's trader account")
	}
	if want.orderbook != "" && ix.Accounts[len(ix.Accounts)-orderbookFromEnd].Pubkey != want.orderbook {
		return nil, refuse(i, "trades another market")
	}
	var p orderPacket
	var triggers []triggerOrder
	var err error
	if withLegs {
		p, triggers, err = decodeLimitWithConditionals(ix.Data[8:])
	} else {
		p, err = decodeOrderPacket(ix.Data[8:])
	}
	if err != nil {
		return nil, refuse(i, err.Error())
	}
	kind := byte(packetLimit)
	switch {
	case want.market:
		kind = packetImmediateOrCancel
	case want.postOnly:
		kind = packetPostOnly
	}
	if (disc == discPlaceMarketOrder) != want.market || p.kind != kind {
		return nil, refuse(i, "is not the requested order type")
	}
	if p.side != want.side || p.baseLots != want.baseLots || p.reduceOnly != want.reduceOnly {
		return nil, refuse(i, "does not match the requested side, size or reduce-only flag")
	}
	if p.hasQuoteLots || p.minBaseLots != 0 || p.minQuoteLots != 0 {
		return nil, refuse(i, "sets a quote-lot limit or minimum fill the request did not ask for")
	}
	worse := p.price > want.priceTicks
	if want.side == sideAsk {
		worse = p.price < want.priceTicks
	}
	if !p.hasPrice || worse {
		return nil, refuse(i, fmt.Sprintf("price bound %d ticks is worse than %d", p.price, want.priceTicks))
	}
	return triggers, nil
}

// checkOwnMove refuses a collateral move unless the authority signs it and both its trader accounts are the authority's own.
func checkOwnMove(i int, ix solana.Instruction, pdas *traderPDAs, authority string) error {
	if len(ix.Accounts) < 6 {
		return refuse(i, "moves collateral with too few accounts")
	}
	signer, from, to := ix.Accounts[3], ix.Accounts[4], ix.Accounts[5]
	if !signer.IsSigner || signer.Pubkey != authority ||
		!pdas.referenced([]accountMeta{{Pubkey: from.Pubkey}}) || !pdas.referenced([]accountMeta{{Pubkey: to.Pubkey}}) {
		return refuse(i, "moves collateral to or from a trader account that is not the authority's")
	}
	return nil
}

// verifyCancel refuses a cancel unless its one Phoenix instruction cancels the requested index on the authority's own trader account.
func (c *Client) verifyCancel(authority string, ixs []solana.Instruction, index uint64) error {
	pdas, err := newTraderPDAs(authority, c.cfg.ProgramID, c.cfg.TraderPDAIndex)
	if err != nil {
		return err
	}
	cancels := 0
	for i, ix := range ixs {
		if ix.ProgramID != c.cfg.ProgramID {
			continue
		}
		if len(ix.Data) != cancelDataLen || [8]byte(ix.Data[:8]) != discCancelConditionalOrder || len(ix.Accounts) != cancelAccounts {
			return refuse(i, "is not a conditional order cancel")
		}
		first, second := ix.Data[9], ix.Data[10]
		if uint64(ix.Data[8]) != index || first > 1 || second > 1 || first+second == 0 {
			return refuse(i, "cancels another conditional order")
		}
		wallet, trader := ix.Accounts[4], ix.Accounts[3]
		if !wallet.IsSigner || wallet.Pubkey != authority || !pdas.referenced([]accountMeta{{Pubkey: trader.Pubkey}}) {
			return refuse(i, "is not signed for the authority's trader account")
		}
		cancels++
	}
	if cancels != 1 {
		return fmt.Errorf("%w: phoenix transaction has %d cancel instructions, want 1", venue.ErrUpstream, cancels)
	}
	return nil
}

// refuse builds the error for an instruction of Phoenix's transaction that fails a check.
func refuse(i int, why string) error {
	return fmt.Errorf("%w: phoenix instruction %d %s", venue.ErrUpstream, i, why)
}
