// Registers a wallet's cross-margin Phoenix trader account through Phoenix's onboarder: /v1/exchange/build-register-ixs
// returns register_trader (when the account does not exist yet) and set_trader_capabilities_delegated, which are checked
// against the source's layouts, signed by the wallet as fee payer and rent payer, and posted to
// /v1/exchange/send-register-ixs, where Phoenix's onboarder (PHOENIX_ONBOARDER) co-signs and sends the transaction.

package phoenix

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the registration routes, the status of a registered account and register_trader's one optional preference bit.
const (
	buildRegisterPath      = "/v1/exchange/build-register-ixs"
	sendRegisterPath       = "/v1/exchange/send-register-ixs"
	statusRegistered       = "registered"
	disableCollateralSweep = 1
)

// discSetCapabilitiesDelegated tags the onboarder's capability grant, set_trader_capabilities_delegated in discriminants.rs.
var discSetCapabilitiesDelegated = discriminator("set_trader_capabilities_delegated")

// allCapabilities is the Borsh capability update onboard_trader_delegated.rs grants: six toggles, each enabled, in its order.
var allCapabilities = []byte{6, 0, 0, 0, 0, 1, 1, 1, 3, 1, 2, 1, 4, 1, 5, 1}

// buildRegisterBody is the request to /v1/exchange/build-register-ixs, as rust/api/src/routes/exchange.rs names it.
type buildRegisterBody struct {
	TraderAuthority string `json:"traderAuthority"`
	TxFeePayer      string `json:"txFeePayer"`
	MaxPositions    int    `json:"maxPositions"`
}

// registerIxs is the reply of /v1/exchange/build-register-ixs.
type registerIxs struct {
	Instructions          []apiInstruction `json:"instructions"`
	TraderPDA             string           `json:"traderPda"`
	TraderOnboarder       string           `json:"traderOnboarder"`
	TxFeePayer            string           `json:"txFeePayer"`
	MaxPositions          int              `json:"maxPositions"`
	IncludeRegisterTrader bool             `json:"includeRegisterTrader"`
}

// sendRegisterBody is the request to /v1/exchange/send-register-ixs: the wallet-signed transaction and who it registers.
type sendRegisterBody struct {
	Transaction           string `json:"transaction"`
	TraderAuthority       string `json:"traderAuthority"`
	TxFeePayer            string `json:"txFeePayer"`
	MaxPositions          int    `json:"maxPositions"`
	TraderPDAIndex        int    `json:"traderPdaIndex"`
	TraderSubaccountIndex int    `json:"traderSubaccountIndex"`
}

// sendRegisterReply is the reply of /v1/exchange/send-register-ixs.
type sendRegisterReply struct {
	Signature string `json:"signature"`
	TraderPDA string `json:"traderPda"`
}

// Register has Phoenix's onboarder register the wallet's cross-margin trader account and grant it every capability;
// an account that already has them is reported as registered and nothing is sent.
func (c *Client) Register(ctx context.Context, account string) (venue.OrderResult, error) {
	auth, p, err := c.writeSetup(account)
	if err != nil {
		return venue.OrderResult{}, err
	}
	onboarder, err := sol.PublicKeyFromBase58(c.cfg.Onboarder)
	if err != nil {
		return venue.OrderResult{}, fmt.Errorf("%w: phoenix onboarder (PHOENIX_ONBOARDER)", venue.ErrNotConfigured)
	}
	res := venue.OrderResult{Venue: venue.Phoenix, Status: statusRegistered}
	done, err := c.registered(ctx, account)
	if err != nil || done {
		return res, err
	}
	k, err := c.exchangeKeys(ctx, p)
	if err != nil {
		return venue.OrderResult{}, err
	}
	var built registerIxs
	body := buildRegisterBody{TraderAuthority: account, TxFeePayer: account, MaxPositions: crossMarginMaxPosition}
	if err := c.post(ctx, buildRegisterPath, body, &built); err != nil {
		return venue.OrderResult{}, err
	}
	ixs, err := c.verifyRegister(built, auth, onboarder, p, k)
	if err != nil {
		return venue.OrderResult{}, err
	}
	pol := c.policy(account)
	pol.AllowedSigners = append(pol.AllowedSigners, onboarder.String())
	relay := func(ctx context.Context, signed []byte) (string, error) {
		var out sendRegisterReply
		err := c.post(ctx, sendRegisterPath, sendRegisterBody{
			Transaction: base64.StdEncoding.EncodeToString(signed), TraderAuthority: account, TxFeePayer: account,
			MaxPositions: built.MaxPositions, TraderPDAIndex: c.cfg.TraderPDAIndex, TraderSubaccountIndex: crossMarginSubaccount,
		}, &out)
		return out.Signature, err
	}
	sig, err := c.sol.SendInstructionsVia(ctx, account, ixs, pol, relay)
	return sendOutcome(res, sig, err)
}

