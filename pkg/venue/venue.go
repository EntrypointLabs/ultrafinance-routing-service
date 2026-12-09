// Package venue defines what every trading venue client offers: Client is the full set of market data, account and
// trading calls the HTTP API needs, and the shared order, side, time-in-force and error types keep every venue's
// answers the same. Errors such as ErrUnsupported tell the API which status to answer with.
package venue

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Name identifies a trading venue.
type Name string

// These are the names of the supported trading venues.
const (
	World       Name = "world"
	Phoenix     Name = "phoenix"
	Hyperliquid Name = "hyperliquid"
	Jupiter     Name = "jupiter"
	JupiterPM   Name = "jupiter_pm"
)

// Side says whether an order or trade is buying or selling.
type Side string

// These are the two sides of a trade: buy and sell.
const (
	Buy  Side = "buy"
	Sell Side = "sell"
)

// OrderType says whether an order has a set price, takes the current market price or waits for a trigger price.
type OrderType string

// These are the supported order types: limit, market, and stop, which waits for TriggerPrice and then trades at Price when set and otherwise at the market.
const (
	LimitOrder  OrderType = "limit"
	MarketOrder OrderType = "market"
	StopOrder   OrderType = "stop"
)

// TimeInForce says how long an order stays open before it is cancelled.
type TimeInForce string

// These say how long an order stays open: until cancelled, fill now or cancel, or only add to the book.
const (
	GTC TimeInForce = "gtc"
	IOC TimeInForce = "ioc"
	ALO TimeInForce = "alo"
)

// These are the possible states an order can be in.
const (
	StatusFilled    = "filled"
	StatusOpen      = "open"
	StatusPending   = "pending"
	StatusCancelled = "cancelled"
	StatusRejected  = "rejected"
)

// MarketKind says what kind of market this is: perpetual, spot or prediction.
type MarketKind string

// These are the supported kinds of market.
const (
	Perp       MarketKind = "perp"
	Spot       MarketKind = "spot"
	Prediction MarketKind = "prediction"
)

var (
	ErrUnsupported           = errors.New("venue: operation unsupported")
	ErrNotFound              = errors.New("venue: not found")
	ErrInvalidOrder          = errors.New("venue: invalid order")
	ErrUpstream              = errors.New("venue: upstream error")
	ErrNotConfigured         = errors.New("venue: not configured")
	ErrUnconfirmed           = errors.New("venue: submitted, outcome unknown")
	ErrRejected              = errors.New("venue: rejected by venue")
	ErrRateLimited           = errors.New("venue: the venue is rate limiting requests, retry shortly")
	ErrMarketDataUnavailable = errors.New("venue: the venue's market list has not loaded yet, retry shortly")
)

// These are stable codes a Refusal carries: an order the venue will not take, and an account that holds too little for it.
const (
	CodeRejected          = "rejected"
	CodeInsufficientFunds = "insufficient_funds"
)

// Refusal is a refusal the caller sees as it is: the HTTP status, a stable code and a plain message that names nothing internal; Transient marks one that rests on state or time that can change and was made before anything was sent.
type Refusal struct {
	Status    int
	Code      string
	Message   string
	Transient bool
}

// Error returns the code and the message.
func (r Refusal) Error() string {
	return r.Code + ": " + r.Message
}

// Is reports a refusal below 500 as ErrRejected and any other as ErrUpstream, so code that sorts errors by those two still works.
func (r Refusal) Is(target error) bool {
	if r.Status < http.StatusInternalServerError {
		return target == ErrRejected
	}
	return target == ErrUpstream
}

