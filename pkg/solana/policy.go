package solana

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math/big"
	"regexp"
	"slices"

	sol "github.com/gagliardetto/solana-go"
	addresslookuptable "github.com/gagliardetto/solana-go/programs/address-lookup-table"
	computebudget "github.com/gagliardetto/solana-go/programs/compute-budget"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
)

// These are where a token mint stores its decimals, where a token account stores its owner, balance, delegate,
// delegated amount and close authority, the size of a basic token account, and the top-level
// associated-token and token instructions we allow.
const (
	mintDecimalsOffset   = 44
	tokenOwnerOffset     = 32
	tokenAmountOffset    = 64
	tokenDelegateOffset  = 72
	tokenStateOffset     = 108
	tokenDelegatedOffset = 121
	tokenCloseAuthOffset = 129
	tokenAccountSize     = 165
	ataCreate            = 0
	ataCreateIdempotent  = 1
	tokenSyncNative      = token.Instruction_SyncNative
)

var (
	errNotTokenMint = errors.New("not a token mint")
	errInvalidUnits = errors.New("invalid base unit amount")
	errNoBound      = errors.New("balance change sets neither min delta nor max decrease")
)

// unitsPattern matches a whole number of base units such as 12 or -5.
var unitsPattern = regexp.MustCompile(`^-?[0-9]+$`)

// blockedSystemInstructions are system actions that move SOL, change account owners or use a durable nonce, which we never allow.
var blockedSystemInstructions = []uint32{
	system.Instruction_Assign,
	system.Instruction_Transfer,
	system.Instruction_TransferWithSeed,
	system.Instruction_AdvanceNonceAccount,
	system.Instruction_WithdrawNonceAccount,
}

// expectation is a balance rule ready to check, with the token account and amounts worked out.
type expectation struct {
	change      BalanceChange
	account     sol.PublicKey
	minDelta    *big.Int
	maxDecrease *big.Int
}

// enforce runs every safety check on a transaction before it is signed.
func (c *Client) enforce(ctx context.Context, account string, tx *sol.Transaction, unsigned []byte, policy Policy) error {
	if err := c.resolveLookups(ctx, &tx.Message); err != nil {
		return err
	}
	if err := checkMessage(&tx.Message, account, policy); err != nil {
		return err
	}
	return c.checkSimulation(ctx, unsigned, &tx.Message, account, policy)
}

// resolveLookups fills in addresses a transaction loads from lookup tables so they can be checked.
func (c *Client) resolveLookups(ctx context.Context, msg *sol.Message) error {
	if msg.GetVersion() == sol.MessageVersionV1 {
		return rejectf("unsupported transaction version")
	}
	ids := msg.GetAddressTableLookups().GetTableIDs()
	if len(ids) == 0 {
		return nil
	}
	accounts, err := c.multipleAccounts(ctx, ids)
	if err != nil {
		return rejectf("resolve address lookup tables: %w", err)
	}
	tables := make(map[sol.PublicKey]sol.PublicKeySlice, len(ids))
	for i, acc := range accounts {
		if acc == nil || acc.Owner != sol.AddressLookupTableProgramID.String() {
			return rejectf("address lookup table %s not found", ids[i])
		}
		data, err := acc.bytes()
		if err != nil {
			return rejectf("address lookup table %s: %w", ids[i], err)
		}
		state, err := addresslookuptable.DecodeAddressLookupTableState(data)
		if err != nil {
			return rejectf("address lookup table %s: %w", ids[i], err)
		}
		tables[ids[i]] = state.Addresses
	}
	if err := msg.SetAddressTables(tables); err != nil {
		return rejectf("address lookup tables: %w", err)
	}
	if err := msg.ResolveLookups(); err != nil {
		return rejectf("address lookup tables: %w", err)
	}
	return nil
}

