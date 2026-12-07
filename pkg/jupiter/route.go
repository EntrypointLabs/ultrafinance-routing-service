// Checks on the Jupiter instruction inside a swap transaction. Jupiter builds
// the transaction, so before it is signed we decode its one route instruction
// with the program's Anchor layouts and refuse it unless the amount in, the
// minimum out, the slippage and the platform fee rate it hands the program to
// enforce on chain are the ones we approved.

package jupiter

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	sgo "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

var errShortData = errors.New("instruction data ends early")

// routeLayout says how one Jupiter route instruction lays out its arguments.
type routeLayout struct {
	name     string
	shared   bool
	v2       bool
	exactOut bool
}

// routeArgs are the amount in, quoted out amount, slippage, platform fee rate and, on a v2 route, the share of any positive slippage the platform keeps, that a route instruction gives the program.
type routeArgs struct {
	name                string
	inAmount            uint64
	quotedOut           uint64
	slippageBps         uint16
	platformFeeBps      uint16
	positiveSlippageBps uint16
}

// swapVariant is one variant of a Jupiter swap enum: its name and its fields' types in order.
type swapVariant struct {
	name   string
	fields string
}

// routeLayouts maps the Anchor discriminator of every Jupiter route instruction we recognise to its layout.
var routeLayouts = func() map[[8]byte]routeLayout {
	out := map[[8]byte]routeLayout{}
	for _, l := range []routeLayout{
		{name: "route"},
		{name: "shared_accounts_route", shared: true},
		{name: "route_v2", v2: true},
		{name: "shared_accounts_route_v2", shared: true, v2: true},
		{name: "exact_out_route", exactOut: true},
		{name: "shared_accounts_exact_out_route", shared: true, exactOut: true},
		{name: "exact_out_route_v2", v2: true, exactOut: true},
		{name: "shared_accounts_exact_out_route_v2", shared: true, v2: true, exactOut: true},
	} {
		out[anchorDiscriminator(l.name)] = l
	}
	return out
}()

// anchorDiscriminator returns the first eight bytes of the SHA-256 of "global:" and the instruction name.
func anchorDiscriminator(name string) [8]byte {
	sum := sha256.Sum256([]byte("global:" + name))
	return [8]byte(sum[:8])
}

// borshReader reads Borsh-encoded values from instruction data and remembers the first read that fails.
type borshReader struct {
	data []byte
	err  error
}

// take returns the next n bytes, or nothing once the data runs out.
func (r *borshReader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > len(r.data) {
		r.err = errShortData
		return nil
	}
	b := r.data[:n]
	r.data = r.data[n:]
	return b
}

// u8 reads one byte.
func (r *borshReader) u8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

// u16 reads a little-endian 16-bit number.
func (r *borshReader) u16() uint16 {
	if b := r.take(2); b != nil {
		return binary.LittleEndian.Uint16(b)
	}
	return 0
}

// u32 reads a little-endian 32-bit number.
func (r *borshReader) u32() uint32 {
	if b := r.take(4); b != nil {
		return binary.LittleEndian.Uint32(b)
	}
	return 0
}

// u64 reads a little-endian 64-bit number.
func (r *borshReader) u64() uint64 {
	if b := r.take(8); b != nil {
		return binary.LittleEndian.Uint64(b)
	}
	return 0
}

// option reads an option tag and says whether a value follows, failing on any tag but 0 or 1.
func (r *borshReader) option() bool {
	tag := r.u8()
	if tag > 1 && r.err == nil {
		r.err = fmt.Errorf("option tag %d", tag)
	}
	return tag == 1 && r.err == nil
}

// skipVariant reads a swap enum variant index and skips the variant's fields, failing on an index the table lacks.
func (r *borshReader) skipVariant(table []swapVariant) {
	idx := int(r.u8())
	if r.err != nil {
		return
	}
	if idx >= len(table) {
		r.err = fmt.Errorf("unknown swap variant %d", idx)
		return
	}
	for _, kind := range strings.Fields(table[idx].fields) {
		r.skipField(kind)
	}
}

