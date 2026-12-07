// The Solana half of the wallet client: it keeps the business, customer, venues and spot fee behind a Solana address
// (the spot fee for builderTTL), signs one venue's transactions with a solana:sign token, a request id taken from the
// transaction's hash and the order or collateral move the venue put in the context (signer.TradeInfo,
// signer.Collateral), resends the same body on a
// network error or 5xx through the shared call, and checks the reply is the same message signed by the account.

package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	sol "github.com/gagliardetto/solana-go"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/solana"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// solanaOwner is the business and customer behind one Solana address, the venues it trades on and its spot fee.
type solanaOwner struct {
	customer
	Venues  []string `json:"venues"`
	SpotFee int      `json:"spot_fee_tenth_bps"`
}

// cachedSolana is a Solana address's owner and when it was read.
type cachedSolana struct {
	owner solanaOwner
	at    time.Time
}

// solanaSignBody is a Solana sign request: the venue, account, transaction, its request id and the order or collateral move it carries.
type solanaSignBody struct {
	Venue        string            `json:"venue"`
	Account      string            `json:"account"`
	Transaction  string            `json:"transaction"`
	RequestID    string            `json:"request_id"`
	Market       string            `json:"market,omitempty"`
	NotionalUSDC string            `json:"notional_usdc,omitempty"`
	Leverage     string            `json:"leverage,omitempty"`
	ReduceOnly   bool              `json:"reduce_only,omitempty"`
	Collateral   *solanaCollateral `json:"collateral,omitempty"`
}

// solanaCollateral is the collateral move a sign request carries: deposit or withdraw, and its amount in base units.
type solanaCollateral struct {
	Kind   string `json:"kind"`
	Amount string `json:"amount"`
}

// solanaSignView is the wallet's reply to a Solana sign request.
type solanaSignView struct {
	Transaction string `json:"transaction"`
	Signature   string `json:"signature"`
}

// venueSigner signs Solana transactions for one venue through the wallet service.
type venueSigner struct {
	client *Client
	venue  venue.Name
}

// Solana returns the signer for one Solana venue's transactions, so the wallet service checks them against that venue.
func (c *Client) Solana(v venue.Name) signer.Solana {
	return venueSigner{client: c, venue: v}
}

// SignTransaction has the customer behind account sign unsignedTx for this signer's venue.
func (s venueSigner) SignTransaction(ctx context.Context, account string, unsignedTx []byte) ([]byte, error) {
	return s.client.signSolana(ctx, s.venue, account, unsignedTx)
}

// SpotFeeFor returns the spot fee account's swaps carry, in tenths of a basis point, reading it again once older than builderTTL.
func (c *Client) SpotFeeFor(ctx context.Context, account string) (int, error) {
	if o, ok := c.solana.Load(account); ok && time.Since(o.(cachedSolana).at) < builderTTL {
		return o.(cachedSolana).owner.SpotFee, nil
	}
	o, err := c.solanaLookup(ctx, account)
	if err != nil {
		return 0, err
	}
	return o.SpotFee, nil
}

// signSolana sends unsignedTx to the wallet service for the customer behind account and checks what comes back.
func (c *Client) signSolana(ctx context.Context, v venue.Name, account string, unsignedTx []byte) ([]byte, error) {
	o, err := c.solanaOwner(ctx, account, v)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(unsignedTx)
	trade, _ := signer.TradeFrom(ctx)
	var move *solanaCollateral
	if col, ok := signer.CollateralFrom(ctx); ok {
		move = &solanaCollateral{Kind: col.Kind, Amount: col.Amount}
	}
	body, err := json.Marshal(solanaSignBody{
		Venue:        string(v),
		Account:      account,
		Transaction:  base64.StdEncoding.EncodeToString(unsignedTx),
		RequestID:    hex.EncodeToString(sum[:]),
		Market:       trade.Market,
		NotionalUSDC: trade.NotionalUSDC,
		Leverage:     trade.Leverage,
		ReduceOnly:   trade.ReduceOnly,
		Collateral:   move,
	})
	if err != nil {
		return nil, fmt.Errorf("wallet: encode sign request: %w", err)
	}
	var out solanaSignView
	if err := c.call(ctx, solanaRoute, http.MethodPost, o.signPath("solana"), body, &out); err != nil {
		return nil, err
	}
	signed, err := base64.StdEncoding.DecodeString(out.Transaction)
	if err != nil {
		return nil, fmt.Errorf("%w: wallet returned an undecodable transaction", venue.ErrUpstream)
	}
	if err := verifySolana(unsignedTx, signed, account, out.Signature); err != nil {
		return nil, err
	}
	return signed, nil
}

// solanaOwner returns the owner behind account, asking the wallet service again when the venue is not yet known.
func (c *Client) solanaOwner(ctx context.Context, account string, v venue.Name) (solanaOwner, error) {
	if o, ok := c.solana.Load(account); ok && slices.Contains(o.(cachedSolana).owner.Venues, string(v)) {
		return o.(cachedSolana).owner, nil
	}
	o, err := c.solanaLookup(ctx, account)
	if err != nil {
		return solanaOwner{}, err
	}
	if !slices.Contains(o.Venues, string(v)) {
		return solanaOwner{}, fmt.Errorf("%w: account has no %s venue account", venue.ErrRejected, v)
	}
	return o, nil
}

// solanaLookup asks the wallet service for the owner behind a Solana address and keeps it.
func (c *Client) solanaLookup(ctx context.Context, account string) (solanaOwner, error) {
	var o solanaOwner
	if err := c.call(ctx, solanaRoute, http.MethodGet, "/internal/v1/solana/accounts/"+url.PathEscape(account), nil, &o); err != nil {
		return solanaOwner{}, err
	}
	if err := o.valid(); err != nil {
		return solanaOwner{}, err
	}
	c.solana.Store(account, cachedSolana{owner: o, at: time.Now()})
	return o, nil
}

// verifySolana checks signed is the unsigned message, paid for and signed by account, with the signature the wallet named.
func verifySolana(unsigned, signed []byte, account, signature string) error {
	sig, err := solana.FirstSignature(unsigned, signed)
	if err != nil {
		return fmt.Errorf("%w: wallet: %w", venue.ErrUpstream, err)
	}
	if sig != signature {
		return fmt.Errorf("%w: wallet named a signature that is not the transaction's", venue.ErrUpstream)
	}
	tx, err := sol.TransactionFromBytes(signed)
	if err != nil {
		return fmt.Errorf("%w: wallet: decode signed transaction", venue.ErrUpstream)
	}
	msg, err := tx.Message.MarshalBinary()
	if err != nil {
		return fmt.Errorf("%w: wallet: encode signed message", venue.ErrUpstream)
	}
	if len(tx.Message.AccountKeys) == 0 {
		return fmt.Errorf("%w: wallet returned a transaction with no accounts", venue.ErrUpstream)
	}
	payer := tx.Message.AccountKeys[0]
	if payer.String() != account || !tx.Signatures[0].Verify(payer, msg) {
		return fmt.Errorf("%w: wallet signature is not the account's", venue.ErrUpstream)
	}
	return nil
}

// These lines make the build fail if Client stops meeting the Solana signer and spot fee contracts.
var (
	_ signer.Solana        = venueSigner{}
	_ signer.SpotFeeSource = (*Client)(nil)
)
