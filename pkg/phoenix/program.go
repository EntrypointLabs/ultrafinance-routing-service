// Ported Phoenix and Ember account layouts: program ids, PDA seeds, discriminators and instruction builders.
// Every constant and byte layout here is copied from Ellipsis-Labs/rise-public; docs/IMPLEMENTATION.md under Phoenix
// lists the exact paths and commit. The builders are pure, so tests can pin them to the source's vectors.

package phoenix

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the program ids and mints that rise-public pins in rust/ix/src/constants.rs.
const (
	EmberProgramID = "EMBERpYNE6ehWmXymZZS2skiFmCa9V5dp14e1iduM5qy"
	USDCMint       = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
)

// These are the PDA seeds rise-public uses in rust/ix/src/constants.rs and rust/accounts/src/pda.rs.
const (
	seedLog                = "log"
	seedGlobal             = "global"
	seedVault              = "vault"
	seedState              = "state"
	seedGlobalTraderIndex  = "global_trader_index"
	seedActiveTraderBuffer = "active_trader_buffer"
	seedSpline             = "spline"
	seedConditionalOrders  = "conditional_orders"
)

// These are the one-byte instruction tags of the SPL programs, from rust/ix/src/create_ata.rs and spl_approve.rs.
const (
	ataCreateIdempotentTag = 1
	tokenApproveTag        = 4
)

// These are the register_trader settings rise-public's build_register_trader uses for a cross-margin account.
const (
	crossMarginSubaccount  = 0
	crossMarginMaxPosition = 128
)

// maxCancelIDs is the most orders one cancel_orders_by_id may name, MAX_CANCEL_ORDER_IDS in rust/ix/src/cancel_orders.rs.
const maxCancelIDs = 100

// bpsDenominator is how many basis points make a whole, BasisPoints::DENOMINATOR in rust/math/src/quantities/types.rs.
const bpsDenominator = 10_000

// leverageBpsPerX is how many basis points make 1x leverage in withdraw_to_target_leverage, from the TS SDK's types.
const leverageBpsPerX = bpsDenominator

// discriminator returns the 8-byte Anchor-style tag sha256("global:"+name)[:8] that both Phoenix and Ember use.
func discriminator(name string) [8]byte {
	sum := sha256.Sum256([]byte("global:" + name))
	var out [8]byte
	copy(out[:], sum[:8])
	return out
}

// These are the instruction tags this package builds or reads, named as in rust/ix/src/discriminants.rs.
var (
	discDepositFunds               = discriminator("deposit_funds")
	discWithdrawFunds              = discriminator("withdraw_funds")
	discRegisterTrader             = discriminator("register_trader")
	discPlaceMarketOrder           = discriminator("place_market_order")
	discPlaceLimitOrder            = discriminator("place_limit_order")
	discPlaceLimitWithConditionals = discriminator("place_limit_order_with_conditionals")
	discTransferCollateral         = discriminator("transfer_collateral")
	discTransferChildToParent      = discriminator("transfer_collateral_child_to_parent")
	discWithdrawToTargetLeverage   = discriminator("withdraw_to_target_leverage")
	discSyncParentToChild          = discriminator("sync_parent_to_child")
	discCreateConditionalOrders    = discriminator("create_conditional_orders_account")
	discPlaceAttachedConditional   = discriminator("place_attached_conditional_order")
	discPlacePositionConditional   = discriminator("place_position_conditional_order")
	discCancelConditionalOrder     = discriminator("cancel_conditional_order")
	discCancelOrdersByID           = discriminator("cancel_orders_by_id")
	discCancelAll                  = discriminator("cancel_all")
	discCancelAllPlusConditional   = discriminator("cancel_all_plus_conditional")
	discEmberDeposit               = discriminator("deposit")
	discEmberWithdraw              = discriminator("withdraw")
)

// programAddresses are the fixed accounts every Phoenix instruction names, all worked out from the program id.
type programAddresses struct {
	program      sol.PublicKey
	logAuthority sol.PublicKey
	globalConfig sol.PublicKey
	emberState   sol.PublicKey
	emberVault   sol.PublicKey
	usdcMint     sol.PublicKey
}

