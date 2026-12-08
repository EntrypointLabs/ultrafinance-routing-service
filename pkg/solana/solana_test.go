package solana

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caarlos0/env/v11"
	sol "github.com/gagliardetto/solana-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are sample addresses and numbers shared by the tests, plus a code that makes the fake RPC drop the connection.
const (
	testOwner       = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	testMint        = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	testOther       = "So11111111111111111111111111111111111111112"
	testTable       = "AddressLookupTab1e1111111111111111111111111"
	testVenue       = "JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"
	testPayerFunds  = 1_000_000_000
	testLastValidBH = 100
	abortCode       = -1
)

// testBlockhash is the block hash the fake RPC hands out.
var testBlockhash = sol.Hash{7, 7, 7}.String()

// handler answers one fake RPC call, returning either a result or an error.
type handler func(params []json.RawMessage) (any, *rpcError)

// fakeRPC is a fake Solana RPC for tests that records every call it receives.
type fakeRPC struct {
	mu       sync.Mutex
	handlers map[string]handler
	calls    map[string]int
	params   map[string][][]json.RawMessage
}

// newFakeRPC starts a fake Solana RPC server and returns it along with its recorder.
func newFakeRPC(t *testing.T) (*fakeRPC, *httptest.Server) {
	t.Helper()
	f := &fakeRPC{
		handlers: map[string]handler{},
		calls:    map[string]int{},
		params:   map[string][][]json.RawMessage{},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.calls[req.Method]++
		f.params[req.Method] = append(f.params[req.Method], req.Params)
		h, ok := f.handlers[req.Method]
		f.mu.Unlock()
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if !ok {
			resp["error"] = rpcError{Code: -32601, Message: "method not found"}
		} else if result, rerr := h(req.Params); rerr != nil {
			if rerr.Code == abortCode {
				panic(http.ErrAbortHandler)
			}
			resp["error"] = rerr
		} else {
			resp["result"] = result
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

// on sets the handler for one RPC method.
func (f *fakeRPC) on(method string, h handler) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method] = h
}

// result makes one RPC method always return the given value.
func (f *fakeRPC) result(method string, v any) {
	f.on(method, func([]json.RawMessage) (any, *rpcError) { return v, nil })
}

// count returns how many times an RPC method was called.
func (f *fakeRPC) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// lastParams returns the parameters of the most recent call to an RPC method.
func (f *fakeRPC) lastParams(method string) []json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	all := f.params[method]
	if len(all) == 0 {
		return nil
	}
	return all[len(all)-1]
}

// allParams returns the parameters of every call to an RPC method, in order.
func (f *fakeRPC) allParams(method string) [][]json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]json.RawMessage(nil), f.params[method]...)
}

// stubSigner is a fake signer for tests that records what it signed and can tamper with the transaction.
type stubSigner struct {
	mu       sync.Mutex
	account  string
	got      []byte
	calls    int
	mutate   func(tx *sol.Transaction)
	onSigned func()
}

// SignTransaction records the request, optionally changes the transaction, and adds a fixed test signature.
func (s *stubSigner) SignTransaction(_ context.Context, account string, unsignedTx []byte) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.account = account
	s.got = append([]byte(nil), unsignedTx...)
	tx, err := sol.TransactionFromBytes(unsignedTx)
	if err != nil {
		return nil, err
	}
	if s.mutate != nil {
		s.mutate(tx)
	}
	tx.Signatures = make([]sol.Signature, tx.Message.Header.NumRequiredSignatures)
	tx.Signatures[0] = sol.MustSignatureFromBase58(testSig())
	if s.onSigned != nil {
		s.onSigned()
	}
	return tx.MarshalBinary()
}

// signCalls returns how many times the signer was asked to sign.
func (s *stubSigner) signCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// testSig returns the fixed signature the fake signer uses.
func testSig() string {
	var s sol.Signature
	for i := range s {
		s[i] = byte(i + 1)
	}
	return s.String()
}

// testConfig holds the default Solana settings used by the tests.
var testConfig = func() Config {
	cfg, err := env.ParseAsWithOptions[Config](env.Options{Environment: map[string]string{}})
	if err != nil {
		panic(err)
	}
	return cfg
}()

// newTestClient builds a client pointed at the fake RPC with short wait times.
func newTestClient(srv *httptest.Server, s *stubSigner) *Client {
	c := New(testConfig, srv.URL, srv.Client(), s)
	c.pollInterval = time.Millisecond
	c.rebroadcastInterval = 5 * time.Millisecond
	c.SetConfirmTimeout(2 * time.Second)
	return c
}

// withSlot wraps a value the way the RPC does, with a slot number alongside it.
func withSlot(v any) map[string]any {
	return map[string]any{"context": map[string]any{"slot": 1}, "value": v}
}

// statuses builds a transaction status reply holding one status.
func statuses(st any) map[string]any {
	return withSlot([]any{st})
}

// confirmedStatus builds a status reply saying the transaction is confirmed.
func confirmedStatus() map[string]any {
	return statuses(map[string]any{"slot": 1, "err": nil, "confirmationStatus": "confirmed"})
}

// rawAccount builds an account reply with the given owner, SOL balance and data.
func rawAccount(owner string, lamports uint64, data []byte) map[string]any {
	return map[string]any{
		"lamports":   lamports,
		"owner":      owner,
		"data":       []string{base64.StdEncoding.EncodeToString(data), "base64"},
		"executable": false,
		"rentEpoch":  0,
	}
}

// tokenAccount builds a token account reply owned by the test wallet and holding the given amount.
func tokenAccount(program string, amount uint64) map[string]any {
	return rawAccount(program, 2_039_280, tokenAccountBytes(amount))
}

// tokenAccountBytes builds the data of a token account owned by the test wallet with the given amount.
func tokenAccountBytes(amount uint64) []byte {
	data := make([]byte, tokenAccountSize)
	copy(data[tokenOwnerOffset:], sol.MustPublicKeyFromBase58(testOwner).Bytes())
	binary.LittleEndian.PutUint64(data[tokenAmountOffset:], amount)
	return data
}

// delegatedTokenAccount builds a token account of the test wallet that has handed spending rights to another wallet.
func delegatedTokenAccount(program string, amount uint64) map[string]any {
	data := tokenAccountBytes(amount)
	data[tokenDelegateOffset] = 1
	copy(data[tokenDelegateOffset+4:], sol.MustPublicKeyFromBase58(testOther).Bytes())
	binary.LittleEndian.PutUint64(data[tokenDelegatedOffset:], amount)
	return rawAccount(program, 2_039_280, data)
}

// reownedTokenAccount builds a token account that used to be the test wallet's but now belongs to another wallet.
func reownedTokenAccount(program string, amount uint64) map[string]any {
	data := tokenAccountBytes(amount)
	copy(data[tokenOwnerOffset:], sol.MustPublicKeyFromBase58(testOther).Bytes())
	return rawAccount(program, 2_039_280, data)
}

// mintAccount builds a token mint reply with the given number of decimals.
func mintAccount(program string, decimals uint8) map[string]any {
	data := make([]byte, 82)
	data[mintDecimalsOffset] = decimals
	return rawAccount(program, 1_461_600, data)
}

// systemAccount builds a plain wallet account reply with the given SOL balance.
func systemAccount(lamports uint64) map[string]any {
	return rawAccount(SystemProgram, lamports, nil)
}

// lookupTableAccount builds an address lookup table reply holding the given addresses.
func lookupTableAccount(addresses ...string) map[string]any {
	data := make([]byte, addresslookupMetaSize)
	binary.LittleEndian.PutUint32(data, 1)
	binary.LittleEndian.PutUint64(data[4:], ^uint64(0))
	for _, a := range addresses {
		data = append(data, sol.MustPublicKeyFromBase58(a).Bytes()...)
	}
	return rawAccount(sol.AddressLookupTableProgramID.String(), 1_000_000, data)
}