// Market describes one tradable market, its trading rules, its status and how busy it is. Status is always one of active, reduce_only, closed or resolved, with the venue's own word in extra.venueStatus. Volume24hUSD, LiquidityUSD, OpenInterestUSD and ListedAt are null when the venue does not give them, and extra.usdEstimated is "true" when the dollar figures are estimated from contracts at a mid price rather than given by the venue; Volume24hContracts and OpenInterestContracts are prediction market figures counted in contracts and null elsewhere.
type Market struct {
	Venue                 Name              `json:"venue"`
	Symbol                string            `json:"symbol"`
	Base                  string            `json:"base"`
	Quote                 string            `json:"quote"`
	Kind                  MarketKind        `json:"kind"`
	TickSize              string            `json:"tickSize,omitempty"`
	LotSize               string            `json:"lotSize,omitempty"`
	MaxLeverage           string            `json:"maxLeverage,omitempty"`
	Status                string            `json:"status" enums:"active,reduce_only,closed,resolved"`
	Title                 string            `json:"title,omitempty"`
	ClosesAt              *time.Time        `json:"closesAt,omitempty"`
	Volume24hUSD          *string           `json:"volume24hUsd" swaggertype:"string" extensions:"x-nullable"`
	LiquidityUSD          *string           `json:"liquidityUsd" swaggertype:"string" extensions:"x-nullable"`
	OpenInterestUSD       *string           `json:"openInterestUsd" swaggertype:"string" extensions:"x-nullable"`
	Volume24hContracts    *string           `json:"volume24hContracts" swaggertype:"string" extensions:"x-nullable"`
	OpenInterestContracts *string           `json:"openInterestContracts" swaggertype:"string" extensions:"x-nullable"`
	ListedAt              *time.Time        `json:"listedAt" extensions:"x-nullable"`
	Extra                 map[string]string `json:"extra,omitempty"`
}

// ExtraAssetClass is the key of a market's Extra that holds the venue's own name for its asset class, when the venue gives one.
const ExtraAssetClass = "assetClass"

// Level is one price and the total size available at that price.
type Level struct {
	Price string `json:"price"`
	Size  string `json:"size"`
}

// OrderBook lists the current buy and sell offers for a market.
type OrderBook struct {
	Venue    Name      `json:"venue"`
	Symbol   string    `json:"symbol"`
	Bids     []Level   `json:"bids"`
	Asks     []Level   `json:"asks"`
	Sequence uint64    `json:"sequence,omitempty"`
	Time     time.Time `json:"time"`
}

// Trade is one completed trade in a market.
type Trade struct {
	Venue  Name      `json:"venue"`
	Symbol string    `json:"symbol"`
	ID     string    `json:"id,omitempty"`
	Side   Side      `json:"side"`
	Price  string    `json:"price"`
	Size   string    `json:"size"`
	Time   time.Time `json:"time"`
}

// Candle summarises prices and volume for a market over one time interval.
type Candle struct {
	Venue    Name      `json:"venue"`
	Symbol   string    `json:"symbol"`
	Interval string    `json:"interval"`
	Open     string    `json:"open"`
	High     string    `json:"high"`
	Low      string    `json:"low"`
	Close    string    `json:"close"`
	Volume   string    `json:"volume"`
	Start    time.Time `json:"start"`
}

// CandleRequest asks for price history of a market over a time range at a given interval.
type CandleRequest struct {
	Symbol   string
	Interval string
	From     time.Time
	To       time.Time
}

// CheckInterval refuses a candle interval the venue does not offer as an invalid request that lists the ones it does.
func CheckInterval(interval string, offered []string) error {
	if slices.Contains(offered, interval) {
		return nil
	}
	return fmt.Errorf("%w: interval %q must be one of %s", ErrInvalidOrder, interval, strings.Join(offered, ", "))
}

// Ticker is a quick snapshot of a market's latest prices and activity.
type Ticker struct {
	Venue        Name      `json:"venue"`
	Symbol       string    `json:"symbol"`
	Last         string    `json:"last,omitempty"`
	Mark         string    `json:"mark,omitempty"`
	Index        string    `json:"index,omitempty"`
	BestBid      string    `json:"bestBid,omitempty"`
	BestAsk      string    `json:"bestAsk,omitempty"`
	Volume24h    string    `json:"volume24h,omitempty"`
	OpenInterest string    `json:"openInterest,omitempty"`
	FundingRate  string    `json:"fundingRate,omitempty"`
	Time         time.Time `json:"time"`
}

// Position is an account's current holding in a market; Claimable marks a resolved prediction position whose payout can be claimed.
type Position struct {
	Venue            Name   `json:"venue"`
	Symbol           string `json:"symbol"`
	Side             Side   `json:"side"`
	Size             string `json:"size"`
	EntryPrice       string `json:"entryPrice,omitempty"`
	MarkPrice        string `json:"markPrice,omitempty"`
	LiquidationPrice string `json:"liquidationPrice,omitempty"`
	Leverage         string `json:"leverage,omitempty"`
	UnrealizedPnl    string `json:"unrealizedPnl,omitempty"`
	Margin           string `json:"margin,omitempty"`
	Claimable        bool   `json:"claimable,omitempty"`
}

