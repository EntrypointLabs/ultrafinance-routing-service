// Package solana signs, sends and confirms Solana transactions and reads account data over RPC. Every transaction is
// checked against its Policy before it is signed, then sent through our RPC (or handed to a Relay that co-signs it),
// rebroadcast and polled until it confirms or expires; without a signer it refuses to sign.
package solana

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

var (
	ErrExpired  = fmt.Errorf("solana: transaction expired: %w", venue.ErrUpstream)
	ErrTxFailed = fmt.Errorf("solana: transaction failed: %w", venue.ErrRejected)
)

// These are the addresses of the standard Solana programs this package works with.
const (
	SystemProgram          = "11111111111111111111111111111111"
	ComputeBudgetProgram   = "ComputeBudget111111111111111111111111111111"
	AssociatedTokenProgram = "ATokenGPvbdGVxr1b2hvZbsiqW5xWH25efTNsLJA8knL"
	TokenProgram           = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	Token2022Program       = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
)

// Config holds the Solana timing and size limits read from environment variables.
type Config struct {
	ConfirmTimeout      time.Duration `env:"SOLANA_CONFIRM_TIMEOUT" envDefault:"60s"`
	PollInterval        time.Duration `env:"SOLANA_POLL_INTERVAL" envDefault:"500ms"`
	RebroadcastInterval time.Duration `env:"SOLANA_REBROADCAST_INTERVAL" envDefault:"2s"`
	MaxTokenAccounts    int           `env:"SOLANA_MAX_TOKEN_ACCOUNTS" envDefault:"2000"`
	MaxResponseBytes    int           `env:"SOLANA_MAX_RESPONSE_BYTES" envDefault:"8388608"`
}

// Validate checks that every Solana timeout, interval and limit is above zero.
func (c Config) Validate() error {
	if c.ConfirmTimeout <= 0 || c.PollInterval <= 0 || c.RebroadcastInterval <= 0 || c.MaxTokenAccounts <= 0 || c.MaxResponseBytes <= 0 {
		return fmt.Errorf("%w: solana timeouts, intervals and limits must be positive", venue.ErrNotConfigured)
	}
	return nil
}

// AccountMeta names one account an instruction uses and whether it signs or is changed.
type AccountMeta struct {
	Pubkey     string
	IsSigner   bool
	IsWritable bool
}

// Instruction is one step of a Solana transaction: the program to call, its accounts and its data.
type Instruction struct {
	ProgramID string
	Accounts  []AccountMeta
	Data      []byte
}

// BalanceChange says how much a wallet's token balance must at least grow, or may at most shrink, in a transaction.
// MinDelta and MaxDecrease are whole numbers of the token's raw base units, never decimal amounts.
type BalanceChange struct {
	Owner       string
	Mint        string
	MinDelta    string
	MaxDecrease string
}

// Policy lists the safety rules a transaction must pass before we sign it; RequiredWritable names accounts it must write,
// such as a fee account. Any token account of the signer not named in Expect may not shrink, close or change hands.
// LastValidBlockHeight is the venue's last block height for a ready-made transaction, raised to our own newest one;
// zero means unknown, so a sent transaction is never reported as expired, only unconfirmed. AllowedApprove, when set, lets exactly that one SPL
// approval through; every other direct token instruction but sync native is still refused.
type Policy struct {
	AllowedPrograms      []string
	AllowedSigners       []string
	RequiredWritable     []string
	MaxComputeUnitPrice  uint64
	Expect               []BalanceChange
	MaxSOLSpend          uint64
	LastValidBlockHeight uint64
	AllowedApprove       *AllowedApprove
}

// AllowedApprove is the one SPL Approve or ApproveChecked a policy lets the signing account give: Delegate may spend
// exactly Amount base units from the token account Source, which the signing account must own and sign for.
type AllowedApprove struct {
	Delegate string
	Source   string
	Amount   uint64
}

// Relay hands a transaction the signing account has signed to someone else, who adds their own signature and sends
// it, and returns the transaction's signature.
type Relay func(ctx context.Context, signedTx []byte) (string, error)

