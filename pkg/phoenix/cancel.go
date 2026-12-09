// Cancels on Phoenix. A trigger order (cond:<index>:<direction>) is cancelled through Phoenix's REST builder; a resting
// limit order, named by the order sequence number OpenOrders returns, and cancel-all are built here from rise-public's
// cancel_orders.rs and cpi.rs, on the trader account the trader state says holds the order. Every built instruction is
// checked again before signing.

package phoenix

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// conditionalPrefix starts the id of a trigger order.
const conditionalPrefix = "cond:"

// restingOrder is one open limit order from the trader state: the id OpenOrders shows and the id the program cancels by.
type restingOrder struct {
	orderID string
	id      cancelID
}

// cancelGroup is everything one subaccount has open on one market, which one transaction cancels together.
type cancelGroup struct {
	subaccount           int
	symbol               string
	orders               []restingOrder
	conditionals         []string
	conditionalElsewhere bool
}

// bookCancel is what one built cancel instruction must say: its tag, trader account, market and, for a cancel by id, its orders.
type bookCancel struct {
	disc          [8]byte
	traderAccount sol.PublicKey
	orderbook     sol.PublicKey
	ids           []cancelID
}

// cancelRequest reads a trigger order id of the form cond:index:direction and builds the cancel request.
func (c *Client) cancelRequest(req venue.CancelOrderRequest) (cancelConditionalBody, error) {
	parts := strings.Split(req.OrderID, ":")
	if len(parts) != 3 || parts[0] != "cond" {
		return cancelConditionalBody{}, fmt.Errorf("%w: trigger order id must be cond:<index>:<greater_than|less_than>", venue.ErrInvalidOrder)
	}
	idx, err := strconv.ParseUint(parts[1], 10, 31)
	if err != nil {
		return cancelConditionalBody{}, fmt.Errorf("%w: conditional order index must be a non-negative integer", venue.ErrInvalidOrder)
	}
	if parts[2] != directionGreater && parts[2] != directionLess {
		return cancelConditionalBody{}, fmt.Errorf("%w: execution direction must be %s or %s", venue.ErrInvalidOrder, directionGreater, directionLess)
	}
	return cancelConditionalBody{
		Authority:             req.Account,
		TraderPDAIndex:        c.cfg.TraderPDAIndex,
		Symbol:                baseSymbol(req.Symbol),
		ConditionalOrderIndex: int(idx),
		ExecutionDirection:    parts[2],
		IsIsolated:            true,
	}, nil
}

// CancelOrder cancels a trigger order through Phoenix's builder or a resting limit order with a local cancel_orders_by_id, answering venue.ErrNotFound for an order no longer open.
func (c *Client) CancelOrder(ctx context.Context, req venue.CancelOrderRequest) (venue.OrderResult, error) {
	if req.Account == "" || req.Symbol == "" {
		return venue.OrderResult{}, fmt.Errorf("%w: account and symbol required", venue.ErrInvalidOrder)
	}
	result := venue.OrderResult{Venue: venue.Phoenix, Symbol: baseSymbol(req.Symbol), OrderID: req.OrderID, ClientID: req.ClientID, Status: statusCancelSubmit}
	if !strings.HasPrefix(req.OrderID, conditionalPrefix) {
		return c.cancelResting(ctx, req, result)
	}
	body, err := c.cancelRequest(req)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if c.sol == nil {
		return venue.OrderResult{}, fmt.Errorf("%w: phoenix solana client", venue.ErrNotConfigured)
	}
	var res []apiInstruction
	if err := c.post(ctx, "/v1/ix/cancel-conditional-order", body, &res); err != nil {
		return venue.OrderResult{}, err
	}
	ixs, err := c.toInstructions(req.Account, res)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.verifyCancel(req.Account, ixs, uint64(body.ConditionalOrderIndex)); err != nil {
		return venue.OrderResult{}, err
	}
	return c.send(ctx, req.Account, ixs, c.policy(req.Account), result)
}

