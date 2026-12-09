package phoenix

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
)

// LeverageTier is one step of a market's leverage limits: the most leverage allowed up to a position size.
type LeverageTier struct {
	MaxLeverage     json.Number `json:"maxLeverage"`
	MaxSizeBaseLots json.Number `json:"maxSizeBaseLots"`
}

// MarketPublicMetadata holds a market's display name, asset class and logo.
type MarketPublicMetadata struct {
	Name       *string `json:"name"`
	AssetClass *string `json:"assetClass"`
	LogoURI    *string `json:"logoUri"`
}

// MarketConfig is the full description of one Phoenix market as the API returns it.
type MarketConfig struct {
	Symbol           string                `json:"symbol"`
	AssetID          int                   `json:"assetId"`
	MarketStatus     string                `json:"marketStatus"`
	MarketPubkey     string                `json:"marketPubkey"`
	SplinePubkey     string                `json:"splinePubkey"`
	DisplayName      *string               `json:"displayName"`
	TickSize         json.Number           `json:"tickSize"`
	BaseLotsDecimals int                   `json:"baseLotsDecimals"`
	TakerFee         json.Number           `json:"takerFee"`
	MakerFee         json.Number           `json:"makerFee"`
	LeverageTiers    []LeverageTier        `json:"leverageTiers"`
	IsolatedOnly     bool                  `json:"isolatedOnly"`
	Metadata         *MarketPublicMetadata `json:"metadata"`
}

// orderbookView is the order book snapshot returned by the Phoenix API.
type orderbookView struct {
	Slot   uint64          `json:"slot"`
	Symbol string          `json:"symbol"`
	Bids   [][]json.Number `json:"bids"`
	Asks   [][]json.Number `json:"asks"`
	Mid    *json.Number    `json:"mid"`
}

// marketStats holds the latest prices, volume and funding numbers for a market.
type marketStats struct {
	Symbol                string      `json:"symbol"`
	TimestampMs           json.Number `json:"timestamp_ms"`
	MarkPrice             json.Number `json:"mark_price"`
	OraclePrice           json.Number `json:"oracle_price"`
	PrevDayMarkPrice      json.Number `json:"prev_day_mark_price"`
	OpenInterest          json.Number `json:"open_interest"`
	DayVolumeUSD          json.Number `json:"day_volume_usd"`
	DayVolumeBase         json.Number `json:"day_volume_base"`
	CurrentFundingRate    json.Number `json:"current_funding_rate"`
	EightHourFundingRate  json.Number `json:"eight_hour_funding_rate"`
	AnnualizedFundingRate json.Number `json:"annualized_funding_rate"`
}

// apiCandle is one price candle as the Phoenix API returns it.
type apiCandle struct {
	Time   int64        `json:"time"`
	Open   json.Number  `json:"open"`
	High   json.Number  `json:"high"`
	Low    json.Number  `json:"low"`
	Close  json.Number  `json:"close"`
	Volume *json.Number `json:"volume"`
}

// fillRecord is one public trade on a market as the Phoenix API returns it.
type fillRecord struct {
	MarketSymbol         string       `json:"marketSymbol"`
	BaseQty              string       `json:"baseQty"`
	QuoteQty             string       `json:"quoteQty"`
	Price                string       `json:"price"`
	Timestamp            textOrNumber `json:"timestamp"`
	TransactionSignature string       `json:"transactionSignature"`
	InstructionType      string       `json:"instructionType"`
}

// page is one page of results from a Phoenix list endpoint.
type page[T any] struct {
	Data       []T     `json:"data"`
	HasMore    bool    `json:"hasMore"`
	NextCursor *string `json:"nextCursor"`
}

// traderStateResponse is the Phoenix API reply describing a trader's current state.
type traderStateResponse struct {
	Authority      string              `json:"authority"`
	TraderPDAIndex int                 `json:"traderPdaIndex"`
	Slot           uint64              `json:"slot"`
	Snapshot       traderStateSnapshot `json:"snapshot"`
}

// traderStateSnapshot lists all of a trader's subaccounts and what the trader may do, as rust/types/src/trader.rs names it.
type traderStateSnapshot struct {
	Capabilities *traderCapabilities  `json:"capabilities"`
	Subaccounts  []subaccountSnapshot `json:"subaccounts"`
}

// traderCapabilities is a trader's capability flags and what each one allows.
type traderCapabilities struct {
	Flags        uint16           `json:"flags"`
	State        string           `json:"state"`
	Capabilities capabilitiesView `json:"capabilities"`
}

