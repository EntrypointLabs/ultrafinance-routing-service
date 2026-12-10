// Tests for the Jupiter venue against an httptest fake of the Jupiter API, a fake Solana client that records
// the transaction and Policy it would sign, and a fake spot fee source. The fake prices quotes honestly and builds
// swaps holding a real Jupiter route instruction, which tests can tamper with. Swap tests run against both swap APIs.
// No test calls Jupiter or a Solana RPC.

package jupiter

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	sgo "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// Test tokens: one crypto token with 9 decimals and one tokenized stock with 8.
var (
	testSOL  = Token{Symbol: "SOL", Name: "Wrapped SOL", Mint: "So11111111111111111111111111111111111111112", Decimals: 9, Kind: KindCrypto}
	testNVDA = Token{Symbol: "NVDAx", Name: "NVIDIA xStock", Mint: sgo.NewWallet().PublicKey().String(), Decimals: 8, Kind: KindStock}
)

// testLastValidBlockHeight is the last valid block height the fake swap and build replies carry.
const testLastValidBlockHeight = 279632475

// jupiterV6 is the Jupiter v6 swap aggregator program that Swap V2 routes execute through, as Jupiter's docs name it.
const jupiterV6 = "JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"

// fakePrices are the fake Price API's USD prices by mint, per share for a stock.
var fakePrices = map[string]float64{testSOL.Mint: 117.940701034589, testNVDA.Mint: 181.25}

// fakeDecimals are the decimals of every mint the fake prices quotes in.
var fakeDecimals = map[string]int{USDCMint: usdcDecimals, testSOL.Mint: testSOL.Decimals, testNVDA.Mint: testNVDA.Decimals}

// fakeJupiter is a stand-in Jupiter API that records the last quote query and swap body.
type fakeJupiter struct {
	t          *testing.T
	quoteBody  map[string]any
	lastQuery  map[string]string
	lastKey    string
	lastSwap   map[string]any
	lastTx     string
	lastOut    string
	buildMut   func(map[string]any)
	cuPrice    uint64
	feeAccount string
	lookup     sgo.PublicKey
	priceHits  atomic.Int32
	quoteHits  atomic.Int32
	quoteError bool
	payer      sgo.PublicKey
	fixedTx    *string
	routeName  string
	tamper     func(*routeArgs)
	jupData    func(routeArgs) [][]byte
	impact     string
	payoutBps  int64
	feeShort   int64
	noPriceFor string
	prices     map[string]float64
	mults      map[string]string
	scaledUI   map[string]map[string]any
	xPrices    map[string]any
}

// fakeMids is a stand-in mid price source holding USD prices by Hyperliquid symbol; any other symbol is not found.
type fakeMids struct {
	prices map[string]float64
	err    error
	asked  []string
}

// Mid records the symbol asked about and returns its preset price, the preset error, or not found.
func (m *fakeMids) Mid(_ context.Context, symbol string) (*big.Rat, error) {
	m.asked = append(m.asked, symbol)
	if m.err != nil {
		return nil, m.err
	}
	px, ok := m.prices[symbol]
	if !ok {
		return nil, venue.ErrNotFound
	}
	return new(big.Rat).SetFloat64(px), nil
}

// handler serves fake price, quote and swap replies shaped like Jupiter's documented examples.
func (f *fakeJupiter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/price/v3", func(w http.ResponseWriter, r *http.Request) {
		f.priceHits.Add(1)
		f.lastKey = r.Header.Get(venue.APIKeyHeader)
		assert.Contains(f.t, r.URL.Query().Get("ids"), testNVDA.Mint)
		page := map[string]any{}
		for mint, usd := range f.prices {
			if mint != f.noPriceFor {
				entry := map[string]any{"usdPrice": usd, "blockId": 454185009, "priceChange24h": -1.28}
				if cfg := f.scaledUI[mint]; cfg != nil {
					entry["scaledUiConfig"] = cfg
				}
				page[mint] = entry
			}
		}
		writeJSON(w, page)
	})
	mux.HandleFunc("/xstocks/public/assets/{symbol}/price-data", func(w http.ResponseWriter, r *http.Request) {
		quote, ok := f.xPrices[r.PathValue("symbol")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, map[string]any{"quote": quote})
	})
	mux.HandleFunc("/swap/v1/quote", func(w http.ResponseWriter, r *http.Request) {
		f.recordQuote(r)
		if f.quoteError {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"Could not find any route <secret>","errorCode":"COULD_NOT_FIND_ANY_ROUTE"}`)
			return
		}
		if f.quoteBody != nil {
			writeJSON(w, f.quoteBody)
			return
		}
		writeJSON(w, f.honestQuote(r.URL.Query(), true))
	})
	mux.HandleFunc("/swap/v2/build", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(f.t, http.MethodGet, r.Method)
		f.recordQuote(r)
		if f.quoteError {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"No routes found"}`)
			return
		}
		if f.quoteBody != nil {
			writeJSON(w, f.quoteBody)
			return
		}
		writeJSON(w, f.build(r.URL.Query()))
	})
	mux.HandleFunc("/swap/v1/swap", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(f.t, http.MethodPost, r.Method)
		assert.Equal(f.t, "application/json", r.Header.Get("Content-Type"))
		f.lastSwap = map[string]any{}
		require.NoError(f.t, json.NewDecoder(r.Body).Decode(&f.lastSwap))
		f.lastTx = f.swapTx(f.lastSwap["quoteResponse"].(map[string]any))
		writeJSON(w, map[string]any{"swapTransaction": f.lastTx, "lastValidBlockHeight": testLastValidBlockHeight, "prioritizationFeeLamports": 9999})
	})
	return mux
}

// recordQuote counts a quote or build call and records its API key and query.
func (f *fakeJupiter) recordQuote(r *http.Request) {
	f.quoteHits.Add(1)
	f.lastKey = r.Header.Get(venue.APIKeyHeader)
	f.lastQuery = map[string]string{}
	for k := range r.URL.Query() {
		f.lastQuery[k] = r.URL.Query().Get(k)
	}
}

// honestQuote prices a quote request at the fake per-share prices times each stock's multiplier, paying out payoutBps of the input's value, which is 9990 (a 0.1% spread) unless a test sets it, and taking the platform fee from the USDC side as Jupiter does; only a Swap V1 quote echoes the fee.
func (f *fakeJupiter) honestQuote(q map[string][]string, echoFee bool) map[string]any {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	in, out, amount := get("inputMint"), get("outputMint"), get("amount")
	feeBps, _ := strconv.Atoi(get("platformFeeBps"))
	payout := f.payoutBps
	if payout == 0 {
		payout = 9990
	}
	raw, _ := new(big.Int).SetString(amount, 10)
	fee := new(big.Int)
	if in == USDCMint {
		fee.Mul(raw, big.NewInt(int64(feeBps))).Quo(fee, big.NewInt(venue.BpsDenom))
	}
	usd := units(new(big.Int).Sub(raw, fee), fakeDecimals[in])
	if in != USDCMint {
		usd.Mul(usd, new(big.Rat).SetFloat64(f.prices[in]))
		usd.Mul(usd, f.mult(in))
	}
	usd.Mul(usd, big.NewRat(payout, venue.BpsDenom))
	if out != USDCMint {
		usd.Quo(usd, new(big.Rat).SetFloat64(f.prices[out]))
		usd.Quo(usd, f.mult(out))
	}
	usd.Mul(usd, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(fakeDecimals[out])), nil)))
	outRaw := new(big.Int).Quo(usd.Num(), usd.Denom())
	if out == USDCMint {
		fee.Mul(outRaw, big.NewInt(int64(feeBps))).Quo(fee, big.NewInt(venue.BpsDenom))
		outRaw.Sub(outRaw, fee)
	}
	impact := f.impact
	if impact == "" {
		impact = "0.0012"
	}
	bps, _ := strconv.Atoi(get("slippageBps"))
	threshold, _ := venue.MinAfterSlippage(outRaw.String(), bps)
	f.lastOut = outRaw.String()
	reply := map[string]any{
		"inputMint": in, "inAmount": amount, "outputMint": out,
		"outAmount": outRaw.String(), "otherAmountThreshold": threshold, "swapMode": "ExactIn",
		"slippageBps": json.Number(get("slippageBps")), "priceImpactPct": impact,
		"routePlan": []any{map[string]any{"swapInfo": map[string]any{
			"ammKey": "amm", "label": "Meteora", "inputMint": in, "outputMint": out, "inAmount": amount, "outAmount": outRaw.String(),
		}, "percent": 100, "bps": 10000}},
	}
	if echoFee {
		var platformFee any
		if feeBps > 0 {
			platformFee = map[string]any{"amount": new(big.Int).Sub(fee, big.NewInt(f.feeShort)).String(), "feeBps": feeBps}
		}
		reply["platformFee"], reply["contextSlot"], reply["timeTaken"] = platformFee, 299283763, 0.015
	}
	return reply
}

// build answers a Swap V2 build request like Jupiter's documented reply: the honest quote, a compute unit price, an idempotent token account creation, a swap instruction holding an honest route instruction that reads one account from a lookup table and writes the fee account when there is one, a blockhash and its last valid block height. Any extra route instructions a test asks for go in otherInstructions, and buildMut may change the reply.
func (f *fakeJupiter) build(q url.Values) map[string]any {
	reply := f.honestQuote(q, false)
	feeBps, _ := strconv.Atoi(q.Get("platformFeeBps"))
	data := f.routeData(reply, uint16(feeBps))
	user := q.Get("taker")
	price := f.cuPrice
	if price == 0 {
		price = 1000
	}
	reply["computeBudgetInstructions"] = []any{apiIx(solana.ComputeBudgetProgram, nil, binary.LittleEndian.AppendUint64([]byte{3}, price))}
	reply["setupInstructions"] = []any{apiIx(solana.AssociatedTokenProgram, []any{apiAcct(user, true, true)}, []byte{1})}
	reply["swapInstruction"], reply["otherInstructions"] = nil, []any{}
	accounts := []any{apiAcct(user, true, true), apiAcct(f.lookup.String(), false, false)}
	if fa := q.Get("feeAccount"); fa != "" {
		accounts = append(accounts, apiAcct(fa, false, true))
	}
	for i, d := range data {
		ix := apiIx(defaults.ProgramID, accounts, d)
		if i == 0 {
			reply["swapInstruction"] = ix
		} else {
			reply["otherInstructions"] = append(reply["otherInstructions"].([]any), ix)
		}
	}
	reply["cleanupInstruction"], reply["tipInstruction"] = nil, nil
	reply["addressesByLookupTableAddress"] = map[string]any{sgo.NewWallet().PublicKey().String(): []any{f.lookup.String()}}
	reply["transactionVersion"] = 0
	hash := make([]any, 32)
	for i := range hash {
		hash[i] = i + 200
	}
	reply["blockhashWithMetadata"] = map[string]any{
		"blockhash": hash, "lastValidBlockHeight": testLastValidBlockHeight,
		"fetchedAt": map[string]any{"secs_since_epoch": 1765000000, "nanos_since_epoch": 0},
	}
	if f.buildMut != nil {
		f.buildMut(reply)
	}
	return reply
}

// apiIx builds one Swap V2 instruction object.
func apiIx(program string, accounts []any, data []byte) map[string]any {
	if accounts == nil {
		accounts = []any{}
	}
	return map[string]any{"programId": program, "accounts": accounts, "data": base64.StdEncoding.EncodeToString(data)}
}

// apiAcct builds one Swap V2 instruction account.
func apiAcct(key string, signer, writable bool) map[string]any {
	return map[string]any{"pubkey": key, "isSigner": signer, "isWritable": writable}
}

// mult returns the fake multiplier of a mint, 1 unless a test sets one.
func (f *fakeJupiter) mult(mint string) *big.Rat {
	m, ok := new(big.Rat).SetString(f.mults[mint])
	if !ok {
		return big.NewRat(1, 1)
	}
	return m
}

// swapTx builds the Swap V1 transaction for a posted quote: by default one honest route instruction carrying the quote's amounts, slippage and fee rate, which a test may tamper with or replace.
func (f *fakeJupiter) swapTx(quote map[string]any) string {
	if f.fixedTx != nil {
		return *f.fixedTx
	}
	var feeBps uint16
	if fee, ok := quote["platformFee"].(map[string]any); ok {
		bps, _ := fee["feeBps"].(float64)
		feeBps = uint16(bps)
	}
	return buildSwapTx(f.t, f.payer, f.routeData(quote, feeBps)...)
}

// routeData encodes the Jupiter instructions for a quote: one honest route instruction carrying its amounts, slippage and the fee rate, which a test may tamper with or replace.
func (f *fakeJupiter) routeData(quote map[string]any, feeBps uint16) [][]byte {
	a := routeArgs{name: f.routeName, platformFeeBps: feeBps}
	a.inAmount, _ = strconv.ParseUint(quote["inAmount"].(string), 10, 64)
	a.quotedOut, _ = strconv.ParseUint(quote["outAmount"].(string), 10, 64)
	slippage, _ := strconv.ParseUint(fmt.Sprint(quote["slippageBps"]), 10, 16)
	a.slippageBps = uint16(slippage)
	if f.tamper != nil {
		f.tamper(&a)
	}
	if f.jupData != nil {
		return f.jupData(a)
	}
	return [][]byte{encodeRoute(f.t, a, whirlpoolStep(f.t))}
}

// writeJSON writes v as a JSON reply.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// defaults is the Jupiter config built only from its default values.
var defaults = func() Config {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{}})
	if err != nil {
		panic(err)
	}
	return cfg
}()

// fakeSol is a stand-in Solana client that records the transaction and Policy it was given, answers dry runs with preset compute units and serves preset mint multipliers.
type fakeSol struct {
	sig         string
	err         error
	calls       int
	tx          []byte
	policy      solana.Policy
	units       uint64
	simErr      error
	simCalls    int
	simTx       []byte
	balances    map[string][]solana.TokenBalance
	scaled      map[string]solana.ScaledUIAmount
	scaledErr   error
	scaledCalls int
}

// ScaledUIAmounts counts the read and returns the preset settings of the asked mints that have one.
func (f *fakeSol) ScaledUIAmounts(_ context.Context, mints []string) (map[string]solana.ScaledUIAmount, error) {
	f.scaledCalls++
	if f.scaledErr != nil {
		return nil, f.scaledErr
	}
	out := map[string]solana.ScaledUIAmount{}
	for _, m := range mints {
		if s, ok := f.scaled[m]; ok {
			out[m] = s
		}
	}
	return out, nil
}

