package phoenix

import (
	"fmt"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// traderSeed is the fixed word used when working out a trader's account address.
const traderSeed = "trader"

// traderPDAs works out and remembers the trader account addresses that belong to one wallet.
type traderPDAs struct {
	authority sol.PublicKey
	program   sol.PublicKey
	pdaIndex  byte
	derived   []string
}

// newTraderPDAs checks the wallet, program and index values and prepares to work out trader addresses.
func newTraderPDAs(authority, program string, pdaIndex int) (*traderPDAs, error) {
	auth, err := sol.PublicKeyFromBase58(authority)
	if err != nil {
		return nil, fmt.Errorf("%w: account must be a solana public key", venue.ErrInvalidOrder)
	}
	prog, err := sol.PublicKeyFromBase58(program)
	if err != nil {
		return nil, fmt.Errorf("%w: phoenix program id", venue.ErrNotConfigured)
	}
	if pdaIndex < 0 || pdaIndex > 255 {
		return nil, fmt.Errorf("%w: phoenix trader pda index must be in [0,255]", venue.ErrNotConfigured)
	}
	return &traderPDAs{authority: auth, program: prog, pdaIndex: byte(pdaIndex)}, nil
}

// at returns the trader account address for a given subaccount number, working it out the first time.
func (t *traderPDAs) at(subaccount int) string {
	for len(t.derived) <= subaccount {
		seeds := [][]byte{[]byte(traderSeed), t.authority[:], {t.pdaIndex, byte(len(t.derived))}}
		pda, _, err := sol.FindProgramAddress(seeds, t.program)
		key := ""
		if err == nil {
			key = pda.String()
		}
		t.derived = append(t.derived, key)
	}
	return t.derived[subaccount]
}

// referenced reports whether any of the given accounts is one of this wallet's trader accounts.
func (t *traderPDAs) referenced(keys []accountMeta) bool {
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[k.Pubkey] = struct{}{}
	}
	for sub := range 256 {
		if _, ok := set[t.at(sub)]; ok {
			return true
		}
	}
	return false
}