// cancelResting finds a resting limit order by sequence number in the trader state and cancels it on the trader account that holds it.
func (c *Client) cancelResting(ctx context.Context, req venue.CancelOrderRequest, result venue.OrderResult) (venue.OrderResult, error) {
	seq, err := strconv.ParseUint(req.OrderID, 10, 64)
	if err != nil {
		return venue.OrderResult{}, fmt.Errorf("%w: phoenix order id must be an order sequence number or cond:<index>:<greater_than|less_than>", venue.ErrInvalidOrder)
	}
	auth, p, err := c.writeSetup(req.Account)
	if err != nil {
		return venue.OrderResult{}, err
	}
	state, err := c.traderState(ctx, req.Account)
	if err != nil {
		return venue.OrderResult{}, err
	}
	groups, err := groupOpen(state, req.Symbol)
	if err != nil {
		return venue.OrderResult{}, err
	}
	for _, g := range groups {
		for _, o := range g.orders {
			if o.id.sequence != seq {
				continue
			}
			k, err := c.exchangeKeys(ctx, p)
			if err != nil {
				return venue.OrderResult{}, err
			}
			m, err := c.bookKeys(ctx, p, g.symbol)
			if err != nil {
				return venue.OrderResult{}, err
			}
			trader := traderAddress(p.program, auth, byte(c.cfg.TraderPDAIndex), byte(g.subaccount))
			ids := []cancelID{o.id}
			ixs := []solana.Instruction{p.cancelOrdersByIDIx(auth, trader, k, m, ids)}
			want := []bookCancel{{disc: discCancelOrdersByID, traderAccount: trader, orderbook: m.orderbook, ids: ids}}
			if err := c.verifyBookCancel(req.Account, ixs, want); err != nil {
				return venue.OrderResult{}, err
			}
			return c.send(ctx, req.Account, ixs, c.policy(req.Account), result)
		}
	}
	return venue.OrderResult{}, fmt.Errorf("%w: phoenix order %s is not open on %s", venue.ErrNotFound, req.OrderID, baseSymbol(req.Symbol))
}

// CancelAll cancels the wallet's open orders, on one market or all, one transaction per subaccount and market, returning one result per order and the joined errors.
func (c *Client) CancelAll(ctx context.Context, account, symbol string) ([]venue.OrderResult, error) {
	auth, p, err := c.writeSetup(account)
	if err != nil {
		return nil, err
	}
	state, err := c.traderState(ctx, account)
	if err != nil {
		return nil, err
	}
	groups, err := groupOpen(state, symbol)
	if err != nil {
		return nil, err
	}
	out := []venue.OrderResult{}
	if len(groups) == 0 {
		return out, nil
	}
	k, err := c.exchangeKeys(ctx, p)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, g := range groups {
		res, err := c.cancelGroup(ctx, account, auth, p, k, g)
		out = append(out, res...)
		errs = append(errs, err)
	}
	return out, errors.Join(errs...)
}

// cancelGroup cancels one subaccount's orders on one market in one transaction, reporting each order and any conditional order it may not reach.
func (c *Client) cancelGroup(ctx context.Context, account string, auth sol.PublicKey, p programAddresses, k exchangeKeys, g cancelGroup) ([]venue.OrderResult, error) {
	base := venue.OrderResult{Venue: venue.Phoenix, Symbol: g.symbol}
	var out []venue.OrderResult
	var errs []error
	ids := make([]string, 0, len(g.orders)+len(g.conditionals))
	for _, o := range g.orders {
		ids = append(ids, o.orderID)
	}
	disc := discCancelAll
	switch {
	case len(g.conditionals) > 0 && g.conditionalElsewhere:
		errs = append(errs, fmt.Errorf("%w: phoenix subaccount %d also holds conditional orders on other markets, so its conditional orders on %s are cancelled only with cancel-all for every market or one by one with cond:<index>:<direction>", venue.ErrUnsupported, g.subaccount, g.symbol))
		for _, id := range g.conditionals {
			r := base
			r.OrderID = id
			out = append(out, r)
		}
	case len(g.conditionals) > 0:
		disc = discCancelAllPlusConditional
		ids = append(ids, g.conditionals...)
	}
	if len(ids) == 0 {
		return out, errors.Join(errs...)
	}
	sent, err := c.sendGroupCancel(ctx, account, auth, p, k, g, disc)
	if sent.Venue == "" {
		sent = base
	}
	for _, id := range ids {
		r := sent
		r.OrderID = id
		out = append(out, r)
	}
	return out, errors.Join(append(errs, err)...)
}

