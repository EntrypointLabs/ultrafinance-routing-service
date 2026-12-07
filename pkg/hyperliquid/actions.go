package hyperliquid

// limitWire says how long a limit order stays open on Hyperliquid.
type limitWire struct {
	Tif string `json:"tif" msgpack:"tif"`
}

// triggerWire describes a stop or take-profit order that fires when a price is reached.
type triggerWire struct {
	IsMarket  bool   `json:"isMarket" msgpack:"isMarket"`
	TriggerPx string `json:"triggerPx" msgpack:"triggerPx"`
	Tpsl      string `json:"tpsl" msgpack:"tpsl"`
}

// orderTypeWire says whether an order is a plain limit order or a trigger order.
type orderTypeWire struct {
	Limit   *limitWire   `json:"limit,omitempty" msgpack:"limit,omitempty"`
	Trigger *triggerWire `json:"trigger,omitempty" msgpack:"trigger,omitempty"`
}

// orderWire is one order in the exact shape Hyperliquid expects.
type orderWire struct {
	Asset      int           `json:"a" msgpack:"a"`
	IsBuy      bool          `json:"b" msgpack:"b"`
	Price      string        `json:"p" msgpack:"p"`
	Size       string        `json:"s" msgpack:"s"`
	ReduceOnly bool          `json:"r" msgpack:"r"`
	OrderType  orderTypeWire `json:"t" msgpack:"t"`
	Cloid      string        `json:"c,omitempty" msgpack:"c,omitempty"`
}

// builderWire names the builder that charges the business's fee on an order and the fee in tenths of a basis point.
type builderWire struct {
	Address string `json:"b" msgpack:"b"`
	Fee     int    `json:"f" msgpack:"f"`
}

// orderAction is the request that places one or more orders, with the builder fee last when there is one.
type orderAction struct {
	Type     string       `json:"type" msgpack:"type"`
	Orders   []orderWire  `json:"orders" msgpack:"orders"`
	Grouping string       `json:"grouping" msgpack:"grouping"`
	Builder  *builderWire `json:"builder,omitempty" msgpack:"builder,omitempty"`
}

// cancelWire names one order to cancel by market and order number.
type cancelWire struct {
	Asset int   `json:"a" msgpack:"a"`
	Oid   int64 `json:"o" msgpack:"o"`
}

// cancelAction is the request that cancels orders by their order numbers.
type cancelAction struct {
	Type    string       `json:"type" msgpack:"type"`
	Cancels []cancelWire `json:"cancels" msgpack:"cancels"`
}

// cancelByCloidWire names one order to cancel by market and our own order ID.
type cancelByCloidWire struct {
	Asset int    `json:"asset" msgpack:"asset"`
	Cloid string `json:"cloid" msgpack:"cloid"`
}

// cancelByCloidAction is the request that cancels orders by our own order IDs.
type cancelByCloidAction struct {
	Type    string              `json:"type" msgpack:"type"`
	Cancels []cancelByCloidWire `json:"cancels" msgpack:"cancels"`
}

// updateLeverageAction is the request that changes leverage and margin mode for one market.
type updateLeverageAction struct {
	Type     string `json:"type" msgpack:"type"`
	Asset    int    `json:"asset" msgpack:"asset"`
	IsCross  bool   `json:"isCross" msgpack:"isCross"`
	Leverage int    `json:"leverage" msgpack:"leverage"`
}