// capabilitiesView says, per action, whether the trader may take it right away.
type capabilitiesView struct {
	PlaceLimitOrder     capabilityAccess `json:"placeLimitOrder"`
	PlaceMarketOrder    capabilityAccess `json:"placeMarketOrder"`
	RiskIncreasingTrade capabilityAccess `json:"riskIncreasingTrade"`
	RiskReducingTrade   capabilityAccess `json:"riskReducingTrade"`
	DepositCollateral   capabilityAccess `json:"depositCollateral"`
	WithdrawCollateral  capabilityAccess `json:"withdrawCollateral"`
}

// capabilityAccess says whether an action is allowed now or only after a cold activation.
type capabilityAccess struct {
	Immediate         bool `json:"immediate"`
	ViaColdActivation bool `json:"viaColdActivation"`
}

// onboarded reports whether the onboarder has granted every capability registration grants.
func (c *traderCapabilities) onboarded() bool {
	if c == nil {
		return false
	}
	v := c.Capabilities
	return v.PlaceLimitOrder.Immediate && v.PlaceMarketOrder.Immediate && v.RiskIncreasingTrade.Immediate &&
		v.RiskReducingTrade.Immediate && v.DepositCollateral.Immediate && v.WithdrawCollateral.Immediate
}

// subaccountSnapshot holds one subaccount's collateral, margin, orders, trigger orders and positions; Phoenix sets marginError instead of margin when it cannot work the margin out.
type subaccountSnapshot struct {
	SubaccountIndex int                `json:"subaccountIndex"`
	Collateral      string             `json:"collateral"`
	Margin          *traderMargin      `json:"margin"`
	MarginError     *string            `json:"marginError"`
	Orders          []marketOrders     `json:"orders"`
	Triggers        []marketTriggers   `json:"triggers"`
	Positions       []positionSnapshot `json:"positions"`
}

// marketTriggers lists a subaccount's conditional take-profit and stop-loss orders on one market, as TraderStateTriggerSnapshot in rust/types/src/trader.rs names them.
type marketTriggers struct {
	Symbol                        string                  `json:"symbol"`
	ConditionalTakeProfitTriggers []conditionalTakeProfit `json:"conditionalTakeProfitTriggers"`
	ConditionalStopLossTriggers   []conditionalStopLoss   `json:"conditionalStopLossTriggers"`
}

// conditionalTakeProfit is one conditional take-profit row of the trader state.
type conditionalTakeProfit struct {
	ID string `json:"conditionalTakeProfitId"`
}

// conditionalStopLoss is one conditional stop-loss row of the trader state.
type conditionalStopLoss struct {
	ID string `json:"conditionalStopLossId"`
}

// ids returns the identifiers of every conditional order on the market.
func (t marketTriggers) ids() []string {
	out := make([]string, 0, len(t.ConditionalTakeProfitTriggers)+len(t.ConditionalStopLossTriggers))
	for _, tp := range t.ConditionalTakeProfitTriggers {
		out = append(out, tp.ID)
	}
	for _, sl := range t.ConditionalStopLossTriggers {
		out = append(out, sl.ID)
	}
	return out
}

// These are the risk states and tiers rust/types/src/market.rs RiskState and RiskTier serialise to.
const (
	riskStateHealthy = "healthy"
	riskTierSafe     = "safe"
)

// riskStates lists every risk state Phoenix sends; any other value is refused.
var riskStates = []string{riskStateHealthy, "unhealthy", "underwater", "zeroCollateralNoPositions"}

// riskTiers lists every risk tier Phoenix sends; any other value is refused.
var riskTiers = []string{riskTierSafe, "atRisk", "cancellable", "liquidatable", "backstopLiquidatable", "highRisk"}

// apiDecimal is a fixed-point number Phoenix sends as {value, decimals, ui}, as rust/types/src/core.rs Decimal names it;
// it holds value times ten to the minus decimals exactly, and the ui text is never read.
type apiDecimal struct {
	r *big.Rat
}