// addresslookupMetaSize is the size of the header at the start of a lookup table account.
const addresslookupMetaSize = 56

// accountsHandler answers account lookups from the given map, returning nothing for unknown addresses.
func accountsHandler(accounts map[string]any) handler {
	return func(params []json.RawMessage) (any, *rpcError) {
		var keys []string
		if err := json.Unmarshal(params[0], &keys); err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		out := make([]any, len(keys))
		for i, k := range keys {
			out[i] = accounts[k]
		}
		return withSlot(out), nil
	}
}

// simulateHandler answers dry-run calls with the given after-state accounts and optional error.
func simulateHandler(accounts map[string]any, simErr any) handler {
	return func(params []json.RawMessage) (any, *rpcError) {
		var opts struct {
			Accounts struct {
				Addresses []string `json:"addresses"`
			} `json:"accounts"`
		}
		if err := json.Unmarshal(params[1], &opts); err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		out := make([]any, len(opts.Accounts.Addresses))
		for i, k := range opts.Accounts.Addresses {
			out[i] = accounts[k]
		}
		return withSlot(map[string]any{"err": simErr, "logs": []string{}, "accounts": out, "unitsConsumed": 1000}), nil
	}
}

// basePolicy returns a simple policy that allows the token, compute and system programs and the test wallet.
func basePolicy() Policy {
	return Policy{
		AllowedPrograms:     []string{TokenProgram, Token2022Program, ComputeBudgetProgram, SystemProgram},
		AllowedSigners:      []string{testOwner},
		MaxComputeUnitPrice: 1_000,
	}
}

// happyChain sets up the fake RPC so a transaction goes through and confirms normally, for a wallet with no token accounts.
func happyChain(f *fakeRPC) {
	f.result("getLatestBlockhash", withSlot(map[string]any{"blockhash": testBlockhash, "lastValidBlockHeight": testLastValidBH}))
	f.result("sendTransaction", testSig())
	f.result("getSignatureStatuses", confirmedStatus())
	f.result("getBlockHeight", 50)
	f.on("getTokenAccountsByOwner", ownedAccountsHandler(nil))
	f.on("getMultipleAccounts", accountsHandler(map[string]any{testOwner: systemAccount(testPayerFunds)}))
	f.on("simulateTransaction", simulateHandler(map[string]any{testOwner: systemAccount(testPayerFunds - 5_000)}, nil))
}

// ownedAccountsHandler answers token account listings with the given addresses for each token program.
func ownedAccountsHandler(byProgram map[string][]string) handler {
	return func(params []json.RawMessage) (any, *rpcError) {
		var filter struct {
			ProgramID string `json:"programId"`
		}
		if err := json.Unmarshal(params[1], &filter); err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		out := []any{}
		for _, key := range byProgram[filter.ProgramID] {
			out = append(out, map[string]any{"pubkey": key, "account": map[string]any{}})
		}
		return withSlot(out), nil
	}
}

// tokenIx returns a sync native token instruction in a transaction signed by the test wallet.
func tokenIx() Instruction {
	return Instruction{
		ProgramID: TokenProgram,
		Accounts: []AccountMeta{
			{Pubkey: testOwner, IsSigner: true, IsWritable: true},
			{Pubkey: testMint, IsWritable: true},
		},
		Data: []byte{tokenSyncNative},
	}
}

// serializedTx builds an unsigned transaction from the given instructions and returns its bytes.
func serializedTx(t *testing.T, ixs ...sol.Instruction) []byte {
	t.Helper()
	tx, err := sol.NewTransaction(ixs, sol.MustHashFromBase58(testBlockhash), sol.TransactionPayer(sol.MustPublicKeyFromBase58(testOwner)))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// solTokenIx returns a sync native token instruction in the Solana library's form.
func solTokenIx() sol.Instruction {
	return sol.NewInstruction(sol.TokenProgramID, sol.AccountMetaSlice{
		sol.NewAccountMeta(sol.MustPublicKeyFromBase58(testOwner), true, true),
		sol.NewAccountMeta(sol.MustPublicKeyFromBase58(testMint), true, false),
	}, []byte{tokenSyncNative})
}

// testTokenBalancesToken2022 checks reading token balances and the request sent to the RPC.
func testTokenBalancesToken2022(t *testing.T) {
	f, srv := newFakeRPC(t)
	f.result("getTokenAccountsByOwner", withSlot([]any{map[string]any{
		"pubkey": "ATAaccount1111111111111111111111111111111111",
		"account": map[string]any{
			"owner": Token2022Program,
			"data": map[string]any{
				"program": "spl-token-2022",
				"parsed": map[string]any{
					"type": "account",
					"info": map[string]any{
						"mint":  testMint,
						"owner": testOwner,
						"tokenAmount": map[string]any{
							"amount":         "1234500",
							"decimals":       6,
							"uiAmount":       1.2345,
							"uiAmountString": "1.2345",
						},
					},
				},
			},
		},
	}}))
	got, err := newTestClient(srv, &stubSigner{}).TokenBalances(context.Background(), testOwner, Token2022Program)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, TokenBalance{
		Mint:     testMint,
		Account:  "ATAaccount1111111111111111111111111111111111",
		Amount:   "1234500",
		Decimals: 6,
		UIAmount: "1.2345",
	}, got[0])

	params := f.lastParams("getTokenAccountsByOwner")
	require.Len(t, params, 3)
	assert.JSONEq(t, `{"programId":"`+Token2022Program+`"}`, string(params[1]))
	assert.Contains(t, string(params[2]), `"jsonParsed"`)
}

// TestTokenBalancesCapsAccounts checks that the number of token accounts returned is capped.
func TestTokenBalancesCapsAccounts(t *testing.T) {
	f, srv := newFakeRPC(t)
	accounts := make([]any, testConfig.MaxTokenAccounts+5)
	for i := range accounts {
		accounts[i] = map[string]any{"pubkey": testMint, "account": map[string]any{}}
	}
	f.result("getTokenAccountsByOwner", withSlot(accounts))
	got, err := newTestClient(srv, &stubSigner{}).TokenBalances(context.Background(), testOwner, TokenProgram)
	require.NoError(t, err)
	assert.Len(t, got, testConfig.MaxTokenAccounts)
}

// testRPCErrorWrapsUpstream checks that RPC errors are reported as upstream errors without extra data.
func testRPCErrorWrapsUpstream(t *testing.T) {
	f, srv := newFakeRPC(t)
	f.on("getBlockHeight", func([]json.RawMessage) (any, *rpcError) {
		return nil, &rpcError{Code: -32000, Message: "boom", Data: json.RawMessage(`"secret-data"`)}
	})
	_, err := newTestClient(srv, &stubSigner{}).blockHeight(context.Background())
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Contains(t, err.Error(), "boom")
	assert.NotContains(t, err.Error(), "secret-data")
}

