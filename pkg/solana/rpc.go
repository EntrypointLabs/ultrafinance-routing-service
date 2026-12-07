package solana

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync/atomic"

	upstreamhttp "github.com/EntrypointLabs/ultrafinance-kit/upstream"
	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// These are the confirmation levels we ask the RPC for and the longest RPC error message we keep.
const (
	commitmentConfirmed = "confirmed"
	commitmentFinalized = "finalized"
	maxErrorMessage     = 256
)

// readMethods lists RPC calls that only read data, so they are safe to retry.
var readMethods = []string{
	"getAccountInfo",
	"getMultipleAccounts",
	"getTokenAccountsByOwner",
	"getLatestBlockhash",
	"getSignatureStatuses",
	"getBlockHeight",
	"simulateTransaction",
	"getAddressLookupTable",
}

// accountOpts asks the RPC to return account data as base64 at the confirmed level.
var accountOpts = map[string]string{"encoding": "base64", "commitment": commitmentConfirmed}

// preflightRejectionCodes are RPC error codes meaning the node refused the transaction before sending it.
var preflightRejectionCodes = []int{-32002, -32003}

// rpcID hands out a new number for each RPC request.
var rpcID atomic.Uint64

// rpcRequest is the JSON body sent to the Solana RPC.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

// rpcError is an error returned by the Solana RPC.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error returns the RPC error code and a shortened message.
func (e *rpcError) Error() string {
	msg := e.Message
	if len(msg) > maxErrorMessage {
		msg = msg[:maxErrorMessage]
	}
	return fmt.Sprintf("rpc error %d: %s", e.Code, msg)
}

// rpcResponse is the JSON reply from the Solana RPC.
type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// commitmentOpts tells the RPC how confirmed the data it returns must be.
type commitmentOpts struct {
	Commitment string `json:"commitment,omitempty"`
}

// latestBlockhash is the newest block hash and the last block where a transaction using it can land.
type latestBlockhash struct {
	Value struct {
		Blockhash            string `json:"blockhash"`
		LastValidBlockHeight uint64 `json:"lastValidBlockHeight"`
	} `json:"value"`
}

// signatureStatus says whether a transaction failed and how confirmed it is.
type signatureStatus struct {
	Err                any    `json:"err"`
	ConfirmationStatus string `json:"confirmationStatus"`
}

// signatureStatuses is the RPC reply listing transaction statuses.
type signatureStatuses struct {
	Value []*signatureStatus `json:"value"`
}

// rpcAccount is an account as the RPC returns it: its SOL balance, owner program and data.
type rpcAccount struct {
	Lamports uint64   `json:"lamports"`
	Owner    string   `json:"owner"`
	Data     []string `json:"data"`
}

// tokenAccountsResult is the RPC reply listing a wallet's token accounts and balances.
type tokenAccountsResult struct {
	Value []tokenAccountEntry `json:"value"`
}

// tokenAccountEntry is one token account in that reply: its address, token and balance.
type tokenAccountEntry struct {
	Pubkey  string `json:"pubkey"`
	Account struct {
		Data struct {
			Parsed struct {
				Info struct {
					Mint        string `json:"mint"`
					TokenAmount struct {
						Amount         string `json:"amount"`
						Decimals       uint8  `json:"decimals"`
						UIAmountString string `json:"uiAmountString"`
					} `json:"tokenAmount"`
				} `json:"info"`
			} `json:"parsed"`
		} `json:"data"`
	} `json:"account"`
}