// TokenBalance is how much of one token a wallet holds in one token account.
type TokenBalance struct {
	Mint     string
	Account  string
	Amount   string
	Decimals uint8
	UIAmount string
}

// Client signs, sends and confirms Solana transactions and reads account data over RPC.
type Client struct {
	rpcURL              string
	http                *http.Client
	signer              signer.Solana
	pollInterval        time.Duration
	rebroadcastInterval time.Duration
	confirmTimeout      time.Duration
	maxTokenAccounts    int
	maxResponseBytes    int
}

// expiryCheck reports whether a transaction can no longer land because it is too old.
type expiryCheck func(ctx context.Context) (bool, error)

// New builds a Solana client, falling back to the default HTTP client and a signer that refuses to sign.
func New(cfg Config, rpcURL string, httpClient *http.Client, s signer.Solana) *Client {
	if httpClient == nil {
		httpClient = pqtls.Client(0)
	}
	if s == nil {
		s = signer.Unconfigured{}
	}
	return &Client{
		rpcURL:              rpcURL,
		http:                httpClient,
		signer:              s,
		pollInterval:        cfg.PollInterval,
		rebroadcastInterval: cfg.RebroadcastInterval,
		confirmTimeout:      cfg.ConfirmTimeout,
		maxTokenAccounts:    cfg.MaxTokenAccounts,
		maxResponseBytes:    cfg.MaxResponseBytes,
	}
}

// SetConfirmTimeout changes how long we wait for a transaction to confirm, ignoring zero or negative values.
func (c *Client) SetConfirmTimeout(d time.Duration) {
	if d > 0 {
		c.confirmTimeout = d
	}
}

// FindATA works out the standard token account address for a wallet and token.
func FindATA(owner, mint, tokenProgram string) (string, error) {
	keys, err := parseKeys(owner, mint, tokenProgram)
	if err != nil {
		return "", err
	}
	ata, _, err := sol.FindAssociatedTokenAddressWithProgram(keys[0], keys[1], keys[2])
	if err != nil {
		return "", fmt.Errorf("find ata: %w", err)
	}
	return ata.String(), nil
}

// SendInstructions builds a transaction from instructions, checks it against the policy, signs, sends and waits for it.
func (c *Client) SendInstructions(ctx context.Context, feePayer string, ixs []Instruction, policy Policy) (string, error) {
	tx, unsigned, expired, err := c.buildTransaction(ctx, feePayer, ixs)
	if err != nil {
		return "", err
	}
	return c.submit(ctx, feePayer, tx, unsigned, policy, expired)
}

// SendInstructionsVia builds a transaction from instructions paid for by feePayer, checks it against the policy, has
// feePayer sign it, hands it to relay, which adds the other required signature and sends it, and waits for it.
// The relay must return the transaction's own signature; the partly signed transaction is never sent by us.
func (c *Client) SendInstructionsVia(ctx context.Context, feePayer string, ixs []Instruction, policy Policy, relay Relay) (string, error) {
	tx, unsigned, expired, err := c.buildTransaction(ctx, feePayer, ixs)
	if err != nil {
		return "", err
	}
	return c.relayAndConfirm(ctx, feePayer, tx, unsigned, policy, expired, relay)
}

// relayAndConfirm checks a transaction against the policy, has account sign it, hands it to relay and waits for it to land.
func (c *Client) relayAndConfirm(ctx context.Context, account string, tx *sol.Transaction, unsigned []byte, policy Policy, expired expiryCheck, relay Relay) (string, error) {
	signed, sig, err := c.checkAndSign(ctx, account, tx, unsigned, policy)
	if err != nil {
		return "", err
	}
	got, err := relay(ctx, signed)
	if err != nil {
		return "", err
	}
	if got != sig {
		return "", fmt.Errorf("%w: relay returned signature %s, want %s", venue.ErrUpstream, got, sig)
	}
	return sig, c.confirm(context.WithoutCancel(ctx), sig, nil, expired)
}

