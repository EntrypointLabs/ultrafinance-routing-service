// Prices one venue's leg of a routed order and picks the winner. A book venue's leg walks its order book for the full
// size and adds the venue's taker fee and the business's app fee on top; a venue whose quote prices its fees in is
// taken as quoted. The best all-in price wins, ties go to the leg listed first, and a gap of more than five percent
// between venues' prices routes nowhere, because the markets may not be the same thing.

package route

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the states of one venue's option: priced and comparable, or left out with a code saying why.
const (
	StatusQuoted   = "quoted"
	StatusExcluded = "excluded"
)

// These are the codes that say why a venue was left out of a route.
const (
	CodeVenueUnavailable     = "venue_unavailable"
	CodeNoAccount            = "no_account"
	CodeNoCollateral         = "no_collateral"
	CodeInsufficientBalance  = "insufficient_balance"
	CodeMarketClosed         = "market_closed"
	CodePositionOnOtherVenue = "position_on_other_venue"
	CodeQuoteFailed          = "quote_failed"
	CodeStaleBook            = "stale_book"
	CodeInsufficientLiquid   = "insufficient_liquidity"
	CodePricesDisagree       = "prices_disagree"
	CodeVenuePinned          = "venue_pinned"
)

// These are the widest gap allowed between venues' prices and how many decimal places prices are written with.
const (
	maxPriceGap   = "0.05"
	priceDecimals = 10
)

var (
	ErrStaleBook  = errors.New("route: order book is stale")
	ErrThinBook   = errors.New("route: order book is too thin for this size")
	ErrEmptyLevel = errors.New("route: order book level is not a positive number")
)

// Option is one venue's answer for a routed order: its price for the full size before and after fees, or why it was left out.
type Option struct {
	Venue         venue.Name `json:"venue"`
	Symbol        string     `json:"symbol"`
	Account       string     `json:"account,omitempty"`
	Status        string     `json:"status" enums:"quoted,excluded"`
	Code          string     `json:"code,omitempty"`
	Reason        string     `json:"reason,omitempty"`
	Size          string     `json:"size,omitempty"`
	Price         string     `json:"price,omitempty"`
	VenueFeeRate  string     `json:"venueFeeRate,omitempty"`
	AppFeeRate    string     `json:"appFeeRate,omitempty"`
	FeesInPrice   bool       `json:"feesInPrice,omitempty"`
	AllInPrice    string     `json:"allInPrice,omitempty"`
	HoldsPosition bool       `json:"holdsPosition,omitempty"`
	Best          bool       `json:"best,omitempty"`
	avg           *big.Rat
	allIn         *big.Rat
}

// Quote is a routed quote: the instrument, the order, every venue's option and the venue chosen, which is empty when none could take it.
type Quote struct {
	Instrument string           `json:"instrument"`
	Kind       venue.MarketKind `json:"kind" enums:"perp,spot"`
	Side       venue.Side       `json:"side" enums:"buy,sell"`
	Size       string           `json:"size"`
	Venue      venue.Name       `json:"venue,omitempty"`
	Symbol     string           `json:"symbol,omitempty"`
	Options    []Option         `json:"options"`
}

// Chosen returns the winning option, or false when no venue could take the order.
func (q Quote) Chosen() (Option, bool) {
	for _, o := range q.Options {
		if o.Best {
			return o, true
		}
	}
	return Option{}, false
}

// Excluded returns a leg left out of the route, with the code and a plain reason.
func Excluded(leg Leg, account, code, reason string) Option {
	return Option{Venue: leg.Venue, Symbol: leg.Symbol, Account: account, Status: StatusExcluded, Code: code, Reason: reason}
}

// Priced returns a leg's option for an order filling at avg before fees: rates are added on top for a buy and taken off for a sell, unless feesInPrice says avg already holds them. size is what the venue's own order will carry.
func Priced(leg Leg, account string, side venue.Side, size string, avg *big.Rat, rates venue.FeeRates, feesInPrice bool) (Option, error) {
	o := Option{Venue: leg.Venue, Symbol: leg.Symbol, Account: account, Status: StatusQuoted, Size: size, FeesInPrice: feesInPrice, avg: avg}
	total := new(big.Rat)
	for _, r := range []string{rates.Venue, rates.App} {
		if r == "" {
			continue
		}
		v, ok := new(big.Rat).SetString(r)
		if !ok || v.Sign() < 0 {
			return Option{}, fmt.Errorf("%w: fee rate %q is not a fraction", venue.ErrUpstream, r)
		}
		total.Add(total, v)
	}
	o.VenueFeeRate, o.AppFeeRate = text(rates.Venue), text(rates.App)
	if feesInPrice {
		total.SetInt64(0)
	}
	if side == venue.Sell {
		total.Neg(total)
	}
	o.allIn = new(big.Rat).Mul(avg, total.Add(total, big.NewRat(1, 1)))
	o.Price, o.AllInPrice = Decimal(avg), Decimal(o.allIn)
	return o, nil
}