// Balance is how much of one asset an account holds and can use.
type Balance struct {
	Asset     string `json:"asset"`
	Total     string `json:"total"`
	Available string `json:"available"`
}

// AccountState is a snapshot of an account's value, balances and positions.
type AccountState struct {
	Venue        Name       `json:"venue"`
	Account      string     `json:"account"`
	Equity       string     `json:"equity,omitempty"`
	MarginUsed   string     `json:"marginUsed,omitempty"`
	Withdrawable string     `json:"withdrawable,omitempty"`
	Balances     []Balance  `json:"balances"`
	Positions    []Position `json:"positions"`
	Time         time.Time  `json:"time"`
}

// Order is an order on a venue and its current status.
type Order struct {
	Venue        Name        `json:"venue"`
	Symbol       string      `json:"symbol"`
	OrderID      string      `json:"orderId"`
	ClientID     string      `json:"clientId,omitempty"`
	Side         Side        `json:"side"`
	Type         OrderType   `json:"type"`
	Price        string      `json:"price,omitempty"`
	Size         string      `json:"size"`
	Filled       string      `json:"filled,omitempty"`
	Status       string      `json:"status"`
	ReduceOnly   bool        `json:"reduceOnly,omitempty"`
	TIF          TimeInForce `json:"tif,omitempty"`
	TriggerPrice string      `json:"triggerPrice,omitempty"`
	Time         time.Time   `json:"time"`
}

// Fill is one completed trade that filled part or all of an order.
type Fill struct {
	Venue   Name      `json:"venue"`
	Symbol  string    `json:"symbol"`
	OrderID string    `json:"orderId,omitempty"`
	TradeID string    `json:"tradeId,omitempty"`
	Side    Side      `json:"side"`
	Price   string    `json:"price"`
	Size    string    `json:"size"`
	Fee     string    `json:"fee,omitempty"`
	Time    time.Time `json:"time"`
}

// PlaceOrderRequest describes an order to place or price.
type PlaceOrderRequest struct {
	Account      string      `json:"account"`
	Symbol       string      `json:"symbol"`
	Side         Side        `json:"side"`
	Type         OrderType   `json:"type"`
	Size         string      `json:"size"`
	Price        string      `json:"price,omitempty"`
	TriggerPrice string      `json:"triggerPrice,omitempty"`
	ReduceOnly   bool        `json:"reduceOnly,omitempty"`
	TIF          TimeInForce `json:"tif,omitempty"`
	Leverage     string      `json:"leverage,omitempty"`
	Slippage     string      `json:"slippage,omitempty"`
	TakeProfit   string      `json:"takeProfit,omitempty"`
	StopLoss     string      `json:"stopLoss,omitempty"`
	ClientID     string      `json:"clientId,omitempty"`
	CopyOf       *CopyOf     `json:"copyOf,omitempty"`
}

// CopyOf is an older way to mark an order as a copy of a followed trader's order; it is accepted and ignored, since the copy trading engine counts copied volume.
type CopyOf struct {
	TraderID      string `json:"traderId"`
	LeaderOrderID string `json:"leaderOrderId"`
}

// DefaultLeverager is a venue that applies a leverage of its own to an order that names none, and says which.
type DefaultLeverager interface {
	DefaultLeverage() string
}

// SwapSpend is the USD a spot or prediction swap spends: a buy's size is the USDC it pays, and a sell spends nothing.
func SwapSpend(req PlaceOrderRequest) string {
	if req.Side == Buy {
		return req.Size
	}
	return "0"
}

// CancelOrderRequest identifies an order to cancel.
type CancelOrderRequest struct {
	Account  string `json:"account"`
	Symbol   string `json:"symbol"`
	OrderID  string `json:"orderId,omitempty"`
	ClientID string `json:"clientId,omitempty"`
}