// SimulateUnits records the dry-run transaction and returns the preset compute units and error.
func (f *fakeSol) SimulateUnits(_ context.Context, tx []byte) (uint64, error) {
	f.simCalls++
	f.simTx = tx
	return f.units, f.simErr
}

// SendSerialized records the transaction and Policy and returns the preset signature and error.
func (f *fakeSol) SendSerialized(_ context.Context, _ string, tx []byte, p solana.Policy) (string, error) {
	f.calls++
	f.tx, f.policy = tx, p
	return f.sig, f.err
}

// TokenBalances returns the preset balances for a token program.
func (f *fakeSol) TokenBalances(_ context.Context, _ string, program string) ([]solana.TokenBalance, error) {
	return f.balances[program], nil
}

// fakeFees is a stand-in spot fee source that returns a preset fee in tenths of a basis point.
type fakeFees struct {
	tenths  int
	err     error
	account string
}

// SpotFeeFor records the account asked about and returns the preset fee and error.
func (f *fakeFees) SpotFeeFor(_ context.Context, account string) (int, error) {
	f.account = account
	return f.tenths, f.err
}

// testEnv holds a client wired to a fake Jupiter API through one swap API version, a fake Solana client, a fake mid price source and a test user.
type testEnv struct {
	c    *Client
	f    *fakeJupiter
	sol  *fakeSol
	mids *fakeMids
	user string
	api  string
}

// swapAPIs are the swap API versions every swap test runs against, the default first.
var swapAPIs = []string{SwapAPIV2, SwapAPIV1}

// bothAPIs runs a swap test once against each swap API version.
func bothAPIs(test func(t *testing.T, api string)) func(t *testing.T) {
	return func(t *testing.T) {
		for _, api := range swapAPIs {
			t.Run(api, func(t *testing.T) { test(t, api) })
		}
	}
}

// newTestEnv starts a fake Jupiter API and returns a client for it with a two-token catalog, swapping through the named swap API.
func newTestEnv(t *testing.T, api string) testEnv {
	user := sgo.NewWallet().PublicKey()
	prices := map[string]float64{}
	for mint, usd := range fakePrices {
		prices[mint] = usd
	}
	routeName := "route"
	if api == SwapAPIV2 {
		routeName = "route_v2"
	}
	f := &fakeJupiter{t: t, payer: user, routeName: routeName, prices: prices, lookup: sgo.NewWallet().PublicKey()}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs, cfg.APIKey, cfg.XStocksURL = srv.URL, nil, "test-key", srv.URL+"/xstocks"
	cfg.Tokens = TokenList{testSOL, testNVDA}
	cfg.PriceTTL = time.Minute
	cfg.SwapAPI = api
	mids := &fakeMids{}
	c, err := New(cfg, venue.HTTP{Base: srv.Client().Transport}, nil, nil, mids, zap.NewNop())
	require.NoError(t, err)
	s := &fakeSol{sig: "sig-1", units: 200_000, scaled: map[string]solana.ScaledUIAmount{testNVDA.Mint: {Multiplier: "1", NewMultiplier: "1"}}}
	c.sol = s
	return testEnv{c: c, f: f, sol: s, mids: mids, user: user.String(), api: api}
}

// transactionAsked reports whether the client went on to get a swap transaction: Swap V1's swap call, or for Swap V2 the dry run that sizes the transaction it assembles.
func (e testEnv) transactionAsked() bool {
	if e.api == SwapAPIV1 {
		return e.f.lastSwap != nil
	}
	return e.sol.simCalls > 0
}

// forgetTransaction clears the record of the last swap transaction asked for.
func (e testEnv) forgetTransaction() {
	e.f.lastSwap = nil
	e.sol.simCalls = 0
}

// feeAccountSent returns the fee account the client sent: on Swap V1's swap call, or on Swap V2's build query.
func (e testEnv) feeAccountSent() string {
	if e.api == SwapAPIV1 {
		fa, _ := e.f.lastSwap["feeAccount"].(string)
		return fa
	}
	return e.f.lastQuery["feeAccount"]
}

// withFee gives the client a fee wallet and a spot fee source charging tenths of a basis point, returning the source and the fee wallet's USDC account.
func (e testEnv) withFee(t *testing.T, tenths int) (*fakeFees, string) {
	owner := sgo.NewWallet().PublicKey().String()
	ata, err := solana.FindATA(owner, USDCMint, solana.TokenProgram)
	require.NoError(t, err)
	e.c.cfg.FeeOwner, e.c.feeAccount = owner, ata
	fees := &fakeFees{tenths: tenths}
	e.c.fees = fees
	return fees, ata
}

// order builds a market order of the given side and size for the test user.
func (e testEnv) order(side venue.Side, symbol, size string) venue.PlaceOrderRequest {
	return venue.PlaceOrderRequest{Account: e.user, Symbol: symbol, Side: side, Type: venue.MarketOrder, Size: size, ClientID: "cid"}
}

// sentTx decodes the transaction the client handed the Solana client.
func (e testEnv) sentTx(t *testing.T) *sgo.Transaction {
	tx, err := sgo.TransactionFromBytes(e.sol.tx)
	require.NoError(t, err)
	return tx
}

// buildSwapTx creates an encoded unsigned swap transaction paid for by payer, shaped like Jupiter's: a compute unit price, an idempotent token account creation and the given Jupiter instructions.
func buildSwapTx(t *testing.T, payer sgo.PublicKey, jupData ...[]byte) string {
	price := binary.LittleEndian.AppendUint64([]byte{3}, 1000)
	ixs := []sgo.Instruction{
		sgo.NewInstruction(sgo.ComputeBudget, nil, price),
		sgo.NewInstruction(sgo.SPLAssociatedTokenAccountProgramID, []*sgo.AccountMeta{sgo.Meta(payer).SIGNER().WRITE()}, []byte{1}),
	}
	for _, d := range jupData {
		ixs = append(ixs, sgo.NewInstruction(sgo.MustPublicKeyFromBase58(defaults.ProgramID), []*sgo.AccountMeta{sgo.Meta(payer).SIGNER().WRITE()}, d))
	}
	tx, err := sgo.NewTransaction(ixs, sgo.Hash{}, sgo.TransactionPayer(payer))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(raw)
}

// variantIndex finds a swap variant's index in a table by name.
func variantIndex(t *testing.T, table []swapVariant, name string) byte {
	for i, v := range table {
		if v.name == name {
			return byte(i)
		}
	}
	t.Fatalf("no swap variant %s", name)
	return 0
}

// whirlpoolStep is one route plan step's swap: a Whirlpool swap from token a to token b.
func whirlpoolStep(t *testing.T) []byte {
	return []byte{variantIndex(t, swapVariants, "Whirlpool"), 1}
}

// encodeRoute encodes a Jupiter route instruction named by a.name with a one-step route plan using the given swap.
func encodeRoute(t *testing.T, a routeArgs, swap []byte) []byte {
	var l routeLayout
	for _, candidate := range routeLayouts {
		if candidate.name == a.name {
			l = candidate
		}
	}
	require.NotEmpty(t, l.name, a.name)
	d := anchorDiscriminator(a.name)
	out := append([]byte{}, d[:]...)
	if l.shared {
		out = append(out, 3)
	}
	plan := binary.LittleEndian.AppendUint32(nil, 1)
	plan = append(plan, swap...)
	if l.v2 {
		plan = binary.LittleEndian.AppendUint16(plan, 10000)
	} else {
		plan = append(plan, 100)
	}
	plan = append(plan, 0, 1)
	if !l.v2 {
		out = append(out, plan...)
	}
	out = binary.LittleEndian.AppendUint64(out, a.inAmount)
	out = binary.LittleEndian.AppendUint64(out, a.quotedOut)
	out = binary.LittleEndian.AppendUint16(out, a.slippageBps)
	if l.v2 {
		out = binary.LittleEndian.AppendUint16(out, a.platformFeeBps)
		out = binary.LittleEndian.AppendUint16(out, a.positiveSlippageBps)
		return append(out, plan...)
	}
	return append(out, byte(a.platformFeeBps))
}

// testMarketsListCatalogPairs checks every catalog token becomes a USDC spot market.
func testMarketsListCatalogPairs(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	ms, err := e.c.Markets(context.Background())
	require.NoError(t, err)
	require.Len(t, ms, 2)
	assert.Equal(t, "NVDAx/USDC", ms[1].Symbol)
	assert.Equal(t, venue.Spot, ms[1].Kind)
	assert.Equal(t, "USDC", ms[1].Quote)
	assert.Equal(t, "0.00000001", ms[1].LotSize)
	assert.Equal(t, KindStock, ms[1].Extra["assetKind"])
	assert.Equal(t, testNVDA.Mint, ms[1].Extra["mint"])
	assert.Equal(t, "shares", ms[1].Extra["units"])
	assert.Equal(t, "1", ms[1].Extra["multiplier"])
	assert.Equal(t, "raw", ms[0].Extra["units"])
	assert.NotContains(t, ms[0].Extra, "multiplier")
	_, err = e.c.Market(context.Background(), "NVDAx")
	assert.ErrorIs(t, err, venue.ErrNotFound)
	_, err = e.c.OrderBook(context.Background(), "NVDAx/USDC", 5)
	assert.ErrorIs(t, err, venue.ErrUnsupported)
}

// testTickerUsesCachedPrices checks that tickers read USD prices with the API key and share one cached price fetch.
func testTickerUsesCachedPrices(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	ctx := context.Background()
	tk, err := e.c.Ticker(ctx, "NVDAx/USDC")
	require.NoError(t, err)
	assert.Equal(t, "181.25", tk.Last)
	assert.Equal(t, "test-key", e.f.lastKey)
	tk, err = e.c.Ticker(ctx, "SOL/USDC")
	require.NoError(t, err)
	assert.Equal(t, "117.940701034589", tk.Mark)
	assert.Equal(t, int32(1), e.f.priceHits.Load())
}

// testQuoteBuyAndSell checks the quote query and the amounts and price returned for buys and sells.
func testQuoteBuyAndSell(t *testing.T, api string) {
	e := newTestEnv(t, api)
	ctx := context.Background()
	q, err := e.c.Quote(ctx, e.order(venue.Buy, "SOL/USDC", "100"))
	require.NoError(t, err)
	want := map[string]string{
		"inputMint": USDCMint, "outputMint": testSOL.Mint, "amount": "100000000",
		"slippageBps": "50", "swapMode": "ExactIn", "restrictIntermediateTokens": "true",
	}
	if api == SwapAPIV2 {
		want = map[string]string{
			"inputMint": USDCMint, "outputMint": testSOL.Mint, "amount": "100000000", "slippageBps": "50",
			"taker": e.user, "wrapAndUnwrapSol": "false", "computeUnitPricePercentile": "high",
			"maxBytes": "1168", "transactionVersion": "0",
		}
	}
	assert.Equal(t, want, e.f.lastQuery)
	assert.Equal(t, "100", q.InAmount)
	assert.Equal(t, "0.847035833", q.OutAmount)
	assert.Equal(t, "118.05875986", q.Price)
	assert.Equal(t, "0.0012", q.PriceImpact)

	sell := e.order(venue.Sell, "NVDAx/USDC", "0.5")
	sell.Slippage = "0.01"
	q, err = e.c.Quote(ctx, sell)
	require.NoError(t, err)
	assert.Equal(t, testNVDA.Mint, e.f.lastQuery["inputMint"])
	assert.Equal(t, USDCMint, e.f.lastQuery["outputMint"])
	assert.Equal(t, "50000000", e.f.lastQuery["amount"])
	assert.Equal(t, "100", e.f.lastQuery["slippageBps"])
	assert.Equal(t, "90.534375", q.OutAmount)
	assert.Equal(t, "181.06875", q.Price)
}

// testOrderInputsAreChecked checks size, slippage and side limits before any quote is asked for.
func testOrderInputsAreChecked(t *testing.T, api string) {
	e := newTestEnv(t, api)
	ctx := context.Background()
	for name, req := range map[string]venue.PlaceOrderRequest{
		"too many decimals": {Symbol: "SOL/USDC", Side: venue.Buy, Size: "0.0000001"},
		"slippage over cap": {Symbol: "SOL/USDC", Side: venue.Buy, Size: "1", Slippage: "0.031"},
		"buy with price":    {Symbol: "SOL/USDC", Side: venue.Buy, Size: "1", Price: "100"},
		"bad side":          {Symbol: "SOL/USDC", Side: "hold", Size: "1"},
		"negative size":     {Symbol: "SOL/USDC", Side: venue.Sell, Size: "-1"},
	} {
		_, err := e.c.Quote(ctx, req)
		assert.ErrorIs(t, err, venue.ErrInvalidOrder, name)
	}
	assert.Zero(t, e.f.quoteHits.Load())
}

// testPlaceOrderPolicyV1 checks the deprecated Swap V1 swap request and the Policy sent with buy and sell swaps.
func testPlaceOrderPolicyV1(t *testing.T) {
	e := newTestEnv(t, SwapAPIV1)
	res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "NVDAx/USDC", "100"))
	require.NoError(t, err)
	assert.Equal(t, venue.OrderResult{Venue: venue.Jupiter, Symbol: "NVDAx/USDC", OrderID: "sig-1", ClientID: "cid", Status: venue.StatusFilled, TxID: "sig-1"}, res)
	assert.Equal(t, e.user, e.f.lastSwap["userPublicKey"])
	assert.Equal(t, false, e.f.lastSwap["wrapAndUnwrapSol"])
	assert.Equal(t, true, e.f.lastSwap["dynamicComputeUnitLimit"])
	assert.Equal(t, "55117241", e.f.lastSwap["quoteResponse"].(map[string]any)["outAmount"])
	assert.Equal(t, "Meteora", e.f.lastSwap["quoteResponse"].(map[string]any)["routePlan"].([]any)[0].(map[string]any)["swapInfo"].(map[string]any)["label"])
	fee := e.f.lastSwap["prioritizationFeeLamports"].(map[string]any)["priorityLevelWithMaxLamports"].(map[string]any)
	assert.Equal(t, float64(defaults.MaxPriorityFee), fee["maxLamports"])

	p := e.sol.policy
	assert.ElementsMatch(t, []string{defaults.ProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram, solana.TokenProgram, solana.Token2022Program}, p.AllowedPrograms)
	assert.NotContains(t, p.AllowedPrograms, solana.SystemProgram)
	assert.Equal(t, []string{e.user}, p.AllowedSigners)
	assert.Equal(t, defaults.MaxComputeUnitPrice, p.MaxComputeUnitPrice)
	assert.Equal(t, defaults.MaxSOLSpendLamports, p.MaxSOLSpend)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: testNVDA.Mint, MinDelta: "54841654"},
		{Owner: e.user, Mint: USDCMint, MaxDecrease: "100000000"},
	}, p.Expect)
	assert.Equal(t, uint64(testLastValidBlockHeight), p.LastValidBlockHeight)
	assert.Equal(t, e.f.lastTx, base64.StdEncoding.EncodeToString(e.sol.tx))

	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
	require.NoError(t, err)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: USDCMint, MinDelta: "175850469"},
		{Owner: e.user, Mint: testSOL.Mint, MaxDecrease: "1500000000"},
	}, e.sol.policy.Expect)
}

