// Swap V2 path, the default: GET /swap/v2/build quotes the swap and returns its raw instructions, lookup tables and
// blockhash in one reply. We check every instruction against the programs a swap may call and the user as the only
// signer, clamp Jupiter's compute unit price, size the compute unit limit by simulating the swap as Jupiter's docs
// advise, and assemble the v0 transaction ourselves; it is then checked, signed through our signer and sent through
// our own RPC like any other venue's.

package jupiter

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"slices"
	"strconv"

	sgo "github.com/gagliardetto/solana-go"
	computebudget "github.com/gagliardetto/solana-go/programs/compute-budget"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Solana's compute unit and transaction size limits, the room left for our compute unit limit instruction and the fee account Jupiter does not count in maxBytes, and the micro-lamports in a lamport.
const (
	maxComputeUnits         = 1_400_000
	maxTransactionBytes     = 1232
	swapMaxBytes            = maxTransactionBytes - 64
	microLamportsPerLamport = 1_000_000
)

// swapV2 is Jupiter's Swap V2 /build call, the router path for integrators who build, sign and send the transaction themselves.
type swapV2 struct {
	c *Client
}

// apiAccount is one account of a Swap V2 instruction and whether it signs or is written.
type apiAccount struct {
	Pubkey     string `json:"pubkey"`
	IsWritable bool   `json:"isWritable"`
	IsSigner   bool   `json:"isSigner"`
}

// apiInstruction is one Swap V2 instruction: its program, accounts and base64 data.
type apiInstruction struct {
	ProgramID string       `json:"programId"`
	Accounts  []apiAccount `json:"accounts"`
	Data      string       `json:"data"`
}

// buildResponse is Swap V2's /build reply: the quote fields every swap API shares, then the instructions, lookup tables, transaction version and blockhash to build the swap from.
type buildResponse struct {
	quoteResponse
	ComputeBudgetInstructions     []apiInstruction    `json:"computeBudgetInstructions"`
	SetupInstructions             []apiInstruction    `json:"setupInstructions"`
	SwapInstruction               *apiInstruction     `json:"swapInstruction"`
	CleanupInstruction            *apiInstruction     `json:"cleanupInstruction"`
	OtherInstructions             []apiInstruction    `json:"otherInstructions"`
	TipInstruction                *apiInstruction     `json:"tipInstruction"`
	AddressesByLookupTableAddress map[string][]string `json:"addressesByLookupTableAddress"`
	TransactionVersion            json.Number         `json:"transactionVersion"`
	BlockhashWithMetadata         struct {
		Blockhash            []int  `json:"blockhash"`
		LastValidBlockHeight uint64 `json:"lastValidBlockHeight"`
	} `json:"blockhashWithMetadata"`
}

// echoesFee reports that a Swap V2 build reply does not show the platform fee it charges.
func (swapV2) echoesFee() bool { return false }

// quote asks Swap V2 to build an exact-in swap for the user as a v0 transaction without SOL wrapping, at Jupiter's high compute unit price, small enough to leave room for our additions and, with a fee, paying our fee account.
func (s swapV2) quote(ctx context.Context, p *swapPlan) error {
	if _, err := solana.ParseKey(p.account); err != nil {
		return fmt.Errorf("jupiter: %w", err)
	}
	q := p.quoteQuery()
	q.Set("taker", p.account)
	if p.feeBps > 0 {
		q.Set("feeAccount", s.c.feeAccount)
	}
	q.Set("wrapAndUnwrapSol", "false")
	q.Set("computeUnitPricePercentile", priorityLevel)
	q.Set("maxBytes", strconv.Itoa(swapMaxBytes))
	q.Set("transactionVersion", "0")
	b := &buildResponse{}
	if err := s.c.call(ctx, http.MethodGet, "/swap/v2/build", q, nil, b); err != nil {
		return err
	}
	p.build, p.quote = b, b.quoteResponse
	return nil
}

