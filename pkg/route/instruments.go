// Package route decides where a routed order goes: a reviewed list of instruments that several venues trade as the
// same product, Derive to find candidates for that list in the market catalogue, and the walk over each venue's book
// that adds its fees and picks the best all-in price. Stocks, stock perps, prediction markets and builder-deployed
// Hyperliquid markets are never routed.
package route

import (
	"slices"
	"strings"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Leg is one venue's market for an instrument.
type Leg struct {
	Venue  venue.Name `json:"venue"`
	Symbol string     `json:"symbol"`
}

// Instrument is one product several venues trade as the same thing, and each venue's market for it in the order ties are broken.
type Instrument struct {
	ID    string           `json:"id"`
	Kind  venue.MarketKind `json:"kind" enums:"perp,spot"`
	Base  string           `json:"base"`
	Quote string           `json:"quote"`
	Legs  []Leg            `json:"legs"`
}

// sharedPerps are the crypto perps Hyperliquid's main exchange and Phoenix both list under the same symbol and in the same units; k-prefixed symbols are 1,000 tokens on both. Checked against both books on 2026-12-09: every pair's mid price was within 1.4%.
var sharedPerps = []string{
	"AAVE", "ADA", "AERO", "ARB", "AVAX", "BNB", "BTC", "CHIP", "CRV", "DOGE", "ENA", "ETH", "FARTCOIN", "FET", "FIL",
	"HYPE", "JTO", "JUP", "kBONK", "kPEPE", "kSHIB", "LINK", "LIT", "LTC", "MEGA", "MET", "MON", "MORPHO", "NEAR",
	"ONDO", "PONS", "PUMP", "RENDER", "SKR", "SOL", "SUI", "TAO", "TRX", "UNI", "VIRTUAL", "VVV", "WLD", "XLM", "XPL",
	"XRP", "ZEC", "ZRO",
}

// sharedSpot are the spot markets Jupiter and Hyperliquid both trade against USDC: SOL on Solana, and Unit's USOL, which Unit backs one for one with SOL, on Hyperliquid.
var sharedSpot = []Instrument{
	{ID: "SOL/USDC", Kind: venue.Spot, Base: "SOL", Quote: "USDC", Legs: []Leg{
		{Venue: venue.Jupiter, Symbol: "SOL/USDC"},
		{Venue: venue.Hyperliquid, Symbol: "USOL/USDC"},
	}},
}

// instruments is every routable instrument, built once from the lists above.
var instruments = build()

// build turns the reviewed lists into instruments, perps first, each sorted by id.
func build() []Instrument {
	out := make([]Instrument, 0, len(sharedPerps)+len(sharedSpot))
	for _, s := range sharedPerps {
		out = append(out, Instrument{ID: s + "-PERP", Kind: venue.Perp, Base: s, Quote: "USD", Legs: []Leg{
			{Venue: venue.Hyperliquid, Symbol: s},
			{Venue: venue.Phoenix, Symbol: s},
		}})
	}
	slices.SortFunc(out, func(a, b Instrument) int { return strings.Compare(a.ID, b.ID) })
	return append(out, sharedSpot...)
}

// Instruments returns every routable instrument; callers must not change it.
func Instruments() []Instrument {
	return instruments
}

// Find returns the instrument with this id, ignoring case.
func Find(id string) (Instrument, bool) {
	i := slices.IndexFunc(instruments, func(in Instrument) bool { return strings.EqualFold(in.ID, id) })
	if i < 0 {
		return Instrument{}, false
	}
	return instruments[i], true
}

// candidateKey is what two markets must share to be offered as the same instrument.
type candidateKey struct {
	kind  venue.MarketKind
	class string
	base  string
	quote string
}

// Derive groups catalogue markets into candidate instruments: active markets of the same kind and asset class whose base and quote match across at least two venues. Unit's U-prefixed Hyperliquid spot tokens count as their underlying, and prediction markets, stocks and builder-deployed markets (a symbol with a colon) are left out. A candidate still needs review before it joins the list above.
func Derive(markets []venue.Market) []Instrument {
	groups := map[candidateKey][]Leg{}
	order := []candidateKey{}
	for _, m := range markets {
		key, ok := keyOf(m)
		if !ok {
			continue
		}
		if slices.ContainsFunc(groups[key], func(l Leg) bool { return l.Venue == m.Venue }) {
			continue
		}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], Leg{Venue: m.Venue, Symbol: m.Symbol})
	}
	out := []Instrument{}
	for _, key := range order {
		if legs := groups[key]; len(legs) > 1 {
			out = append(out, Instrument{ID: idOf(key), Kind: key.kind, Base: key.base, Quote: key.quote, Legs: legs})
		}
	}
	return out
}

// keyOf returns what a market must share with another to be the same instrument, or false when it can never be routed.
func keyOf(m venue.Market) (candidateKey, bool) {
	class := strings.ToLower(m.Extra["assetClass"])
	routable := m.Kind == venue.Perp || m.Kind == venue.Spot
	if !routable || m.Status != "active" || strings.Contains(m.Symbol, ":") || class == "stock" || class == "stocks" {
		return candidateKey{}, false
	}
	base, quote := m.Base, m.Quote
	if m.Kind == venue.Perp {
		quote = "USD"
	}
	if m.Venue == venue.Hyperliquid && m.Kind == venue.Spot && len(base) > 1 && strings.HasPrefix(base, "U") {
		base = base[1:]
	}
	if class == "" {
		class = "crypto"
	}
	return candidateKey{kind: m.Kind, class: class, base: base, quote: quote}, base != "" && quote != ""
}

// idOf names a candidate the way the reviewed list does: BTC-PERP for a perp, SOL/USDC for spot.
func idOf(k candidateKey) string {
	if k.kind == venue.Perp {
		return k.base + "-PERP"
	}
	return k.base + "/" + k.quote
}