// testPlaceOrderRejections checks limit orders, cancels, a missing Solana client and bad accounts are refused.
func testPlaceOrderRejections(t *testing.T, api string) {
	e := newTestEnv(t, api)
	ctx := context.Background()
	limit := e.order(venue.Buy, "SOL/USDC", "1")
	limit.Type, limit.Price = venue.LimitOrder, "100"
	_, err := e.c.PlaceOrder(ctx, limit)
	assert.ErrorIs(t, err, venue.ErrUnsupported)
	_, err = e.c.CancelOrder(ctx, venue.CancelOrderRequest{})
	assert.ErrorIs(t, err, venue.ErrUnsupported)
	_, err = e.c.CancelAll(ctx, e.user, "")
	assert.ErrorIs(t, err, venue.ErrUnsupported)
	bad := e.order(venue.Buy, "SOL/USDC", "1")
	bad.Account = "not-a-key"
	_, err = e.c.PlaceOrder(ctx, bad)
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	e.c.sol = nil
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
	assert.Zero(t, e.sol.calls)
}

// testPlaceOrderRejectsForeignFeePayer checks that a missing Swap V1 transaction, or one paid by someone else, is never sent.
func testPlaceOrderRejectsForeignFeePayer(t *testing.T) {
	e := newTestEnv(t, SwapAPIV1)
	foreign := buildSwapTx(t, sgo.NewWallet().PublicKey())
	e.f.fixedTx = &foreign
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	empty := ""
	e.f.fixedTx = &empty
	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Zero(t, e.sol.calls)
}

// testPlaceOrderRejectsMismatchedQuote checks that a quote that differs from the request is never turned into a swap.
func testPlaceOrderRejectsMismatchedQuote(t *testing.T, api string) {
	base := map[string]any{"inputMint": USDCMint, "outputMint": testSOL.Mint, "inAmount": "1000000", "outAmount": "8000000", "swapMode": "ExactIn", "slippageBps": 50}
	for name, mut := range map[string]func(map[string]any){
		"output mint":  func(m map[string]any) { m["outputMint"] = testNVDA.Mint },
		"input mint":   func(m map[string]any) { m["inputMint"] = testNVDA.Mint },
		"in amount":    func(m map[string]any) { m["inAmount"] = "9999999" },
		"swap mode":    func(m map[string]any) { m["swapMode"] = "ExactOut" },
		"slippage":     func(m map[string]any) { m["slippageBps"] = 5000 },
		"no out":       func(m map[string]any) { delete(m, "outAmount") },
		"zero out":     func(m map[string]any) { m["outAmount"] = "0" },
		"not a number": func(m map[string]any) { m["outAmount"] = "lots" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			body := map[string]any{}
			for k, v := range base {
				body[k] = v
			}
			mut(body)
			e.f.quoteBody = body
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.False(t, e.transactionAsked())
			assert.Zero(t, e.sol.calls)
		})
	}
}

// testPlaceOrderSendOutcomes checks the order status and error for each way sending can end.
func testPlaceOrderSendOutcomes(t *testing.T, api string) {
	cases := []struct {
		name    string
		sig     string
		err     error
		status  string
		wantErr error
	}{
		{"unconfirmed keeps signature", "sig-u", errors.Join(venue.ErrUnconfirmed, errors.New("timeout")), venue.StatusPending, nil},
		{"failed on chain", "sig-f", errors.Join(solana.ErrTxFailed, venue.ErrRejected), venue.StatusRejected, venue.ErrRejected},
		{"policy rejection", "", venue.ErrInvalidOrder, "", venue.ErrInvalidOrder},
		{"transport failure", "", errors.New("dial"), "", venue.ErrUpstream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestEnv(t, api)
			e.sol.sig, e.sol.err = tc.sig, tc.err
			res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.status, res.Status)
			assert.Equal(t, tc.sig, res.TxID)
		})
	}
}

// testUpstreamErrorsAreRedacted checks that either swap API's no-route reply maps to not found and hides Jupiter's message.
func testUpstreamErrorsAreRedacted(t *testing.T, api string) {
	e := newTestEnv(t, api)
	e.f.quoteError = true
	_, err := e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.ErrorIs(t, err, venue.ErrNotFound)
	assert.Equal(t, "jupiter: http 400: COULD_NOT_FIND_ANY_ROUTE", err.Error())
	assert.NotContains(t, err.Error(), "secret")
	assert.ErrorIs(t, newAPIError(400, []byte(`{"error":"bad"}`)), venue.ErrInvalidOrder)
	assert.ErrorIs(t, newAPIError(400, []byte(`{"error":"No routes found"}`)), venue.ErrNotFound)
	assert.ErrorIs(t, newAPIError(429, nil), venue.ErrRateLimited)
}

// testAccountStateReadsBothTokenPrograms checks that USDC and catalog balances are read from both token programs in raw units.
func testAccountStateReadsBothTokenPrograms(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	e.sol.balances = map[string][]solana.TokenBalance{
		solana.TokenProgram: {
			{Mint: USDCMint, Amount: "0", Decimals: 6},
			{Mint: testSOL.Mint, Amount: "1500000000", Decimals: 9, UIAmount: "1.5"},
			{Mint: sgo.NewWallet().PublicKey().String(), Amount: "5", Decimals: 0},
		},
		solana.Token2022Program: {
			{Mint: testNVDA.Mint, Amount: "250000000", Decimals: 8, UIAmount: "2.6"},
			{Mint: testNVDA.Mint, Amount: "0", Decimals: 8},
		},
	}
	st, err := e.c.AccountState(context.Background(), e.user)
	require.NoError(t, err)
	assert.Equal(t, []venue.Balance{
		{Asset: "USDC", Total: "0", Available: "0"},
		{Asset: "SOL", Total: "1.5", Available: "1.5"},
		{Asset: "NVDAx", Total: "2.5", Available: "2.5"},
	}, st.Balances)
	assert.Empty(t, st.Positions)
	_, err = e.c.AccountState(context.Background(), "nope")
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	orders, err := e.c.OpenOrders(context.Background(), e.user)
	require.NoError(t, err)
	assert.Empty(t, orders)
}

// testConfigDefaultsAndCatalogOverride checks the defaults validate with no fee wallet and a 100 bps cap, and that JUPITER_TOKENS replaces the catalog.
func testConfigDefaultsAndCatalogOverride(t *testing.T) {
	require.NoError(t, defaults.Validate())
	assert.Empty(t, defaults.FeeOwner)
	assert.Equal(t, 100, defaults.MaxFeeBps)
	assert.Equal(t, 1.0, defaults.MaxPriceImpactPct)
	assert.Equal(t, 200, defaults.MaxPriceDeviationBps)
	assert.Equal(t, 30*time.Second, defaults.MultiplierTTL)
	assert.Equal(t, 15*time.Minute, defaults.MultiplierPause)
	assert.Equal(t, defaultCatalog, defaults.catalog())
	assert.Equal(t, "https://api.jup.ag", defaults.APIFallbackURLs[0])

	list := `[{"symbol":"NVDAx","name":"NVIDIA xStock","mint":"` + testNVDA.Mint + `","decimals":8,"kind":"stock"}]`
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{"JUPITER_TOKENS": list}})
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, []Token{testNVDA}, cfg.catalog())

	_, err = env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{"JUPITER_TOKENS": "NVDAx"}})
	assert.Error(t, err)
}

// testConfigRejectsBadValues checks that bad slippage, program IDs and catalog entries fail validation.
func testConfigRejectsBadValues(t *testing.T) {
	for name, mut := range map[string]func(*Config){
		"slippage over cap": func(c *Config) { c.SlippageBps = c.MaxSlippageBps + 1 },
		"bad program":       func(c *Config) { c.ProgramID = "nope" },
		"bad mint":          func(c *Config) { c.Tokens = TokenList{{Symbol: "X", Mint: "nope", Decimals: 6, Kind: KindCrypto}} },
		"usdc in catalog":   func(c *Config) { c.Tokens = TokenList{{Symbol: "USDC", Mint: USDCMint, Decimals: 6, Kind: KindCrypto}} },
		"repeated symbol": func(c *Config) {
			c.Tokens = TokenList{testSOL, {Symbol: "SOL", Mint: testNVDA.Mint, Decimals: 8, Kind: KindCrypto}}
		},
		"bad kind": func(c *Config) { c.Tokens = TokenList{{Symbol: "X", Mint: testNVDA.Mint, Decimals: 8, Kind: "bond"}} },
		"bad decimals": func(c *Config) {
			c.Tokens = TokenList{{Symbol: "X", Mint: testNVDA.Mint, Decimals: 40, Kind: KindStock}}
		},
		"no price ttl":      func(c *Config) { c.PriceTTL = 0 },
		"no multiplier ttl": func(c *Config) { c.MultiplierTTL = 0 },
		"negative pause":    func(c *Config) { c.MultiplierPause = -time.Second },
		"bad fee owner":     func(c *Config) { c.FeeOwner = "nope" },
		"negative fee cap":  func(c *Config) { c.MaxFeeBps = -1 },
		"no price impact":   func(c *Config) { c.MaxPriceImpactPct = 0 },
		"impact over 100":   func(c *Config) { c.MaxPriceImpactPct = 101 },
		"deviation too big": func(c *Config) { c.MaxPriceDeviationBps = venue.BpsDenom },
		"fee cap too high":  func(c *Config) { c.MaxFeeBps = venue.BpsDenom },
		"unknown swap api":  func(c *Config) { c.SwapAPI = "v3" },
	} {
		cfg := defaults
		mut(&cfg)
		assert.ErrorIs(t, cfg.Validate(), venue.ErrNotConfigured, name)
	}
}

// testFeeBpsAndAccountSent checks the fee bps go on the quote, the fee account on the swap (Swap V1) or the build (Swap V2), and the fee into the quote and Policy.
func testFeeBpsAndAccountSent(t *testing.T, api string) {
	e := newTestEnv(t, api)
	fees, ata := e.withFee(t, 255)
	ctx := context.Background()
	q, err := e.c.Quote(ctx, e.order(venue.Buy, "NVDAx/USDC", "100"))
	require.NoError(t, err)
	assert.Equal(t, e.user, fees.account)
	assert.Equal(t, "25", e.f.lastQuery["platformFeeBps"])
	assert.Equal(t, "0.25", q.Fee)
	assert.Equal(t, 25, q.FeeBps)

	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "NVDAx/USDC", "100"))
	require.NoError(t, err)
	assert.Equal(t, ata, e.feeAccountSent())
	assert.Equal(t, []string{ata}, e.sol.policy.RequiredWritable)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: testNVDA.Mint, MinDelta: "54704550"},
		{Owner: e.user, Mint: USDCMint, MaxDecrease: "100000000"},
		{Owner: e.c.cfg.FeeOwner, Mint: USDCMint, MinDelta: "249999"},
	}, e.sol.policy.Expect)

	q, err = e.c.Quote(ctx, e.order(venue.Sell, "SOL/USDC", "1.5"))
	require.NoError(t, err)
	assert.Equal(t, "0.441835", q.Fee)
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Sell, "SOL/USDC", "1.5"))
	require.NoError(t, err)
	assert.Equal(t, solana.BalanceChange{Owner: e.c.cfg.FeeOwner, Mint: USDCMint, MinDelta: "439624"}, e.sol.policy.Expect[2])
}

// testNoFeeWhenZeroOrUnset checks that a zero fee, a fee under one basis point, no fee wallet or no source sends no fee at all.
func testNoFeeWhenZeroOrUnset(t *testing.T, api string) {
	for name, set := range map[string]func(e testEnv){
		"zero fee":      func(e testEnv) { e.withFee(t, 0) },
		"under one bps": func(e testEnv) { e.withFee(t, 9) },
		"no fee wallet": func(e testEnv) { e.withFee(t, 255); e.c.cfg.FeeOwner, e.c.feeAccount = "", "" },
		"no fee source": func(e testEnv) { e.withFee(t, 255); e.c.fees = nil },
		"nothing wired": func(testEnv) {},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			set(e)
			q, err := e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			require.NoError(t, err)
			assert.Empty(t, q.Fee)
			assert.Zero(t, q.FeeBps)
			_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			require.NoError(t, err)
			assert.NotContains(t, e.f.lastQuery, "platformFeeBps")
			assert.Empty(t, e.feeAccountSent())
			assert.Empty(t, e.sol.policy.RequiredWritable)
			assert.Len(t, e.sol.policy.Expect, 2)
		})
	}
}

// testFeeRoundsDown checks tenths of a basis point become whole basis points rounded down.
func testFeeRoundsDown(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	fees, _ := e.withFee(t, 0)
	for tenths, want := range map[int]int{0: 0, 9: 0, 10: 1, 19: 1, 255: 25, 999: 99, 1000: 100} {
		fees.tenths = tenths
		got, err := e.c.spotFeeBps(context.Background(), e.user)
		require.NoError(t, err)
		assert.Equal(t, want, got, "%d tenths", tenths)
	}
}

// testFeeCapEnforced checks a fee above JUPITER_MAX_FEE_BPS, a negative fee or a failed fee lookup stops the order before any quote.
func testFeeCapEnforced(t *testing.T, api string) {
	e := newTestEnv(t, api)
	fees, _ := e.withFee(t, 1010)
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrRejected)
	e.c.cfg.MaxFeeBps, fees.tenths = 20, 210
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrRejected)
	fees.tenths = 200
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.NoError(t, err)
	hits := e.f.quoteHits.Load()
	fees.tenths = -10
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	fees.tenths, fees.err = 10, venue.ErrUpstream
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Equal(t, hits, e.f.quoteHits.Load())
	assert.Zero(t, e.sol.calls)
}