// skipField skips one swap variant field of the given type, failing on a type it does not know.
func (r *borshReader) skipField(kind string) {
	switch kind {
	case "bool", "u8", "enum":
		r.take(1)
	case "u32":
		r.take(4)
	case "u64":
		r.take(8)
	case "u128", "bytes16":
		r.take(16)
	case "bytes32":
		r.take(32)
	case "u64x5":
		r.take(40)
	case "option_u8":
		if r.option() {
			r.take(1)
		}
	case "accounts_info":
		r.take(2 * int(r.u32()))
	case "option_accounts_info":
		if r.option() {
			r.take(2 * int(r.u32()))
		}
	case "vec_u8":
		r.take(int(r.u32()))
	case "candidates", "candidates_with_bps":
		n := r.u32()
		for i := uint32(0); i < n && r.err == nil; i++ {
			r.skipVariant(candidateSwapVariants)
			if kind == "candidates_with_bps" {
				r.take(4)
			}
		}
	default:
		r.err = fmt.Errorf("unknown field type %q", kind)
	}
}

// skipRoutePlan skips a route plan: a list of steps, each a swap variant then its share and two token indexes, which take tail bytes: a one-byte percent in a v1 plan and a two-byte bps share in a v2 plan.
func (r *borshReader) skipRoutePlan(tail int) {
	n := r.u32()
	for i := uint32(0); i < n && r.err == nil; i++ {
		r.skipVariant(swapVariants)
		r.take(tail)
	}
}

// decodeRoute decodes a Jupiter instruction's arguments and route plan, refusing an unknown instruction, an exact-out route, data that does not decode, a route plan step of a swap variant we do not know, and bytes left over at the end.
func decodeRoute(data []byte) (routeArgs, error) {
	if len(data) < 8 {
		return routeArgs{}, fmt.Errorf("jupiter: swap has a jupiter instruction without a discriminator: %w", venue.ErrUpstream)
	}
	l, ok := routeLayouts[[8]byte(data[:8])]
	if !ok {
		return routeArgs{}, fmt.Errorf("jupiter: swap has an unrecognised jupiter instruction: %w", venue.ErrUpstream)
	}
	if l.exactOut {
		return routeArgs{}, fmt.Errorf("jupiter: swap uses %s on an exact-in order: %w", l.name, venue.ErrUpstream)
	}
	r := &borshReader{data: data[8:]}
	if l.shared {
		r.u8()
	}
	a := routeArgs{name: l.name}
	if !l.v2 {
		r.skipRoutePlan(3)
	}
	a.inAmount = r.u64()
	a.quotedOut = r.u64()
	a.slippageBps = r.u16()
	if l.v2 {
		a.platformFeeBps = r.u16()
		a.positiveSlippageBps = r.u16()
		r.skipRoutePlan(4)
	} else {
		a.platformFeeBps = uint16(r.u8())
	}
	if r.err == nil && len(r.data) != 0 {
		r.err = fmt.Errorf("%d bytes after the route", len(r.data))
	}
	if r.err != nil {
		return routeArgs{}, fmt.Errorf("jupiter: swap %s instruction does not decode (%v): %w", l.name, r.err, venue.ErrUpstream)
	}
	return a, nil
}

// checkRoute refuses a swap transaction unless it holds exactly one Jupiter instruction, an exact-in route that spends the order size, charges our platform fee rate, keeps none of the positive slippage (we never ask for any), allows no more slippage than ours and cannot pay out less than minOut on chain, which also means its quoted out amount is at least minOut.
func (c *Client) checkRoute(raw []byte, p swapPlan, minOut string) error {
	tx, err := sgo.TransactionFromBytes(raw)
	if err != nil {
		return fmt.Errorf("jupiter: parse swap transaction: %w", venue.ErrUpstream)
	}
	var routes []routeArgs
	for i, ix := range tx.Message.Instructions {
		program, err := tx.Message.Program(ix.ProgramIDIndex)
		if err != nil {
			return fmt.Errorf("jupiter: swap instruction %d: %v: %w", i, err, venue.ErrUpstream)
		}
		if program.String() != c.cfg.ProgramID {
			continue
		}
		a, err := decodeRoute(ix.Data)
		if err != nil {
			return err
		}
		routes = append(routes, a)
	}
	if len(routes) != 1 {
		return fmt.Errorf("jupiter: swap has %d jupiter instructions, want 1: %w", len(routes), venue.ErrUpstream)
	}
	a := routes[0]
	if strconv.FormatUint(a.inAmount, 10) != p.rawIn {
		return fmt.Errorf("jupiter: %s spends %d, want %s: %w", a.name, a.inAmount, p.rawIn, venue.ErrUpstream)
	}
	if int(a.slippageBps) > p.bps {
		return fmt.Errorf("jupiter: %s allows %d bps slippage, max %d: %w", a.name, a.slippageBps, p.bps, venue.ErrUpstream)
	}
	if int(a.platformFeeBps) != p.feeBps {
		return fmt.Errorf("jupiter: %s charges %d bps platform fee, want %d: %w", a.name, a.platformFeeBps, p.feeBps, venue.ErrUpstream)
	}
	if a.positiveSlippageBps != 0 {
		return fmt.Errorf("jupiter: %s keeps %d bps of positive slippage, want 0: %w", a.name, a.positiveSlippageBps, venue.ErrUpstream)
	}
	floor, ok := venue.MinAfterSlippage(strconv.FormatUint(a.quotedOut, 10), int(a.slippageBps))
	least, _ := new(big.Int).SetString(floor, 10)
	want, _ := new(big.Int).SetString(minOut, 10)
	if !ok || least == nil || want == nil || least.Cmp(want) < 0 {
		return fmt.Errorf("jupiter: %s quotes %d out at %d bps slippage, below our minimum %s: %w", a.name, a.quotedOut, a.slippageBps, minOut, venue.ErrUpstream)
	}
	return nil
}