// checkMessage checks the signers and programs of a transaction against the policy.
func checkMessage(msg *sol.Message, account string, policy Policy) error {
	if len(policy.AllowedPrograms) == 0 {
		return rejectf("policy allows no programs")
	}
	keys := msg.AccountKeys
	numSigners := int(msg.Header.NumRequiredSignatures)
	if numSigners == 0 || numSigners > len(keys) {
		return rejectf("malformed signer header")
	}
	if !slices.Contains(policy.AllowedSigners, keys[0].String()) {
		return rejectf("fee payer %s is not an allowed signer", keys[0])
	}
	signers := keys[:numSigners]
	for _, s := range signers {
		if !slices.Contains(policy.AllowedSigners, s.String()) {
			return rejectf("signer %s is not allowed", s)
		}
	}
	if !slices.Contains(signers.ToBase58(), account) {
		return rejectf("signing account %s is not a required signer", account)
	}
	if err := checkRequiredWritable(msg, policy.RequiredWritable); err != nil {
		return err
	}
	for i, ix := range msg.Instructions {
		program, err := msg.Program(ix.ProgramIDIndex)
		if err != nil {
			return rejectf("instruction %d: %w", i, err)
		}
		if !slices.Contains(policy.AllowedPrograms, program.String()) {
			return rejectf("instruction %d: program %s is not allowed", i, program)
		}
		if err := checkInstruction(i, msg, program, ix, account, policy); err != nil {
			return err
		}
	}
	return nil
}

// checkRequiredWritable refuses a transaction that does not write every account the policy requires.
func checkRequiredWritable(msg *sol.Message, required []string) error {
	for _, r := range required {
		key, err := ParseKey(r)
		if err != nil {
			return err
		}
		writable, err := msg.IsWritable(key)
		if err != nil {
			return rejectf("required account %s: %w", r, err)
		}
		if !writable {
			return rejectf("required account %s is not written by the transaction", r)
		}
	}
	return nil
}

// checkInstruction refuses one instruction if it pays too much in fees, moves SOL, uses a nonce or is a direct token
// action other than account creation, sync native or the one approval the policy allows.
func checkInstruction(i int, msg *sol.Message, program sol.PublicKey, ix sol.CompiledInstruction, account string, policy Policy) error {
	data := []byte(ix.Data)
	switch program {
	case sol.ComputeBudget:
		if len(data) == 0 || data[0] != computebudget.Instruction_SetComputeUnitPrice {
			return nil
		}
		if len(data) < 9 {
			return rejectf("instruction %d: malformed compute unit price", i)
		}
		if price := binary.LittleEndian.Uint64(data[1:9]); price > policy.MaxComputeUnitPrice {
			return rejectf("instruction %d: compute unit price %d exceeds %d", i, price, policy.MaxComputeUnitPrice)
		}
	case sol.SystemProgramID:
		if len(data) >= 4 && slices.Contains(blockedSystemInstructions, binary.LittleEndian.Uint32(data)) {
			return rejectf("instruction %d: system transfer, assign or nonce use is not allowed", i)
		}
	case sol.SPLAssociatedTokenAccountProgramID:
		if len(data) > 0 && data[0] != ataCreate && data[0] != ataCreateIdempotent {
			return rejectf("instruction %d: only associated token account creation is allowed", i)
		}
	case sol.TokenProgramID, sol.Token2022ProgramID:
		if program == sol.TokenProgramID && allowedApprove(msg, ix, account, policy.AllowedApprove) {
			return nil
		}
		if len(data) == 0 || data[0] != tokenSyncNative {
			return rejectf("instruction %d: only sync native is allowed as a direct token instruction", i)
		}
	}
	return nil
}

// allowedApprove reports whether a classic token instruction is exactly the approval the policy allows: Approve or
// ApproveChecked from rule.Source to rule.Delegate for rule.Amount, owned and signed by the signing account.
func allowedApprove(msg *sol.Message, ix sol.CompiledInstruction, account string, rule *AllowedApprove) bool {
	if rule == nil {
		return false
	}
	data := []byte(ix.Data)
	metas, err := ix.ResolveInstructionAccounts(msg)
	if err != nil || len(data) < 9 {
		return false
	}
	var source, delegate, owner *sol.AccountMeta
	switch {
	case data[0] == token.Instruction_Approve && len(data) == 9 && len(metas) == 3:
		source, delegate, owner = metas[0], metas[1], metas[2]
	case data[0] == token.Instruction_ApproveChecked && len(data) == 10 && len(metas) == 4:
		source, delegate, owner = metas[0], metas[2], metas[3]
	default:
		return false
	}
	return source.PublicKey.String() == rule.Source && delegate.PublicKey.String() == rule.Delegate &&
		owner.PublicKey.String() == account && owner.IsSigner && binary.LittleEndian.Uint64(data[1:9]) == rule.Amount
}