// transaction assembles the built swap for the user: it checks the instructions, simulates the swap at the most compute units to size the limit at 1.2 times what it used, caps the compute unit price at JUPITER_MAX_COMPUTE_UNIT_PRICE and so that the priority fee stays within JUPITER_MAX_PRIORITY_FEE_LAMPORTS, and returns the unsigned transaction with Jupiter's last valid block height.
func (s swapV2) transaction(ctx context.Context, p swapPlan) ([]byte, uint64, error) {
	b := p.build
	if b == nil {
		return nil, 0, fmt.Errorf("jupiter: swap was not built: %w", venue.ErrUpstream)
	}
	body, price, err := s.instructions(p.account, b)
	if err != nil {
		return nil, 0, err
	}
	hash, err := b.blockhash()
	if err != nil {
		return nil, 0, err
	}
	price = min(price, s.c.cfg.MaxComputeUnitPrice)
	trial, err := assemble(p.account, body, maxComputeUnits, price, hash, b.AddressesByLookupTableAddress)
	if err != nil {
		return nil, 0, err
	}
	used, err := s.c.sol.SimulateUnits(ctx, trial)
	if err != nil {
		return nil, 0, fmt.Errorf("jupiter: size compute units: %w", err)
	}
	limit := computeUnitLimit(used)
	price = min(price, maxUnitPrice(s.c.cfg.MaxPriorityFee, limit))
	raw, err := assemble(p.account, body, limit, price, hash, b.AddressesByLookupTableAddress)
	if err != nil {
		return nil, 0, err
	}
	return raw, b.BlockhashWithMetadata.LastValidBlockHeight, nil
}

// instructions checks the build reply asks for a v0 transaction with no tip and one swap instruction, that every instruction calls only a program a swap may call and has no signer but the user, and returns the setup, swap, cleanup and other instructions in the order Jupiter's docs build them, with the compute unit price Jupiter asks for.
func (s swapV2) instructions(taker string, b *buildResponse) ([]solana.Instruction, uint64, error) {
	if v := b.TransactionVersion.String(); v != "" && v != "0" {
		return nil, 0, fmt.Errorf("jupiter: swap built for transaction version %s, want 0: %w", v, venue.ErrUpstream)
	}
	if b.TipInstruction != nil {
		return nil, 0, fmt.Errorf("jupiter: swap carries a tip we did not ask for: %w", venue.ErrUpstream)
	}
	if b.SwapInstruction == nil {
		return nil, 0, fmt.Errorf("jupiter: swap has no swap instruction: %w", venue.ErrUpstream)
	}
	price, err := computeUnitPrice(b.ComputeBudgetInstructions)
	if err != nil {
		return nil, 0, err
	}
	list := append(slices.Clone(b.SetupInstructions), *b.SwapInstruction)
	if b.CleanupInstruction != nil {
		list = append(list, *b.CleanupInstruction)
	}
	list = append(list, b.OtherInstructions...)
	allowed := s.c.allowedPrograms()
	out := make([]solana.Instruction, 0, len(list))
	for i, ix := range list {
		if ix.ProgramID == solana.ComputeBudgetProgram || !slices.Contains(allowed, ix.ProgramID) {
			return nil, 0, fmt.Errorf("jupiter: swap instruction %d calls %s, which a swap may not: %w", i, ix.ProgramID, venue.ErrUpstream)
		}
		converted, err := ix.toSolana(taker)
		if err != nil {
			return nil, 0, fmt.Errorf("jupiter: swap instruction %d: %w", i, err)
		}
		out = append(out, converted)
	}
	return out, price, nil
}

// toSolana turns a Swap V2 instruction into the Solana client's form, refusing data that is not base64 and any signer but the taker.
func (ix apiInstruction) toSolana(taker string) (solana.Instruction, error) {
	data, err := base64.StdEncoding.DecodeString(ix.Data)
	if err != nil {
		return solana.Instruction{}, fmt.Errorf("data is not base64: %w", venue.ErrUpstream)
	}
	metas := make([]solana.AccountMeta, 0, len(ix.Accounts))
	for _, a := range ix.Accounts {
		if a.IsSigner && a.Pubkey != taker {
			return solana.Instruction{}, fmt.Errorf("asks %s to sign: %w", a.Pubkey, venue.ErrUpstream)
		}
		metas = append(metas, solana.AccountMeta{Pubkey: a.Pubkey, IsSigner: a.IsSigner, IsWritable: a.IsWritable})
	}
	return solana.Instruction{ProgramID: ix.ProgramID, Accounts: metas, Data: data}, nil
}