// newProgramAddresses works out the log authority, global configuration and Ember accounts for a Phoenix program.
func newProgramAddresses(program, usdcMint string) (programAddresses, error) {
	prog, err := sol.PublicKeyFromBase58(program)
	if err != nil {
		return programAddresses{}, fmt.Errorf("%w: phoenix program id", venue.ErrNotConfigured)
	}
	usdc, err := sol.PublicKeyFromBase58(usdcMint)
	if err != nil {
		return programAddresses{}, fmt.Errorf("%w: phoenix usdc mint", venue.ErrNotConfigured)
	}
	ember := sol.MustPublicKeyFromBase58(EmberProgramID)
	return programAddresses{
		program:      prog,
		logAuthority: pda(prog, []byte(seedLog)),
		globalConfig: pda(prog, []byte(seedGlobal)),
		emberState:   pda(ember, prog[:], []byte(seedState)),
		emberVault:   pda(ember, prog[:], []byte(seedVault)),
		usdcMint:     usdc,
	}, nil
}

// pda works out a program-derived address, returning the zero key in the practically impossible case that none exists.
func pda(program sol.PublicKey, seeds ...[]byte) sol.PublicKey {
	key, _, err := sol.FindProgramAddress(seeds, program)
	if err != nil {
		return sol.PublicKey{}
	}
	return key
}

// traderAddress works out a trader account: seeds "trader", authority and the two bytes pda index and subaccount.
func traderAddress(program, authority sol.PublicKey, pdaIndex, subaccount byte) sol.PublicKey {
	return pda(program, []byte(traderSeed), authority[:], []byte{pdaIndex, subaccount})
}

// arenaAddress works out a global trader index or active trader buffer account; index 0 is the header.
func arenaAddress(program sol.PublicKey, seed string, index uint16) sol.PublicKey {
	return pda(program, []byte(seed), binary.LittleEndian.AppendUint16(nil, index))
}

// ataAddress works out a wallet's associated token account for a classic SPL token mint.
func ataAddress(owner, mint sol.PublicKey) sol.PublicKey {
	return pda(sol.SPLAssociatedTokenAccountProgramID, owner[:], sol.TokenProgramID[:], mint[:])
}

// meta builds one account entry of an instruction.
func meta(key sol.PublicKey, signer, writable bool) solana.AccountMeta {
	return solana.AccountMeta{Pubkey: key.String(), IsSigner: signer, IsWritable: writable}
}

// amountData returns an 8-byte tag followed by a little-endian u64 amount.
func amountData(disc [8]byte, amount uint64) []byte {
	return binary.LittleEndian.AppendUint64(disc[:], amount)
}

// logAndGlobal returns the three accounts that open every Phoenix instruction, with the global config writable or not.
func (p programAddresses) logAndGlobal(globalWritable bool) []solana.AccountMeta {
	return []solana.AccountMeta{
		meta(p.program, false, false),
		meta(p.logAuthority, false, false),
		meta(p.globalConfig, false, globalWritable),
	}
}

// writableKeys turns a list of keys into writable, non-signing account entries.
func writableKeys(keys []sol.PublicKey) []solana.AccountMeta {
	out := make([]solana.AccountMeta, 0, len(keys))
	for _, k := range keys {
		out = append(out, meta(k, false, true))
	}
	return out
}

// createATAIdempotentIx creates a wallet's token account for a mint if it does not exist yet, as create_ata.rs does.
func createATAIdempotentIx(payer, owner, mint sol.PublicKey) solana.Instruction {
	return solana.Instruction{
		ProgramID: sol.SPLAssociatedTokenAccountProgramID.String(),
		Accounts: []solana.AccountMeta{
			meta(payer, true, true),
			meta(ataAddress(owner, mint), false, true),
			meta(owner, false, false),
			meta(mint, false, false),
			meta(sol.SystemProgramID, false, false),
			meta(sol.TokenProgramID, false, false),
		},
		Data: []byte{ataCreateIdempotentTag},
	}
}

// splApproveIx lets a delegate spend up to amount from a token account, as spl_approve.rs does.
func splApproveIx(source, delegate, owner sol.PublicKey, amount uint64) solana.Instruction {
	return solana.Instruction{
		ProgramID: sol.TokenProgramID.String(),
		Accounts: []solana.AccountMeta{
			meta(source, false, true),
			meta(delegate, false, false),
			meta(owner, true, false),
		},
		Data: binary.LittleEndian.AppendUint64([]byte{tokenApproveTag}, amount),
	}
}

