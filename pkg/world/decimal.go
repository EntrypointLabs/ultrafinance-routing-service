package world

import "github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"

// tokenDecimals is the number of decimal places of CASH and every outcome token.
const tokenDecimals = 6

// contracts turns a World fixed-point count, given in raw six-decimal units, into whole contracts, or "" when it is not a number.
func contracts(fp venue.Num) string {
	return venue.FromUnits(string(fp), tokenDecimals)
}