// buildTransaction makes an unsigned transaction from instructions with a fresh blockhash, and the check that says when it expires.
func (c *Client) buildTransaction(ctx context.Context, feePayer string, ixs []Instruction) (*sol.Transaction, []byte, expiryCheck, error) {
	bh, err := c.latestBlockhash(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	hash, err := sol.HashFromBase58(bh.Value.Blockhash)
	if err != nil {
		return nil, nil, nil, upstream("getLatestBlockhash", err)
	}
	tx, unsigned, err := UnsignedTransaction(feePayer, ixs, hash, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	return tx, unsigned, c.blockHeightPassed(bh.Value.LastValidBlockHeight), nil
}

// UnsignedTransaction builds an unsigned transaction from instructions paid for by feePayer on the given blockhash, legacy without lookup tables and v0 loading accounts from the given tables with them.
func UnsignedTransaction(feePayer string, ixs []Instruction, blockhash sol.Hash, tables map[string][]string) (*sol.Transaction, []byte, error) {
	payer, err := ParseKey(feePayer)
	if err != nil {
		return nil, nil, err
	}
	solIxs, err := toSolanaInstructions(ixs)
	if err != nil {
		return nil, nil, err
	}
	opts := []sol.TransactionOption{sol.TransactionPayer(payer)}
	if len(tables) > 0 {
		lookups := make(map[sol.PublicKey]sol.PublicKeySlice, len(tables))
		for table, addresses := range tables {
			keys, err := parseKeys(append([]string{table}, addresses...)...)
			if err != nil {
				return nil, nil, err
			}
			lookups[keys[0]] = keys[1:]
		}
		opts = append(opts, sol.TransactionAddressTables(lookups))
	}
	tx, err := sol.NewTransaction(solIxs, blockhash, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: build transaction: %w", venue.ErrInvalidOrder, err)
	}
	unsigned, err := tx.MarshalBinary()
	if err != nil {
		return nil, nil, fmt.Errorf("serialize transaction: %w", err)
	}
	return tx, unsigned, nil
}

// SendSerialized checks, signs, sends and waits for a ready-made transaction, proving expiry only past both the venue's and our own newest last valid block.
func (c *Client) SendSerialized(ctx context.Context, account string, unsignedTx []byte, policy Policy) (string, error) {
	tx, expired, err := c.decodeSerialized(ctx, unsignedTx, policy)
	if err != nil {
		return "", err
	}
	return c.submit(ctx, account, tx, unsignedTx, policy, expired)
}

// SendSerializedVia checks a ready-made transaction, has account sign it, hands it to relay, which adds the other
// required signature and sends it, and waits for it; the partly signed transaction is never sent by us.
func (c *Client) SendSerializedVia(ctx context.Context, account string, unsignedTx []byte, policy Policy, relay Relay) (string, error) {
	tx, expired, err := c.decodeSerialized(ctx, unsignedTx, policy)
	if err != nil {
		return "", err
	}
	return c.relayAndConfirm(ctx, account, tx, unsignedTx, policy, expired, relay)
}

// decodeSerialized reads a ready-made transaction and builds its expiry check from the later of the venue's and our own newest last valid block.
func (c *Client) decodeSerialized(ctx context.Context, unsignedTx []byte, policy Policy) (*sol.Transaction, expiryCheck, error) {
	tx, err := sol.TransactionFromBytes(unsignedTx)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: decode transaction: %w", venue.ErrInvalidOrder, err)
	}
	lastValid := policy.LastValidBlockHeight
	if lastValid > 0 {
		bh, err := c.latestBlockhash(ctx)
		if err != nil {
			return nil, nil, err
		}
		lastValid = max(lastValid, bh.Value.LastValidBlockHeight)
	}
	return tx, c.blockHeightPassed(lastValid), nil
}

// TokenBalances lists a wallet's token balances for one token program, up to the configured limit.
func (c *Client) TokenBalances(ctx context.Context, owner string, programID string) ([]TokenBalance, error) {
	all, err := c.tokenAccountsByOwner(ctx, owner, programID)
	if err != nil {
		return nil, err
	}
	accounts := all[:min(len(all), c.maxTokenAccounts)]
	out := make([]TokenBalance, 0, len(accounts))
	for _, acc := range accounts {
		info := acc.Account.Data.Parsed.Info
		out = append(out, TokenBalance{
			Mint:     info.Mint,
			Account:  acc.Pubkey,
			Amount:   info.TokenAmount.Amount,
			Decimals: info.TokenAmount.Decimals,
			UIAmount: info.TokenAmount.UIAmountString,
		})
	}
	return out, nil
}

// tokenAccountsByOwner fetches every token account a wallet holds under one token program, with no limit.
func (c *Client) tokenAccountsByOwner(ctx context.Context, owner string, programID string) ([]tokenAccountEntry, error) {
	if _, err := parseKeys(owner, programID); err != nil {
		return nil, err
	}
	var res tokenAccountsResult
	err := c.call(ctx, "getTokenAccountsByOwner", &res,
		owner,
		map[string]string{"programId": programID},
		map[string]string{"encoding": "jsonParsed", "commitment": commitmentConfirmed},
	)
	return res.Value, err
}

// AccountData returns the raw data and owner program of an account, or nothing if it does not exist.
func (c *Client) AccountData(ctx context.Context, address string) ([]byte, string, error) {
	key, err := ParseKey(address)
	if err != nil {
		return nil, "", err
	}
	acc, err := c.accountInfo(ctx, key)
	if err != nil || acc == nil {
		return nil, "", err
	}
	data, err := acc.bytes()
	if err != nil {
		return nil, "", upstream("getAccountInfo", errors.New("malformed account data"))
	}
	return data, acc.Owner, nil
}

// ScaledUIAmount is a Token-2022 mint's scaled UI amount setting: the stored multiplier, the next one and the Unix
// second it takes effect. The stored multiplier is not updated when that second passes, so readers must pick.
type ScaledUIAmount struct {
	Multiplier                      string `json:"multiplier"`
	NewMultiplier                   string `json:"newMultiplier"`
	NewMultiplierEffectiveTimestamp int64  `json:"newMultiplierEffectiveTimestamp"`
}

// parsedMint is a mint account as the RPC returns it with jsonParsed encoding, keeping only its extensions.
type parsedMint struct {
	Owner string `json:"owner"`
	Data  struct {
		Parsed struct {
			Type string `json:"type"`
			Info struct {
				Extensions []struct {
					Extension string          `json:"extension"`
					State     json.RawMessage `json:"state"`
				} `json:"extensions"`
			} `json:"info"`
		} `json:"parsed"`
	} `json:"data"`
}

// maxMultipleAccounts is the most addresses one getMultipleAccounts call may ask for.
const maxMultipleAccounts = 100

// ScaledUIAmounts reads the scaled UI amount setting of each Token-2022 mint, leaving out mints that are missing, not
// Token-2022 mints or have no such setting.
func (c *Client) ScaledUIAmounts(ctx context.Context, mints []string) (map[string]ScaledUIAmount, error) {
	keys, err := parseKeys(mints...)
	if err != nil {
		return nil, err
	}
	out := make(map[string]ScaledUIAmount, len(mints))
	for start := 0; start < len(keys); start += maxMultipleAccounts {
		batch := sol.PublicKeySlice(keys[start:min(start+maxMultipleAccounts, len(keys))])
		var res struct {
			Value []*parsedMint `json:"value"`
		}
		opts := map[string]string{"encoding": "jsonParsed", "commitment": commitmentConfirmed}
		if err := c.call(ctx, "getMultipleAccounts", &res, batch.ToBase58(), opts); err != nil {
			return nil, err
		}
		if len(res.Value) != len(batch) {
			return nil, upstream("getMultipleAccounts", fmt.Errorf("got %d accounts for %d keys", len(res.Value), len(batch)))
		}
		for i, acc := range res.Value {
			if acc == nil || acc.Owner != Token2022Program || acc.Data.Parsed.Type != "mint" {
				continue
			}
			for _, ext := range acc.Data.Parsed.Info.Extensions {
				if ext.Extension != "scaledUiAmountConfig" {
					continue
				}
				var s ScaledUIAmount
				if err := json.Unmarshal(ext.State, &s); err != nil {
					return nil, upstream("getMultipleAccounts", errors.New("malformed scaled ui amount config"))
				}
				out[batch[i].String()] = s
			}
		}
	}
	return out, nil
}

// submit checks a transaction against the policy, signs and sends it, then waits for the result.
func (c *Client) submit(ctx context.Context, account string, tx *sol.Transaction, unsigned []byte, policy Policy, expired expiryCheck) (string, error) {
	signed, sig, err := c.checkAndSign(ctx, account, tx, unsigned, policy)
	if err != nil {
		return "", err
	}
	if err := c.sendRaw(ctx, signed, true); isPreflightRejection(err) {
		return "", fmt.Errorf("%w: %w", venue.ErrRejected, err)
	}
	return sig, c.confirm(context.WithoutCancel(ctx), sig, signed, expired)
}

// checkAndSign checks a transaction against the policy, has account sign it and returns the signed bytes and main signature.
func (c *Client) checkAndSign(ctx context.Context, account string, tx *sol.Transaction, unsigned []byte, policy Policy) ([]byte, string, error) {
	if err := c.enforce(ctx, account, tx, unsigned, policy); err != nil {
		return nil, "", err
	}
	signed, err := c.signer.SignTransaction(ctx, account, unsigned)
	if err != nil {
		return nil, "", fmt.Errorf("sign transaction: %w", err)
	}
	sig, err := FirstSignature(unsigned, signed)
	if err != nil {
		return nil, "", err
	}
	return signed, sig, nil
}

// FirstSignature makes sure the signer did not change the transaction and returns its main signature.
func FirstSignature(unsigned, signed []byte) (string, error) {
	want, err := sol.TransactionFromBytes(unsigned)
	if err != nil {
		return "", fmt.Errorf("decode unsigned transaction: %w", err)
	}
	got, err := sol.TransactionFromBytes(signed)
	if err != nil {
		return "", fmt.Errorf("decode signed transaction: %w", err)
	}
	wantMsg, err := want.Message.MarshalBinary()
	if err != nil {
		return "", fmt.Errorf("encode unsigned message: %w", err)
	}
	gotMsg, err := got.Message.MarshalBinary()
	if err != nil {
		return "", fmt.Errorf("encode signed message: %w", err)
	}
	if !bytes.Equal(wantMsg, gotMsg) {
		return "", errors.New("sign transaction: signer altered the message")
	}
	if len(got.Signatures) == 0 || got.Signatures[0].IsZero() {
		return "", errors.New("sign transaction: fee payer signature missing")
	}
	return got.Signatures[0].String(), nil
}

// confirm keeps checking a sent transaction and resending it until it lands, fails, expires or time runs out; with no
// signed bytes, as when someone else sent it, it only checks.
func (c *Client) confirm(ctx context.Context, signature string, signed []byte, expired expiryCheck) error {
	ctx, cancel := context.WithTimeout(ctx, c.confirmTimeout)
	defer cancel()
	poll := time.NewTicker(c.pollInterval)
	defer poll.Stop()
	rebroadcast := time.NewTicker(c.rebroadcastInterval)
	defer rebroadcast.Stop()
	for {
		if done, err := c.settle(ctx, signature, expired); done {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %s not confirmed within %s", venue.ErrUnconfirmed, signature, c.confirmTimeout)
		case <-rebroadcast.C:
			if signed != nil {
				_ = c.sendRaw(ctx, signed, false)
			}
		case <-poll.C:
		}
	}
}

// settle checks once whether a transaction has landed, failed or expired, and reports if we can stop waiting.
func (c *Client) settle(ctx context.Context, signature string, expired expiryCheck) (bool, error) {
	st, err := c.signatureStatus(ctx, signature)
	if err != nil {
		return false, nil
	}
	if st != nil {
		return outcome(signature, st)
	}
	gone, err := expired(ctx)
	if err != nil || !gone {
		return false, nil
	}
	st, err = c.signatureStatus(ctx, signature)
	if err != nil {
		return false, nil
	}
	if st != nil {
		return outcome(signature, st)
	}
	return true, fmt.Errorf("%w: %s", ErrExpired, signature)
}

// outcome turns a transaction status into done or not done, with an error if it failed.
func outcome(signature string, st *signatureStatus) (bool, error) {
	if st.Err != nil {
		return true, fmt.Errorf("%w: %s: %v", ErrTxFailed, signature, st.Err)
	}
	return st.ConfirmationStatus == "confirmed" || st.ConfirmationStatus == "finalized", nil
}

// blockHeightPassed returns a check that says the transaction expired once the finalized chain moves past its last
// valid block; with no last valid block known it never says so.
func (c *Client) blockHeightPassed(lastValidBlockHeight uint64) expiryCheck {
	return func(ctx context.Context) (bool, error) {
		if lastValidBlockHeight == 0 {
			return false, nil
		}
		height, err := c.blockHeight(ctx)
		if err != nil {
			return false, err
		}
		return height > lastValidBlockHeight, nil
	}
}

// toSolanaInstructions converts our instructions into the Solana library's form, checking every address.
func toSolanaInstructions(ixs []Instruction) ([]sol.Instruction, error) {
	out := make([]sol.Instruction, 0, len(ixs))
	for _, ix := range ixs {
		program, err := ParseKey(ix.ProgramID)
		if err != nil {
			return nil, err
		}
		metas := make(sol.AccountMetaSlice, 0, len(ix.Accounts))
		for _, a := range ix.Accounts {
			key, err := ParseKey(a.Pubkey)
			if err != nil {
				return nil, err
			}
			metas = append(metas, sol.NewAccountMeta(key, a.IsWritable, a.IsSigner))
		}
		out = append(out, sol.NewInstruction(program, metas, ix.Data))
	}
	return out, nil
}

// DecodeUnsigned decodes a venue's base64 transaction and checks that feePayer pays its fees.
func DecodeUnsigned(b64, feePayer string) ([]byte, error) {
	if b64 == "" {
		return nil, fmt.Errorf("venue response has no transaction: %w", venue.ErrUpstream)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("decode transaction: %w", venue.ErrUpstream)
	}
	tx, err := sol.TransactionFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("parse transaction: %w", venue.ErrUpstream)
	}
	if keys := tx.Message.AccountKeys; len(keys) == 0 || keys[0].String() != feePayer {
		return nil, fmt.Errorf("transaction fee payer is not %s: %w", feePayer, venue.ErrInvalidOrder)
	}
	return raw, nil
}