// UnmarshalJSON reads value and decimals exactly and refuses any other shape, such as a plain string, null or a missing part.
func (d *apiDecimal) UnmarshalJSON(b []byte) error {
	var raw struct {
		Value    *int64 `json:"value"`
		Decimals *int8  `json:"decimals"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if raw.Value == nil || raw.Decimals == nil {
		return errors.New("phoenix decimal needs value and decimals")
	}
	d.r = new(big.Rat).Mul(new(big.Rat).SetInt64(*raw.Value), pow10(-int(*raw.Decimals)))
	return nil
}

// rat returns the number, which is nil when Phoenix left the field out.
func (d apiDecimal) rat() *big.Rat {
	return d.r
}

// String returns the number as plain decimal text.
func (d apiDecimal) String() string {
	return ratString(d.r)
}

// namedDecimal pairs a decimal field with its JSON name so a missing one can be named.
type namedDecimal struct {
	name  string
	value apiDecimal
}

// missingDecimal returns the name of the first field Phoenix left out, or an empty string when all are there.
func missingDecimal(fields ...namedDecimal) string {
	for _, f := range fields {
		if f.value.rat() == nil {
			return f.name
		}
	}
	return ""
}

// traderMargin holds a subaccount's margin and risk numbers, as rust/types/src/trader.rs TraderStateMargin names them.
type traderMargin struct {
	EffectiveCollateral         apiDecimal                `json:"effectiveCollateral"`
	WithdrawableQuoteCollateral apiDecimal                `json:"withdrawableQuoteCollateral"`
	UnrealizedPnl               apiDecimal                `json:"unrealizedPnl"`
	PortfolioValue              apiDecimal                `json:"portfolioValue"`
	InitialMargin               apiDecimal                `json:"initialMargin"`
	MaintenanceMargin           apiDecimal                `json:"maintenanceMargin"`
	RiskState                   string                    `json:"riskState"`
	RiskTier                    string                    `json:"riskTier"`
	Positions                   map[string]positionMargin `json:"positions"`
}

// UnmarshalJSON reads the margin and refuses it when a number is missing or the risk state or tier is unknown.
func (m *traderMargin) UnmarshalJSON(b []byte) error {
	type plain traderMargin
	var v plain
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if name := missingDecimal(
		namedDecimal{"effectiveCollateral", v.EffectiveCollateral},
		namedDecimal{"withdrawableQuoteCollateral", v.WithdrawableQuoteCollateral},
		namedDecimal{"unrealizedPnl", v.UnrealizedPnl},
		namedDecimal{"portfolioValue", v.PortfolioValue},
		namedDecimal{"initialMargin", v.InitialMargin},
		namedDecimal{"maintenanceMargin", v.MaintenanceMargin},
	); name != "" {
		return fmt.Errorf("phoenix margin has no %s", name)
	}
	if !slices.Contains(riskStates, v.RiskState) || !slices.Contains(riskTiers, v.RiskTier) {
		return fmt.Errorf("phoenix margin has unknown risk state %q or tier %q", v.RiskState, v.RiskTier)
	}
	if v.Positions == nil {
		return errors.New("phoenix margin has no positions")
	}
	*m = traderMargin(v)
	return nil
}

// positionMargin holds the value, margin and liquidation price of one position, as TraderStatePositionMargin names them.
type positionMargin struct {
	PositionValue    apiDecimal `json:"positionValue"`
	InitialMargin    apiDecimal `json:"initialMargin"`
	LiquidationPrice apiDecimal `json:"liquidationPrice"`
}

// UnmarshalJSON reads one position's margin and refuses it when a number is missing.
func (p *positionMargin) UnmarshalJSON(b []byte) error {
	type plain positionMargin
	var v plain
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	if name := missingDecimal(
		namedDecimal{"positionValue", v.PositionValue},
		namedDecimal{"initialMargin", v.InitialMargin},
		namedDecimal{"liquidationPrice", v.LiquidationPrice},
	); name != "" {
		return fmt.Errorf("phoenix position margin has no %s", name)
	}
	*p = positionMargin(v)
	return nil
}

// marketOrders lists a trader's open orders on one market.
type marketOrders struct {
	Symbol string       `json:"symbol"`
	Orders []stateOrder `json:"orders"`
}

// stateOrder is one open order inside the trader state reply; its side is "bid" or "ask".
type stateOrder struct {
	OrderSequenceNumber string `json:"orderSequenceNumber"`
	Side                string `json:"side"`
	OrderType           string `json:"orderType"`
	PriceTicks          string `json:"priceTicks"`
	PriceUSD            string `json:"priceUsd"`
	SizeRemainingLots   string `json:"sizeRemainingLots"`
	InitialSizeLots     string `json:"initialSizeLots"`
	ReduceOnly          bool   `json:"reduceOnly"`
	Status              string `json:"status"`
}

// positionSnapshot is one open position inside the trader state reply.
type positionSnapshot struct {
	Symbol           string `json:"symbol"`
	BasePositionLots string `json:"basePositionLots"`
	EntryPriceUSD    string `json:"entryPriceUsd"`
}

// textOrNumber is a field Phoenix's SDK reads as either a JSON string or a JSON number, kept as its text.
type textOrNumber string

// UnmarshalJSON keeps a JSON string as is and a JSON number as its digits, refusing any other shape.
func (t *textOrNumber) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*t = textOrNumber(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*t = textOrNumber(n)
	return nil
}

// orderHistoryItem is one past order from the trader's order history; its side is "bid" or "ask".
type orderHistoryItem struct {
	OrderSequenceNumber string  `json:"orderSequenceNumber"`
	MarketSymbol        string  `json:"marketSymbol"`
	Status              string  `json:"status"`
	Side                string  `json:"side"`
	IsReduceOnly        bool    `json:"isReduceOnly"`
	Price               string  `json:"price"`
	BaseQty             string  `json:"baseQty"`
	FilledBaseQty       string  `json:"filledBaseQty"`
	PlacedAt            *string `json:"placedAt"`
}

// tradeHistoryItem is one past fill from the trader's trade history.
type tradeHistoryItem struct {
	MarketSymbol        string       `json:"marketSymbol"`
	Timestamp           textOrNumber `json:"timestamp"`
	BaseLotsDelta       string       `json:"baseLotsDelta"`
	Price               string       `json:"price"`
	Fees                string       `json:"fees"`
	FillID              *string      `json:"fillId"`
	Signature           *string      `json:"signature"`
	OrderSequenceNumber *json.Number `json:"orderSequenceNumber"`
	RealizedPnl         string       `json:"realizedPnl"`
}

// accountMeta describes one account an instruction uses and whether it signs or is changed.
type accountMeta struct {
	Pubkey     string `json:"pubkey"`
	IsSigner   bool   `json:"isSigner"`
	IsWritable bool   `json:"isWritable"`
}

// apiInstruction is one Solana instruction as the Phoenix API returns it.
type apiInstruction struct {
	ProgramID string        `json:"programId"`
	Keys      []accountMeta `json:"keys"`
	Data      []int         `json:"data"`
}

// conditionalTrigger is one take-profit or stop-loss leg sent to Phoenix as a ConditionalTriggerRequest: the side it
// trades, how it executes ("limit" or "ioc") and its trigger and execution prices in ticks.
type conditionalTrigger struct {
	Side                  string `json:"side"`
	OrderKind             string `json:"orderKind"`
	TriggerPriceInTicks   uint64 `json:"triggerPriceInTicks"`
	ExecutionPriceInTicks uint64 `json:"executionPriceInTicks"`
}

// placeOrderBody is the request sent to Phoenix to build a new order.
type placeOrderBody struct {
	Authority       string              `json:"authority"`
	Symbol          string              `json:"symbol"`
	Side            string              `json:"side"`
	PDAIndex        *int                `json:"pdaIndex,omitempty"`
	Quantity        json.Number         `json:"quantity"`
	Price           *json.Number        `json:"price,omitempty"`
	MaxPriceInTicks *uint64             `json:"maxPriceInTicks,omitempty"`
	IsPostOnly      *bool               `json:"isPostOnly,omitempty"`
	IsReduceOnly    *bool               `json:"isReduceOnly,omitempty"`
	TargetLeverage  *json.Number        `json:"targetLeverage,omitempty"`
	GreaterTrigger  *conditionalTrigger `json:"greaterTrigger,omitempty"`
	LessTrigger     *conditionalTrigger `json:"lessTrigger,omitempty"`
	SizePercent     *int                `json:"sizePercent,omitempty"`
}

// enhancedResponse is the Phoenix reply that carries the instructions for a new order.
type enhancedResponse struct {
	Instructions []apiInstruction `json:"instructions"`
}

// positionConditionalBody is the request that asks Phoenix to build a trigger order on an open position, as PlacePositionConditionalOrderRequest in rust/types/src/ix.rs names it.
type positionConditionalBody struct {
	Authority             string              `json:"authority"`
	TraderPDAIndex        int                 `json:"traderPdaIndex"`
	TraderSubaccountIndex int                 `json:"traderSubaccountIndex"`
	IsIsolated            bool                `json:"isIsolated"`
	Symbol                string              `json:"symbol"`
	GreaterTrigger        *conditionalTrigger `json:"greaterTrigger,omitempty"`
	LessTrigger           *conditionalTrigger `json:"lessTrigger,omitempty"`
	NumBaseLots           uint64              `json:"numBaseLots"`
}

// cancelConditionalBody is the request sent to Phoenix to cancel a trigger order.
type cancelConditionalBody struct {
	Authority             string `json:"authority"`
	TraderPDAIndex        int    `json:"traderPdaIndex"`
	Symbol                string `json:"symbol"`
	ConditionalOrderIndex int    `json:"conditionalOrderIndex"`
	ExecutionDirection    string `json:"executionDirection"`
	IsIsolated            bool   `json:"isIsolated"`
}