// Select picks the option with the best all-in price, lowest for a buy and highest for a sell, and marks it Best. When a venue holds a position in the instrument only that venue may take the order, and when venues' prices are more than five percent apart none may.
func Select(side venue.Side, options []Option) []Option {
	holder := -1
	for i, o := range options {
		if o.HoldsPosition {
			holder = i
			break
		}
	}
	quoted := []int{}
	for i, o := range options {
		switch {
		case o.Status != StatusQuoted:
		case holder >= 0 && i != holder:
			options[i] = Excluded(Leg{Venue: o.Venue, Symbol: o.Symbol}, o.Account, CodePositionOnOtherVenue,
				"the customer holds a position in this market on "+string(options[holder].Venue)+", so the order goes there or nowhere")
		default:
			quoted = append(quoted, i)
		}
	}
	if pricesDisagree(options, quoted) {
		for _, i := range quoted {
			o := options[i]
			options[i] = Excluded(Leg{Venue: o.Venue, Symbol: o.Symbol}, o.Account, CodePricesDisagree,
				"venues' prices are more than 5% apart, so they may not be the same market")
		}
		return options
	}
	best := -1
	for _, i := range quoted {
		if best < 0 || better(side, options[i].allIn, options[best].allIn) {
			best = i
		}
	}
	if best >= 0 {
		options[best].Best = true
	}
	return options
}

// better reports whether price a beats price b for this side; equal prices do not, so the earlier leg keeps a tie.
func better(side venue.Side, a, b *big.Rat) bool {
	if side == venue.Sell {
		return a.Cmp(b) > 0
	}
	return a.Cmp(b) < 0
}

// pricesDisagree reports whether the highest and lowest prices before fees among the given options are more than maxPriceGap apart.
func pricesDisagree(options []Option, idx []int) bool {
	var low, high *big.Rat
	for _, i := range idx {
		p := options[i].avg
		if low == nil || p.Cmp(low) < 0 {
			low = p
		}
		if high == nil || p.Cmp(high) > 0 {
			high = p
		}
	}
	if low == nil || low.Sign() <= 0 {
		return false
	}
	gap, _ := new(big.Rat).SetString(maxPriceGap)
	limit := new(big.Rat).Mul(low, gap.Add(gap, big.NewRat(1, 1)))
	return high.Cmp(limit) > 0
}

// WalkSize walks the side of book an order of size base units takes and returns its average price; the book must be younger than maxAge at now and deep enough to fill all of size.
func WalkSize(book venue.OrderBook, side venue.Side, size *big.Rat, now time.Time, maxAge time.Duration) (*big.Rat, error) {
	levels, err := sideOf(book, side, now, maxAge)
	if err != nil {
		return nil, err
	}
	left, notional := new(big.Rat).Set(size), new(big.Rat)
	for _, l := range levels {
		px, sz, err := level(l)
		if err != nil {
			return nil, err
		}
		take := sz
		if left.Cmp(sz) < 0 {
			take = left
		}
		notional.Add(notional, new(big.Rat).Mul(take, px))
		left.Sub(left, take)
		if left.Sign() == 0 {
			return notional.Quo(notional, size), nil
		}
	}
	return nil, ErrThinBook
}

// WalkSpend walks the asks a buy spending budget quote units takes and returns the base units it buys and their average price; the book must be younger than maxAge at now and deep enough to spend all of budget.
func WalkSpend(book venue.OrderBook, budget *big.Rat, now time.Time, maxAge time.Duration) (*big.Rat, *big.Rat, error) {
	levels, err := sideOf(book, venue.Buy, now, maxAge)
	if err != nil {
		return nil, nil, err
	}
	left, bought := new(big.Rat).Set(budget), new(big.Rat)
	for _, l := range levels {
		px, sz, err := level(l)
		if err != nil {
			return nil, nil, err
		}
		cost := new(big.Rat).Mul(px, sz)
		if left.Cmp(cost) <= 0 {
			bought.Add(bought, new(big.Rat).Quo(left, px))
			return bought, new(big.Rat).Quo(budget, bought), nil
		}
		bought.Add(bought, sz)
		left.Sub(left, cost)
	}
	return nil, nil, ErrThinBook
}

// sideOf returns the levels an order on side takes, asks for a buy and bids for a sell, after checking the book's age.
func sideOf(book venue.OrderBook, side venue.Side, now time.Time, maxAge time.Duration) ([]venue.Level, error) {
	if book.Time.IsZero() || now.Sub(book.Time) > maxAge {
		return nil, ErrStaleBook
	}
	if side == venue.Sell {
		return book.Bids, nil
	}
	return book.Asks, nil
}

// level reads one book level's price and size, both of which must be positive.
func level(l venue.Level) (*big.Rat, *big.Rat, error) {
	px, ok1 := new(big.Rat).SetString(l.Price)
	sz, ok2 := new(big.Rat).SetString(l.Size)
	if !ok1 || !ok2 || px.Sign() <= 0 || sz.Sign() <= 0 {
		return nil, nil, ErrEmptyLevel
	}
	return px, sz, nil
}

// FloorTo rounds a positive amount down to a whole number of lot steps, or returns it unchanged when lot is empty or not positive.
func FloorTo(amount *big.Rat, lot string) *big.Rat {
	step, ok := new(big.Rat).SetString(lot)
	if lot == "" || !ok || step.Sign() <= 0 {
		return new(big.Rat).Set(amount)
	}
	n := new(big.Rat).Quo(amount, step)
	whole := new(big.Int).Quo(n.Num(), n.Denom())
	return new(big.Rat).Mul(new(big.Rat).SetInt(whole), step)
}

// Decimal writes a number with at most ten decimal places, rounded half away from zero, without trailing zeros.
func Decimal(r *big.Rat) string {
	s := r.FloatString(priceDecimals)
	if strings.Contains(s, ".") {
		s = strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// text writes a fee rate the way it was given, or "0" when none was given.
func text(rate string) string {
	if rate == "" {
		return "0"
	}
	return rate
}