// ModifyOrderRequest names an open order and the new price, size or trigger price it should have; a field left empty keeps the order's own value.
type ModifyOrderRequest struct {
	Account      string `json:"account"`
	Symbol       string `json:"symbol"`
	OrderID      string `json:"orderId,omitempty"`
	ClientID     string `json:"clientId,omitempty"`
	Price        string `json:"price,omitempty"`
	Size         string `json:"size,omitempty"`
	TriggerPrice string `json:"triggerPrice,omitempty"`
}

// Modifier is a venue that changes an open order in place, as one action at the venue.
type Modifier interface {
	ModifyOrder(ctx context.Context, req ModifyOrderRequest) (OrderResult, error)
}

// ClaimRequest names the resolved prediction position whose payout an account claims, by its outcome symbol.
type ClaimRequest struct {
	Account string `json:"account"`
	Symbol  string `json:"symbol"`
}

// Claimer is a prediction venue that pays out a winning position once its market has resolved.
type Claimer interface {
	Claim(ctx context.Context, req ClaimRequest) (OrderResult, error)
}

// OrderResult reports what happened after placing or cancelling an order.
type OrderResult struct {
	Venue     Name   `json:"venue"`
	Symbol    string `json:"symbol"`
	OrderID   string `json:"orderId,omitempty"`
	ClientID  string `json:"clientId,omitempty"`
	Status    string `json:"status"`
	TxID      string `json:"txId,omitempty"`
	FilledAvg string `json:"filledAvg,omitempty"`
	Filled    string `json:"filled,omitempty"`
}

// Quote is the estimated price and cost of an order before it is placed; Fee and FeeBps are the platform fee it carries.
type Quote struct {
	Venue       Name   `json:"venue"`
	Symbol      string `json:"symbol"`
	Side        Side   `json:"side"`
	InAmount    string `json:"inAmount"`
	OutAmount   string `json:"outAmount"`
	Price       string `json:"price"`
	PriceImpact string `json:"priceImpact,omitempty"`
	Fee         string `json:"fee,omitempty"`
	FeeBps      int    `json:"feeBps,omitempty"`
}

// PlatformFee is the platform fee a Jupiter-style quote reply says it charges: the raw amount and its basis points.
type PlatformFee struct {
	Amount Num `json:"amount"`
	FeeBps Num `json:"feeBps"`
}

// MarketData is what a venue offers for reading markets, prices and history.
type MarketData interface {
	Markets(ctx context.Context) ([]Market, error)
	Market(ctx context.Context, symbol string) (Market, error)
	OrderBook(ctx context.Context, symbol string, depth int) (OrderBook, error)
	Trades(ctx context.Context, symbol string, limit int) ([]Trade, error)
	Candles(ctx context.Context, req CandleRequest) ([]Candle, error)
	Ticker(ctx context.Context, symbol string) (Ticker, error)
}

// Account is what a venue offers for reading an account's balances, orders and fills.
type Account interface {
	AccountState(ctx context.Context, account string) (AccountState, error)
	OpenOrders(ctx context.Context, account string) ([]Order, error)
	OrderHistory(ctx context.Context, account string, limit int) ([]Order, error)
	Fills(ctx context.Context, account string, limit int) ([]Fill, error)
}

// Trading is what a venue offers for pricing, placing and cancelling orders; SpendUSD is the most USD an order can spend, the size a swap buy pays or the full notional an opening perp order moves, and "0" for an order that spends nothing.
type Trading interface {
	Quote(ctx context.Context, req PlaceOrderRequest) (Quote, error)
	SpendUSD(ctx context.Context, req PlaceOrderRequest) (string, error)
	PlaceOrder(ctx context.Context, req PlaceOrderRequest) (OrderResult, error)
	CancelOrder(ctx context.Context, req CancelOrderRequest) (OrderResult, error)
	CancelAll(ctx context.Context, account, symbol string) ([]OrderResult, error)
}

// FeeRates are the fees one account pays taking liquidity on a market, as fractions of the traded value: the venue's own taker fee and the business's app fee that rides on the order.
type FeeRates struct {
	Venue string
	App   string
}

// Fees is a venue whose quotes leave its fees out, so they are added on top: it names the taker and app fee rates an account pays on a market. Venues whose quotes already price their fees in do not offer it.
type Fees interface {
	Fees(ctx context.Context, account, symbol string) (FeeRates, error)
}

// Client is a full connection to one venue covering market data, accounts and trading.
type Client interface {
	Name() Name
	MarketData
	Account
	Trading
}