// swapVariants is the Swap enum of Jupiter's route plan steps, in on-chain order, with each variant's field types.
var swapVariants = []swapVariant{
	{"Saber", ""},
	{"SaberAddDecimalsDeposit", ""},
	{"SaberAddDecimalsWithdraw", ""},
	{"TokenSwap", ""},
	{"Sencha", ""},
	{"Step", ""},
	{"Cropper", ""},
	{"Raydium", ""},
	{"Crema", "bool"},
	{"Lifinity", ""},
	{"Mercurial", ""},
	{"Cykura", ""},
	{"Serum", "enum"},
	{"MarinadeDeposit", ""},
	{"MarinadeUnstake", ""},
	{"Aldrin", "enum"},
	{"AldrinV2", "enum"},
	{"Whirlpool", "bool"},
	{"Invariant", "bool"},
	{"Meteora", ""},
	{"GooseFX", ""},
	{"DeltaFi", "bool"},
	{"Balansol", ""},
	{"MarcoPolo", "bool"},
	{"Dradex", "enum"},
	{"LifinityV2", ""},
	{"RaydiumClmm", ""},
	{"Openbook", "enum"},
	{"Phoenix", "enum"},
	{"Symmetry", "u64 u64"},
	{"TokenSwapV2", ""},
	{"HeliumTreasuryManagementRedeemV0", ""},
	{"StakeDexStakeWrappedSol", ""},
	{"StakeDexSwapViaStake", "u32"},
	{"GooseFXV2", ""},
	{"Perps", ""},
	{"PerpsAddLiquidity", ""},
	{"PerpsRemoveLiquidity", ""},
	{"MeteoraDlmm", ""},
	{"OpenBookV2", "enum"},
	{"RaydiumClmmV2", ""},
	{"StakeDexPrefundWithdrawStakeAndDepositStake", "u32"},
	{"Clone", "u8 bool bool"},
	{"SanctumS", "u8 u8 u32 u32"},
	{"SanctumSAddLiquidity", "u8 u32"},
	{"SanctumSRemoveLiquidity", "u8 u32"},
	{"RaydiumCP", ""},
	{"WhirlpoolSwapV2", "bool option_accounts_info"},
	{"OneIntro", ""},
	{"PumpWrappedBuy", ""},
	{"PumpWrappedSell", ""},
	{"PerpsV2", ""},
	{"PerpsV2AddLiquidity", ""},
	{"PerpsV2RemoveLiquidity", ""},
	{"MoonshotWrappedBuy", ""},
	{"MoonshotWrappedSell", ""},
	{"StabbleStableSwap", ""},
	{"StabbleWeightedSwap", ""},
	{"Obric", "bool"},
	{"FoxBuyFromEstimatedCost", ""},
	{"FoxClaimPartial", "bool"},
	{"SolFi", "bool"},
	{"SolayerDelegateNoInit", ""},
	{"SolayerUndelegateNoInit", ""},
	{"TokenMill", "enum"},
	{"DaosFunBuy", ""},
	{"DaosFunSell", ""},
	{"ZeroFi", ""},
	{"StakeDexWithdrawWrappedSol", ""},
	{"VirtualsBuy", ""},
	{"VirtualsSell", ""},
	{"Perena", "u8 u8"},
	{"PumpSwapBuy", ""},
	{"PumpSwapSell", ""},
	{"Gamma", ""},
	{"MeteoraDlmmSwapV2", "accounts_info"},
	{"Woofi", ""},
	{"MeteoraDammV2", ""},
	{"MeteoraDynamicBondingCurveSwap", ""},
	{"StabbleStableSwapV2", ""},
	{"StabbleWeightedSwapV2", ""},
	{"RaydiumLaunchlabBuy", "u64"},
	{"RaydiumLaunchlabSell", "u64"},
	{"BoopdotfunWrappedBuy", ""},
	{"BoopdotfunWrappedSell", ""},
	{"Plasma", "enum"},
	{"GoonFi", "bool u8"},
	{"HumidiFi", "u64 bool"},
	{"MeteoraDynamicBondingCurveSwapWithRemainingAccounts", ""},
	{"TesseraV", "enum"},
	{"PumpWrappedBuyV2", ""},
	{"PumpWrappedSellV2", ""},
	{"PumpSwapBuyV2", ""},
	{"PumpSwapSellV2", ""},
	{"Heaven", "bool"},
	{"SolFiV2", "bool"},
	{"Aquifer", ""},
	{"PumpWrappedBuyV3", ""},
	{"PumpWrappedSellV3", ""},
	{"PumpSwapBuyV3", ""},
	{"PumpSwapSellV3", ""},
	{"JupiterLendDeposit", ""},
	{"JupiterLendRedeem", ""},
	{"DefiTuna", "bool option_accounts_info"},
	{"AlphaQ", "bool"},
	{"RaydiumV2", ""},
	{"SarosDlmm", "bool"},
	{"Futarchy", "enum"},
	{"MeteoraDammV2WithRemainingAccounts", ""},
	{"Obsidian", ""},
	{"WhaleStreet", "enum"},
	{"DynamicV1", "candidates option_u8"},
	{"PumpWrappedBuyV4", ""},
	{"PumpWrappedSellV4", ""},
	{"CarrotIssue", ""},
	{"CarrotRedeem", ""},
	{"Manifest", "enum"},
	{"BisonFi", "bool"},
	{"HumidiFiV2", "u64 bool"},
	{"PerenaStar", "bool"},
	{"JupiterRfqV2", "enum vec_u8"},
	{"GoonFiV2", "bool"},
	{"Scorch", "u128"},
	{"VaultLiquidUnstake", "u64x5 u64"},
	{"XOrca", ""},
	{"Quantum", "enum"},
	{"WhaleStreetV2", "enum u64 u64"},
	{"Riptide", "bool"},
	{"RunnerRodeo", ""},
	{"TaurusFi", "bool"},
	{"Omnipair", ""},
	{"MSwap", ""},
	{"Hylo", "enum"},
	{"VoltrDeposit", ""},
	{"VoltrWithdraw", ""},
	{"SanctumSV2", "u8 u8 u32 u32"},
	{"LemmingsFi", "bool"},
	{"ScaleVmmBuy", ""},
	{"ScaleVmmSell", ""},
	{"ScaleAmmBuy", ""},
	{"ScaleAmmSell", ""},
	{"BisonFiV2", "bool"},
	{"Trends", ""},
	{"HumaDeposit", ""},
	{"HumaInstantWithdraw", ""},
	{"Kipseli", "bool"},
	{"DynamicV2", "candidates_with_bps u8 u8"},
	{"PumpSwapBuyV3WithCashbackClaim", ""},
	{"PumpSwapSellV3WithCashbackClaim", ""},
	{"PumpWrappedBuyV4WithCashbackClaim", ""},
	{"PumpWrappedSellV4WithCashbackClaim", ""},
	{"GoonFiV3", "bool"},
	{"PumpWrappedBuyV5", "bool"},
	{"PumpWrappedSellV5", "bool"},
	{"ZeroFiSwapV2", ""},
	{"BisonFiPredict", "enum bool"},
	{"ByrealDynamicV3", ""},
	{"Flux", "u64 bool"},
	{"VaultLiquidSellLst", ""},
	{"VaultLiquidBuyLst", "u64"},
	{"KipseliV2", "bool"},
	{"Deriverse", "enum u32"},
	{"Hadron", "bool"},
	{"BinaryFi", ""},
	{"Metric", "bool"},
	{"JupiterLendDexSwap", "bool"},
	{"Gatorswap", "bool"},
	{"Flint", "bool bool"},
	{"Denali", "bool"},
	{"PerenaStarV2Deposit", ""},
	{"PerenaStarV2WithdrawFromExternal", "u8"},
	{"SanctumSols", "enum"},
	{"HyloV2", "enum"},
	{"SanctumPamm", ""},
	{"Archer", "enum"},
	{"TrenchWrappedBuy", ""},
	{"TrenchWrappedSell", ""},
	{"BisonFiMarketBacked", "bool"},
	{"TesseraVV2", "enum"},
	{"Stableswap", ""},
	{"BinaryFiV2", ""},
	{"KipseliV3", "bool"},
	{"PerenaStarV2TrancheDeposit", "enum"},
	{"PerenaStarV2TrancheWithdrawFromExternal", "enum option_u8"},
	{"Quay", "bool"},
	{"HumidiFiRouter", "u64 bytes32 bytes16 bool"},
	{"HumidiFiRouterV2", "u64 u64 bytes32 bytes16 bool"},
	{"PumpWrappedBuyV6", "bool bool"},
	{"HyloRouter", ""},
	{"Memefun", "bool"},
	{"HumidiFiRouterV3", "u64 u64 u64 u64 bytes32 bytes16 bool"},
	{"PumpWrappedBuyV7", "bool bool"},
	{"PumpWrappedSellV6", "bool"},
	{"PumpSwapBuyV4", "bool"},
	{"PumpSwapSellV4", "bool"},
	{"ZeroFiSwapV3", ""},
	{"DenaliV2", "bool"},
	{"QuantumV2", "enum"},
	{"DrFraudsworthSolBuy", ""},
	{"DrFraudsworthSolSell", "bool"},
	{"DrFraudsworthSplBuy", ""},
	{"DrFraudsworthSplSell", ""},
	{"DrFraudsworthVaultConvert", ""},
	{"BisonFiMarketBackedV2", "bool"},
	{"GoonFiV4", "bool"},
	{"BisonFiMarketBackedV3", "bool"},
	{"KipseliV4", "bool"},
	{"ScorchV2", "u128"},
	{"TesseraVV3", "enum"},
	{"QuantumV3", "enum"},
	{"MeteoraDlmmPro", "accounts_info"},
	{"HyloRouterV2", ""},
	{"BinaryFiV3", ""},
	{"HadronV2", "bool"},
	{"ObsidianV2", ""},
	{"RiptideV2", "bool"},
	{"BinaryFiV4", ""},
	{"LendReferralDepositUnderlying", ""},
	{"LendReferralRedeemToUnderlying", ""},
	{"LendReferralDepositFToken", ""},
	{"LendReferralRedeemToFToken", ""},
}