// emberAccounts lists the eight accounts Ember's deposit and withdraw both take, as ember_deposit.rs orders them.
func (p programAddresses) emberAccounts(trader, canonicalMint sol.PublicKey) []solana.AccountMeta {
	return []solana.AccountMeta{
		meta(trader, true, false),
		meta(p.emberState, false, false),
		meta(p.usdcMint, false, false),
		meta(canonicalMint, false, true),
		meta(ataAddress(trader, p.usdcMint), false, true),
		meta(ataAddress(trader, canonicalMint), false, true),
		meta(p.emberVault, false, true),
		meta(sol.TokenProgramID, false, false),
	}
}

// emberDepositIx turns amount USDC into the same amount of Phoenix's canonical token, as ember_deposit.rs does.
func (p programAddresses) emberDepositIx(trader, canonicalMint sol.PublicKey, amount uint64) solana.Instruction {
	return solana.Instruction{
		ProgramID: EmberProgramID,
		Accounts:  p.emberAccounts(trader, canonicalMint),
		Data:      amountData(discEmberDeposit, amount),
	}
}

// emberWithdrawIx turns amount of the canonical token back into USDC; the 1 byte is Borsh's Some tag, as ember_withdraw.rs writes.
func (p programAddresses) emberWithdrawIx(trader, canonicalMint sol.PublicKey, amount uint64) solana.Instruction {
	data := append(discEmberWithdraw[:], 1)
	return solana.Instruction{
		ProgramID: EmberProgramID,
		Accounts:  p.emberAccounts(trader, canonicalMint),
		Data:      binary.LittleEndian.AppendUint64(data, amount),
	}
}

// depositFundsIx moves canonical tokens from the wallet into its trader account, with accounts as deposit_funds.rs orders them.
func (p programAddresses) depositFundsIx(trader, traderAccount sol.PublicKey, k exchangeKeys, amount uint64) solana.Instruction {
	accounts := append(p.logAndGlobal(true),
		meta(trader, true, false),
		meta(ataAddress(trader, k.canonicalMint), false, true),
		meta(traderAccount, false, true),
		meta(k.globalVault, false, true),
		meta(sol.TokenProgramID, false, false),
	)
	accounts = append(accounts, writableKeys(k.globalTraderIndex)...)
	accounts = append(accounts, writableKeys(k.activeTraderBuffer)...)
	return solana.Instruction{ProgramID: p.program.String(), Accounts: accounts, Data: amountData(discDepositFunds, amount)}
}

// withdrawFundsIx moves canonical tokens from the trader account to the wallet, with accounts as withdraw_funds.rs orders them.
func (p programAddresses) withdrawFundsIx(trader, traderAccount sol.PublicKey, k exchangeKeys, amount uint64) solana.Instruction {
	accounts := append(p.logAndGlobal(true),
		meta(trader, true, false),
		meta(traderAccount, false, true),
		meta(k.perpAssetMap, false, true),
		meta(k.globalVault, false, true),
		meta(ataAddress(trader, k.canonicalMint), false, true),
		meta(sol.TokenProgramID, false, false),
	)
	accounts = append(accounts, writableKeys(k.globalTraderIndex)...)
	accounts = append(accounts, writableKeys(k.activeTraderBuffer)...)
	accounts = append(accounts, meta(k.withdrawQueue, false, true))
	return solana.Instruction{ProgramID: p.program.String(), Accounts: accounts, Data: amountData(discWithdrawFunds, amount)}
}

// registerTraderIx creates a trader account that payer funds, with the data and accounts register_trader.rs writes.
func (p programAddresses) registerTraderIx(payer, trader sol.PublicKey, pdaIndex, subaccount byte, maxPositions uint32) solana.Instruction {
	data := binary.LittleEndian.AppendUint32(discRegisterTrader[:], maxPositions)
	data = binary.LittleEndian.AppendUint32(data, 0)
	data = append(data, pdaIndex, subaccount)
	accounts := append(p.logAndGlobal(false),
		meta(payer, true, true),
		meta(trader, false, false),
		meta(traderAddress(p.program, trader, pdaIndex, subaccount), false, true),
		meta(sol.SystemProgramID, false, false),
	)
	return solana.Instruction{ProgramID: p.program.String(), Accounts: accounts, Data: data}
}

// depositIxs is rise-public's buildDepositIxs: create the canonical token account, convert USDC through Ember, deposit it.
func (p programAddresses) depositIxs(trader, traderAccount sol.PublicKey, k exchangeKeys, amount uint64) []solana.Instruction {
	return []solana.Instruction{
		createATAIdempotentIx(trader, trader, k.canonicalMint),
		p.emberDepositIx(trader, k.canonicalMint, amount),
		p.depositFundsIx(trader, traderAccount, k, amount),
	}
}