// checkSimulation dry-runs the transaction and refuses it if expected balances, any other token account of the
// signer, or the SOL spend break the policy.
func (c *Client) checkSimulation(ctx context.Context, unsigned []byte, msg *sol.Message, account string, policy Policy) error {
	signer, err := ParseKey(account)
	if err != nil {
		return err
	}
	expects, err := c.expectations(ctx, policy.Expect)
	if err != nil {
		return err
	}
	owned, err := c.ownedTokenAccounts(ctx, account)
	if err != nil {
		return err
	}
	w := newWatchList()
	for _, e := range expects {
		w.add(e.account)
	}
	for _, key := range owned {
		if writable, err := msg.IsWritable(key); err == nil && writable {
			w.add(key)
		}
	}
	payer := msg.AccountKeys[0]
	w.add(payer)
	pre, err := c.multipleAccounts(ctx, w.keys)
	if err != nil {
		return err
	}
	post, err := c.simulate(ctx, unsigned, w.keys)
	if err != nil {
		return err
	}
	expected := make(map[sol.PublicKey]bool, len(expects))
	for _, e := range expects {
		expected[e.account] = true
		i := w.index[e.account]
		if err := e.check(tokenAmount(pre[i]), tokenAmount(post[i])); err != nil {
			return err
		}
	}
	for i, key := range w.keys {
		if err := checkSignerTokenAccount(key, signer, pre[i], post[i], expected[key]); err != nil {
			return err
		}
	}
	i := w.index[payer]
	payerPre, payerPost := lamports(pre[i]), lamports(post[i])
	if policy.MaxSOLSpend > 0 && payerPre > payerPost && payerPre-payerPost > policy.MaxSOLSpend {
		return rejectf("fee payer spends %d lamports, max %d", payerPre-payerPost, policy.MaxSOLSpend)
	}
	return nil
}

// watchList is the ordered, duplicate-free list of accounts whose before and after state we compare.
type watchList struct {
	keys  sol.PublicKeySlice
	index map[sol.PublicKey]int
}

// newWatchList returns an empty watch list.
func newWatchList() *watchList {
	return &watchList{index: map[sol.PublicKey]int{}}
}

// add puts an account on the watch list unless it is already there.
func (w *watchList) add(key sol.PublicKey) {
	if _, ok := w.index[key]; ok {
		return
	}
	w.index[key] = len(w.keys)
	w.keys = append(w.keys, key)
}

// check refuses a balance change that grows less than the minimum or shrinks more than the maximum.
func (e expectation) check(pre, post *big.Int) error {
	delta := new(big.Int).Sub(post, pre)
	if e.minDelta != nil && delta.Cmp(e.minDelta) < 0 {
		return rejectf("%s balance of %s changes by %s base units, want at least %s", e.change.Mint, e.change.Owner, delta, e.minDelta)
	}
	if e.maxDecrease != nil && new(big.Int).Neg(delta).Cmp(e.maxDecrease) > 0 {
		return rejectf("%s balance of %s decreases by %s base units, max %s", e.change.Mint, e.change.Owner, new(big.Int).Neg(delta), e.maxDecrease)
	}
	return nil
}

// ownedTokenAccounts lists every Token and Token-2022 account the wallet owns before the transaction.
func (c *Client) ownedTokenAccounts(ctx context.Context, owner string) (sol.PublicKeySlice, error) {
	var out sol.PublicKeySlice
	for _, program := range []string{TokenProgram, Token2022Program} {
		accounts, err := c.tokenAccountsByOwner(ctx, owner, program)
		if err != nil {
			return nil, err
		}
		for _, acc := range accounts {
			key, err := sol.PublicKeyFromBase58(acc.Pubkey)
			if err != nil {
				return nil, upstream("getTokenAccountsByOwner", errors.New("malformed account address"))
			}
			out = append(out, key)
		}
	}
	return out, nil
}

// checkSignerTokenAccount refuses a change to a token account the signer owned before the transaction: a new owner,
// delegate or close authority on any of them, and a lower balance or a close on one the policy does not expect.
// A token account the transaction creates for the signer must come with no delegate or close authority.
func checkSignerTokenAccount(key, signer sol.PublicKey, pre, post *rpcAccount, expected bool) error {
	before, after := tokenData(pre), tokenData(post)
	if before == nil || !bytes.Equal(before[tokenOwnerOffset:tokenAmountOffset], signer[:]) {
		if before == nil && after != nil && bytes.Equal(after[tokenOwnerOffset:tokenAmountOffset], signer[:]) && hasAuthorities(after) {
			return rejectf("new token account %s of the signer gets a delegate or close authority", key)
		}
		return nil
	}
	if after == nil {
		if expected {
			return nil
		}
		return rejectf("token account %s of the signer is closed", key)
	}
	if !bytes.Equal(authorities(before), authorities(after)) {
		return rejectf("token account %s of the signer changes owner, delegate or close authority", key)
	}
	if !expected && tokenAmount(post).Cmp(tokenAmount(pre)) < 0 {
		return rejectf("token account %s of the signer decreases by %s base units, but no decrease is expected", key, new(big.Int).Sub(tokenAmount(pre), tokenAmount(post)))
	}
	return nil
}