// testRPCErrorRedaction checks that network, status, bad and oversized replies never leak the RPC address or key.
func testRPCErrorRedaction(t *testing.T) {
	const secret = "api-key-s3cr3t"
	cases := map[string]func(t *testing.T) string{
		"transport": func(t *testing.T) string {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			return srv.URL
		},
		"status": func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "upstream body "+secret, http.StatusBadGateway)
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		},
		"malformed": func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("<html>" + secret))
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		},
		"oversized": func(t *testing.T) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"result":"` + strings.Repeat("a", testConfig.MaxResponseBytes) + `"}`))
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			base := setup(t)
			rpcURL := base + "/rpc?api-key=" + secret
			c := New(testConfig, rpcURL, nil, nil)
			_, err := c.blockHeight(context.Background())
			require.Error(t, err)
			assert.ErrorIs(t, err, venue.ErrUpstream)
			assert.NotContains(t, err.Error(), secret)
			assert.NotContains(t, err.Error(), "/rpc")
		})
	}
}

// testRPCErrorKeepsCancellation checks that a cancelled call still reports cancellation without leaking the address.
func testRPCErrorKeepsCancellation(t *testing.T) {
	_, srv := newFakeRPC(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := New(testConfig, srv.URL+"/rpc?api-key=SECRET", srv.Client(), &stubSigner{})
	_, err := c.blockHeight(ctx)
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, err.Error(), "SECRET")
	assert.NotContains(t, err.Error(), "/rpc")
}

// testFindATA checks token account addresses for both token programs and a bad wallet.
func testFindATA(t *testing.T) {
	classic, err := FindATA(testOwner, testMint, TokenProgram)
	require.NoError(t, err)
	t22, err := FindATA(testOwner, testMint, Token2022Program)
	require.NoError(t, err)
	assert.NotEqual(t, classic, t22)

	want, _, err := sol.FindAssociatedTokenAddress(sol.MustPublicKeyFromBase58(testOwner), sol.MustPublicKeyFromBase58(testMint))
	require.NoError(t, err)
	assert.Equal(t, want.String(), classic)

	_, err = FindATA("bad", testMint, TokenProgram)
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// testProgramConstants checks our program addresses match the Solana library's.
func testProgramConstants(t *testing.T) {
	assert.Equal(t, sol.SystemProgramID.String(), SystemProgram)
	assert.Equal(t, sol.ComputeBudget.String(), ComputeBudgetProgram)
	assert.Equal(t, sol.SPLAssociatedTokenAccountProgramID.String(), AssociatedTokenProgram)
	assert.Equal(t, sol.TokenProgramID.String(), TokenProgram)
	assert.Equal(t, sol.Token2022ProgramID.String(), Token2022Program)
}

// testSendInstructions checks the full flow of building, dry-running, signing and sending a transaction.
func testSendInstructions(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	s := &stubSigner{}
	got, err := newTestClient(srv, s).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
	assert.Equal(t, testOwner, s.account)

	tx, err := sol.TransactionFromBytes(s.got)
	require.NoError(t, err)
	assert.Equal(t, testOwner, tx.Message.AccountKeys[0].String())
	assert.Equal(t, testBlockhash, tx.Message.RecentBlockhash.String())
	require.Len(t, tx.Signatures, 1)
	assert.True(t, tx.Signatures[0].IsZero())

	sim := f.lastParams("simulateTransaction")
	require.Len(t, sim, 2)
	var simTx string
	require.NoError(t, json.Unmarshal(sim[0], &simTx))
	assert.Equal(t, base64.StdEncoding.EncodeToString(s.got), simTx)
	assert.JSONEq(t, `{"encoding":"base64","sigVerify":false,"replaceRecentBlockhash":false,"commitment":"confirmed","accounts":{"encoding":"base64","addresses":["`+testOwner+`"]}}`, string(sim[1]))

	sent := f.allParams("sendTransaction")[0]
	require.Len(t, sent, 2)
	var encoded string
	require.NoError(t, json.Unmarshal(sent[0], &encoded))
	signed, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	signedTx, err := sol.TransactionFromBytes(signed)
	require.NoError(t, err)
	assert.Equal(t, testSig(), signedTx.Signatures[0].String())
	assert.Contains(t, string(sent[1]), `"skipPreflight":false`)
}

// testSendInstructionsUnconfirmedReturnsSignature checks that a timeout still returns the signature as unconfirmed.
func testSendInstructionsUnconfirmedReturnsSignature(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(nil))
	c := newTestClient(srv, &stubSigner{})
	c.SetConfirmTimeout(50 * time.Millisecond)
	got, err := c.SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, venue.ErrUnconfirmed)
	assert.NotErrorIs(t, err, ErrExpired)
}

// testSendInstructionsStatusErrorsStayUnconfirmed checks that failing status lookups never count as expiry.
func testSendInstructionsStatusErrorsStayUnconfirmed(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.on("getSignatureStatuses", func([]json.RawMessage) (any, *rpcError) {
		return nil, &rpcError{Code: -32000, Message: "unavailable"}
	})
	f.result("getBlockHeight", testLastValidBH+10)
	c := newTestClient(srv, &stubSigner{})
	c.SetConfirmTimeout(50 * time.Millisecond)
	got, err := c.SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, venue.ErrUnconfirmed)
}

// testSendInstructionsSendNetworkErrorKeepsConfirming checks that a dropped send still goes on to confirm.
func testSendInstructionsSendNetworkErrorKeepsConfirming(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	var sends atomic.Int32
	f.on("sendTransaction", func([]json.RawMessage) (any, *rpcError) {
		if sends.Add(1) == 1 {
			return nil, &rpcError{Code: abortCode}
		}
		return testSig(), nil
	})
	got, err := newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
}

// testSendInstructionsSendNetworkErrorUnconfirmed checks that a dropped send that never lands is unconfirmed, not failed.
func testSendInstructionsSendNetworkErrorUnconfirmed(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.on("sendTransaction", func([]json.RawMessage) (any, *rpcError) { return nil, &rpcError{Code: abortCode} })
	f.result("getSignatureStatuses", statuses(nil))
	c := newTestClient(srv, &stubSigner{})
	c.SetConfirmTimeout(50 * time.Millisecond)
	got, err := c.SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, venue.ErrUnconfirmed)
	assert.NotErrorIs(t, err, ErrTxFailed)
}

// testSendInstructionsCallerCancelStillConfirms checks that we keep confirming after the caller gives up.
func testSendInstructionsCallerCancelStillConfirms(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &stubSigner{onSigned: cancel}
	got, err := newTestClient(srv, s).SendInstructions(ctx, testOwner, []Instruction{tokenIx()}, basePolicy())
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
	assert.Positive(t, f.count("getSignatureStatuses"))
}

// testSendInstructionsProvenExpiry checks that a transaction past its last valid block is reported as expired.
func testSendInstructionsProvenExpiry(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(nil))
	f.result("getBlockHeight", testLastValidBH+1)
	got, err := newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, ErrExpired)
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotErrorIs(t, err, venue.ErrRejected)
	assert.NotErrorIs(t, err, venue.ErrUnconfirmed)
	assert.Equal(t, 2, f.count("getSignatureStatuses"))
}

// testSendInstructionsHeightNotPassedIsNotExpired checks that reaching but not passing the last block is not expiry.
func testSendInstructionsHeightNotPassedIsNotExpired(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(nil))
	f.result("getBlockHeight", testLastValidBH)
	c := newTestClient(srv, &stubSigner{})
	c.SetConfirmTimeout(30 * time.Millisecond)
	_, err := c.SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	assert.ErrorIs(t, err, venue.ErrUnconfirmed)
	assert.NotErrorIs(t, err, ErrExpired)
}

// testSendInstructionsRecheckFindsLanded checks that a transaction found on the final recheck counts as landed.
func testSendInstructionsRecheckFindsLanded(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	var n atomic.Int32
	f.on("getSignatureStatuses", func([]json.RawMessage) (any, *rpcError) {
		if n.Add(1) == 1 {
			return statuses(nil), nil
		}
		return confirmedStatus(), nil
	})
	f.result("getBlockHeight", testLastValidBH+1)
	got, err := newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
	assert.Equal(t, 1, f.count("getBlockHeight"))
}

// testSendInstructionsTxFailed checks that a transaction that landed with an error is reported as failed.
func testSendInstructionsTxFailed(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(map[string]any{
		"slot": 1, "err": map[string]any{"InstructionError": []any{0, "Custom"}}, "confirmationStatus": "confirmed",
	}))
	got, err := newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, ErrTxFailed)
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.NotErrorIs(t, err, venue.ErrUpstream)
}

// testSendInstructionsRebroadcasts checks that the same transaction is resent while waiting, skipping pre-send checks.
func testSendInstructionsRebroadcasts(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	var n atomic.Int32
	f.on("getSignatureStatuses", func([]json.RawMessage) (any, *rpcError) {
		if n.Add(1) < 40 {
			return statuses(nil), nil
		}
		return confirmedStatus(), nil
	})
	c := newTestClient(srv, &stubSigner{})
	c.pollInterval = 2 * time.Millisecond
	c.rebroadcastInterval = time.Millisecond
	_, err := c.SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	require.NoError(t, err)

	sends := f.allParams("sendTransaction")
	require.Greater(t, len(sends), 1)
	assert.Contains(t, string(sends[0][1]), `"skipPreflight":false`)
	for _, p := range sends[1:] {
		assert.Equal(t, string(sends[0][0]), string(p[0]))
		assert.Contains(t, string(p[1]), `"skipPreflight":true`)
	}
}

// testSendPreflightFailureIsRejected checks that a node refusing the transaction before sending is reported as rejected.
func testSendPreflightFailureIsRejected(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.on("sendTransaction", func([]json.RawMessage) (any, *rpcError) {
		return nil, &rpcError{Code: -32002, Message: "Transaction simulation failed"}
	})
	got, err := newTestClient(srv, &stubSigner{}).SendSerialized(context.Background(), testOwner, serializedTx(t, solTokenIx()), basePolicy())
	assert.Empty(t, got)
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.Zero(t, f.count("getSignatureStatuses"))
}

// testSendSerialized checks that a ready-made transaction is signed and sent unchanged.
func testSendSerialized(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	raw := serializedTx(t, solTokenIx())
	s := &stubSigner{}
	got, err := newTestClient(srv, s).SendSerialized(context.Background(), testOwner, raw, basePolicy())
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
	assert.Equal(t, raw, s.got)
}

// testSendSerializedProvenExpiry checks that a ready-made transaction is expired once the finalized height passes the venue's last valid block.
func testSendSerializedProvenExpiry(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(nil))
	f.result("getBlockHeight", testLastValidBH+1)
	policy := basePolicy()
	policy.LastValidBlockHeight = testLastValidBH
	got, err := newTestClient(srv, &stubSigner{}).SendSerialized(context.Background(), testOwner, serializedTx(t, solTokenIx()), policy)
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, ErrExpired)
	assert.JSONEq(t, `{"commitment":"finalized"}`, string(f.lastParams("getBlockHeight")[0]))
	assert.Equal(t, 2, f.count("getSignatureStatuses"))
}

// testSendSerializedLowVenueHeightIsNotExpiry checks a venue naming too low a last valid block cannot make a live transaction look expired.
func testSendSerializedLowVenueHeightIsNotExpiry(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(nil))
	f.result("getBlockHeight", testLastValidBH-1)
	policy := basePolicy()
	policy.LastValidBlockHeight = 1
	c := newTestClient(srv, &stubSigner{})
	c.SetConfirmTimeout(30 * time.Millisecond)
	got, err := c.SendSerialized(context.Background(), testOwner, serializedTx(t, solTokenIx()), policy)
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, venue.ErrUnconfirmed)
	assert.NotErrorIs(t, err, ErrExpired)
}

// testSendSerializedAmbiguousExpiryIsUnconfirmed checks that a sent transaction with no known last valid block stays
// unconfirmed, which the API reports as pending (202), even when the chain is far past it.
func testSendSerializedAmbiguousExpiryIsUnconfirmed(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.result("getSignatureStatuses", statuses(nil))
	f.result("getBlockHeight", 1_000_000_000)
	c := newTestClient(srv, &stubSigner{})
	c.SetConfirmTimeout(30 * time.Millisecond)
	got, err := c.SendSerialized(context.Background(), testOwner, serializedTx(t, solTokenIx()), basePolicy())
	assert.Equal(t, testSig(), got)
	assert.ErrorIs(t, err, venue.ErrUnconfirmed)
	assert.NotErrorIs(t, err, ErrExpired)
	assert.Zero(t, f.count("getBlockHeight"))
	res, err := SwapOutcome(venue.OrderResult{}, got, err)
	require.NoError(t, err)
	assert.Equal(t, venue.StatusPending, res.Status)
}

// testSendSerializedV0LookupTables checks transactions built with lookup tables, refusing a bad table address, and sends them both when the table is found and when it is missing.
func testSendSerializedV0LookupTables(t *testing.T) {
	tables := map[string][]string{testTable: {testMint}}
	tx, raw, err := UnsignedTransaction(testOwner, []Instruction{tokenIx()}, sol.MustHashFromBase58(testBlockhash), tables)
	require.NoError(t, err)
	require.True(t, tx.Message.IsVersioned())
	require.Len(t, tx.Message.AddressTableLookups, 1)
	_, _, err = UnsignedTransaction(testOwner, []Instruction{tokenIx()}, sol.Hash{}, map[string][]string{"nope": nil})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)

	t.Run("resolved", func(t *testing.T) {
		f, srv := newFakeRPC(t)
		happyChain(f)
		f.on("getMultipleAccounts", accountsHandler(map[string]any{
			testOwner: systemAccount(testPayerFunds),
			testTable: lookupTableAccount(testMint),
		}))
		got, err := newTestClient(srv, &stubSigner{}).SendSerialized(context.Background(), testOwner, raw, basePolicy())
		require.NoError(t, err)
		assert.Equal(t, testSig(), got)
	})

	t.Run("missing table", func(t *testing.T) {
		f, srv := newFakeRPC(t)
		happyChain(f)
		s := &stubSigner{}
		_, err := newTestClient(srv, s).SendSerialized(context.Background(), testOwner, raw, basePolicy())
		assert.ErrorIs(t, err, venue.ErrRejected)
		assert.Contains(t, err.Error(), "lookup table")
		assert.Zero(t, s.signCalls())
	})
}

// testSignerAlteringMessageIsNotSent checks that a transaction changed by the signer is never sent.
func testSignerAlteringMessageIsNotSent(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	s := &stubSigner{mutate: func(tx *sol.Transaction) { tx.Message.RecentBlockhash = sol.Hash{9} }}
	_, err := newTestClient(srv, s).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy())
	require.Error(t, err)
	assert.Zero(t, f.count("sendTransaction"))
}

// computeUnitPriceIx builds an instruction that sets the fee price per compute unit.
func computeUnitPriceIx(price uint64) Instruction {
	data := make([]byte, 9)
	data[0] = 3
	binary.LittleEndian.PutUint64(data[1:], price)
	return Instruction{ProgramID: ComputeBudgetProgram, Data: data}
}

// systemIx builds a system program instruction of the given kind signed by the test wallet.
func systemIx(kind uint32) Instruction {
	data := make([]byte, 12)
	binary.LittleEndian.PutUint32(data, kind)
	return Instruction{ProgramID: SystemProgram, Accounts: []AccountMeta{
		{Pubkey: testOwner, IsSigner: true, IsWritable: true},
		{Pubkey: testOther, IsWritable: true},
	}, Data: data}
}

// tokenAuthorityIx builds a token instruction of the given kind with the test wallet as the approving account.
func tokenAuthorityIx(program string, kind byte, authorityIndex int) Instruction {
	accounts := make([]AccountMeta, authorityIndex+1)
	for i := range accounts {
		accounts[i] = AccountMeta{Pubkey: testMint, IsWritable: true}
	}
	accounts[0] = AccountMeta{Pubkey: testOther, IsWritable: true}
	accounts[authorityIndex] = AccountMeta{Pubkey: testOwner, IsSigner: true}
	return Instruction{ProgramID: program, Accounts: accounts, Data: []byte{kind, 0, 0, 0, 0, 0, 0, 0, 0, 6}}
}

// testPolicyRejections checks that each unsafe transaction is refused before it is signed or sent.
func testPolicyRejections(t *testing.T) {
	cases := []struct {
		name   string
		ixs    []Instruction
		policy func(p *Policy)
		reason string
	}{
		{name: "no programs allowed", ixs: []Instruction{tokenIx()}, policy: func(p *Policy) { p.AllowedPrograms = nil }, reason: "allows no programs"},
		{name: "program not allowed", ixs: []Instruction{tokenIx()}, policy: func(p *Policy) { p.AllowedPrograms = []string{SystemProgram} }, reason: "is not allowed"},
		{name: "fee payer not allowed", ixs: []Instruction{tokenIx()}, policy: func(p *Policy) { p.AllowedSigners = []string{testOther} }, reason: "fee payer"},
		{name: "extra signer not allowed", ixs: []Instruction{{ProgramID: TokenProgram, Accounts: []AccountMeta{{Pubkey: testOther, IsSigner: true}}, Data: []byte{tokenSyncNative}}}, reason: "signer " + testOther},
		{name: "compute unit price too high", ixs: []Instruction{computeUnitPriceIx(1_001), tokenIx()}, reason: "compute unit price"},
		{name: "system transfer", ixs: []Instruction{systemIx(2)}, reason: "system transfer"},
		{name: "system assign", ixs: []Instruction{systemIx(1)}, reason: "system transfer"},
		{name: "system transfer with seed", ixs: []Instruction{systemIx(11)}, reason: "system transfer"},
		{name: "system advance nonce", ixs: []Instruction{systemIx(4)}, reason: "nonce"},
		{name: "system withdraw nonce", ixs: []Instruction{systemIx(5)}, reason: "nonce"},
		{name: "token transfer", ixs: []Instruction{tokenAuthorityIx(TokenProgram, 3, 2)}, reason: "only sync native"},
		{name: "token approve", ixs: []Instruction{tokenAuthorityIx(TokenProgram, 4, 2)}, reason: "only sync native"},
		{name: "token set authority", ixs: []Instruction{tokenAuthorityIx(TokenProgram, 6, 1)}, reason: "only sync native"},
		{name: "token burn", ixs: []Instruction{tokenAuthorityIx(TokenProgram, 8, 2)}, reason: "only sync native"},
		{name: "token close account", ixs: []Instruction{tokenAuthorityIx(TokenProgram, 9, 2)}, reason: "only sync native"},
		{name: "token-2022 transfer checked", ixs: []Instruction{tokenAuthorityIx(Token2022Program, 12, 3)}, reason: "only sync native"},
		{name: "token-2022 burn checked", ixs: []Instruction{tokenAuthorityIx(Token2022Program, 15, 2)}, reason: "only sync native"},
		{name: "token-2022 transfer checked with fee", ixs: []Instruction{tokenAuthorityIx(Token2022Program, 26, 3)}, reason: "only sync native"},
		{name: "token transfer by a non-signer", ixs: []Instruction{tokenAuthorityIx(TokenProgram, 3, 1)}, reason: "only sync native"},
		{name: "empty token instruction", ixs: []Instruction{{ProgramID: TokenProgram, Accounts: []AccountMeta{{Pubkey: testOwner, IsSigner: true}}}}, reason: "only sync native"},
		{name: "associated token recover nested", ixs: []Instruction{{ProgramID: AssociatedTokenProgram, Accounts: []AccountMeta{{Pubkey: testOwner, IsSigner: true, IsWritable: true}}, Data: []byte{2}}}, policy: allowATA, reason: "only associated token account creation"},
		{name: "required account missing", ixs: []Instruction{tokenIx()}, policy: func(p *Policy) { p.RequiredWritable = []string{testOther} }, reason: "not written"},
		{name: "required account read only", ixs: []Instruction{{ProgramID: TokenProgram, Accounts: []AccountMeta{{Pubkey: testOwner, IsSigner: true, IsWritable: true}, {Pubkey: testOther}}, Data: []byte{tokenSyncNative}}}, policy: func(p *Policy) { p.RequiredWritable = []string{testOther} }, reason: "not written"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeRPC(t)
			happyChain(f)
			policy := basePolicy()
			if tc.policy != nil {
				tc.policy(&policy)
			}
			s := &stubSigner{}
			got, err := newTestClient(srv, s).SendInstructions(context.Background(), testOwner, tc.ixs, policy)
			assert.Empty(t, got)
			assert.ErrorIs(t, err, venue.ErrRejected)
			assert.Contains(t, err.Error(), tc.reason)
			assert.Zero(t, s.signCalls())
			assert.Zero(t, f.count("simulateTransaction"))
			assert.Zero(t, f.count("sendTransaction"))
		})
	}
}

// allowATA adds the associated token program to a test policy.
func allowATA(p *Policy) {
	p.AllowedPrograms = append(p.AllowedPrograms, AssociatedTokenProgram)
}

// ataIx builds an associated token instruction of the given kind paid for by the test wallet.
func ataIx(data ...byte) Instruction {
	return Instruction{ProgramID: AssociatedTokenProgram, Accounts: []AccountMeta{
		{Pubkey: testOwner, IsSigner: true, IsWritable: true},
		{Pubkey: testOther, IsWritable: true},
	}, Data: data}
}

// testPolicyAllowsCheapComputePriceAccountCreationAndSyncNative checks that a capped fee, account creation and sync native writing the required account are allowed.
func testPolicyAllowsCheapComputePriceAccountCreationAndSyncNative(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	policy := basePolicy()
	allowATA(&policy)
	policy.RequiredWritable = []string{testMint}
	_, err := newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner,
		[]Instruction{computeUnitPriceIx(1_000), ataIx(), ataIx(ataCreate), ataIx(ataCreateIdempotent), tokenIx()}, policy)
	require.NoError(t, err)
}

// testPolicySigningAccountMustBeRequiredSigner checks that we refuse to sign for an account the transaction does not need.
func testPolicySigningAccountMustBeRequiredSigner(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	policy := basePolicy()
	policy.AllowedSigners = append(policy.AllowedSigners, testOther)
	s := &stubSigner{}
	_, err := newTestClient(srv, s).SendSerialized(context.Background(), testOther, serializedTx(t, solTokenIx()), policy)
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.Contains(t, err.Error(), "not a required signer")
	assert.Zero(t, s.signCalls())
}

// testPolicySimulation checks the balance and SOL spend rules, in raw base units, against dry-run results.
func testPolicySimulation(t *testing.T) {
	ata, err := FindATA(testOwner, testMint, TokenProgram)
	require.NoError(t, err)
	cases := []struct {
		name     string
		pre      uint64
		post     uint64
		spent    uint64
		maxSpend uint64
		minDelta string
		maxDecr  string
		simErr   any
		reason   string
	}{
		{name: "decrease within max", pre: 5_000_000, post: 3_000_000, maxDecr: "2000000"},
		{name: "decrease above max", pre: 5_000_000, post: 2_999_999, maxDecr: "2000000", reason: "decreases by 2000001 base units, max 2000000"},
		{name: "min delta and max decrease", pre: 0, post: 2_000_000, minDelta: "1500000", maxDecr: "0"},
		{name: "no bound", pre: 0, post: 2_000_000, reason: "neither min delta nor max decrease"},
		{name: "meets min delta", pre: 100, post: 1_500_100, spent: 5_000, maxSpend: 5_000, minDelta: "1500000"},
		{name: "below min delta", pre: 100, post: 1_500_099, spent: 5_000, minDelta: "1500000", reason: "want at least 1500000"},
		{name: "spends too much sol", pre: 0, post: 2_000_000, spent: 5_001, maxSpend: 5_000, minDelta: "1500000", reason: "fee payer spends 5001"},
		{name: "simulation error", pre: 0, post: 2_000_000, minDelta: "1500000", simErr: map[string]any{"InstructionError": []any{0, "Custom"}}, reason: "simulation failed"},
		{name: "decimal amount is not raw units", pre: 0, post: 2_000_000, minDelta: "1.5", reason: "invalid base unit amount"},
		{name: "raw units ignore mint decimals", pre: 0, post: 2, minDelta: "2"},
		{name: "invalid min delta", pre: 0, post: 2_000_000, minDelta: "1e9", reason: "invalid base unit amount"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeRPC(t)
			happyChain(f)
			f.on("getMultipleAccounts", accountsHandler(map[string]any{
				testOwner: systemAccount(testPayerFunds),
				testMint:  mintAccount(TokenProgram, 6),
				ata:       tokenAccount(TokenProgram, tc.pre),
			}))
			f.on("simulateTransaction", simulateHandler(map[string]any{
				testOwner: systemAccount(testPayerFunds - tc.spent),
				ata:       tokenAccount(TokenProgram, tc.post),
			}, tc.simErr))
			policy := basePolicy()
			policy.Expect = []BalanceChange{{Owner: testOwner, Mint: testMint, MinDelta: tc.minDelta, MaxDecrease: tc.maxDecr}}
			policy.MaxSOLSpend = tc.maxSpend
			s := &stubSigner{}
			got, err := newTestClient(srv, s).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, policy)
			if tc.reason == "" {
				require.NoError(t, err)
				assert.Equal(t, testSig(), got)
				var opts struct {
					Accounts struct {
						Addresses []string `json:"addresses"`
					} `json:"accounts"`
				}
				require.NoError(t, json.Unmarshal(f.lastParams("simulateTransaction")[1], &opts))
				assert.Equal(t, []string{ata, testOwner}, opts.Accounts.Addresses)
				return
			}
			assert.Empty(t, got)
			assert.ErrorIs(t, err, venue.ErrRejected)
			assert.Contains(t, err.Error(), tc.reason)
			assert.Zero(t, s.signCalls())
			assert.Zero(t, f.count("sendTransaction"))
		})
	}
}

// testPolicySignerTokenAccounts checks that a swap may only move the expected token accounts of the signer, and that
// draining, burning, closing or handing over any of them is refused while the honest swap passes.
func testPolicySignerTokenAccounts(t *testing.T) {
	ata := func(mint, program string) string {
		key, err := FindATA(testOwner, mint, program)
		require.NoError(t, err)
		return key
	}
	inATA, outATA := ata(testMint, TokenProgram), ata(testOther, Token2022Program)
	extra, readOnly := ata(testTable, Token2022Program), ata(testTable, TokenProgram)
	ix := Instruction{ProgramID: testVenue, Accounts: []AccountMeta{
		{Pubkey: testOwner, IsSigner: true, IsWritable: true},
		{Pubkey: inATA, IsWritable: true},
		{Pubkey: outATA, IsWritable: true},
		{Pubkey: extra, IsWritable: true},
		{Pubkey: readOnly},
	}, Data: []byte{9}}
	cases := []struct {
		name   string
		pre    map[string]any
		post   map[string]any
		reason string
	}{
		{name: "honest swap"},
		{name: "second route leg drains another token account", post: map[string]any{extra: tokenAccount(Token2022Program, 6_000)}, reason: "token account " + extra + " of the signer decreases by 1000"},
		{name: "extra transfer checked with fee", post: map[string]any{extra: tokenAccount(Token2022Program, 0)}, reason: "decreases by 7000"},
		{name: "burn", post: map[string]any{extra: tokenAccount(Token2022Program, 6_999)}, reason: "decreases by 1"},
		{name: "close", post: map[string]any{extra: nil}, reason: "token account " + extra + " of the signer is closed"},
		{name: "delegate change", post: map[string]any{extra: delegatedTokenAccount(Token2022Program, 7_000)}, reason: "changes owner, delegate or close authority"},
		{name: "delegate on expected account", post: map[string]any{inATA: delegatedTokenAccount(TokenProgram, 4_000)}, reason: "changes owner, delegate or close authority"},
		{name: "owner change", post: map[string]any{extra: reownedTokenAccount(Token2022Program, 7_000)}, reason: "changes owner, delegate or close authority"},
		{name: "new account with delegate", pre: map[string]any{outATA: nil}, post: map[string]any{outATA: delegatedTokenAccount(Token2022Program, 150)}, reason: "new token account"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pre := map[string]any{
				testOwner: systemAccount(testPayerFunds),
				testMint:  mintAccount(TokenProgram, 6),
				testOther: mintAccount(Token2022Program, 9),
				inATA:     tokenAccount(TokenProgram, 5_000),
				outATA:    tokenAccount(Token2022Program, 0),
				extra:     tokenAccount(Token2022Program, 7_000),
				readOnly:  tokenAccount(TokenProgram, 1),
			}
			post := map[string]any{
				testOwner: systemAccount(testPayerFunds - 5_000),
				inATA:     tokenAccount(TokenProgram, 4_000),
				outATA:    tokenAccount(Token2022Program, 150),
				extra:     tokenAccount(Token2022Program, 7_000),
			}
			for k, v := range tc.pre {
				pre[k] = v
			}
			for k, v := range tc.post {
				post[k] = v
			}
			f, srv := newFakeRPC(t)
			happyChain(f)
			f.on("getTokenAccountsByOwner", ownedAccountsHandler(map[string][]string{
				TokenProgram:     {inATA, readOnly},
				Token2022Program: {outATA, extra},
			}))
			f.on("getMultipleAccounts", accountsHandler(pre))
			f.on("simulateTransaction", simulateHandler(post, nil))
			policy := basePolicy()
			policy.AllowedPrograms = append(policy.AllowedPrograms, testVenue)
			policy.Expect = []BalanceChange{
				{Owner: testOwner, Mint: testOther, MinDelta: "100"},
				{Owner: testOwner, Mint: testMint, MaxDecrease: "1000"},
			}
			s := &stubSigner{}
			got, err := newTestClient(srv, s).SendInstructions(context.Background(), testOwner, []Instruction{ix}, policy)
			if tc.reason == "" {
				require.NoError(t, err)
				assert.Equal(t, testSig(), got)
				var opts struct {
					Accounts struct {
						Addresses []string `json:"addresses"`
					} `json:"accounts"`
				}
				require.NoError(t, json.Unmarshal(f.lastParams("simulateTransaction")[1], &opts))
				assert.Equal(t, []string{outATA, inATA, extra, testOwner}, opts.Accounts.Addresses)
				return
			}
			assert.Empty(t, got)
			assert.ErrorIs(t, err, venue.ErrRejected)
			assert.Contains(t, err.Error(), tc.reason)
			assert.Zero(t, s.signCalls())
			assert.Zero(t, f.count("sendTransaction"))
		})
	}
}

// testPolicySimulationMissingAccountCountsAsZero checks that a token account that does not exist yet counts as a zero balance.
func testPolicySimulationMissingAccountCountsAsZero(t *testing.T) {
	ata, err := FindATA(testOwner, testMint, Token2022Program)
	require.NoError(t, err)
	f, srv := newFakeRPC(t)
	happyChain(f)
	f.on("getMultipleAccounts", accountsHandler(map[string]any{
		testOwner: systemAccount(testPayerFunds),
		testMint:  mintAccount(Token2022Program, 0),
	}))
	f.on("simulateTransaction", simulateHandler(map[string]any{
		testOwner: systemAccount(testPayerFunds),
		ata:       tokenAccount(Token2022Program, 3),
	}, nil))
	policy := basePolicy()
	policy.Expect = []BalanceChange{{Owner: testOwner, Mint: testMint, MinDelta: "3"}}
	_, err = newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, policy)
	require.NoError(t, err)
}

// testPolicyUnknownMintRejected checks that a balance rule for an unknown token is refused.
func testPolicyUnknownMintRejected(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	policy := basePolicy()
	policy.Expect = []BalanceChange{{Owner: testOwner, Mint: testMint, MinDelta: "1"}}
	_, err := newTestClient(srv, &stubSigner{}).SendInstructions(context.Background(), testOwner, []Instruction{tokenIx()}, policy)
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.True(t, errors.Is(err, venue.ErrRejected), fmt.Sprint(err))
	assert.Contains(t, err.Error(), "not a token mint")
}

// testAccountData checks reading an existing account, a missing account and a bad address.
func testAccountData(t *testing.T) {
	f, srv := newFakeRPC(t)
	f.on("getAccountInfo", func(params []json.RawMessage) (any, *rpcError) {
		var key string
		if err := json.Unmarshal(params[0], &key); err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		if key == testMint {
			return withSlot(mintAccount(Token2022Program, 6)), nil
		}
		return withSlot(nil), nil
	})
	c := newTestClient(srv, &stubSigner{})

	data, owner, err := c.AccountData(context.Background(), testMint)
	require.NoError(t, err)
	assert.Equal(t, Token2022Program, owner)
	require.Len(t, data, 82)
	assert.Equal(t, byte(6), data[mintDecimalsOffset])
	assert.JSONEq(t, `{"encoding":"base64","commitment":"confirmed"}`, string(f.lastParams("getAccountInfo")[1]))

	data, owner, err = c.AccountData(context.Background(), testOther)
	require.NoError(t, err)
	assert.Nil(t, data)
	assert.Empty(t, owner)

	_, _, err = c.AccountData(context.Background(), "bad")
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// testScaledUIAmounts checks reading Token-2022 scaled UI amount settings with jsonParsed, skipping missing accounts,
// classic mints and mints without the extension, and refusing a malformed setting.
func testScaledUIAmounts(t *testing.T) {
	f, srv := newFakeRPC(t)
	mint := func(owner string, exts ...any) map[string]any {
		return map[string]any{"owner": owner, "lamports": 1, "data": map[string]any{
			"program": "spl-token-2022", "parsed": map[string]any{"type": "mint", "info": map[string]any{"decimals": 8, "extensions": exts}},
		}}
	}
	scaled := map[string]any{"extension": "scaledUiAmountConfig", "state": map[string]any{
		"authority": testOwner, "multiplier": "1.00282", "newMultiplier": "1.0038", "newMultiplierEffectiveTimestamp": 1765000000,
	}}
	other := map[string]any{"extension": "metadataPointer", "state": map[string]any{"metadataAddress": testMint}}
	f.result("getMultipleAccounts", withSlot([]any{mint(Token2022Program, other, scaled), nil, mint(Token2022Program, other), mint(TokenProgram, scaled)}))
	c := newTestClient(srv, &stubSigner{})
	got, err := c.ScaledUIAmounts(context.Background(), []string{testMint, testOther, testTable, testVenue})
	require.NoError(t, err)
	assert.Equal(t, map[string]ScaledUIAmount{testMint: {Multiplier: "1.00282", NewMultiplier: "1.0038", NewMultiplierEffectiveTimestamp: 1765000000}}, got)
	params := f.lastParams("getMultipleAccounts")
	assert.JSONEq(t, `["`+testMint+`","`+testOther+`","`+testTable+`","`+testVenue+`"]`, string(params[0]))
	assert.JSONEq(t, `{"encoding":"jsonParsed","commitment":"confirmed"}`, string(params[1]))

	f.result("getMultipleAccounts", withSlot([]any{mint(Token2022Program)}))
	_, err = c.ScaledUIAmounts(context.Background(), []string{testMint, testOther})
	assert.ErrorIs(t, err, venue.ErrUpstream)
	bad := map[string]any{"extension": "scaledUiAmountConfig", "state": map[string]any{"newMultiplierEffectiveTimestamp": "soon"}}
	f.result("getMultipleAccounts", withSlot([]any{mint(Token2022Program, bad)}))
	_, err = c.ScaledUIAmounts(context.Background(), []string{testMint})
	assert.ErrorIs(t, err, venue.ErrUpstream)
	_, err = c.ScaledUIAmounts(context.Background(), []string{"bad"})
	assert.ErrorIs(t, err, venue.ErrInvalidOrder)
}

// testAccountDataRedactsURL checks that account read errors never leak the RPC address or key.
func testAccountDataRedactsURL(t *testing.T) {
	const secret = "api-key-s3cr3t"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, secret, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	_, _, err := New(testConfig, srv.URL+"/?api-key="+secret, nil, nil).AccountData(context.Background(), testMint)
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.NotContains(t, err.Error(), secret)
	assert.NotContains(t, err.Error(), srv.URL)
}

// testReadsFailOverAndSendsDoNot checks that reads move to the backup RPC but sends never do.
func testReadsFailOverAndSendsDoNot(t *testing.T) {
	var primaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(primary.Close)
	f, fallback := newFakeRPC(t)
	happyChain(f)
	base, hc, err := venue.HTTP{Cooldown: time.Nanosecond}.Client("solana", primary.URL, []string{fallback.URL})
	require.NoError(t, err)
	c := New(testConfig, base, hc, &stubSigner{})

	_, err = c.blockHeight(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, f.count("getBlockHeight"))
	assert.Equal(t, int32(1), primaryHits.Load())

	err = c.sendRaw(context.Background(), []byte{1}, true)
	assert.ErrorIs(t, err, venue.ErrUpstream)
	assert.Equal(t, int32(2), primaryHits.Load())
	assert.Zero(t, f.count("sendTransaction"))
}

// TestEndToEnd reads balances and accounts, then builds, checks, signs, sends and confirms transactions.
func TestEndToEnd(t *testing.T) {
	t.Run("read token balances", testTokenBalancesToken2022)
	t.Run("read account data", testAccountData)
	t.Run("read scaled ui amounts", testScaledUIAmounts)
	t.Run("build simulate sign send and confirm", testSendInstructions)
	t.Run("send serialized unchanged", testSendSerialized)
	t.Run("send serialized with lookup tables", testSendSerializedV0LookupTables)
	t.Run("simulate units", testSimulateUnits)
}

// testSimulateUnits checks a dry run for compute units skips signature checks, uses a fresh blockhash, returns the units used and refuses a failing transaction.
func testSimulateUnits(t *testing.T) {
	f, srv := newFakeRPC(t)
	f.on("simulateTransaction", simulateHandler(nil, nil))
	c := newTestClient(srv, &stubSigner{})
	units, err := c.SimulateUnits(context.Background(), serializedTx(t, solTokenIx()))
	require.NoError(t, err)
	assert.Equal(t, uint64(1000), units)
	params := f.lastParams("simulateTransaction")
	require.Len(t, params, 2)
	assert.Contains(t, string(params[1]), `"sigVerify":false`)
	assert.Contains(t, string(params[1]), `"replaceRecentBlockhash":true`)
	assert.NotContains(t, string(params[1]), `"accounts"`)

	f.on("simulateTransaction", simulateHandler(nil, map[string]any{"InstructionError": []any{0, "Custom"}}))
	_, err = c.SimulateUnits(context.Background(), serializedTx(t, solTokenIx()))
	assert.ErrorIs(t, err, venue.ErrRejected)
}

// TestSendOutcomes checks how sent transactions are reported when they land, fail, expire or stay unknown.
func TestSendOutcomes(t *testing.T) {
	t.Run("unconfirmed returns signature", testSendInstructionsUnconfirmedReturnsSignature)
	t.Run("status errors stay unconfirmed", testSendInstructionsStatusErrorsStayUnconfirmed)
	t.Run("send network error keeps confirming", testSendInstructionsSendNetworkErrorKeepsConfirming)
	t.Run("send network error unconfirmed", testSendInstructionsSendNetworkErrorUnconfirmed)
	t.Run("caller cancel still confirms", testSendInstructionsCallerCancelStillConfirms)
	t.Run("proven expiry", testSendInstructionsProvenExpiry)
	t.Run("height not passed is not expired", testSendInstructionsHeightNotPassedIsNotExpired)
	t.Run("recheck finds landed", testSendInstructionsRecheckFindsLanded)
	t.Run("tx failed", testSendInstructionsTxFailed)
	t.Run("rebroadcasts", testSendInstructionsRebroadcasts)
	t.Run("preflight failure is rejected", testSendPreflightFailureIsRejected)
	t.Run("serialized proven expiry", testSendSerializedProvenExpiry)
	t.Run("serialized ambiguous expiry is unconfirmed", testSendSerializedAmbiguousExpiryIsUnconfirmed)
	t.Run("serialized low venue height is not expiry", testSendSerializedLowVenueHeightIsNotExpiry)
	t.Run("reads fail over and sends do not", testReadsFailOverAndSendsDoNot)
}

// TestPolicy checks that unsafe transactions are refused before they are ever signed.
func TestPolicy(t *testing.T) {
	t.Run("rejections", testPolicyRejections)
	t.Run("allows cheap compute price account creation and sync native", testPolicyAllowsCheapComputePriceAccountCreationAndSyncNative)
	t.Run("signer token accounts", testPolicySignerTokenAccounts)
	t.Run("signing account must be required signer", testPolicySigningAccountMustBeRequiredSigner)
	t.Run("signer altering message is not sent", testSignerAlteringMessageIsNotSent)
	t.Run("simulation", testPolicySimulation)
	t.Run("simulation missing account counts as zero", testPolicySimulationMissingAccountCountsAsZero)
	t.Run("unknown mint rejected", testPolicyUnknownMintRejected)
	t.Run("program constants", testProgramConstants)
	t.Run("find ata", testFindATA)
	t.Run("allowed approve", testPolicyAllowedApprove)
	t.Run("send via relay", testSendInstructionsVia)
	t.Run("send serialized via relay", testSendSerializedVia)
}

// approveIx builds an SPL approval from source to delegate for amount, owned and signed by the test wallet; checked adds the mint.
func approveIx(source, delegate string, amount uint64, checked bool) Instruction {
	data := binary.LittleEndian.AppendUint64([]byte{4}, amount)
	accounts := []AccountMeta{{Pubkey: source, IsWritable: true}, {Pubkey: delegate}, {Pubkey: testOwner, IsSigner: true}}
	if checked {
		data = append([]byte{13}, append(data[1:], 6)...)
		accounts = []AccountMeta{accounts[0], {Pubkey: testMint}, accounts[1], accounts[2]}
	}
	return Instruction{ProgramID: TokenProgram, Accounts: accounts, Data: data}
}

// testPolicyAllowedApprove checks that only the one approval the policy names gets through, and none without a rule.
func testPolicyAllowedApprove(t *testing.T) {
	rule := &AllowedApprove{Delegate: testMint, Source: testOther, Amount: 5_000_000}
	cases := []struct {
		name string
		ix   Instruction
		rule *AllowedApprove
		ok   bool
	}{
		{name: "honest approve", ix: approveIx(testOther, testMint, 5_000_000, false), rule: rule, ok: true},
		{name: "honest approve checked", ix: approveIx(testOther, testMint, 5_000_000, true), rule: rule, ok: true},
		{name: "wrong delegate", ix: approveIx(testOther, testOwner, 5_000_000, false), rule: rule},
		{name: "wrong source", ix: approveIx(testMint, testMint, 5_000_000, false), rule: rule},
		{name: "larger amount", ix: approveIx(testOther, testMint, 5_000_001, false), rule: rule},
		{name: "no rule for this venue", ix: approveIx(testOther, testMint, 5_000_000, false)},
		{name: "token-2022 approve", ix: func() Instruction {
			ix := approveIx(testOther, testMint, 5_000_000, false)
			ix.ProgramID = Token2022Program
			return ix
		}(), rule: rule},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeRPC(t)
			happyChain(f)
			policy := basePolicy()
			policy.AllowedApprove = tc.rule
			s := &stubSigner{}
			_, err := newTestClient(srv, s).SendInstructions(context.Background(), testOwner, []Instruction{tc.ix}, policy)
			if tc.ok {
				require.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, venue.ErrRejected)
			assert.Contains(t, err.Error(), "only sync native")
			assert.Zero(t, s.signCalls())
		})
	}
}

// testSendInstructionsVia checks a co-signed transaction is signed by us, handed to the relay, never sent by us and confirmed by its signature.
func testSendInstructionsVia(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	s := &stubSigner{}
	var relayed []byte
	relay := func(_ context.Context, signed []byte) (string, error) {
		relayed = signed
		return testSig(), nil
	}
	got, err := newTestClient(srv, s).SendInstructionsVia(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy(), relay)
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
	tx, err := sol.TransactionFromBytes(relayed)
	require.NoError(t, err)
	assert.Equal(t, testSig(), tx.Signatures[0].String())
	assert.Zero(t, f.count("sendTransaction"))

	wrong := func(context.Context, []byte) (string, error) { return "other", nil }
	_, err = newTestClient(srv, &stubSigner{}).SendInstructionsVia(context.Background(), testOwner, []Instruction{tokenIx()}, basePolicy(), wrong)
	assert.ErrorIs(t, err, venue.ErrUpstream)

	policy := basePolicy()
	policy.AllowedSigners = []string{testOther}
	s = &stubSigner{}
	_, err = newTestClient(srv, s).SendInstructionsVia(context.Background(), testOwner, []Instruction{tokenIx()}, policy, relay)
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.Zero(t, s.signCalls())
}

// testSendSerializedVia checks a ready-made co-signed transaction is checked, signed by us, handed to the relay, never sent by us and confirmed by its signature.
func testSendSerializedVia(t *testing.T) {
	f, srv := newFakeRPC(t)
	happyChain(f)
	var relayed []byte
	relay := func(_ context.Context, signed []byte) (string, error) {
		relayed = signed
		return testSig(), nil
	}
	got, err := newTestClient(srv, &stubSigner{}).SendSerializedVia(context.Background(), testOwner, serializedTx(t, solTokenIx()), basePolicy(), relay)
	require.NoError(t, err)
	assert.Equal(t, testSig(), got)
	require.NotNil(t, relayed)
	assert.Zero(t, f.count("sendTransaction"))

	policy := basePolicy()
	policy.AllowedSigners = []string{testOther}
	s := &stubSigner{}
	_, err = newTestClient(srv, s).SendSerializedVia(context.Background(), testOwner, serializedTx(t, solTokenIx()), policy, relay)
	assert.ErrorIs(t, err, venue.ErrRejected)
	assert.Zero(t, s.signCalls())
}

// TestRedaction checks that RPC errors never reveal URLs, keys or raw responses.
func TestRedaction(t *testing.T) {
	t.Run("rpc error wraps upstream", testRPCErrorWrapsUpstream)
	t.Run("rpc error redaction", testRPCErrorRedaction)
	t.Run("rpc error keeps cancellation", testRPCErrorKeepsCancellation)
	t.Run("account data redacts url", testAccountDataRedactsURL)
}