// testWrongFeeRejected checks a quote or route whose platform fee differs from ours is never swapped, and a swap must write our fee account.
func testWrongFeeRejected(t *testing.T, api string) {
	if api == SwapAPIV2 {
		testWrongFeeRejectedV2(t)
		return
	}
	base := map[string]any{"inputMint": USDCMint, "outputMint": testSOL.Mint, "inAmount": "1000000", "outAmount": "8000000", "swapMode": "ExactIn", "slippageBps": 50}
	for name, c := range map[string]struct {
		tenths int
		fee    any
	}{
		"fee bps differ":     {tenths: 255, fee: map[string]any{"amount": "2500", "feeBps": 30}},
		"fee missing":        {tenths: 255, fee: nil},
		"unasked fee":        {tenths: 0, fee: map[string]any{"amount": "2500", "feeBps": 25}},
		"sell fee not a num": {tenths: 255, fee: map[string]any{"amount": "lots", "feeBps": 25}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			e.withFee(t, c.tenths)
			body := map[string]any{"platformFee": c.fee}
			for k, v := range base {
				body[k] = v
			}
			side := venue.Buy
			if name == "sell fee not a num" {
				side = venue.Sell
				body["inputMint"], body["outputMint"], body["inAmount"] = testSOL.Mint, USDCMint, "1000000000"
			}
			e.f.quoteBody = body
			_, err := e.c.PlaceOrder(context.Background(), e.order(side, "SOL/USDC", "1"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.False(t, e.transactionAsked())
			assert.Zero(t, e.sol.calls)
		})
	}
	e := newTestEnv(t, api)
	_, ata := e.withFee(t, 255)
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.NoError(t, err)
	assert.Equal(t, []string{ata}, e.sol.policy.RequiredWritable)
	assert.NotEqual(t, e.c.cfg.FeeOwner, ata)
}

// testHonestSwapPasses checks an honest buy and sell, with a fee, pass every check under each exact-in route instruction Jupiter can build, and that the swap's last valid block height reaches the Policy.
func testHonestSwapPasses(t *testing.T, api string) {
	for _, name := range []string{"route", "shared_accounts_route", "route_v2", "shared_accounts_route_v2"} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			e.withFee(t, 255)
			e.f.routeName = name
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "NVDAx/USDC", "100"))
			require.NoError(t, err)
			_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
			require.NoError(t, err)
			assert.Equal(t, 2, e.sol.calls)
			assert.Equal(t, uint64(testLastValidBlockHeight), e.sol.policy.LastValidBlockHeight)
		})
	}
}

// testTamperedRouteRefused checks a route instruction whose amounts, slippage or fee rate differ from what we approved is never sent, even though the quote itself was honest.
func testTamperedRouteRefused(t *testing.T, api string) {
	for name, tamper := range map[string]func(*routeArgs){
		"quoted out amount": func(a *routeArgs) { a.quotedOut = 1 },
		"quoted out amount just below min out": func(a *routeArgs) {
			a.quotedOut = a.quotedOut * 99 / 100
		},
		"slippage bps":            func(a *routeArgs) { a.slippageBps = 5000 },
		"slippage bps by one":     func(a *routeArgs) { a.slippageBps++ },
		"platform fee bps zeroed": func(a *routeArgs) { a.platformFeeBps = 0 },
		"in amount":               func(a *routeArgs) { a.inAmount *= 2 },
	} {
		for _, route := range []string{"route", "route_v2"} {
			t.Run(name+" "+route, func(t *testing.T) {
				e := newTestEnv(t, api)
				e.withFee(t, 255)
				e.f.routeName, e.f.tamper = route, tamper
				_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
				assert.ErrorIs(t, err, venue.ErrUpstream)
				assert.Zero(t, e.sol.calls)
			})
		}
	}
}

// testPositiveSlippageRefused checks a v2 route that keeps any positive slippage for the platform is never sent, while one keeping none is.
func testPositiveSlippageRefused(t *testing.T, api string) {
	for _, route := range []string{"route_v2", "shared_accounts_route_v2"} {
		t.Run(route, func(t *testing.T) {
			e := newTestEnv(t, api)
			e.withFee(t, 255)
			e.f.routeName = route
			e.f.tamper = func(a *routeArgs) { a.positiveSlippageBps = 50 }
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, e.sol.calls)
		})
	}
}

// testUndecodableJupiterInstructionRefused checks a swap is never sent when a Jupiter instruction is unknown, does not decode, is exact-out, or is missing or repeated.
func testUndecodableJupiterInstructionRefused(t *testing.T, api string) {
	honest := func(a routeArgs) []byte { return encodeRoute(t, a, whirlpoolStep(t)) }
	for name, data := range map[string]func(routeArgs) [][]byte{
		"unknown discriminator": func(routeArgs) [][]byte { return [][]byte{{1, 2, 3, 4, 5, 6, 7, 8, 9}} },
		"no discriminator":      func(routeArgs) [][]byte { return [][]byte{{1}} },
		"token ledger route": func(a routeArgs) [][]byte {
			d := anchorDiscriminator("route_with_token_ledger")
			return [][]byte{append(d[:], honest(a)[8:]...)}
		},
		"truncated":            func(a routeArgs) [][]byte { b := honest(a); return [][]byte{b[:len(b)-2]} },
		"trailing bytes":       func(a routeArgs) [][]byte { return [][]byte{append(honest(a), 0)} },
		"unknown swap variant": func(a routeArgs) [][]byte { return [][]byte{encodeRoute(t, a, []byte{255})} },
		"exact out route": func(a routeArgs) [][]byte {
			d := anchorDiscriminator("exact_out_route")
			return [][]byte{append(d[:], honest(a)[8:]...)}
		},
		"two routes": func(a routeArgs) [][]byte { return [][]byte{honest(a), honest(a)} },
		"no route":   func(routeArgs) [][]byte { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			e.f.jupData = data
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, e.sol.calls)
		})
	}
}

// testRoutePlanDecodesEveryFieldKind checks a v1 route plan with optional, listed and nested swap fields decodes to the arguments after it, so the amounts are read where the program reads them, and a v2 route plan after its arguments decodes exactly to the end.
func testRoutePlanDecodesEveryFieldKind(t *testing.T) {
	var plan []byte
	plan = binary.LittleEndian.AppendUint32(plan, 4)
	plan = append(plan, variantIndex(t, swapVariants, "WhirlpoolSwapV2"), 1, 1, 2, 0, 0, 0, 1, 3, 2, 4, 50, 0, 1)
	plan = append(plan, variantIndex(t, swapVariants, "DynamicV2"), 2, 0, 0, 0)
	plan = append(plan, variantIndex(t, candidateSwapVariants, "HumidiFi"), 1, 2, 3, 4, 5, 6, 7, 8, 1, 0, 0, 0, 0)
	plan = append(plan, variantIndex(t, candidateSwapVariants, "WhirlpoolV2"), 0, 0, 1, 0, 0, 0)
	plan = append(plan, 4, 2, 25, 1, 2)
	plan = append(plan, variantIndex(t, swapVariants, "JupiterRfqV2"), 0, 3, 0, 0, 0, 9, 9, 9, 25, 2, 3)
	plan = append(plan, variantIndex(t, swapVariants, "DynamicV1"), 0, 0, 0, 0, 1, 7, 0, 3, 4)
	d := anchorDiscriminator("shared_accounts_route")
	data := append(append(d[:], 9), plan...)
	data = binary.LittleEndian.AppendUint64(data, 1_000_000)
	data = binary.LittleEndian.AppendUint64(data, 8_000_000)
	data = binary.LittleEndian.AppendUint16(data, 50)
	data = append(data, 25)
	a, err := decodeRoute(data)
	require.NoError(t, err)
	assert.Equal(t, routeArgs{name: "shared_accounts_route", inAmount: 1_000_000, quotedOut: 8_000_000, slippageBps: 50, platformFeeBps: 25}, a)
	data[8+1+4+2] = 2
	_, err = decodeRoute(data)
	assert.ErrorIs(t, err, venue.ErrUpstream)

	d = anchorDiscriminator("shared_accounts_route_v2")
	v2 := append(d[:], 9)
	v2 = binary.LittleEndian.AppendUint64(v2, 1_000_000)
	v2 = binary.LittleEndian.AppendUint64(v2, 8_000_000)
	v2 = binary.LittleEndian.AppendUint16(v2, 50)
	v2 = binary.LittleEndian.AppendUint16(v2, 25)
	v2 = binary.LittleEndian.AppendUint16(v2, 0)
	v2 = binary.LittleEndian.AppendUint32(v2, 2)
	v2 = append(v2, variantIndex(t, swapVariants, "MeteoraDlmmSwapV2"), 1, 0, 0, 0, 4, 2)
	v2 = append(binary.LittleEndian.AppendUint16(v2, 5000), 0, 1)
	v2 = append(v2, variantIndex(t, swapVariants, "HumidiFi"), 1, 2, 3, 4, 5, 6, 7, 8, 1)
	v2 = append(binary.LittleEndian.AppendUint16(v2, 5000), 1, 2)
	a, err = decodeRoute(v2)
	require.NoError(t, err)
	assert.Equal(t, routeArgs{name: "shared_accounts_route_v2", inAmount: 1_000_000, quotedOut: 8_000_000, slippageBps: 50, platformFeeBps: 25}, a)
	for name, bad := range map[string][]byte{"trailing byte": append(slices.Clone(v2), 0), "truncated": v2[:len(v2)-1]} {
		_, err = decodeRoute(bad)
		assert.ErrorIs(t, err, venue.ErrUpstream, name)
	}
}

// testPriceImpactCapped checks a quote whose price impact is over JUPITER_MAX_PRICE_IMPACT_PCT, or missing, is refused, and one just under it is not.
func testPriceImpactCapped(t *testing.T, api string) {
	e := newTestEnv(t, api)
	e.f.impact = "0.0101"
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.False(t, e.transactionAsked())
	e.f.impact = "0.0099"
	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.NoError(t, err)
	e.c.cfg.MaxPriceImpactPct = 0.5
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrRejected)
	e.f.impact = "high"
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Equal(t, 1, e.sol.calls)
}

// testPriceDeviationRefused checks a quote paying more than JUPITER_MAX_PRICE_DEVIATION_BPS below the cached price is refused on both sides, one within it passes, and a token with no cached price is refused.
func testPriceDeviationRefused(t *testing.T, api string) {
	for _, side := range []venue.Side{venue.Buy, venue.Sell} {
		e := newTestEnv(t, api)
		e.withFee(t, 255)
		e.f.payoutBps = 9790
		_, err := e.c.PlaceOrder(context.Background(), e.order(side, "NVDAx/USDC", "10"))
		assert.ErrorIs(t, err, venue.ErrUpstream, side)
		assert.False(t, e.transactionAsked(), side)
		e.f.payoutBps = 9810
		_, err = e.c.PlaceOrder(context.Background(), e.order(side, "NVDAx/USDC", "10"))
		require.NoError(t, err, side)
		e.c.cfg.MaxPriceDeviationBps = 100
		_, err = e.c.Quote(context.Background(), e.order(side, "NVDAx/USDC", "10"))
		assert.ErrorIs(t, err, venue.ErrUpstream, side)
	}
	e := newTestEnv(t, api)
	e.f.noPriceFor = testNVDA.Mint
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "NVDAx/USDC", "10"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Zero(t, e.sol.calls)
}

// testStaleCachedPriceRefused checks a quote is refused once the cached Jupiter prices are older than VENUE_PRICE_MAX_AGE and cannot be refreshed in time.
func testStaleCachedPriceRefused(t *testing.T, api string) {
	e := newTestEnv(t, api)
	_, err := e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.NoError(t, err)
	e.c.priceMaxAge = time.Nanosecond
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
}

// testHyperliquidMidChecked checks a crypto quote is refused when it pays out more than the allowed deviation below Hyperliquid's mid, passes within it, fails closed when the mid source errors, and is only logged when Hyperliquid has no market.
func testHyperliquidMidChecked(t *testing.T, api string) {
	sol := fakePrices[testSOL.Mint]
	for name, tc := range map[string]struct {
		mid     float64
		err     error
		wantErr error
	}{
		"mid matches jupiter":     {mid: sol},
		"mid 1.5% above passes":   {mid: sol * 1.015},
		"mid 2.5% above refused":  {mid: sol * 1.025, wantErr: venue.ErrUpstream},
		"no hyperliquid market":   {},
		"mid source fails closed": {err: venue.ErrUpstream, wantErr: venue.ErrUpstream},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			e.mids.err = tc.err
			if tc.mid != 0 {
				e.mids.prices = map[string]float64{"SOL": tc.mid}
			}
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.Zero(t, e.sol.calls)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, []string{"SOL"}, e.mids.asked)
		})
	}
}

// testXStocksPriceChecked checks a stock quote is refused when it pays out more than the allowed deviation below the xStocks share price, passes within it, and is only logged when xStocks publishes no price.
func testXStocksPriceChecked(t *testing.T, api string) {
	nvda := fakePrices[testNVDA.Mint]
	for name, tc := range map[string]struct {
		quote   any
		wantErr error
	}{
		"price matches jupiter":    {quote: nvda},
		"price 1.5% above passes":  {quote: nvda * 1.015},
		"price 2.5% above refused": {quote: nvda * 1.025, wantErr: venue.ErrUpstream},
		"null price":               {quote: nil},
		"not listed":               {},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, api)
			if name != "not listed" {
				e.f.xPrices = map[string]any{testNVDA.Symbol: tc.quote}
			}
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "NVDAx/USDC", "10"))
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.Zero(t, e.sol.calls)
				return
			}
			require.NoError(t, err)
			assert.Empty(t, e.mids.asked)
		})
	}
}

// testExpectedFeeAtLeastOneUnit checks the fee account must receive at least one unit whenever a fee is expected, and nothing when none is.
func testExpectedFeeAtLeastOneUnit(t *testing.T) {
	for name, tc := range map[string]struct {
		plan swapPlan
		want string
	}{
		"no fee":                   {plan: swapPlan{side: venue.Buy}, want: "0"},
		"zero fee":                 {plan: swapPlan{side: venue.Buy, rawFee: "0"}, want: "0"},
		"one unit buy":             {plan: swapPlan{side: venue.Buy, rawFee: "1"}, want: "1"},
		"one unit sell":            {plan: swapPlan{side: venue.Sell, rawFee: "1", bps: 300}, want: "1"},
		"two units buy":            {plan: swapPlan{side: venue.Buy, rawFee: "2"}, want: "1"},
		"larger fee less one unit": {plan: swapPlan{side: venue.Buy, rawFee: "250000"}, want: "249999"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.plan.minFee())
		})
	}
}

