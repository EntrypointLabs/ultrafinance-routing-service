// Deposits USDC into a Phoenix trader account and withdraws free collateral back to USDC; register.go registers the account.
// The instructions are built locally from the ported layouts in program.go; only the exchange's dynamic
// account keys come from Phoenix's API, and each one that has a derivation in the source is checked against it.

package phoenix

import (
	"context"
	"fmt"
	"math/big"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the statuses and limits of collateral moves.
const (
	collateralSymbol    = "USDC"
	maxArenaAccounts    = 256
	exchangeKeysAPIPath = "/v1/view/exchange/keys"
)

// exchangeKeysView is the reply of /v1/view/exchange/keys, as rust/types/src/exchange.rs ExchangeKeysView names it.
type exchangeKeysView struct {
	ProgramID          *string  `json:"programId"`
	GlobalConfig       string   `json:"globalConfig"`
	CanonicalMint      string   `json:"canonicalMint"`
	GlobalVault        string   `json:"globalVault"`
	PerpAssetMap       string   `json:"perpAssetMap"`
	GlobalTraderIndex  []string `json:"globalTraderIndex"`
	ActiveTraderBuffer []string `json:"activeTraderBuffer"`
	WithdrawQueue      string   `json:"withdrawQueue"`
}

// exchangeKeys are the checked exchange accounts that deposit and withdraw instructions name.
type exchangeKeys struct {
	canonicalMint      sol.PublicKey
	globalVault        sol.PublicKey
	perpAssetMap       sol.PublicKey
	withdrawQueue      sol.PublicKey
	globalTraderIndex  []sol.PublicKey
	activeTraderBuffer []sol.PublicKey
}

// addresses works out the fixed Phoenix and Ember accounts for the configured program and USDC mint.
func (c *Client) addresses() (programAddresses, error) {
	return newProgramAddresses(c.cfg.ProgramID, c.cfg.USDCMint)
}

// arenaSet returns every valid overflow arena address (indices 1 to 256) for the trader index and trader buffer seeds.
func (c *Client) arenaSet(program sol.PublicKey) map[string]map[string]bool {
	c.arenaOnce.Do(func() {
		c.arenas = map[string]map[string]bool{}
		for _, seed := range []string{seedGlobalTraderIndex, seedActiveTraderBuffer} {
			set := make(map[string]bool, maxArenaAccounts)
			for i := 1; i <= maxArenaAccounts; i++ {
				set[arenaAddress(program, seed, uint16(i)).String()] = true
			}
			c.arenas[seed] = set
		}
	})
	return c.arenas
}

// exchangeKeys fetches the exchange's account keys and refuses any that do not match their derivation in the source.
func (c *Client) exchangeKeys(ctx context.Context, p programAddresses) (exchangeKeys, error) {
	var v exchangeKeysView
	if err := c.get(ctx, exchangeKeysAPIPath, nil, &v); err != nil {
		return exchangeKeys{}, err
	}
	return checkExchangeKeys(v, p, c.arenaSet(p.program))
}

// checkExchangeKeys parses the keys and checks the program, global config, vault and trader index accounts.
func checkExchangeKeys(v exchangeKeysView, p programAddresses, arenas map[string]map[string]bool) (exchangeKeys, error) {
	bad := func(what string) (exchangeKeys, error) {
		return exchangeKeys{}, fmt.Errorf("%w: phoenix exchange keys: %s", venue.ErrUpstream, what)
	}
	if v.ProgramID != nil && *v.ProgramID != p.program.String() {
		return bad("program id is not the configured one")
	}
	if v.GlobalConfig != p.globalConfig.String() {
		return bad("global config is not the program's")
	}
	var k exchangeKeys
	var err error
	for _, f := range []struct {
		raw string
		dst *sol.PublicKey
	}{{v.CanonicalMint, &k.canonicalMint}, {v.GlobalVault, &k.globalVault}, {v.PerpAssetMap, &k.perpAssetMap}, {v.WithdrawQueue, &k.withdrawQueue}} {
		if *f.dst, err = sol.PublicKeyFromBase58(f.raw); err != nil {
			return bad("malformed key")
		}
	}
	if k.globalVault != pda(p.program, []byte(seedVault), k.canonicalMint[:]) {
		return bad("global vault is not the canonical mint's vault")
	}
	if k.globalTraderIndex, err = arenaKeys(p.program, seedGlobalTraderIndex, v.GlobalTraderIndex, arenas); err != nil {
		return bad(err.Error())
	}
	if k.activeTraderBuffer, err = arenaKeys(p.program, seedActiveTraderBuffer, v.ActiveTraderBuffer, arenas); err != nil {
		return bad(err.Error())
	}
	return k, nil
}

// arenaKeys checks that the first key is the header at index 0 and every other key is a distinct overflow arena.
func arenaKeys(program sol.PublicKey, seed string, raw []string, arenas map[string]map[string]bool) ([]sol.PublicKey, error) {
	if len(raw) == 0 || len(raw) > maxArenaAccounts+1 {
		return nil, fmt.Errorf("%s has %d accounts", seed, len(raw))
	}
	if raw[0] != arenaAddress(program, seed, 0).String() {
		return nil, fmt.Errorf("%s header is not the program's", seed)
	}
	seen := map[string]bool{}
	out := make([]sol.PublicKey, 0, len(raw))
	for i, r := range raw {
		if i > 0 && (!arenas[seed][r] || seen[r]) {
			return nil, fmt.Errorf("%s account %d is not a program arena", seed, i)
		}
		seen[r] = true
		out = append(out, sol.MustPublicKeyFromBase58(r))
	}
	return out, nil
}

// usdcBaseUnits turns a positive USDC amount into base units, refusing fractions of a base unit and amounts too big for u64.
func usdcBaseUnits(amount string) (uint64, error) {
	v, err := parsePositive("amount", amount)
	if err != nil {
		return 0, err
	}
	v.Mul(v, pow10(quoteLotDecimals))
	if !v.IsInt() || !v.Num().IsUint64() {
		return 0, fmt.Errorf("%w: amount must have at most %d decimals and fit the venue's range", venue.ErrInvalidOrder, quoteLotDecimals)
	}
	return v.Num().Uint64(), nil
}

// collateralRequest checks the wallet and amount and loads everything a deposit or withdrawal needs.
func (c *Client) collateralRequest(ctx context.Context, account, amount string) (programAddresses, sol.PublicKey, exchangeKeys, uint64, error) {
	units, err := usdcBaseUnits(amount)
	if err != nil {
		return programAddresses{}, sol.PublicKey{}, exchangeKeys{}, 0, err
	}
	auth, p, err := c.writeSetup(account)
	if err != nil {
		return programAddresses{}, sol.PublicKey{}, exchangeKeys{}, 0, err
	}
	k, err := c.exchangeKeys(ctx, p)
	if err != nil {
		return programAddresses{}, sol.PublicKey{}, exchangeKeys{}, 0, err
	}
	return p, auth, k, units, nil
}

// writeSetup checks the wallet and that a Solana client is set, and returns the wallet key and program accounts.
func (c *Client) writeSetup(account string) (sol.PublicKey, programAddresses, error) {
	auth, err := sol.PublicKeyFromBase58(account)
	if err != nil {
		return sol.PublicKey{}, programAddresses{}, fmt.Errorf("%w: account must be a solana public key", venue.ErrInvalidOrder)
	}
	p, err := c.addresses()
	if err != nil {
		return sol.PublicKey{}, programAddresses{}, err
	}
	if c.sol == nil {
		return sol.PublicKey{}, programAddresses{}, fmt.Errorf("%w: phoenix solana client", venue.ErrNotConfigured)
	}
	return auth, p, nil
}

// crossMarginAccount returns the wallet's cross-margin trader account at the configured index.
func (c *Client) crossMarginAccount(p programAddresses, auth sol.PublicKey) sol.PublicKey {
	return traderAddress(p.program, auth, byte(c.cfg.TraderPDAIndex), crossMarginSubaccount)
}

// collateralPolicy returns the signing rules for a deposit or withdrawal: Phoenix, Ember and the token programs, and the expected USDC change.
func (c *Client) collateralPolicy(authority string, programs []string, change solana.BalanceChange) solana.Policy {
	pol := c.policy(authority)
	pol.AllowedPrograms = append(pol.AllowedPrograms, programs...)
	pol.Expect = []solana.BalanceChange{change}
	return pol
}

// Deposit moves amount USDC from the wallet into its Phoenix cross-margin trader account through Ember.
func (c *Client) Deposit(ctx context.Context, account, amount string) (venue.OrderResult, error) {
	p, auth, k, units, err := c.collateralRequest(ctx, account, amount)
	if err != nil {
		return venue.OrderResult{}, err
	}
	units64 := new(big.Int).SetUint64(units).String()
	pol := c.collateralPolicy(account, []string{EmberProgramID, solana.AssociatedTokenProgram},
		solana.BalanceChange{Owner: account, Mint: p.usdcMint.String(), MaxDecrease: units64})
	ctx = signer.WithCollateral(ctx, signer.Collateral{Kind: signer.CollateralDeposit, Amount: units64})
	return c.send(ctx, account, p.depositIxs(auth, c.crossMarginAccount(p, auth), k, units), pol,
		venue.OrderResult{Venue: venue.Phoenix, Symbol: collateralSymbol, Status: statusSubmitted})
}

// Withdraw moves amount of free collateral from the cross-margin trader account back to the wallet as USDC,
// after checking Phoenix's account data says the account is healthy and the amount is withdrawable. Its one token
// approval, of exactly amount from the wallet's canonical-token account to the Ember state, is the only one allowed.
func (c *Client) Withdraw(ctx context.Context, account, amount string) (venue.OrderResult, error) {
	p, auth, k, units, err := c.collateralRequest(ctx, account, amount)
	if err != nil {
		return venue.OrderResult{}, err
	}
	if err := c.checkWithdrawable(ctx, account, amount); err != nil {
		return venue.OrderResult{}, err
	}
	units64 := new(big.Int).SetUint64(units).String()
	pol := c.collateralPolicy(account, []string{EmberProgramID, solana.AssociatedTokenProgram, solana.TokenProgram},
		solana.BalanceChange{Owner: account, Mint: p.usdcMint.String(), MinDelta: units64})
	pol.AllowedApprove = &solana.AllowedApprove{Delegate: p.emberState.String(), Source: ataAddress(auth, k.canonicalMint).String(), Amount: units}
	ctx = signer.WithCollateral(ctx, signer.Collateral{Kind: signer.CollateralWithdraw, Amount: units64})
	return c.send(ctx, account, p.withdrawIxs(auth, c.crossMarginAccount(p, auth), k, units), pol,
		venue.OrderResult{Venue: venue.Phoenix, Symbol: collateralSymbol, Status: statusSubmitted})
}

// checkWithdrawable refuses a withdrawal unless the cross-margin subaccount's margin is there, healthy, safe and has
// at least amount free; a margin Phoenix could not work out, or one with a missing number, refuses it too.
func (c *Client) checkWithdrawable(ctx context.Context, account, amount string) error {
	st, err := c.traderState(ctx, account)
	if err != nil {
		return err
	}
	want, ok := parseDecimal(amount)
	if !ok {
		return fmt.Errorf("%w: amount is not a decimal", venue.ErrInvalidOrder)
	}
	for _, sa := range st.Snapshot.Subaccounts {
		if sa.SubaccountIndex != crossMarginSubaccount {
			continue
		}
		m, err := sa.margin()
		if err != nil {
			return err
		}
		if m.RiskState != riskStateHealthy || m.RiskTier != riskTierSafe {
			return fmt.Errorf("%w: phoenix account is %s/%s; only a healthy, safe account may withdraw", venue.ErrInvalidOrder, m.RiskState, m.RiskTier)
		}
		if free := m.WithdrawableQuoteCollateral.rat(); want.Cmp(free) > 0 {
			return fmt.Errorf("%w: amount %s exceeds free collateral %s", venue.ErrInvalidOrder, amount, ratString(free))
		}
		return nil
	}
	return fmt.Errorf("%w: phoenix account has no cross-margin subaccount", venue.ErrInvalidOrder)
}