// call sends one RPC request, checks the reply and reads the result into out.
func (c *Client) call(ctx context.Context, method string, out any, params ...any) error {
	body, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: rpcID.Add(1), Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("encode %s: %w", method, err)
	}
	if slices.Contains(readMethods, method) {
		ctx = upstreamhttp.WithIdempotent(ctx)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.rpcURL, bytes.NewReader(body))
	if err != nil {
		return upstream(method, venue.RedactURLError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return upstream(method, venue.RedactURLError(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(c.maxResponseBytes)+1))
	if err != nil {
		return upstream(method, venue.RedactURLError(err))
	}
	if len(raw) > c.maxResponseBytes {
		return upstream(method, fmt.Errorf("response exceeds %d bytes", c.maxResponseBytes))
	}
	if resp.StatusCode != http.StatusOK {
		return upstream(method, fmt.Errorf("http status %d", resp.StatusCode))
	}
	var rr rpcResponse
	if err := json.Unmarshal(raw, &rr); err != nil {
		return upstream(method, errors.New("malformed response"))
	}
	if rr.Error != nil {
		return upstream(method, rr.Error)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(rr.Result, out); err != nil {
		return upstream(method, errors.New("malformed result"))
	}
	return nil
}

// latestBlockhash fetches the newest block hash to build a transaction with.
func (c *Client) latestBlockhash(ctx context.Context) (latestBlockhash, error) {
	var out latestBlockhash
	err := c.call(ctx, "getLatestBlockhash", &out, commitmentOpts{Commitment: commitmentConfirmed})
	return out, err
}

// blockHeight fetches the finalized block height of the chain.
func (c *Client) blockHeight(ctx context.Context) (uint64, error) {
	var out uint64
	err := c.call(ctx, "getBlockHeight", &out, commitmentOpts{Commitment: commitmentFinalized})
	return out, err
}

// signatureStatus fetches the status of one transaction, or nothing if it is not known yet.
func (c *Client) signatureStatus(ctx context.Context, signature string) (*signatureStatus, error) {
	var out signatureStatuses
	if err := c.call(ctx, "getSignatureStatuses", &out, []string{signature}, map[string]bool{"searchTransactionHistory": true}); err != nil {
		return nil, err
	}
	if len(out.Value) == 0 {
		return nil, nil
	}
	return out.Value[0], nil
}

// accountInfo fetches one account, or nothing if it does not exist.
func (c *Client) accountInfo(ctx context.Context, key sol.PublicKey) (*rpcAccount, error) {
	var out struct {
		Value *rpcAccount `json:"value"`
	}
	err := c.call(ctx, "getAccountInfo", &out, key.String(), accountOpts)
	return out.Value, err
}

// multipleAccounts fetches several accounts at once, in the same order as the addresses.
func (c *Client) multipleAccounts(ctx context.Context, keys sol.PublicKeySlice) ([]*rpcAccount, error) {
	var out struct {
		Value []*rpcAccount `json:"value"`
	}
	err := c.call(ctx, "getMultipleAccounts", &out, keys.ToBase58(), accountOpts)
	if err != nil {
		return nil, err
	}
	if len(out.Value) != len(keys) {
		return nil, upstream("getMultipleAccounts", fmt.Errorf("got %d accounts for %d keys", len(out.Value), len(keys)))
	}
	return out.Value, nil
}

// simulation is what a dry run reports: its error, the watched accounts afterwards and the compute units it used.
type simulation struct {
	Err           any           `json:"err"`
	Accounts      []*rpcAccount `json:"accounts"`
	UnitsConsumed uint64        `json:"unitsConsumed"`
}

// simulate dry-runs a transaction and returns how the watched accounts would look afterwards.
func (c *Client) simulate(ctx context.Context, unsignedTx []byte, watch sol.PublicKeySlice) ([]*rpcAccount, error) {
	sim, err := c.dryRun(ctx, unsignedTx, false, map[string]any{"encoding": "base64", "addresses": watch.ToBase58()})
	if err != nil {
		return nil, err
	}
	if len(sim.Accounts) != len(watch) {
		return nil, upstream("simulateTransaction", fmt.Errorf("got %d accounts for %d keys", len(sim.Accounts), len(watch)))
	}
	return sim.Accounts, nil
}

// SimulateUnits dry-runs an unsigned transaction on a fresh blockhash and returns the compute units it used, refusing one that fails.
func (c *Client) SimulateUnits(ctx context.Context, unsignedTx []byte) (uint64, error) {
	sim, err := c.dryRun(ctx, unsignedTx, true, nil)
	if err != nil {
		return 0, err
	}
	return sim.UnitsConsumed, nil
}

// dryRun simulates a transaction without checking signatures, optionally on a fresh blockhash and returning watched accounts, and refuses one that fails.
func (c *Client) dryRun(ctx context.Context, unsignedTx []byte, freshBlockhash bool, accounts map[string]any) (simulation, error) {
	opts := map[string]any{
		"encoding":               "base64",
		"sigVerify":              false,
		"replaceRecentBlockhash": freshBlockhash,
		"commitment":             commitmentConfirmed,
	}
	if accounts != nil {
		opts["accounts"] = accounts
	}
	var out struct {
		Value simulation `json:"value"`
	}
	if err := c.call(ctx, "simulateTransaction", &out, base64.StdEncoding.EncodeToString(unsignedTx), opts); err != nil {
		return simulation{}, err
	}
	if out.Value.Err != nil {
		return simulation{}, rejectf("simulation failed: %v", out.Value.Err)
	}
	return out.Value, nil
}

// sendRaw sends a signed transaction, with or without the node's pre-send checks.
func (c *Client) sendRaw(ctx context.Context, signedTx []byte, preflight bool) error {
	return c.call(ctx, "sendTransaction", nil, base64.StdEncoding.EncodeToString(signedTx), map[string]any{
		"encoding":            "base64",
		"skipPreflight":       !preflight,
		"preflightCommitment": commitmentConfirmed,
	})
}

// isPreflightRejection reports whether an error means the node refused the transaction before sending it.
func isPreflightRejection(err error) bool {
	var rerr *rpcError
	if !errors.As(err, &rerr) {
		return false
	}
	return slices.Contains(preflightRejectionCodes, rerr.Code)
}

// bytes decodes an account's base64 data, returning nothing for a missing or empty account.
func (a *rpcAccount) bytes() ([]byte, error) {
	if a == nil || len(a.Data) == 0 {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(a.Data[0])
}

// upstream wraps an error to say the RPC call failed.
func upstream(op string, err error) error {
	return fmt.Errorf("%w: %s: %w", venue.ErrUpstream, op, err)
}

// rejectf builds an error saying the transaction was refused by our safety checks.
func rejectf(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{venue.ErrRejected}, args...)...)
}