// computeUnitPrice reads the compute unit price from the build reply's compute budget instructions, which must be at most one SetComputeUnitPrice and nothing else; with none the price is 0.
func computeUnitPrice(ixs []apiInstruction) (uint64, error) {
	if len(ixs) == 0 {
		return 0, nil
	}
	data, err := base64.StdEncoding.DecodeString(ixs[0].Data)
	isPrice := err == nil && len(data) == 9 && data[0] == computebudget.Instruction_SetComputeUnitPrice
	if len(ixs) > 1 || ixs[0].ProgramID != solana.ComputeBudgetProgram || len(ixs[0].Accounts) != 0 || !isPrice {
		return 0, fmt.Errorf("jupiter: swap compute budget is not one compute unit price: %w", venue.ErrUpstream)
	}
	return binary.LittleEndian.Uint64(data[1:]), nil
}

// blockhash reads the build reply's blockhash, which must be 32 bytes, and refuses a reply without a last valid block height.
func (b *buildResponse) blockhash() (sgo.Hash, error) {
	var hash sgo.Hash
	meta := b.BlockhashWithMetadata
	if len(meta.Blockhash) != len(hash) || meta.LastValidBlockHeight == 0 {
		return hash, fmt.Errorf("jupiter: swap has no usable blockhash: %w", venue.ErrUpstream)
	}
	for i, v := range meta.Blockhash {
		if v < 0 || v > math.MaxUint8 {
			return hash, fmt.Errorf("jupiter: swap blockhash byte %d is %d: %w", i, v, venue.ErrUpstream)
		}
		hash[i] = byte(v)
	}
	return hash, nil
}

// computeUnitLimit is 1.2 times the compute units a simulation used, rounded up and at most Solana's limit; the limit itself when the simulation reports none.
func computeUnitLimit(used uint64) uint32 {
	if used == 0 || used >= maxComputeUnits {
		return maxComputeUnits
	}
	return uint32(min((used*6+4)/5, maxComputeUnits))
}

// maxUnitPrice is the highest compute unit price, in micro-lamports, that keeps the priority fee for limit compute units within maxFee lamports.
func maxUnitPrice(maxFee uint64, limit uint32) uint64 {
	hi, lo := bits.Mul64(maxFee, microLamportsPerLamport)
	if hi >= uint64(limit) {
		return math.MaxUint64
	}
	q, _ := bits.Div64(hi, lo, uint64(limit))
	return q
}

// assemble builds the unsigned swap transaction paid for by the taker: our compute unit limit and price, then the checked instructions, loading accounts from Jupiter's lookup tables, and refuses one too large for Solana.
func assemble(taker string, body []solana.Instruction, limit uint32, price uint64, hash sgo.Hash, tables map[string][]string) ([]byte, error) {
	ixs := append([]solana.Instruction{
		{ProgramID: solana.ComputeBudgetProgram, Data: binary.LittleEndian.AppendUint32([]byte{computebudget.Instruction_SetComputeUnitLimit}, limit)},
		{ProgramID: solana.ComputeBudgetProgram, Data: binary.LittleEndian.AppendUint64([]byte{computebudget.Instruction_SetComputeUnitPrice}, price)},
	}, body...)
	tx, raw, err := solana.UnsignedTransaction(taker, ixs, hash, tables)
	if err != nil {
		return nil, fmt.Errorf("jupiter: build swap transaction (%v): %w", err, venue.ErrUpstream)
	}
	msg, err := tx.Message.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("jupiter: encode swap message: %w", venue.ErrUpstream)
	}
	if size := 1 + 64*int(tx.Message.Header.NumRequiredSignatures) + len(msg); size > maxTransactionBytes {
		return nil, fmt.Errorf("jupiter: swap transaction is %d bytes, max %d: %w", size, maxTransactionBytes, venue.ErrUpstream)
	}
	return raw, nil
}