// withdrawIxs is rise-public's buildWithdrawIxs: token accounts, Ember approval, Phoenix withdrawal, then conversion to USDC.
func (p programAddresses) withdrawIxs(trader, traderAccount sol.PublicKey, k exchangeKeys, amount uint64) []solana.Instruction {
	return []solana.Instruction{
		createATAIdempotentIx(trader, trader, k.canonicalMint),
		splApproveIx(ataAddress(trader, k.canonicalMint), p.emberState, trader, amount),
		createATAIdempotentIx(trader, trader, p.usdcMint),
		p.withdrawFundsIx(trader, traderAccount, k, amount),
		p.emberWithdrawIx(trader, k.canonicalMint, amount),
	}
}

// marketKeys are a market's orderbook and spline collection accounts, which every cancel instruction names.
type marketKeys struct {
	orderbook sol.PublicKey
	spline    sol.PublicKey
}

// cancelID names one resting order by its price in ticks and sequence number, as CancelId in rust/ix/src/types.rs.
type cancelID struct {
	priceTicks uint64
	sequence   uint64
}

// conditionalOrdersAddress works out a trader account's conditional orders account, seeds "conditional_orders" and the trader account.
func conditionalOrdersAddress(program, traderAccount sol.PublicKey) sol.PublicKey {
	return pda(program, []byte(seedConditionalOrders), traderAccount[:])
}

// cancelOrderAccounts lists the accounts of every cancel instruction, as build_cancel_order_accounts in cancel_orders.rs orders them.
func (p programAddresses) cancelOrderAccounts(trader, traderAccount sol.PublicKey, k exchangeKeys, m marketKeys) []solana.AccountMeta {
	accounts := append(p.logAndGlobal(true),
		meta(trader, true, false),
		meta(traderAccount, false, true),
		meta(k.perpAssetMap, false, true),
	)
	accounts = append(accounts, writableKeys(k.globalTraderIndex)...)
	accounts = append(accounts, writableKeys(k.activeTraderBuffer)...)
	return append(accounts, meta(m.orderbook, false, true), meta(m.spline, false, true))
}

// cancelOrdersByIDData is cancel_orders_by_id's data: the tag, a u32 count, then each CancelId as a zero u32 node pointer and two u64s.
func cancelOrdersByIDData(ids []cancelID) []byte {
	data := binary.LittleEndian.AppendUint32(discCancelOrdersByID[:], uint32(len(ids)))
	for _, id := range ids {
		data = binary.LittleEndian.AppendUint32(data, 0)
		data = binary.LittleEndian.AppendUint64(data, id.priceTicks)
		data = binary.LittleEndian.AppendUint64(data, id.sequence)
	}
	return data
}

// cancelOrdersByIDIx cancels the named resting orders of one trader account in one market, as create_cancel_orders_by_id_ix does.
func (p programAddresses) cancelOrdersByIDIx(trader, traderAccount sol.PublicKey, k exchangeKeys, m marketKeys, ids []cancelID) solana.Instruction {
	return solana.Instruction{
		ProgramID: p.program.String(),
		Accounts:  p.cancelOrderAccounts(trader, traderAccount, k, m),
		Data:      cancelOrdersByIDData(ids),
	}
}

// cancelAllIx cancels every resting order of one trader account in one market, as create_cancel_all_ix does.
func (p programAddresses) cancelAllIx(trader, traderAccount sol.PublicKey, k exchangeKeys, m marketKeys) solana.Instruction {
	return solana.Instruction{
		ProgramID: p.program.String(),
		Accounts:  p.cancelOrderAccounts(trader, traderAccount, k, m),
		Data:      slices.Clone(discCancelAll[:]),
	}
}

// cancelAllPlusConditionalIx is cancel_all with the trader's conditional orders account added last, as CancelAllPlusConditional in rust/ix/src/cpi.rs writes it.
func (p programAddresses) cancelAllPlusConditionalIx(trader, traderAccount sol.PublicKey, k exchangeKeys, m marketKeys) solana.Instruction {
	accounts := append(p.cancelOrderAccounts(trader, traderAccount, k, m), meta(conditionalOrdersAddress(p.program, traderAccount), false, true))
	return solana.Instruction{
		ProgramID: p.program.String(),
		Accounts:  accounts,
		Data:      slices.Clone(discCancelAllPlusConditional[:]),
	}
}