// testMidSourceRequired checks a client cannot be built without a mid price source, so the second price check is never silently off.
func testMidSourceRequired(t *testing.T) {
	_, err := New(defaults, venue.HTTP{}, nil, nil, nil, zap.NewNop())
	assert.Error(t, err)
}

// testSellFeeComputedByUs checks the sell fee shown and required is the one we work back from the out amount; on Swap V1, whose quote echoes the fee, a quoted fee that is zero or more than one unit below ours is refused while one unit of rounding is allowed.
func testSellFeeComputedByUs(t *testing.T, api string) {
	if api == SwapAPIV2 {
		e := newTestEnv(t, api)
		e.withFee(t, 255)
		q, err := e.c.Quote(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
		require.NoError(t, err)
		assert.Equal(t, "0.441835", q.Fee)
		_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
		require.NoError(t, err)
		assert.Equal(t, "439624", e.sol.policy.Expect[2].MinDelta)
		return
	}
	for short, ok := range map[int64]bool{0: true, 1: true, 2: false} {
		e := newTestEnv(t, api)
		e.withFee(t, 255)
		e.f.feeShort = short
		q, err := e.c.Quote(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
		if ok {
			require.NoError(t, err, short)
			assert.Equal(t, "0.441835", q.Fee)
		} else {
			assert.ErrorIs(t, err, venue.ErrUpstream, short)
		}
	}
	e := newTestEnv(t, api)
	e.withFee(t, 255)
	e.f.feeShort = 441835
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Zero(t, e.sol.calls)
}

// testBuyFeeHasNoSlippage checks a buy's fee minimum is our fee less one unit, whatever the slippage.
func testBuyFeeHasNoSlippage(t *testing.T, api string) {
	e := newTestEnv(t, api)
	e.withFee(t, 255)
	req := e.order(venue.Buy, "NVDAx/USDC", "100")
	req.Slippage = "0.03"
	_, err := e.c.PlaceOrder(context.Background(), req)
	require.NoError(t, err)
	assert.Equal(t, "249999", e.sol.policy.Expect[2].MinDelta)
	e = newTestEnv(t, api)
	e.withFee(t, 255)
	_, err = e.c.Quote(context.Background(), e.order(venue.Buy, "NVDAx/USDC", "0.0003"))
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// programsOf lists the program each instruction of a transaction calls, in order.
func programsOf(t *testing.T, tx *sgo.Transaction) []string {
	out := make([]string, 0, len(tx.Message.Instructions))
	for _, ix := range tx.Message.Instructions {
		program, err := tx.Message.Program(ix.ProgramIDIndex)
		require.NoError(t, err)
		out = append(out, program.String())
	}
	return out
}

// computeBudgetOf reads the compute unit limit and price a transaction we assembled sets in its first two instructions.
func computeBudgetOf(t *testing.T, raw []byte) (uint32, uint64) {
	tx, err := sgo.TransactionFromBytes(raw)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(tx.Message.Instructions), 2)
	limit, price := []byte(tx.Message.Instructions[0].Data), []byte(tx.Message.Instructions[1].Data)
	require.Len(t, limit, 5)
	require.Len(t, price, 9)
	require.Equal(t, byte(2), limit[0])
	require.Equal(t, byte(3), price[0])
	return binary.LittleEndian.Uint32(limit[1:]), binary.LittleEndian.Uint64(price[1:])
}

// testPlaceOrderPolicyV2 checks a Swap V2 buy and sell: the build query, the transaction we assemble from the build reply (our compute unit limit and Jupiter's price, then its instructions in order, loading from its lookup table, on its blockhash), the dry run that sized it and the Policy.
func testPlaceOrderPolicyV2(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	res, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "NVDAx/USDC", "100"))
	require.NoError(t, err)
	assert.Equal(t, venue.OrderResult{Venue: venue.Jupiter, Symbol: "NVDAx/USDC", OrderID: "sig-1", ClientID: "cid", Status: venue.StatusFilled, TxID: "sig-1"}, res)
	assert.Equal(t, e.user, e.f.lastQuery["taker"])
	assert.Equal(t, "false", e.f.lastQuery["wrapAndUnwrapSol"])
	assert.Equal(t, "0", e.f.lastQuery["transactionVersion"])
	for _, k := range []string{"platformFeeBps", "feeAccount", "swapMode", "tipAmount", "payer"} {
		assert.NotContains(t, e.f.lastQuery, k)
	}
	assert.Nil(t, e.f.lastSwap)

	tx := e.sentTx(t)
	assert.True(t, tx.Message.IsVersioned())
	require.Len(t, tx.Message.AddressTableLookups, 1)
	assert.Equal(t, []string{solana.ComputeBudgetProgram, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram, jupiterV6}, programsOf(t, tx))
	var hash sgo.Hash
	for i := range hash {
		hash[i] = byte(i + 200)
	}
	assert.Equal(t, hash, tx.Message.RecentBlockhash)
	assert.Equal(t, sgo.MustPublicKeyFromBase58(e.user), tx.Message.AccountKeys[0])
	limit, price := computeBudgetOf(t, e.sol.tx)
	assert.Equal(t, uint32(240_000), limit)
	assert.Equal(t, uint64(1000), price)
	limit, _ = computeBudgetOf(t, e.sol.simTx)
	assert.Equal(t, uint32(maxComputeUnits), limit)
	assert.Equal(t, 1, e.sol.simCalls)

	p := e.sol.policy
	assert.ElementsMatch(t, []string{defaults.ProgramID, solana.ComputeBudgetProgram, solana.AssociatedTokenProgram, solana.TokenProgram, solana.Token2022Program}, p.AllowedPrograms)
	assert.NotContains(t, p.AllowedPrograms, solana.SystemProgram)
	assert.Equal(t, []string{e.user}, p.AllowedSigners)
	assert.Equal(t, defaults.MaxComputeUnitPrice, p.MaxComputeUnitPrice)
	assert.Equal(t, defaults.MaxSOLSpendLamports, p.MaxSOLSpend)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: testNVDA.Mint, MinDelta: "54841654"},
		{Owner: e.user, Mint: USDCMint, MaxDecrease: "100000000"},
	}, p.Expect)
	assert.Equal(t, uint64(testLastValidBlockHeight), p.LastValidBlockHeight)

	_, err = e.c.PlaceOrder(context.Background(), e.order(venue.Sell, "SOL/USDC", "1.5"))
	require.NoError(t, err)
	assert.Equal(t, []solana.BalanceChange{
		{Owner: e.user, Mint: USDCMint, MinDelta: "175850469"},
		{Owner: e.user, Mint: testSOL.Mint, MaxDecrease: "1500000000"},
	}, e.sol.policy.Expect)
}

// testWrongFeeRejectedV2 checks a Swap V2 build that charges a fee we did not ask for, or whose route instruction charges another fee rate, is never sent, and that with our fee the build is asked to pay our fee account, which the swap must write.
func testWrongFeeRejectedV2(t *testing.T) {
	for name, tc := range map[string]struct {
		tenths int
		mut    func(e testEnv)
	}{
		"unasked fee in reply": {tenths: 0, mut: func(e testEnv) {
			e.f.buildMut = func(m map[string]any) { m["platformFee"] = map[string]any{"amount": "2500", "feeBps": 25} }
		}},
		"route fee bps differ":      {tenths: 255, mut: func(e testEnv) { e.f.tamper = func(a *routeArgs) { a.platformFeeBps = 30 } }},
		"route fee charged unasked": {tenths: 0, mut: func(e testEnv) { e.f.tamper = func(a *routeArgs) { a.platformFeeBps = 25 } }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, SwapAPIV2)
			e.withFee(t, tc.tenths)
			tc.mut(e)
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, e.sol.calls)
		})
	}
	e := newTestEnv(t, SwapAPIV2)
	_, ata := e.withFee(t, 255)
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.NoError(t, err)
	assert.Equal(t, "25", e.f.lastQuery["platformFeeBps"])
	assert.Equal(t, ata, e.f.lastQuery["feeAccount"])
	assert.Equal(t, []string{ata}, e.sol.policy.RequiredWritable)
	assert.Contains(t, e.sentTx(t).Message.AccountKeys, sgo.MustPublicKeyFromBase58(ata))
}

// testBuildTamperingRefused checks a Swap V2 build reply is never assembled, simulated or sent when it carries a tip, an instruction for a program a swap may not call, a compute budget other than one compute unit price, a signer other than the user, undecodable data, no swap instruction, the wrong transaction version, a bad blockhash, no last valid block height, a bad lookup table or a transaction too large for Solana.
func testBuildTamperingRefused(t *testing.T) {
	user := func(m map[string]any) string {
		return m["setupInstructions"].([]any)[0].(map[string]any)["accounts"].([]any)[0].(map[string]any)["pubkey"].(string)
	}
	price := binary.LittleEndian.AppendUint64([]byte{3}, 1000)
	for name, mut := range map[string]func(m map[string]any){
		"tip instruction": func(m map[string]any) {
			m["tipInstruction"] = apiIx(solana.SystemProgram, []any{apiAcct(user(m), true, true)}, []byte{2, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0})
		},
		"system program in setup": func(m map[string]any) {
			m["setupInstructions"] = []any{apiIx(solana.SystemProgram, []any{apiAcct(user(m), true, true)}, []byte{2, 0, 0, 0})}
		},
		"unknown program in other": func(m map[string]any) {
			m["otherInstructions"] = []any{apiIx(sgo.NewWallet().PublicKey().String(), nil, []byte{1})}
		},
		"swap calls another program": func(m map[string]any) {
			m["swapInstruction"].(map[string]any)["programId"] = sgo.NewWallet().PublicKey().String()
		},
		"compute budget in setup": func(m map[string]any) {
			m["setupInstructions"] = []any{apiIx(solana.ComputeBudgetProgram, nil, price)}
		},
		"compute unit limit in budget": func(m map[string]any) {
			m["computeBudgetInstructions"] = []any{apiIx(solana.ComputeBudgetProgram, nil, []byte{2, 1, 0, 0, 0})}
		},
		"two compute unit prices": func(m map[string]any) {
			m["computeBudgetInstructions"] = []any{apiIx(solana.ComputeBudgetProgram, nil, price), apiIx(solana.ComputeBudgetProgram, nil, price)}
		},
		"compute price from another program": func(m map[string]any) {
			m["computeBudgetInstructions"] = []any{apiIx(solana.TokenProgram, nil, price)}
		},
		"foreign signer": func(m map[string]any) {
			m["setupInstructions"] = []any{apiIx(solana.AssociatedTokenProgram, []any{apiAcct(sgo.NewWallet().PublicKey().String(), true, true)}, []byte{1})}
		},
		"data not base64": func(m map[string]any) {
			m["setupInstructions"].([]any)[0].(map[string]any)["data"] = "!!!"
		},
		"no swap instruction":        func(m map[string]any) { m["swapInstruction"] = nil },
		"transaction version 1":      func(m map[string]any) { m["transactionVersion"] = 1 },
		"short blockhash":            func(m map[string]any) { m["blockhashWithMetadata"].(map[string]any)["blockhash"] = make([]int, 31) },
		"blockhash byte over 255":    func(m map[string]any) { m["blockhashWithMetadata"].(map[string]any)["blockhash"].([]any)[0] = 256 },
		"no last valid block height": func(m map[string]any) { m["blockhashWithMetadata"].(map[string]any)["lastValidBlockHeight"] = 0 },
		"bad lookup table":           func(m map[string]any) { m["addressesByLookupTableAddress"] = map[string]any{"nope": []any{}} },
		"too large": func(m map[string]any) {
			m["otherInstructions"] = []any{apiIx(solana.AssociatedTokenProgram, []any{apiAcct(user(m), true, true)}, make([]byte, 1100))}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, SwapAPIV2)
			e.f.buildMut = mut
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.Zero(t, e.sol.simCalls)
			assert.Zero(t, e.sol.calls)
		})
	}
}

// testComputeUnitsSized checks the compute unit limit is 1.2 times what the dry run used, capped at Solana's limit, the price Jupiter asks for is capped at JUPITER_MAX_COMPUTE_UNIT_PRICE and by JUPITER_MAX_PRIORITY_FEE_LAMPORTS over the limit, and a failed dry run sends nothing.
func testComputeUnitsSized(t *testing.T) {
	for name, tc := range map[string]struct {
		units, ask, maxFee uint64
		limit              uint32
		price              uint64
	}{
		"limit is 1.2 times use":    {units: 200_000, ask: 1000, maxFee: 200_000, limit: 240_000, price: 1000},
		"rounds the limit up":       {units: 100_001, ask: 1000, maxFee: 200_000, limit: 120_002, price: 1000},
		"no units reported":         {units: 0, ask: 1000, maxFee: 200_000, limit: maxComputeUnits, price: 1000},
		"use over solana's limit":   {units: 2_000_000, ask: 1000, maxFee: 200_000, limit: maxComputeUnits, price: 1000},
		"price over priority cap":   {units: 200_000, ask: 4_000_000, maxFee: 200_000, limit: 240_000, price: 833_333},
		"price over unit price cap": {units: 200_000, ask: 10_000_000, maxFee: 1_000_000_000, limit: 240_000, price: defaults.MaxComputeUnitPrice},
		"no priority fee allowed":   {units: 200_000, ask: 1000, maxFee: 0, limit: 240_000, price: 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, SwapAPIV2)
			e.sol.units, e.f.cuPrice, e.c.cfg.MaxPriorityFee = tc.units, tc.ask, tc.maxFee
			_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
			require.NoError(t, err)
			limit, price := computeBudgetOf(t, e.sol.tx)
			assert.Equal(t, tc.limit, limit)
			assert.Equal(t, tc.price, price)
			assert.LessOrEqual(t, uint64(limit)*price/microLamportsPerLamport, tc.maxFee)
			_, simPrice := computeBudgetOf(t, e.sol.simTx)
			assert.LessOrEqual(t, simPrice, defaults.MaxComputeUnitPrice)
		})
	}
	assert.Equal(t, uint64(math.MaxUint64), maxUnitPrice(math.MaxUint64, 1))
	e := newTestEnv(t, SwapAPIV2)
	e.sol.simErr = fmt.Errorf("%w: simulation failed", venue.ErrRejected)
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.Zero(t, e.sol.calls)
}