// sendGroupCancel builds, checks and sends the cancel_all or cancel_all_plus_conditional for one subaccount and market.
func (c *Client) sendGroupCancel(ctx context.Context, account string, auth sol.PublicKey, p programAddresses, k exchangeKeys, g cancelGroup, disc [8]byte) (venue.OrderResult, error) {
	m, err := c.bookKeys(ctx, p, g.symbol)
	if err != nil {
		return venue.OrderResult{}, err
	}
	trader := traderAddress(p.program, auth, byte(c.cfg.TraderPDAIndex), byte(g.subaccount))
	ix := p.cancelAllIx(auth, trader, k, m)
	if disc == discCancelAllPlusConditional {
		ix = p.cancelAllPlusConditionalIx(auth, trader, k, m)
	}
	ixs := []solana.Instruction{ix}
	if err := c.verifyBookCancel(account, ixs, []bookCancel{{disc: disc, traderAccount: trader, orderbook: m.orderbook}}); err != nil {
		return venue.OrderResult{}, err
	}
	return c.send(ctx, account, ixs, c.policy(account), venue.OrderResult{Venue: venue.Phoenix, Symbol: g.symbol, Status: statusCancelSubmit})
}

// groupOpen groups the trader state's open orders by subaccount and market, keeping only the named market, and marks subaccounts with conditional orders left out.
func groupOpen(state traderStateResponse, symbol string) ([]cancelGroup, error) {
	keep := func(s string) bool { return symbol == "" || baseSymbol(s) == baseSymbol(symbol) }
	var out []cancelGroup
	for _, sa := range state.Snapshot.Subaccounts {
		if sa.SubaccountIndex < 0 || sa.SubaccountIndex > 255 {
			return nil, fmt.Errorf("%w: phoenix subaccount index %d is out of range", venue.ErrUpstream, sa.SubaccountIndex)
		}
		bySymbol := map[string]*cancelGroup{}
		group := func(s string) *cancelGroup {
			s = baseSymbol(s)
			if g, ok := bySymbol[s]; ok {
				return g
			}
			g := &cancelGroup{subaccount: sa.SubaccountIndex, symbol: s}
			bySymbol[s] = g
			return g
		}
		elsewhere := false
		for _, t := range sa.Triggers {
			ids := t.ids()
			switch {
			case len(ids) == 0:
			case keep(t.Symbol):
				g := group(t.Symbol)
				g.conditionals = append(g.conditionals, ids...)
			default:
				elsewhere = true
			}
		}
		for _, mo := range sa.Orders {
			if !keep(mo.Symbol) {
				continue
			}
			for _, o := range mo.Orders {
				ro, err := toRestingOrder(o)
				if err != nil {
					return nil, err
				}
				g := group(mo.Symbol)
				g.orders = append(g.orders, ro)
			}
		}
		groups := make([]cancelGroup, 0, len(bySymbol))
		for _, g := range bySymbol {
			if len(g.orders) == 0 && len(g.conditionals) == 0 {
				continue
			}
			g.conditionalElsewhere = elsewhere
			groups = append(groups, *g)
		}
		slices.SortFunc(groups, func(a, b cancelGroup) int { return cmp.Compare(a.symbol, b.symbol) })
		out = append(out, groups...)
	}
	return out, nil
}