// candidateSwapVariants is the CandidateSwap enum inside Jupiter's dynamic swap steps, in on-chain order.
var candidateSwapVariants = []swapVariant{
	{"HumidiFi", "u64 bool"},
	{"TesseraV", "enum"},
	{"HumidiFiV2", "u64 bool"},
	{"RaydiumV2", ""},
	{"RaydiumClmm", ""},
	{"Whirlpool", "bool"},
	{"ZeroFi", ""},
	{"BisonFiV2", "bool"},
	{"GoonFiV2", "bool"},
	{"GoonFiV3", "bool"},
	{"WhirlpoolV2", "bool option_accounts_info"},
	{"ZeroFiSwapV2", ""},
	{"BisonFiMarketBacked", "bool"},
	{"RaydiumClmmV2", ""},
	{"TesseraVV2", "enum"},
	{"HumidiFiRouter", "u64 bytes32 bytes16 bool"},
	{"HumidiFiRouterV2", "u64 u64 bytes32 bytes16 bool"},
	{"HumidiFiRouterV3", "u64 u64 u64 u64 bytes32 bytes16 bool"},
	{"ZeroFiSwapV3", ""},
	{"BisonFiMarketBackedV2", "bool"},
	{"GoonFiV4", "bool"},
	{"BisonFiMarketBackedV3", "bool"},
	{"TesseraVV3", "enum"},
}