// testProgramIDPinned checks the default Jupiter program is the v6 swap aggregator program Jupiter's docs name for Swap V2 routes, that the Policy allows it, and that the route instruction of an assembled Swap V2 swap calls it.
func testProgramIDPinned(t *testing.T) {
	assert.Equal(t, jupiterV6, defaults.ProgramID)
	e := newTestEnv(t, SwapAPIV2)
	_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
	require.NoError(t, err)
	programs := programsOf(t, e.sentTx(t))
	assert.Equal(t, jupiterV6, programs[len(programs)-1])
	assert.Contains(t, e.sol.policy.AllowedPrograms, jupiterV6)
}

// testSwapAPISwitch checks JUPITER_SWAP_API defaults to v2, accepts v1 and nothing else, and picks which Jupiter endpoints a swap uses.
func testSwapAPISwitch(t *testing.T) {
	assert.Equal(t, SwapAPIV2, defaults.SwapAPI)
	for value, ok := range map[string]bool{"v1": true, "v2": true, "v3": false, "V2": false} {
		cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{"JUPITER_SWAP_API": value}})
		require.NoError(t, err)
		if ok {
			assert.NoError(t, cfg.Validate(), value)
		} else {
			assert.ErrorIs(t, cfg.Validate(), venue.ErrNotConfigured, value)
		}
	}
	for _, api := range swapAPIs {
		e := newTestEnv(t, api)
		_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "SOL/USDC", "1"))
		require.NoError(t, err, api)
		if api == SwapAPIV1 {
			assert.IsType(t, swapV1{}, e.c.api)
			assert.NotNil(t, e.f.lastSwap)
			assert.Contains(t, e.f.lastQuery, "swapMode")
			assert.Zero(t, e.sol.simCalls)
			continue
		}
		assert.IsType(t, swapV2{}, e.c.api)
		assert.Nil(t, e.f.lastSwap)
		assert.Contains(t, e.f.lastQuery, "taker")
		assert.Equal(t, 1, e.sol.simCalls)
	}
}

// TestSwapV2 checks the Swap V2 build path: its fee handling, every check on the build reply, compute unit sizing, the pinned Jupiter program and the switch back to Swap V1.
func TestSwapV2(t *testing.T) {
	t.Run("build tampering refused", testBuildTamperingRefused)
	t.Run("compute units sized", testComputeUnitsSized)
	t.Run("program id pinned", testProgramIDPinned)
	t.Run("swap api switch", testSwapAPISwitch)
}

// TestEndToEnd lists Jupiter markets, reads prices, quotes swaps and places them under the Policy.
func TestEndToEnd(t *testing.T) {
	t.Run("markets list catalog pairs", testMarketsListCatalogPairs)
	t.Run("ticker uses cached prices", testTickerUsesCachedPrices)
	t.Run("quote buy and sell", bothAPIs(testQuoteBuyAndSell))
	t.Run("place order policy v2", testPlaceOrderPolicyV2)
	t.Run("place order policy v1", testPlaceOrderPolicyV1)
	t.Run("account state reads both token programs", testAccountStateReadsBothTokenPrograms)
}

// TestPlaceOrderSafety checks that a swap is refused whenever the order, quote or transaction looks wrong.
func TestPlaceOrderSafety(t *testing.T) {
	t.Run("order inputs are checked", bothAPIs(testOrderInputsAreChecked))
	t.Run("rejections", bothAPIs(testPlaceOrderRejections))
	t.Run("rejects foreign fee payer", testPlaceOrderRejectsForeignFeePayer)
	t.Run("rejects mismatched quote", bothAPIs(testPlaceOrderRejectsMismatchedQuote))
	t.Run("send outcomes", bothAPIs(testPlaceOrderSendOutcomes))
	t.Run("upstream errors are redacted", bothAPIs(testUpstreamErrorsAreRedacted))
}

// TestPlatformFee checks the business's spot fee is charged as Jupiter's platform fee into our USDC fee account.
func TestPlatformFee(t *testing.T) {
	t.Run("fee bps and account sent", bothAPIs(testFeeBpsAndAccountSent))
	t.Run("no fee when zero or unset", bothAPIs(testNoFeeWhenZeroOrUnset))
	t.Run("fee rounds down", testFeeRoundsDown)
	t.Run("fee cap enforced", bothAPIs(testFeeCapEnforced))
	t.Run("wrong fee rejected", bothAPIs(testWrongFeeRejected))
}

// TestRouteChecks checks the Jupiter route instruction inside a swap is decoded and must match what we approved.
func TestRouteChecks(t *testing.T) {
	t.Run("honest swap passes", bothAPIs(testHonestSwapPasses))
	t.Run("tampered route refused", bothAPIs(testTamperedRouteRefused))
	t.Run("undecodable jupiter instruction refused", bothAPIs(testUndecodableJupiterInstructionRefused))
	t.Run("route plan decodes every field kind", testRoutePlanDecodesEveryFieldKind)
	t.Run("positive slippage kept refused", bothAPIs(testPositiveSlippageRefused))
}

// TestQuoteChecks checks quotes are held to the price impact cap, the cached price and our own fee.
func TestQuoteChecks(t *testing.T) {
	t.Run("price impact capped", bothAPIs(testPriceImpactCapped))
	t.Run("price deviation refused", bothAPIs(testPriceDeviationRefused))
	t.Run("stale cached price refused", bothAPIs(testStaleCachedPriceRefused))
	t.Run("hyperliquid mid checked", bothAPIs(testHyperliquidMidChecked))
	t.Run("xstocks price checked", bothAPIs(testXStocksPriceChecked))
	t.Run("expected fee is at least one unit", testExpectedFeeAtLeastOneUnit)
	t.Run("mid price source required", testMidSourceRequired)
	t.Run("sell fee computed by us", bothAPIs(testSellFeeComputedByUs))
	t.Run("buy fee has no slippage", bothAPIs(testBuyFeeHasNoSlippage))
}

// TestConfig checks the Jupiter defaults, the catalog override and validation.
func TestConfig(t *testing.T) {
	t.Run("defaults and catalog override", testConfigDefaultsAndCatalogOverride)
	t.Run("rejects bad values", testConfigRejectsBadValues)
}

// testNow is the fixed clock the multiplier tests run at.
var testNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// setNVDA fixes the client's clock at now and gives NVDAx the chain multiplier setting s, forgetting any cached one.
func (e testEnv) setNVDA(now time.Time, s solana.ScaledUIAmount) {
	e.c.now = func() time.Time { return now }
	e.sol.scaled[testNVDA.Mint] = s
	e.c.multipliers.byMint = nil
}

// apiScaled builds a Price API scaledUiConfig block.
func apiScaled(prescaled float64, multiplier, next string, at any) map[string]any {
	return map[string]any{"usdPricePrescaled": prescaled, "multiplier": multiplier, "newMultiplier": next, "newMultiplierEffectiveAt": at}
}

// testMultiplierOneAndScaled checks NVDAx at multiplier 1 and at today's 1.00282 (and AAPLx's 1.0038): sells are sized in shares and sent as raw units over the multiplier, honest buys pass the price check, and quotes, balances, the ticker and the market are in shares.
func testMultiplierOneAndScaled(t *testing.T, api string) {
	for _, tc := range []struct {
		mult, sellRaw, sellShares, buyRaw, buyShares, balance string
	}{
		{mult: "1", sellRaw: "100000000", sellShares: "1", buyRaw: "55117241", buyShares: "0.55117241", balance: "2.5"},
		{mult: "1.00282", sellRaw: "99718793", sellShares: "0.99999999", buyRaw: "54962247", buyShares: "0.5511724", balance: "2.50705"},
		{mult: "1.0038", sellRaw: "99621438", sellShares: "0.99999999", buyRaw: "54908588", buyShares: "0.5511724", balance: "2.5095"},
	} {
		t.Run(tc.mult, func(t *testing.T) {
			e := newTestEnv(t, api)
			ctx := context.Background()
			at := testNow.Add(-30 * 24 * time.Hour).Unix()
			e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: tc.mult, NewMultiplier: tc.mult, NewMultiplierEffectiveTimestamp: at})
			e.f.mults = map[string]string{testNVDA.Mint: tc.mult}
			if tc.mult != "1" {
				e.f.scaledUI = map[string]map[string]any{testNVDA.Mint: apiScaled(181.25, tc.mult, tc.mult, at)}
			}
			q, err := e.c.Quote(ctx, e.order(venue.Buy, "NVDAx/USDC", "100"))
			require.NoError(t, err)
			assert.Equal(t, tc.buyShares, q.OutAmount)
			_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "NVDAx/USDC", "100"))
			require.NoError(t, err)
			assert.Equal(t, tc.buyRaw, e.f.lastOut)

			q, err = e.c.Quote(ctx, e.order(venue.Sell, "NVDAx/USDC", "1"))
			require.NoError(t, err)
			assert.Equal(t, tc.sellRaw, e.f.lastQuery["amount"])
			assert.Equal(t, tc.sellShares, q.InAmount)
			_, err = e.c.PlaceOrder(ctx, e.order(venue.Sell, "NVDAx/USDC", "1"))
			require.NoError(t, err)
			assert.Equal(t, tc.sellRaw, e.sol.policy.Expect[1].MaxDecrease)

			tk, err := e.c.Ticker(ctx, "NVDAx/USDC")
			require.NoError(t, err)
			assert.Equal(t, "181.25", tk.Last)
			m, err := e.c.Market(ctx, "NVDAx/USDC")
			require.NoError(t, err)
			assert.Equal(t, tc.mult, m.Extra["multiplier"])
			assert.Equal(t, "shares", m.Extra["units"])
			e.sol.balances = map[string][]solana.TokenBalance{solana.Token2022Program: {{Mint: testNVDA.Mint, Amount: "250000000", Decimals: 8}}}
			st, err := e.c.AccountState(ctx, e.user)
			require.NoError(t, err)
			assert.Equal(t, []venue.Balance{{Asset: "NVDAx", Total: tc.balance, Available: tc.balance}}, st.Balances)
		})
	}
}

// testSplitTenForOne checks that after a 10:1 split, with the price per share cut tenfold and the stored multiplier still 1, an honest buy and sell pass while a quote paying 50% below fair value is refused on both sides.
func testSplitTenForOne(t *testing.T, api string) {
	for _, side := range []venue.Side{venue.Buy, venue.Sell} {
		e := newTestEnv(t, api)
		ctx := context.Background()
		at := testNow.Add(-time.Hour).Unix()
		e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: "1", NewMultiplier: "10", NewMultiplierEffectiveTimestamp: at})
		e.f.prices[testNVDA.Mint] = 18.125
		e.f.mults = map[string]string{testNVDA.Mint: "10"}
		e.f.scaledUI = map[string]map[string]any{testNVDA.Mint: apiScaled(181.25, "10", "10", at)}
		_, err := e.c.PlaceOrder(ctx, e.order(side, "NVDAx/USDC", "10"))
		require.NoError(t, err, side)
		if side == venue.Sell {
			assert.Equal(t, "100000000", e.sol.policy.Expect[1].MaxDecrease)
		}
		e.forgetTransaction()
		e.f.payoutBps = 5000
		_, err = e.c.PlaceOrder(ctx, e.order(side, "NVDAx/USDC", "10"))
		assert.ErrorIs(t, err, venue.ErrUpstream, side)
		assert.False(t, e.transactionAsked(), side)
		assert.Equal(t, 1, e.sol.calls, side)
	}
}

// testStaleStoredMultiplier checks newMultiplier is used once its time has passed even though the stored multiplier is stale, the stored one before, and that the chain is reread when a change takes effect even inside the TTL.
func testStaleStoredMultiplier(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	ctx := context.Background()
	at := testNow
	e.c.cfg.MultiplierTTL = 24 * time.Hour
	e.setNVDA(at.Add(-time.Hour), solana.ScaledUIAmount{Multiplier: "1.00282", NewMultiplier: "1.0038", NewMultiplierEffectiveTimestamp: at.Unix()})
	m, err := e.c.Market(ctx, "NVDAx/USDC")
	require.NoError(t, err)
	assert.Equal(t, "1.00282", m.Extra["multiplier"])
	e.c.now = func() time.Time { return at.Add(time.Second) }
	m, err = e.c.Market(ctx, "NVDAx/USDC")
	require.NoError(t, err)
	assert.Equal(t, "1.0038", m.Extra["multiplier"])
	assert.Equal(t, 2, e.sol.scaledCalls)
	e.c.now = func() time.Time { return at.Add(time.Minute) }
	_, err = e.c.Market(ctx, "NVDAx/USDC")
	require.NoError(t, err)
	assert.Equal(t, 2, e.sol.scaledCalls)
}

// testPauseWindow checks stock trades and quotes are refused from JUPITER_MULTIPLIER_PAUSE before to the same after a scheduled change, pass outside it, and that crypto keeps trading.
func testPauseWindow(t *testing.T, api string) {
	for _, tc := range []struct {
		offset time.Duration
		paused bool
	}{
		{offset: 20 * time.Minute},
		{offset: 15 * time.Minute, paused: true},
		{offset: 10 * time.Minute, paused: true},
		{offset: 0, paused: true},
		{offset: -10 * time.Minute, paused: true},
		{offset: -15 * time.Minute, paused: true},
		{offset: -20 * time.Minute},
	} {
		e := newTestEnv(t, api)
		ctx := context.Background()
		e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: "1", NewMultiplier: "1", NewMultiplierEffectiveTimestamp: testNow.Add(tc.offset).Unix()})
		_, qerr := e.c.Quote(ctx, e.order(venue.Sell, "NVDAx/USDC", "1"))
		_, perr := e.c.PlaceOrder(ctx, e.order(venue.Buy, "NVDAx/USDC", "10"))
		if tc.paused {
			assert.ErrorIs(t, qerr, venue.ErrRejected, tc.offset)
			assert.ErrorIs(t, perr, venue.ErrRejected, tc.offset)
			assert.ErrorContains(t, perr, "trading is paused", tc.offset)
			assert.Zero(t, e.f.quoteHits.Load(), tc.offset)
			_, err := e.c.PlaceOrder(ctx, e.order(venue.Buy, "SOL/USDC", "10"))
			require.NoError(t, err, tc.offset)
		} else {
			require.NoError(t, qerr, tc.offset)
			require.NoError(t, perr, tc.offset)
		}
	}
}