// toRestingOrder reads an open order's sequence number and price in ticks, refusing a reply that does not carry both.
func toRestingOrder(o stateOrder) (restingOrder, error) {
	seq, err := strconv.ParseUint(o.OrderSequenceNumber, 10, 64)
	if err != nil {
		return restingOrder{}, fmt.Errorf("%w: phoenix order sequence number %q is not a u64", venue.ErrUpstream, o.OrderSequenceNumber)
	}
	ticks, err := strconv.ParseUint(o.PriceTicks, 10, 64)
	if err != nil {
		return restingOrder{}, fmt.Errorf("%w: phoenix order %s price in ticks %q is not a u64", venue.ErrUpstream, o.OrderSequenceNumber, o.PriceTicks)
	}
	return restingOrder{orderID: o.OrderSequenceNumber, id: cancelID{priceTicks: ticks, sequence: seq}}, nil
}

// bookKeys reads a market's orderbook and spline accounts and checks the spline is the one derived from the orderbook.
func (c *Client) bookKeys(ctx context.Context, p programAddresses, symbol string) (marketKeys, error) {
	m, err := c.MarketConfig(ctx, symbol)
	if err != nil {
		return marketKeys{}, err
	}
	book, err := sol.PublicKeyFromBase58(m.MarketPubkey)
	if err != nil {
		return marketKeys{}, fmt.Errorf("%w: phoenix market %s orderbook key is malformed", venue.ErrUpstream, baseSymbol(symbol))
	}
	spline, err := sol.PublicKeyFromBase58(m.SplinePubkey)
	if err != nil || spline != pda(p.program, []byte(seedSpline), book[:]) {
		return marketKeys{}, fmt.Errorf("%w: phoenix market %s spline is not the orderbook's", venue.ErrUpstream, baseSymbol(symbol))
	}
	return marketKeys{orderbook: book, spline: spline}, nil
}

// verifyBookCancel refuses a cancel unless each instruction is exactly the expected one, signed by the authority alone on its own trader account and market.
func (c *Client) verifyBookCancel(authority string, ixs []solana.Instruction, want []bookCancel) error {
	pdas, err := newTraderPDAs(authority, c.cfg.ProgramID, c.cfg.TraderPDAIndex)
	if err != nil {
		return err
	}
	if len(ixs) != len(want) {
		return fmt.Errorf("%w: phoenix transaction has %d cancel instructions, want %d", venue.ErrUpstream, len(ixs), len(want))
	}
	for i, ix := range ixs {
		w := want[i]
		data := slices.Clone(w.disc[:])
		trailing := 0
		switch w.disc {
		case discCancelOrdersByID:
			if len(w.ids) == 0 || len(w.ids) > maxCancelIDs {
				return refuse(i, fmt.Sprintf("names %d orders, want 1 to %d", len(w.ids), maxCancelIDs))
			}
			data = cancelOrdersByIDData(w.ids)
		case discCancelAllPlusConditional:
			trailing = 1
		case discCancelAll:
		default:
			return refuse(i, "is not a cancel")
		}
		if ix.ProgramID != c.cfg.ProgramID || !bytes.Equal(ix.Data, data) {
			return refuse(i, "is not the requested cancel")
		}
		n := len(ix.Accounts)
		if n < 10+trailing {
			return refuse(i, "cancels with too few accounts")
		}
		for j, a := range ix.Accounts {
			if a.IsSigner != (j == 3) {
				return refuse(i, "is not signed by the authority alone")
			}
		}
		signer, trader := ix.Accounts[3], ix.Accounts[4]
		if signer.Pubkey != authority || trader.Pubkey != w.traderAccount.String() || !trader.IsWritable ||
			!pdas.referenced([]accountMeta{{Pubkey: trader.Pubkey}}) {
			return refuse(i, "is not signed for the authority's trader account")
		}
		if ix.Accounts[n-2-trailing].Pubkey != w.orderbook.String() {
			return refuse(i, "cancels on another market")
		}
		if trailing == 1 && ix.Accounts[n-1].Pubkey != conditionalOrdersAddress(sol.MustPublicKeyFromBase58(c.cfg.ProgramID), w.traderAccount).String() {
			return refuse(i, "names another trader's conditional orders")
		}
	}
	return nil
}