// registered reports whether Phoenix knows the wallet's cross-margin subaccount and its onboarder has granted every capability.
func (c *Client) registered(ctx context.Context, account string) (bool, error) {
	st, err := c.traderState(ctx, account)
	if errors.Is(err, venue.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, sa := range st.Snapshot.Subaccounts {
		if sa.SubaccountIndex == crossMarginSubaccount {
			return st.Snapshot.Capabilities.onboarded(), nil
		}
	}
	return false, nil
}

// verifyRegister refuses Phoenix's registration unless it registers the wallet's own cross-margin account, paid by the
// wallet, and grants it capabilities signed by the configured onboarder, with nothing else but compute budget settings.
func (c *Client) verifyRegister(b registerIxs, auth, onboarder sol.PublicKey, p programAddresses, k exchangeKeys) ([]solana.Instruction, error) {
	trader := c.crossMarginAccount(p, auth)
	switch {
	case b.TraderOnboarder != onboarder.String():
		return nil, fmt.Errorf("%w: phoenix registration names onboarder %s, not the configured one", venue.ErrUpstream, b.TraderOnboarder)
	case b.TxFeePayer != auth.String() || b.TraderPDA != trader.String():
		return nil, fmt.Errorf("%w: phoenix registration is for another payer or trader account", venue.ErrUpstream)
	case b.MaxPositions < 1 || b.MaxPositions > crossMarginMaxPosition:
		return nil, fmt.Errorf("%w: phoenix registration has %d max positions", venue.ErrUpstream, b.MaxPositions)
	}
	ixs, err := c.registerInstructions(b.Instructions, auth, onboarder)
	if err != nil {
		return nil, err
	}
	registers, grants := 0, 0
	for i, ix := range ixs {
		if ix.ProgramID == solana.ComputeBudgetProgram {
			continue
		}
		var err error
		switch disc := [8]byte(ix.Data[:8]); disc {
		case discRegisterTrader:
			registers++
			err = c.checkRegisterTrader(ix, auth, p, b.MaxPositions)
		case discSetCapabilitiesDelegated:
			grants++
			err = checkCapabilityGrant(ix, auth, trader, onboarder, p, k)
		default:
			err = errors.New("is not a registration instruction")
		}
		if err != nil {
			return nil, refuse(i, err.Error())
		}
	}
	if grants != 1 || registers > 1 || (registers == 1) != b.IncludeRegisterTrader {
		return nil, fmt.Errorf("%w: phoenix registration has %d register and %d capability instructions", venue.ErrUpstream, registers, grants)
	}
	return ixs, nil
}

// registerInstructions converts Phoenix's registration instructions, refusing any other program, short Phoenix data
// or a signer other than the wallet and the onboarder.
func (c *Client) registerInstructions(in []apiInstruction, auth, onboarder sol.PublicKey) ([]solana.Instruction, error) {
	out := make([]solana.Instruction, 0, len(in))
	for i, ix := range in {
		if ix.ProgramID != c.cfg.ProgramID && ix.ProgramID != solana.ComputeBudgetProgram {
			return nil, refuse(i, "targets program "+ix.ProgramID)
		}
		data := make([]byte, len(ix.Data))
		for j, b := range ix.Data {
			if b < 0 || b > 255 {
				return nil, refuse(i, "has a data byte out of range")
			}
			data[j] = byte(b)
		}
		if ix.ProgramID == c.cfg.ProgramID && len(data) < 8 {
			return nil, refuse(i, "has no instruction tag")
		}
		metas := make([]solana.AccountMeta, 0, len(ix.Keys))
		for _, k := range ix.Keys {
			if k.IsSigner && k.Pubkey != auth.String() && k.Pubkey != onboarder.String() {
				return nil, refuse(i, "requires unexpected signer "+k.Pubkey)
			}
			metas = append(metas, solana.AccountMeta{Pubkey: k.Pubkey, IsSigner: k.IsSigner, IsWritable: k.IsWritable})
		}
		out = append(out, solana.Instruction{ProgramID: ix.ProgramID, Accounts: metas, Data: data})
	}
	return out, nil
}

// checkRegisterTrader compares register_trader with the source's layout for the wallet paying for its own cross-margin
// account; only the collateral-sweep preference bit may differ.
func (c *Client) checkRegisterTrader(ix solana.Instruction, auth sol.PublicKey, p programAddresses, maxPositions int) error {
	want := p.registerTraderIx(auth, auth, byte(c.cfg.TraderPDAIndex), crossMarginSubaccount, uint32(maxPositions))
	if len(ix.Data) != len(want.Data) || !slices.Equal(ix.Accounts, want.Accounts) {
		return errors.New("does not register the wallet's own cross-margin account")
	}
	bits := binary.LittleEndian.Uint32(ix.Data[12:16])
	got := slices.Concat(ix.Data[:12], ix.Data[16:])
	if !bytes.Equal(got, slices.Concat(want.Data[:12], want.Data[16:])) || bits&^disableCollateralSweep != 0 {
		return errors.New("registers with other settings")
	}
	return nil
}

// checkCapabilityGrant compares set_trader_capabilities_delegated with onboard_trader_delegated.rs: every capability
// on, signed by the onboarder, for the wallet's trader account, with only the program's trader index accounts after it.
func checkCapabilityGrant(ix solana.Instruction, auth, trader, onboarder sol.PublicKey, p programAddresses, k exchangeKeys) error {
	if !bytes.Equal(ix.Data[8:], allCapabilities) {
		return errors.New("grants other capabilities")
	}
	head := []solana.AccountMeta{meta(p.program, false, false), meta(p.logAuthority, false, false), meta(p.globalConfig, false, false), meta(onboarder, true, false)}
	if len(ix.Accounts) < len(head)+2 || !slices.Equal(ix.Accounts[:len(head)], head) {
		return errors.New("is not signed by the onboarder under the program's accounts")
	}
	permission := ix.Accounts[len(head)]
	if permission.IsSigner || !permission.IsWritable || permission.Pubkey == auth.String() || permission.Pubkey == trader.String() {
		return errors.New("has a malformed permission account")
	}
	if ix.Accounts[len(head)+1] != meta(trader, false, true) {
		return errors.New("grants capabilities to another trader account")
	}
	index := slices.Concat(writableKeys(k.globalTraderIndex), writableKeys(k.activeTraderBuffer))
	if !slices.Equal(ix.Accounts[len(head)+2:], index) {
		return errors.New("names other trader index accounts than the exchange's")
	}
	return nil
}