// testUnknownMultiplierFailsClosed checks a stock is not quoted, traded or shown as a balance when its multiplier is missing, malformed or unreadable, including after an earlier good read has expired, or with no Solana client.
func testUnknownMultiplierFailsClosed(t *testing.T, api string) {
	ctx := context.Background()
	for name, setup := range map[string]func(e testEnv){
		"missing":    func(e testEnv) { delete(e.sol.scaled, testNVDA.Mint) },
		"read fails": func(e testEnv) { e.sol.scaledErr = errors.New("rpc down") },
		"malformed":  func(e testEnv) { e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: "x", NewMultiplier: "x"}) },
		"zero":       func(e testEnv) { e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: "0", NewMultiplier: "0"}) },
	} {
		e := newTestEnv(t, api)
		e.c.now = func() time.Time { return testNow }
		setup(e)
		_, err := e.c.Quote(ctx, e.order(venue.Buy, "NVDAx/USDC", "10"))
		assert.ErrorIs(t, err, venue.ErrUpstream, name)
		_, err = e.c.PlaceOrder(ctx, e.order(venue.Sell, "NVDAx/USDC", "1"))
		assert.ErrorIs(t, err, venue.ErrUpstream, name)
		e.sol.balances = map[string][]solana.TokenBalance{solana.Token2022Program: {{Mint: testNVDA.Mint, Amount: "250000000", Decimals: 8}}}
		_, err = e.c.AccountState(ctx, e.user)
		assert.ErrorIs(t, err, venue.ErrUpstream, name)
		m, err := e.c.Market(ctx, "NVDAx/USDC")
		require.NoError(t, err, name)
		assert.NotContains(t, m.Extra, "multiplier", name)
		assert.Zero(t, e.f.quoteHits.Load(), name)
		assert.Zero(t, e.sol.calls, name)
	}

	e := newTestEnv(t, api)
	e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: "1", NewMultiplier: "1"})
	_, err := e.c.Quote(ctx, e.order(venue.Buy, "NVDAx/USDC", "10"))
	require.NoError(t, err)
	e.sol.scaledErr = errors.New("rpc down")
	e.c.now = func() time.Time { return testNow.Add(time.Minute) }
	_, err = e.c.Quote(ctx, e.order(venue.Buy, "NVDAx/USDC", "10"))
	assert.ErrorIs(t, err, venue.ErrUpstream)

	e = newTestEnv(t, api)
	e.c.sol = nil
	_, err = e.c.Quote(ctx, e.order(venue.Buy, "NVDAx/USDC", "10"))
	assert.ErrorIs(t, err, venue.ErrNotConfigured)
}

// testAPIChainDisagreementRefused checks a trade is refused when the Price API's scaledUiConfig differs from the chain by more than 1e-9 relative or in its effective time, and passes when it agrees in any time format.
func testAPIChainDisagreementRefused(t *testing.T, api string) {
	at := testNow.Add(-30 * 24 * time.Hour)
	for name, tc := range map[string]struct {
		block map[string]any
		ok    bool
	}{
		"multiplier differs":      {block: apiScaled(181.76, "1.00283", "1.00283", at.Unix())},
		"new multiplier differs":  {block: apiScaled(181.76, "1.00282", "1.0038", at.Unix())},
		"effective time differs":  {block: apiScaled(181.76, "1.00282", "1.00282", at.Unix()+1)},
		"effective time missing":  {block: apiScaled(181.76, "1.00282", "1.00282", nil)},
		"multiplier missing":      {block: apiScaled(181.76, "", "1.00282", at.Unix())},
		"within 1e-9":             {block: apiScaled(181.76, "1.002820000001", "1.002820000001", at.Unix()), ok: true},
		"effective time in ms":    {block: apiScaled(181.76, "1.00282", "1.00282", at.UnixMilli()), ok: true},
		"effective time rfc 3339": {block: apiScaled(181.76, "1.00282", "1.00282", at.Format(time.RFC3339)), ok: true},
	} {
		e := newTestEnv(t, api)
		e.setNVDA(testNow, solana.ScaledUIAmount{Multiplier: "1.00282", NewMultiplier: "1.00282", NewMultiplierEffectiveTimestamp: at.Unix()})
		e.f.mults = map[string]string{testNVDA.Mint: "1.00282"}
		e.f.scaledUI = map[string]map[string]any{testNVDA.Mint: tc.block}
		_, err := e.c.PlaceOrder(context.Background(), e.order(venue.Buy, "NVDAx/USDC", "10"))
		if tc.ok {
			require.NoError(t, err, name)
			continue
		}
		assert.ErrorIs(t, err, venue.ErrUpstream, name)
		assert.Zero(t, e.f.quoteHits.Load(), name)
	}
}

// testSharesRawRounding checks shares become raw units by dividing by the multiplier and rounding down, refusing a size under one raw unit, and raw units become shares by multiplying and cutting to whole base units.
func testSharesRawRounding(t *testing.T) {
	for _, tc := range []struct {
		shares, mult, raw, back string
	}{
		{shares: "1", mult: "1", raw: "100000000", back: "1"},
		{shares: "1", mult: "1.00282", raw: "99718793", back: "0.99999999"},
		{shares: "2.5", mult: "1.0038", raw: "249053596", back: "2.49999999"},
		{shares: "10", mult: "10", raw: "100000000", back: "10"},
		{shares: "0.00000003", mult: "2", raw: "1", back: "0.00000002"},
	} {
		m, _ := new(big.Rat).SetString(tc.mult)
		raw, err := sharesToRaw(tc.shares, 8, m)
		require.NoError(t, err, tc)
		assert.Equal(t, tc.raw, raw, tc)
		assert.Equal(t, tc.back, rawToShares(raw, 8, m), tc)
	}
	_, err := sharesToRaw("0.00000001", 8, big.NewRat(3, 2))
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
	_, err = sharesToRaw("0.000000001", 8, big.NewRat(1, 1))
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// testCryptoNeverReadsMultipliers checks crypto quotes, orders, balances and markets never read a multiplier and keep raw-unit amounts.
func testCryptoNeverReadsMultipliers(t *testing.T, api string) {
	e := newTestEnv(t, api)
	ctx := context.Background()
	e.sol.scaledErr = errors.New("must not be called")
	q, err := e.c.Quote(ctx, e.order(venue.Sell, "SOL/USDC", "1.5"))
	require.NoError(t, err)
	assert.Equal(t, "1500000000", e.f.lastQuery["amount"])
	assert.Equal(t, "1.5", q.InAmount)
	_, err = e.c.PlaceOrder(ctx, e.order(venue.Buy, "SOL/USDC", "100"))
	require.NoError(t, err)
	e.sol.balances = map[string][]solana.TokenBalance{solana.TokenProgram: {{Mint: testSOL.Mint, Amount: "1500000000", Decimals: 9}}}
	st, err := e.c.AccountState(ctx, e.user)
	require.NoError(t, err)
	assert.Equal(t, []venue.Balance{{Asset: "SOL", Total: "1.5", Available: "1.5"}}, st.Balances)
	m, err := e.c.Market(ctx, "SOL/USDC")
	require.NoError(t, err)
	assert.Equal(t, "raw", m.Extra["units"])
	assert.Zero(t, e.sol.scaledCalls)
}

// TestStockMultipliers checks xStocks are sized, priced and shown in shares using the chain's effective multiplier, paused around a change and refused when the multiplier is unknown or disputed.
func TestStockMultipliers(t *testing.T) {
	t.Run("multiplier one and scaled", bothAPIs(testMultiplierOneAndScaled))
	t.Run("split ten for one", bothAPIs(testSplitTenForOne))
	t.Run("stale stored multiplier", testStaleStoredMultiplier)
	t.Run("pause window", bothAPIs(testPauseWindow))
	t.Run("unknown multiplier fails closed", bothAPIs(testUnknownMultiplierFailsClosed))
	t.Run("api and chain disagreement refused", bothAPIs(testAPIChainDisagreementRefused))
	t.Run("shares and raw rounding", testSharesRawRounding)
	t.Run("crypto never reads multipliers", bothAPIs(testCryptoNeverReadsMultipliers))
}

// wifMint is the static fallback WIF mint, whose fixed symbol must survive Jupiter calling it $WIF.
const wifMint = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"

// fakeCatalog is a stand-in for Jupiter's Tokens API and xStocks' public asset list.
type fakeCatalog struct {
	verified []map[string]any
	search   map[string]map[string]any
	xstocks  []map[string]any
	fail     atomic.Bool
	tagCalls atomic.Int32
	searched []string
}

// handler serves the verified tag, mint search and xStocks asset list, or 500s on every call while fail is set.
func (f *fakeCatalog) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/tokens/v2/tag", func(w http.ResponseWriter, r *http.Request) {
		f.tagCalls.Add(1)
		if f.fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.URL.Query().Get("query") != "verified" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeJSON(w, f.verified)
	})
	mux.HandleFunc("/tokens/v2/search", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		for _, m := range strings.Split(r.URL.Query().Get("query"), ",") {
			f.searched = append(f.searched, m)
			if tok, ok := f.search[m]; ok {
				out = append(out, tok)
			}
		}
		writeJSON(w, out)
	})
	mux.HandleFunc("/xstocks/public/assets", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("network") != "Solana" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]any{"nodes": f.xstocks, "page": map[string]any{"currentPage": 0, "hasNextPage": false}})
	})
	return mux
}

// jupTok builds a Tokens API token; a nil decimals is sent as null.
func jupTok(mint, symbol string, decimals any, liquidity, price float64, program string) map[string]any {
	return map[string]any{
		"id": mint, "name": symbol + " token", "symbol": symbol, "decimals": decimals, "tokenProgram": program,
		"usdPrice": price, "liquidity": liquidity, "isVerified": true,
		"firstPool": map[string]any{"id": "pool", "createdAt": "2024-05-01T10:00:00Z"},
		"stats24h":  map[string]any{"buyVolume": 1000.5, "sellVolume": 2000.25},
	}
}

// xStock builds an xStocks asset deployed on Solana at mint.
func xStock(symbol, mint string, halted bool) map[string]any {
	return map[string]any{
		"symbol": symbol, "name": symbol + " xStock", "isTradingHalted": halted,
		"deployments": []map[string]any{{"network": "Ethereum", "address": "0xabc"}, {"network": "Solana", "address": mint}},
	}
}

// newMint returns a fresh random mint address.
func newMint() string { return sgo.NewWallet().PublicKey().String() }

// catalogEnv holds a client with the live catalog on, wired to fake catalog sources and a fake Solana client.
type catalogEnv struct {
	c   *Client
	f   *fakeCatalog
	sol *fakeSol
}

// newCatalogEnv starts the fake catalog sources and returns a client that has not refreshed yet.
func newCatalogEnv(t *testing.T) catalogEnv {
	f := &fakeCatalog{search: map[string]map[string]any{}}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	cfg := defaults
	cfg.APIURL, cfg.APIFallbackURLs, cfg.XStocksURL = srv.URL, nil, srv.URL+"/xstocks"
	c, err := New(cfg, venue.HTTP{Base: srv.Client().Transport}, nil, nil, &fakeMids{}, zap.NewNop())
	require.NoError(t, err)
	s := &fakeSol{scaled: map[string]solana.ScaledUIAmount{}}
	c.sol = s
	c.now = func() time.Time { return testNow }
	return catalogEnv{c: c, f: f, sol: s}
}

// manyTokens returns n verified crypto tokens with distinct symbols and liquidity.
func manyTokens(n int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		out[i] = jupTok(newMint(), "TK"+strconv.Itoa(i), 6, float64(1000+i), 1, solana.TokenProgram)
	}
	return out
}

// testListWaitsForLiveCatalog checks a live client refuses the market list before its first fetch while single-token reads still use the static fallback, then lists the whole live catalog once it loads.
func testListWaitsForLiveCatalog(t *testing.T) {
	e := newCatalogEnv(t)
	_, err := e.c.Markets(context.Background())
	require.ErrorIs(t, err, venue.ErrMarketDataUnavailable)
	m, err := e.c.Market(context.Background(), "WIF/USDC")
	require.NoError(t, err)
	assert.Equal(t, venue.MarketActive, m.Status)
	assert.Nil(t, m.Volume24hUSD)
	assert.Nil(t, m.LiquidityUSD)
	assert.Nil(t, m.ListedAt)
	_, err = e.c.token("NVDAx/USDC")
	assert.NoError(t, err)

	e.f.verified = append(manyTokens(len(defaultCatalog)+10), jupTok(wifMint, "WIF", 6, 1e6, 2, solana.TokenProgram))
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	ms, err := e.c.Markets(context.Background())
	require.NoError(t, err)
	assert.Len(t, ms, len(defaultCatalog)+11)
}

