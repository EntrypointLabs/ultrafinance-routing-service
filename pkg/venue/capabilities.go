package venue

// Capabilities says what a venue supports, so a client offers only the orders, actions and history the venue serves.
type Capabilities struct {
	OrderTypes         []OrderType   `json:"orderTypes"`
	TimeInForce        []TimeInForce `json:"timeInForce"`
	Leverage           bool          `json:"leverage"`
	TakeProfitStopLoss bool          `json:"takeProfitStopLoss"`
	ReduceOnly         bool          `json:"reduceOnly"`
	ModifyOrder        bool          `json:"modifyOrder"`
	CancelOrder        bool          `json:"cancelOrder"`
	CancelAll          bool          `json:"cancelAll"`
	OpenOrders         bool          `json:"openOrders"`
	OrderHistory       bool          `json:"orderHistory"`
	Fills              bool          `json:"fills"`
	Collateral         bool          `json:"collateral"`
	Claim              bool          `json:"claim"`
}

// Describer is a venue that reports its Capabilities.
type Describer interface {
	Capabilities() Capabilities
}

// SwapCapabilities is what a venue whose trades are market swaps that fill at once supports: market orders and the fills the platform booked.
func SwapCapabilities() Capabilities {
	return Capabilities{OrderTypes: []OrderType{MarketOrder}, TimeInForce: []TimeInForce{}, OrderHistory: true, Fills: true}
}