// tokenData returns an account's data if it is a live token account, or nothing otherwise.
func tokenData(acc *rpcAccount) []byte {
	if acc == nil || acc.Lamports == 0 || (acc.Owner != TokenProgram && acc.Owner != Token2022Program) {
		return nil
	}
	data, err := acc.bytes()
	if err != nil || len(data) < tokenAccountSize {
		return nil
	}
	return data
}

// authorities returns the bytes of a token account that say who controls it: owner, delegate, delegated amount and close authority.
func authorities(data []byte) []byte {
	out := slices.Clone(data[tokenOwnerOffset:tokenAmountOffset])
	out = append(out, data[tokenDelegateOffset:tokenStateOffset]...)
	return append(out, data[tokenDelegatedOffset:tokenAccountSize]...)
}

// hasAuthorities reports whether a token account has a delegate or a close authority set.
func hasAuthorities(data []byte) bool {
	return data[tokenDelegateOffset] != 0 || data[tokenCloseAuthOffset] != 0
}

// expectations turns the policy's balance rules into base unit amounts on the right token accounts.
func (c *Client) expectations(ctx context.Context, changes []BalanceChange) ([]expectation, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	mints := make(sol.PublicKeySlice, len(changes))
	for i, ch := range changes {
		mint, err := ParseKey(ch.Mint)
		if err != nil {
			return nil, err
		}
		mints[i] = mint
	}
	accounts, err := c.multipleAccounts(ctx, mints)
	if err != nil {
		return nil, err
	}
	out := make([]expectation, len(changes))
	for i, ch := range changes {
		program, err := mintProgram(accounts[i])
		if err != nil {
			return nil, rejectf("mint %s: %w", ch.Mint, err)
		}
		ata, err := FindATA(ch.Owner, ch.Mint, program)
		if err != nil {
			return nil, err
		}
		if ch.MinDelta == "" && ch.MaxDecrease == "" {
			return nil, rejectf("%s: %w", ch.Mint, errNoBound)
		}
		minDelta, err := parseOptionalUnits(ch.MinDelta)
		if err != nil {
			return nil, rejectf("min delta for %s: %w", ch.Mint, err)
		}
		maxDecrease, err := parseOptionalUnits(ch.MaxDecrease)
		if err != nil {
			return nil, rejectf("max decrease for %s: %w", ch.Mint, err)
		}
		out[i] = expectation{change: ch, account: sol.MustPublicKeyFromBase58(ata), minDelta: minDelta, maxDecrease: maxDecrease}
	}
	return out, nil
}

// mintProgram returns the token program that owns a mint, or an error if the account is not a token mint.
func mintProgram(acc *rpcAccount) (string, error) {
	if acc == nil || (acc.Owner != TokenProgram && acc.Owner != Token2022Program) {
		return "", errNotTokenMint
	}
	data, err := acc.bytes()
	if err != nil {
		return "", err
	}
	if len(data) <= mintDecimalsOffset {
		return "", errNotTokenMint
	}
	return acc.Owner, nil
}

// tokenAmount reads the balance held in a token account, treating a missing account as zero.
func tokenAmount(acc *rpcAccount) *big.Int {
	data, err := acc.bytes()
	if err != nil || len(data) < tokenAmountOffset+8 {
		return new(big.Int)
	}
	return new(big.Int).SetUint64(binary.LittleEndian.Uint64(data[tokenAmountOffset:]))
}

// lamports returns an account's SOL balance, treating a missing account as zero.
func lamports(acc *rpcAccount) uint64 {
	if acc == nil {
		return 0
	}
	return acc.Lamports
}

// parseOptionalUnits reads a whole number of base units, or nothing if it is empty.
func parseOptionalUnits(amount string) (*big.Int, error) {
	if amount == "" {
		return nil, nil
	}
	if !unitsPattern.MatchString(amount) {
		return nil, errInvalidUnits
	}
	n, ok := new(big.Int).SetString(amount, 10)
	if !ok {
		return nil, errInvalidUnits
	}
	return n, nil
}