// testVerifiedAndXStocksMerge checks the merge: verified crypto plus every xStock Jupiter knows, xStocks as stocks with xStocks' symbol, USDC and tokens with no decimals, price or liquidity left out, fallback symbols kept, Token-2022 mints with the Scaled UI Amount extension flagged and Jupiter's figures mapped.
func testVerifiedAndXStocksMerge(t *testing.T) {
	e := newCatalogEnv(t)
	bonk := newMint()
	scaledCrypto, plain2022 := newMint(), newMint()
	tsla, unverifiedStock, unknownStock := newMint(), newMint(), newMint()
	noDecimals, noLiquidity := newMint(), newMint()
	e.f.verified = []map[string]any{
		jupTok(wifMint, "$WIF", 6, 5e6, 2, solana.TokenProgram),
		jupTok(bonk, "BONKER", 5, 1e6, 0.1, solana.TokenProgram),
		jupTok(USDCMint, "USDC", 6, 9e9, 1, solana.TokenProgram),
		jupTok(noDecimals, "NODEC", nil, 1e6, 1, solana.TokenProgram),
		jupTok(noLiquidity, "DRY", 6, 0, 1, solana.TokenProgram),
		jupTok(scaledCrypto, "SCL", 6, 1e6, 1, solana.Token2022Program),
		jupTok(plain2022, "PLN", 6, 1e6, 1, solana.Token2022Program),
		jupTok(tsla, "TSLAX", 8, 2e6, 400, solana.Token2022Program),
	}
	e.f.search[unverifiedStock] = jupTok(unverifiedStock, "ABCx", 8, 5e5, 50, solana.Token2022Program)
	e.f.xstocks = []map[string]any{xStock("TSLAx", tsla, false), xStock("ABCx", unverifiedStock, true), xStock("ZZZx", unknownStock, false)}
	e.sol.scaled = map[string]solana.ScaledUIAmount{
		scaledCrypto: {Multiplier: "1", NewMultiplier: "1"}, tsla: {Multiplier: "1", NewMultiplier: "1"}, unverifiedStock: {Multiplier: "1", NewMultiplier: "1"},
	}
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	assert.ElementsMatch(t, []string{unverifiedStock, unknownStock}, e.f.searched)

	cat := e.c.cat.Load()
	symbols := make([]string, 0, len(cat.tokens))
	for _, tk := range cat.tokens {
		symbols = append(symbols, tk.Symbol)
	}
	assert.Equal(t, []string{"ABCx", "BONKER", "PLN", "SCL", "TSLAx", "WIF"}, symbols)
	assert.Equal(t, KindStock, cat.byMint[tsla].Kind)
	assert.Equal(t, KindStock, cat.byMint[unverifiedStock].Kind)
	assert.Equal(t, KindCrypto, cat.byMint[bonk].Kind)
	assert.True(t, cat.byMint[scaledCrypto].ScaledUI)
	assert.False(t, cat.byMint[plain2022].ScaledUI)
	assert.True(t, cat.byMint[scaledCrypto].scaled())
	assert.Equal(t, testNow, cat.fetched)

	m, err := e.c.Market(context.Background(), "ABCx/USDC")
	require.NoError(t, err)
	assert.Equal(t, "shares", m.Extra["units"])
	assert.Equal(t, "true", m.Extra["tradingHalted"])
	require.NotNil(t, m.Volume24hUSD)
	assert.Equal(t, "3000.75", *m.Volume24hUSD)
	require.NotNil(t, m.LiquidityUSD)
	assert.Equal(t, "500000", *m.LiquidityUSD)
	require.NotNil(t, m.ListedAt)
	assert.Equal(t, time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC), *m.ListedAt)
	m, err = e.c.Market(context.Background(), "SCL/USDC")
	require.NoError(t, err)
	assert.Equal(t, "shares", m.Extra["units"])
	assert.Equal(t, "1", m.Extra["multiplier"])
	_, err = e.c.Market(context.Background(), "$WIF/USDC")
	assert.ErrorIs(t, err, venue.ErrNotFound)
}

// testMissingFiguresAreNull checks Jupiter figures that are absent come back as null rather than zero.
func testMissingFiguresAreNull(t *testing.T) {
	e := newCatalogEnv(t)
	mint := newMint()
	tok := jupTok(mint, "BARE", 6, 1e6, 1, solana.TokenProgram)
	delete(tok, "stats24h")
	delete(tok, "firstPool")
	e.f.verified = []map[string]any{tok}
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	m, err := e.c.Market(context.Background(), "BARE/USDC")
	require.NoError(t, err)
	assert.Nil(t, m.Volume24hUSD)
	assert.Nil(t, m.ListedAt)
	assert.NotNil(t, m.LiquidityUSD)
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"volume24hUsd":null`)
	assert.Contains(t, string(raw), `"openInterestUsd":null`)
}

// jupTokens decodes fake Jupiter token listings into the client's token type.
func jupTokens(t *testing.T, ms ...map[string]any) []jupToken {
	out := make([]jupToken, 0, len(ms))
	for _, m := range ms {
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		var jt jupToken
		require.NoError(t, json.Unmarshal(raw, &jt))
		out = append(out, jt)
	}
	return out
}

// testDroppedTokensLoggedOnce checks a symbol clash or unusable symbol is logged when it first appears or changes, not on every refresh, and each refresh logs one summary with the counts.
func testDroppedTokensLoggedOnce(t *testing.T) {
	deep, shallow, deeper, bad := newMint(), newMint(), newMint(), newMint()
	core, logs := observer.New(zap.InfoLevel)
	log := zap.New(core)
	var l issueLog
	refresh := func(ms ...map[string]any) {
		tokens, _, _, issues := buildCatalog(jupTokens(t, ms...), nil, nil, log)
		l.report(log, issues, len(tokens))
	}
	messages := func() []string {
		var out []string
		for _, e := range logs.TakeAll() {
			out = append(out, e.Message)
		}
		return out
	}
	base := []map[string]any{
		jupTok(deep, "DOG", 6, 1e6, 1, solana.TokenProgram),
		jupTok(shallow, "DOG", 6, 1e3, 1, solana.TokenProgram),
		jupTok(bad, "BAD SYM", 6, 1e3, 1, solana.TokenProgram),
	}
	clash := "jupiter catalog: symbol clash, keeping the xstock or more liquid token"
	unusable := "jupiter catalog: unusable symbol, skipped"
	summary := "jupiter catalog refreshed"

	refresh(base...)
	got := logs.All()
	assert.ElementsMatch(t, []string{unusable, clash, summary}, messages())
	last := got[len(got)-1].ContextMap()
	assert.Equal(t, map[string]any{"tokens": int64(1), "symbolClashes": int64(1), "unusableSymbols": int64(1)}, last)

	refresh(base...)
	assert.Equal(t, []string{summary}, messages())

	refresh(append(base, jupTok(deeper, "DOG", 6, 1e9, 1, solana.TokenProgram))...)
	assert.Equal(t, []string{clash, clash, summary}, messages())

	refresh(base...)
	assert.Equal(t, []string{clash, summary}, messages())
}

// testSymbolCollision checks a clash keeps the xStock over a crypto token and the more liquid of two crypto tokens.
func testSymbolCollision(t *testing.T) {
	stockMint, cryptoMint := newMint(), newMint()
	deep, shallow := newMint(), newMint()
	verified := []jupToken{}
	for _, m := range []map[string]any{
		jupTok(cryptoMint, "AAPLx", 6, 9e9, 1, solana.TokenProgram),
		jupTok(stockMint, "AAPLX", 8, 1e3, 200, solana.Token2022Program),
		jupTok(shallow, "DOG", 6, 1e3, 1, solana.TokenProgram),
		jupTok(deep, "DOG", 6, 1e6, 1, solana.TokenProgram),
	} {
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		var jt jupToken
		require.NoError(t, json.Unmarshal(raw, &jt))
		verified = append(verified, jt)
	}
	stocks := []xStockAsset{{Symbol: "AAPLx", Deployments: []struct {
		Address string `json:"address"`
		Network string `json:"network"`
	}{{Address: stockMint, Network: "Solana"}}}}
	tokens, _, _, _ := buildCatalog(verified, nil, stocks, zap.NewNop())
	require.Len(t, tokens, 2)
	assert.Equal(t, "AAPLx", tokens[0].Symbol)
	assert.Equal(t, stockMint, tokens[0].Mint)
	assert.Equal(t, KindStock, tokens[0].Kind)
	assert.Equal(t, "DOG", tokens[1].Symbol)
	assert.Equal(t, deep, tokens[1].Mint)
}

// testRefreshFailureKeepsOldList checks a failed refresh keeps the last good list and its fetch time.
func testRefreshFailureKeepsOldList(t *testing.T) {
	e := newCatalogEnv(t)
	e.f.verified = manyTokens(10)
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	before := e.c.cat.Load()
	e.f.fail.Store(true)
	e.c.now = func() time.Time { return testNow.Add(time.Hour) }
	assert.ErrorIs(t, e.c.refreshCatalog(context.Background()), venue.ErrUpstream)
	assert.Same(t, before, e.c.cat.Load())
	_, err := e.c.token("TK3/USDC")
	assert.NoError(t, err)
}

// testShrinkGuard checks a refresh that drops more than 20% of the live list is refused and one dropping 20% is taken.
func testShrinkGuard(t *testing.T) {
	e := newCatalogEnv(t)
	all := manyTokens(10)
	e.f.verified = all
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	e.f.verified = all[:7]
	assert.ErrorIs(t, e.c.refreshCatalog(context.Background()), errCatalogShrink)
	assert.Len(t, e.c.cat.Load().tokens, 10)
	e.f.verified = all[:8]
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	assert.Len(t, e.c.cat.Load().tokens, 8)
}

// testMaxAgeFailsClosed checks that once the live list is older than JUPITER_CATALOG_MAX_AGE, quotes in tokens outside the static fallback are refused and their markets show closed, while fallback tokens still trade.
func testMaxAgeFailsClosed(t *testing.T) {
	e := newCatalogEnv(t)
	e.f.verified = append(manyTokens(3), jupTok(wifMint, "WIF", 6, 1e6, 2, solana.TokenProgram))
	require.NoError(t, e.c.refreshCatalog(context.Background()))
	e.c.now = func() time.Time { return testNow.Add(e.c.cfg.CatalogMaxAge - time.Minute) }
	_, err := e.c.token("TK1/USDC")
	require.NoError(t, err)

	e.c.now = func() time.Time { return testNow.Add(e.c.cfg.CatalogMaxAge + time.Minute) }
	_, err = e.c.Quote(context.Background(), venue.PlaceOrderRequest{Account: newMint(), Symbol: "TK1/USDC", Side: venue.Buy, Type: venue.MarketOrder, Size: "10"})
	assert.ErrorIs(t, err, venue.ErrUpstream)
	m, err := e.c.Market(context.Background(), "TK1/USDC")
	require.NoError(t, err)
	assert.Equal(t, venue.MarketClosed, m.Status)
	_, err = e.c.token("WIF/USDC")
	assert.NoError(t, err)
	m, err = e.c.Market(context.Background(), "WIF/USDC")
	require.NoError(t, err)
	assert.Equal(t, venue.MarketActive, m.Status)
}

// testCatalogOverrideStaysFixed checks JUPITER_TOKENS turns the live catalog off.
func testCatalogOverrideStaysFixed(t *testing.T) {
	e := newTestEnv(t, SwapAPIV2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.c.RunCatalog(ctx)
	assert.Len(t, e.c.cat.Load().tokens, 2)
	assert.True(t, e.c.cat.Load().fetched.IsZero())
}

// testFirstLoadRetriesSoon checks a failed first load is retried on a short backoff instead of the refresh interval, and once loaded the catalog waits the full interval.
func testFirstLoadRetriesSoon(t *testing.T) {
	e := newCatalogEnv(t)
	e.c.cfg.CatalogRefresh = time.Hour
	e.c.firstRetry, e.c.maxRetry = 5*time.Millisecond, 20*time.Millisecond
	e.f.verified = manyTokens(3)
	e.f.fail.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.c.RunCatalog(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	require.Eventually(t, func() bool { return e.f.tagCalls.Load() >= 3 }, 5*time.Second, time.Millisecond)
	_, err := e.c.Markets(context.Background())
	require.ErrorIs(t, err, venue.ErrMarketDataUnavailable)

	e.f.fail.Store(false)
	require.Eventually(t, func() bool { return !e.c.cat.Load().fetched.IsZero() }, 5*time.Second, time.Millisecond)
	ms, err := e.c.Markets(context.Background())
	require.NoError(t, err)
	assert.Len(t, ms, 3)
	calls := e.f.tagCalls.Load()
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, calls, e.f.tagCalls.Load(), "a loaded catalog waits the full refresh interval")
}

// TestLiveCatalog checks the live Jupiter catalog: the market list waiting for the first fetch, quick retries of a failed first fetch, the verified and xStocks merge, symbol clashes, failed and shrinking refreshes, the maximum age and the config override.
func TestLiveCatalog(t *testing.T) {
	t.Run("list waits for live catalog", testListWaitsForLiveCatalog)
	t.Run("first load retries soon", testFirstLoadRetriesSoon)
	t.Run("verified and xstocks merge", testVerifiedAndXStocksMerge)
	t.Run("missing figures are null", testMissingFiguresAreNull)
	t.Run("symbol collision", testSymbolCollision)
	t.Run("dropped tokens logged once", testDroppedTokensLoggedOnce)
	t.Run("refresh failure keeps old list", testRefreshFailureKeepsOldList)
	t.Run("shrink guard", testShrinkGuard)
	t.Run("max age fails closed", testMaxAgeFailsClosed)
	t.Run("config override stays fixed", testCatalogOverrideStaysFixed)
}

// TestSpendUSD checks a buy spends its size in USD and a sell of shares spends nothing.
func TestSpendUSD(t *testing.T) {
	c := &Client{}
	buy, err := c.SpendUSD(context.Background(), venue.PlaceOrderRequest{Side: venue.Buy, Size: "25"})
	require.NoError(t, err)
	require.Equal(t, "25", buy)
	sell, err := c.SpendUSD(context.Background(), venue.PlaceOrderRequest{Side: venue.Sell, Size: "40"})
	require.NoError(t, err)
	require.Equal(t, "0", sell)
}

// TestPriceBookAsksOnlyForNewMints checks a newly asked-about mint is fetched alone while fresh prices are reused, and the next refresh asks for every mint.
func TestPriceBookAsksOnlyForNewMints(t *testing.T) {
	var mu sync.Mutex
	var asked [][]string
	fetch := func(_ context.Context, mints []string) (map[string]price, error) {
		mu.Lock()
		asked = append(asked, mints)
		mu.Unlock()
		out := map[string]price{}
		for _, m := range mints {
			out[m] = price{USDPrice: venue.Num("1")}
		}
		return out, nil
	}
	ctx := context.Background()
	book := newPriceBook(time.Hour, fetch, nil)
	book.want("a", "b")
	_, err := book.Get(ctx)
	require.NoError(t, err)
	book.want("c")
	got, err := book.Get(ctx)
	require.NoError(t, err)
	assert.Len(t, got, 3)
	mu.Lock()
	assert.Equal(t, [][]string{{"a", "b"}, {"c"}}, asked)
	mu.Unlock()

	stale := newPriceBook(time.Nanosecond, fetch, nil)
	mu.Lock()
	asked = nil
	mu.Unlock()
	stale.want("a")
	_, err = stale.Get(ctx)
	require.NoError(t, err)
	time.Sleep(time.Millisecond)
	stale.want("b")
	got, err = stale.Get(ctx)
	require.NoError(t, err)
	assert.Contains(t, got, "a")
	mu.Lock()
	assert.Equal(t, []string{"a", "b"}, asked[1], "prices older than the ttl are fetched again, not reused")
	mu.Unlock()
}