// SwapOutcome fills in a swap's result from the send's signature and error: filled, pending while unconfirmed, or rejected.
func SwapOutcome(res venue.OrderResult, sig string, err error) (venue.OrderResult, error) {
	res.OrderID, res.TxID = sig, sig
	switch {
	case err == nil:
		res.Status = venue.StatusFilled
		return res, nil
	case sig != "" && errors.Is(err, venue.ErrUnconfirmed):
		res.Status = venue.StatusPending
		return res, nil
	case sig != "":
		res.Status = venue.StatusRejected
		return res, sendError(err)
	default:
		return venue.OrderResult{}, sendError(err)
	}
}

// sendError labels a send failure, marking unexpected failures as upstream errors.
func sendError(err error) error {
	if errors.Is(err, venue.ErrInvalidOrder) || errors.Is(err, venue.ErrRejected) || errors.Is(err, venue.ErrNotConfigured) {
		return fmt.Errorf("send: %w", err)
	}
	return fmt.Errorf("send: %w: %w", venue.ErrUpstream, err)
}

// ParseKey reads a Solana address from text, returning an invalid order error if it is malformed.
func ParseKey(s string) (sol.PublicKey, error) {
	key, err := sol.PublicKeyFromBase58(s)
	if err != nil {
		return sol.PublicKey{}, fmt.Errorf("%w: invalid public key %q: %w", venue.ErrInvalidOrder, s, err)
	}
	return key, nil
}

// parseKeys reads several Solana addresses from text, stopping at the first bad one.
func parseKeys(ss ...string) ([]sol.PublicKey, error) {
	keys := make([]sol.PublicKey, len(ss))
	for i, s := range ss {
		key, err := ParseKey(s)
		if err != nil {
			return nil, err
		}
		keys[i] = key
	}
	return keys, nil
}
