package wallet

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	sol "github.com/gagliardetto/solana-go"
	computebudget "github.com/gagliardetto/solana-go/programs/compute-budget"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/hyperliquid"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/venue"
)

// fakeWallet stands in for the wallet service: it checks the service token, records each request and answers with
// the scripted replies first, then with a real signature from the customer's key.
type fakeWallet struct {
	t       *testing.T
	key     []byte
	account string
	mu      sync.Mutex
	lookups int
	builder gin.H
	bodies  []string
	replies []func(c *gin.Context)
	solKey  sol.PrivateKey
	solLook int
	venues  []string
	spotFee int
	alter   bool
}

// next records a request body and returns the next scripted reply, or nil when none is left.
func (f *fakeWallet) next(raw []byte) func(c *gin.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bodies = append(f.bodies, string(raw))
	var reply func(c *gin.Context)
	if len(f.replies) > 0 {
		reply, f.replies = f.replies[0], f.replies[1:]
	}
	return reply
}

// solanaLookup answers the Solana address lookup with the fake's venues and spot fee.
func (f *fakeWallet) solanaLookup(c *gin.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.solLook++
	c.JSON(http.StatusOK, gin.H{"app_id": 7, "customer_id": "0196c0de-0000-7000-8000-000000000001", "venues": f.venues, "spot_fee_tenth_bps": f.spotFee})
}

// signSolana answers one Solana sign request by signing the transaction's message with the fake's key.
func (f *fakeWallet) signSolana(c *gin.Context) {
	raw, _ := io.ReadAll(c.Request.Body)
	if reply := f.next(raw); reply != nil {
		reply(c)
		return
	}
	var body struct {
		Transaction string `json:"transaction"`
	}
	require.NoError(f.t, json.Unmarshal(raw, &body))
	unsigned, err := base64.StdEncoding.DecodeString(body.Transaction)
	require.NoError(f.t, err)
	tx, err := sol.TransactionFromBytes(unsigned)
	require.NoError(f.t, err)
	if f.alter {
		tx.Message.RecentBlockhash = sol.Hash{9}
	}
	msg, err := tx.Message.MarshalBinary()
	require.NoError(f.t, err)
	sig, err := f.solKey.Sign(msg)
	require.NoError(f.t, err)
	tx.Signatures = []sol.Signature{sig}
	signed, err := tx.MarshalBinary()
	require.NoError(f.t, err)
	c.JSON(http.StatusOK, gin.H{"transaction": base64.StdEncoding.EncodeToString(signed), "signature": sig.String()})
}

// sign answers one sign request.
func (f *fakeWallet) sign(c *gin.Context) {
	raw, _ := io.ReadAll(c.Request.Body)
	if reply := f.next(raw); reply != nil {
		reply(c)
		return
	}
	var body struct {
		Action string `json:"action"`
		Nonce  int64  `json:"nonce"`
	}
	require.NoError(f.t, json.Unmarshal(raw, &body))
	packed, err := base64.StdEncoding.DecodeString(body.Action)
	require.NoError(f.t, err)
	sig := signWith(f.t, f.key, packed, body.Nonce)
	c.JSON(http.StatusOK, gin.H{"account": f.account, "type": "order", "nonce": body.Nonce, "signature": gin.H{"r": sig.R, "s": sig.S, "v": sig.V}})
}

// signWith signs the phantom agent message for a packed action and nonce, as the customer's wallet would.
func signWith(t *testing.T, key, packed []byte, nonce int64) signer.HyperliquidSignature {
	payload, err := hyperliquid.PhantomAgentTypedData(hyperliquid.PackedActionHash(packed, "", nonce), false)
	require.NoError(t, err)
	var td apitypes.TypedData
	require.NoError(t, json.Unmarshal(payload, &td))
	digest, _, err := apitypes.TypedDataAndHash(td)
	require.NoError(t, err)
	priv, err := crypto.ToECDSA(key)
	require.NoError(t, err)
	sig, err := crypto.Sign(digest, priv)
	require.NoError(t, err)
	return signer.HyperliquidSignature{R: hexutil.Encode(sig[:32]), S: hexutil.Encode(sig[32:64]), V: int(sig[64]) + 27}
}

// refuse returns a scripted reply with the status, error code and headers given.
func refuse(status int, code string, headers ...string) func(c *gin.Context) {
	return func(c *gin.Context) {
		for i := 0; i+1 < len(headers); i += 2 {
			c.Header(headers[i], headers[i+1])
		}
		c.JSON(status, gin.H{"error": gin.H{"code": code, "message": "refused for test"}})
	}
}

// setup starts a fake wallet that only accepts this service's tokens holding hyperliquid:sign, and a client for it.
func setup(t *testing.T) (*Client, *fakeWallet, signer.HyperliquidRequest) {
	gin.SetMode(gin.TestMode)
	seed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	tokens, err := auth.NewSigner("ultrafinance-routing-service", base64.StdEncoding.EncodeToString(seed), "k1")
	require.NoError(t, err)
	keys := httptest.NewServer(tokens.JWKSHandler())
	t.Cleanup(keys.Close)
	fetcher, err := auth.NewJWKSFetcher(auth.Issuer{Name: "ultrafinance-routing-service", JWKSURL: keys.URL + auth.JWKSPath, Kind: auth.Service})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fetcher.Close() })
	require.NoError(t, fetcher.FetchOnStartup(context.Background()))

	key := hexutil.MustDecode("0x0123456789012345678901234567890123456789012345678901234567890123")
	priv, err := crypto.ToECDSA(key)
	require.NoError(t, err)
	account := crypto.PubkeyToAddress(priv.PublicKey).Hex()
	f := &fakeWallet{t: t, key: key, account: account, solKey: sol.NewWallet().PrivateKey, venues: []string{"jupiter"}}
	engine := gin.New()
	internal := engine.Group("/internal/v1", auth.RequireServiceJWT(auth.NewVerifier(fetcher), "ultrafinance-wallet-service", ScopeHyperliquidSign))
	internal.GET("/hyperliquid/accounts/:address", func(c *gin.Context) {
		f.mu.Lock()
		f.lookups++
		reply := gin.H{"app_id": 7, "customer_id": "0196c0de-0000-7000-8000-000000000001"}
		if f.builder != nil {
			reply["builder"] = f.builder
		}
		f.mu.Unlock()
		c.JSON(http.StatusOK, reply)
	})
	internal.POST("/apps/7/customers/0196c0de-0000-7000-8000-000000000001/hyperliquid/sign", f.sign)
	engine.GET("/internal/v1/apps/:app_id/accounts/:address", auth.RequireServiceJWT(auth.NewVerifier(fetcher), "ultrafinance-wallet-service", ScopeRead), f.ownership)
	engine.GET("/internal/v1/venue-fills", auth.RequireServiceJWT(auth.NewVerifier(fetcher), "ultrafinance-wallet-service", ScopeRead), f.fills)
	solanaGroup := engine.Group("/internal/v1", auth.RequireServiceJWT(auth.NewVerifier(fetcher), "ultrafinance-wallet-service", ScopeSolanaSign))
	solanaGroup.GET("/solana/accounts/:address", f.solanaLookup)
	solanaGroup.POST("/apps/7/customers/0196c0de-0000-7000-8000-000000000001/solana/sign", f.signSolana)
	srv := httptest.NewServer(engine)
	t.Cleanup(srv.Close)

	client, err := New(Config{URL: srv.URL, Audience: "ultrafinance-wallet-service", Timeout: 5 * time.Second, Retries: 2, Backoff: time.Millisecond}, tokens, nil)
	require.NoError(t, err)
	packed, err := hyperliquid.PackAction(map[string]any{"type": "cancel", "cancels": []any{map[string]any{"a": 1, "o": 7}}})
	require.NoError(t, err)
	nonce := time.Now().UnixMilli()
	payload, err := hyperliquid.PhantomAgentTypedData(hyperliquid.PackedActionHash(packed, "", nonce), false)
	require.NoError(t, err)
	return client, f, signer.HyperliquidRequest{Account: account, Action: packed, Nonce: nonce, TypedData: payload}
}

// TestSignHyperliquid checks the wallet client signs through the wallet service, retries only what is safe to
// resend, verifies the signature and turns every refusal into the right error.
func TestSignHyperliquid(t *testing.T) {
	ctx := context.Background()

	t.Run("signs and the signature recovers to the account", func(t *testing.T) {
		c, f, req := setup(t)
		sig, err := c.SignHyperliquid(ctx, req)
		require.NoError(t, err)
		require.Contains(t, []int{27, 28}, sig.V)
		require.NoError(t, verify(req.TypedData, sig, req.Account))
		_, err = c.SignHyperliquid(ctx, req)
		require.NoError(t, err)
		require.Equal(t, 1, f.lookups, "the account's customer is looked up once")
		require.JSONEq(t, `{"action":"`+base64.StdEncoding.EncodeToString(req.Action)+`","nonce":`+jsonInt(req.Nonce)+`}`, f.bodies[0])
	})

	t.Run("a 5xx is resent with the identical body", func(t *testing.T) {
		c, f, req := setup(t)
		f.replies = []func(*gin.Context){refuse(http.StatusInternalServerError, "internal"), refuse(http.StatusServiceUnavailable, "market_data_unavailable")}
		_, err := c.SignHyperliquid(ctx, req)
		require.NoError(t, err)
		require.Len(t, f.bodies, 3)
		require.Equal(t, f.bodies[0], f.bodies[1])
		require.Equal(t, f.bodies[0], f.bodies[2])
	})

	t.Run("a 5xx that never clears is an upstream error", func(t *testing.T) {
		c, f, req := setup(t)
		down := refuse(http.StatusServiceUnavailable, "market_data_unavailable")
		f.replies = []func(*gin.Context){down, down, down}
		_, err := c.SignHyperliquid(ctx, req)
		require.ErrorIs(t, err, venue.ErrUpstream)
		require.Len(t, f.bodies, 3)
	})

	t.Run("refusals are mapped and never resent", func(t *testing.T) {
		cases := []struct {
			reply func(*gin.Context)
			want  error
		}{
			{refuse(http.StatusConflict, "conflict"), signer.ErrNonceReused},
			{refuse(http.StatusUnprocessableEntity, "trade_refused"), venue.ErrRejected},
			{refuse(http.StatusLocked, "signing_refused"), venue.ErrRejected},
			{refuse(http.StatusNotFound, "not_found"), venue.ErrRejected},
			{refuse(http.StatusTooManyRequests, "rate_limited", "Retry-After", "1"), venue.ErrUpstream},
		}
		for _, tc := range cases {
			c, f, req := setup(t)
			f.replies = []func(*gin.Context){tc.reply}
			_, err := c.SignHyperliquid(ctx, req)
			require.ErrorIs(t, err, tc.want)
			require.Len(t, f.bodies, 1)
		}
	})

	t.Run("a coded refusal keeps the wallet's status and code", func(t *testing.T) {
		cases := []struct {
			status int
			code   string
			sent   int
		}{
			{http.StatusUnprocessableEntity, "builder_missing", 1},
			{http.StatusUnprocessableEntity, "trade_refused", 1},
			{http.StatusLocked, "signing_paused", 1},
			{http.StatusServiceUnavailable, "not_configured", 3},
		}
		for _, tc := range cases {
			c, f, req := setup(t)
			reply := refuse(tc.status, tc.code)
			f.replies = []func(*gin.Context){reply, reply, reply}
			_, err := c.SignHyperliquid(ctx, req)
			var refused venue.Refusal
			require.ErrorAs(t, err, &refused, tc.code)
			require.Equal(t, tc.status, refused.Status)
			require.Equal(t, tc.code, refused.Code)
			require.NotContains(t, refused.Message, "refused by the business's rules")
			require.Len(t, f.bodies, tc.sent, tc.code)
		}
	})

	t.Run("a transient refusal keeps its mark", func(t *testing.T) {
		for _, transient := range []bool{true, false} {
			c, f, req := setup(t)
			var headers []string
			if transient {
				headers = []string{httperror.TransientHeader, "true"}
			}
			f.replies = []func(*gin.Context){refuse(http.StatusUnprocessableEntity, "daily_turnover_exceeded", headers...)}
			_, err := c.SignHyperliquid(ctx, req)
			var refused venue.Refusal
			require.ErrorAs(t, err, &refused)
			require.Equal(t, transient, refused.Transient)
		}
	})

	t.Run("leverage above the cap carries the asset and cap", func(t *testing.T) {
		c, f, req := setup(t)
		f.replies = []func(*gin.Context){refuse(http.StatusUnprocessableEntity, signer.CodeLeverageAboveCap, headerLeverageAsset, "3", headerLeverageCap, "10")}
		_, err := c.SignHyperliquid(ctx, req)
		var above signer.LeverageAboveCapError
		require.ErrorAs(t, err, &above)
		require.Equal(t, 3, above.Asset)
		require.Equal(t, 10, above.Cap)
	})

	t.Run("a builder fee mismatch names the fee to carry, and it is kept for the account", func(t *testing.T) {
		c, f, req := setup(t)
		f.replies = []func(*gin.Context){refuse(http.StatusUnprocessableEntity, codeBuilderFee, headerBuilderAddress, "0xb1", headerBuilderFee, "37")}
		_, err := c.SignHyperliquid(ctx, req)
		var mismatch signer.BuilderFeeMismatchError
		require.ErrorAs(t, err, &mismatch)
		require.Equal(t, &signer.BuilderFee{Address: "0xb1", Fee: 37}, mismatch.Want)
		got, err := c.BuilderFor(ctx, req.Account)
		require.NoError(t, err)
		require.Equal(t, mismatch.Want, got)

		f.replies = []func(*gin.Context){refuse(http.StatusUnprocessableEntity, codeBuilderFee)}
		_, err = c.SignHyperliquid(ctx, req)
		require.ErrorAs(t, err, &mismatch)
		require.Nil(t, mismatch.Want, "no headers means carry no builder")
		f.replies = []func(*gin.Context){refuse(http.StatusUnprocessableEntity, codeBuilderFee, headerBuilderAddress, "0xb1", headerBuilderFee, "x")}
		_, err = c.SignHyperliquid(ctx, req)
		require.ErrorIs(t, err, venue.ErrUpstream)
	})

	t.Run("a signature from another key is refused", func(t *testing.T) {
		c, f, req := setup(t)
		other, err := crypto.GenerateKey()
		require.NoError(t, err)
		f.key = crypto.FromECDSA(other)
		_, err = c.SignHyperliquid(ctx, req)
		require.ErrorIs(t, err, venue.ErrUpstream)
	})

	t.Run("a token without the scope is refused as not configured", func(t *testing.T) {
		c, _, req := setup(t)
		c.http.Transport = auth.Transport(mustSigner(t), "ultrafinance-wallet-service", nil, ScopeRead)
		_, err := c.SignHyperliquid(ctx, req)
		require.ErrorIs(t, err, signer.ErrNotConfigured)
	})
}

// unsignedSolana builds an unsigned transaction paid for by account, as the Solana client sends it to be signed.
func unsignedSolana(t *testing.T, account sol.PublicKey) []byte {
	ix := computebudget.NewSetComputeUnitPriceInstruction(1).Build()
	tx, err := sol.NewTransaction([]sol.Instruction{ix}, sol.Hash{1}, sol.TransactionPayer(account))
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

// TestSignSolana checks the wallet client signs one venue's transactions through the wallet service, retries only what
// is safe to resend, checks the signed message is the account's and turns every refusal into the right error.
func TestSignSolana(t *testing.T) {
	ctx := context.Background()

	t.Run("signs for the venue and the transaction is the account's", func(t *testing.T) {
		c, f, _ := setup(t)
		account := f.solKey.PublicKey()
		unsigned := unsignedSolana(t, account)
		signed, err := c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsigned)
		require.NoError(t, err)
		_, err = c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsigned)
		require.NoError(t, err)
		require.Equal(t, 1, f.solLook, "the address's customer is looked up once")
		sum := sha256.Sum256(unsigned)
		require.JSONEq(t, `{"venue":"jupiter","account":"`+account.String()+`","transaction":"`+base64.StdEncoding.EncodeToString(unsigned)+`","request_id":"`+hex.EncodeToString(sum[:])+`"}`, f.bodies[0])
		require.Equal(t, f.bodies[0], f.bodies[1], "the same transaction is the same request")
		tx, err := sol.TransactionFromBytes(signed)
		require.NoError(t, err)
		require.NoError(t, tx.VerifySignatures())
	})

	t.Run("sends the order the venue put in the context", func(t *testing.T) {
		c, f, _ := setup(t)
		f.venues = []string{"jupiter", "world", "phoenix"}
		account := f.solKey.PublicKey()
		tests := []struct {
			name     string
			venue    venue.Name
			trade    signer.TradeInfo
			expected string
		}{
			{name: "buy", venue: venue.Jupiter, trade: signer.Swap("NVDAx/USDC", "25.5"), expected: `"market":"NVDAx/USDC","notional_usdc":"25.5"`},
			{name: "sell", venue: venue.World, trade: signer.Swap("WILL-X-YES", "0"), expected: `"market":"WILL-X-YES","notional_usdc":"0"`},
			{name: "phoenix opening order", venue: venue.Phoenix, trade: signer.PerpOrder("SOL", "5", "101", false), expected: `"market":"SOL","leverage":"5","notional_usdc":"101"`},
			{name: "phoenix closing order", venue: venue.Phoenix, trade: signer.PerpOrder("SOL", "5", "", true), expected: `"market":"SOL","leverage":"5","reduce_only":true`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				unsigned := unsignedSolana(t, account)
				_, err := c.Solana(tt.venue).SignTransaction(signer.WithTrade(ctx, tt.trade), account.String(), unsigned)
				require.NoError(t, err)
				sum := sha256.Sum256(unsigned)
				require.JSONEq(t, `{"venue":"`+string(tt.venue)+`","account":"`+account.String()+`","transaction":"`+base64.StdEncoding.EncodeToString(unsigned)+`","request_id":"`+hex.EncodeToString(sum[:])+`",`+tt.expected+`}`, f.bodies[len(f.bodies)-1])
			})
		}
	})

	t.Run("sends the collateral move the venue put in the context", func(t *testing.T) {
		c, f, _ := setup(t)
		f.venues = []string{"jupiter", "phoenix"}
		account := f.solKey.PublicKey()
		unsigned := unsignedSolana(t, account)
		move := signer.WithCollateral(ctx, signer.Collateral{Kind: signer.CollateralWithdraw, Amount: "5000000"})
		_, err := c.Solana(venue.Phoenix).SignTransaction(move, account.String(), unsigned)
		require.NoError(t, err)
		sum := sha256.Sum256(unsigned)
		require.JSONEq(t, `{"venue":"phoenix","account":"`+account.String()+`","transaction":"`+base64.StdEncoding.EncodeToString(unsigned)+`","request_id":"`+hex.EncodeToString(sum[:])+`","collateral":{"kind":"withdraw","amount":"5000000"}}`, f.bodies[len(f.bodies)-1])
	})

	t.Run("a venue the address does not trade on is looked up again, then refused", func(t *testing.T) {
		c, f, _ := setup(t)
		account := f.solKey.PublicKey()
		_, err := c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.NoError(t, err)
		_, err = c.Solana(venue.Phoenix).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.ErrorIs(t, err, venue.ErrRejected)
		require.Equal(t, 2, f.solLook)
		f.mu.Lock()
		f.venues = []string{"jupiter", "phoenix"}
		f.mu.Unlock()
		_, err = c.Solana(venue.Phoenix).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.NoError(t, err)
		require.Contains(t, f.bodies[len(f.bodies)-1], `"venue":"phoenix"`)
	})

	t.Run("a 5xx is resent with the identical body", func(t *testing.T) {
		c, f, _ := setup(t)
		f.replies = []func(*gin.Context){refuse(http.StatusInternalServerError, "internal"), refuse(http.StatusBadGateway, "privy_unavailable")}
		account := f.solKey.PublicKey()
		_, err := c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.NoError(t, err)
		require.Len(t, f.bodies, 3)
		require.Equal(t, f.bodies[0], f.bodies[1])
		require.Equal(t, f.bodies[0], f.bodies[2])
	})

	t.Run("refusals are mapped and never resent", func(t *testing.T) {
		cases := []struct {
			reply func(*gin.Context)
			want  error
		}{
			{refuse(http.StatusConflict, "conflict"), venue.ErrRejected},
			{refuse(http.StatusUnprocessableEntity, "program_not_allowed"), venue.ErrRejected},
			{refuse(http.StatusLocked, "signing_refused"), venue.ErrRejected},
			{refuse(http.StatusNotFound, "not_found"), venue.ErrRejected},
			{refuse(http.StatusTooManyRequests, "rate_limited", "Retry-After", "1"), venue.ErrUpstream},
		}
		for _, tc := range cases {
			c, f, _ := setup(t)
			f.replies = []func(*gin.Context){tc.reply}
			account := f.solKey.PublicKey()
			_, err := c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, signer.ErrNonceReused)
			require.Len(t, f.bodies, 1)
		}
	})

	t.Run("a changed message, another key or a wrong signature is refused", func(t *testing.T) {
		c, f, _ := setup(t)
		account := f.solKey.PublicKey()
		f.alter = true
		_, err := c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.ErrorIs(t, err, venue.ErrUpstream)

		f.alter = false
		f.solKey = sol.NewWallet().PrivateKey
		_, err = c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.ErrorIs(t, err, venue.ErrUpstream)

		f.replies = []func(*gin.Context){func(c *gin.Context) {
			c.JSON(http.StatusOK, gin.H{"transaction": "not base64!", "signature": "x"})
		}}
		_, err = c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsignedSolana(t, account))
		require.ErrorIs(t, err, venue.ErrUpstream)
	})

	t.Run("a signature the transaction does not carry is refused", func(t *testing.T) {
		c, f, _ := setup(t)
		account := f.solKey.PublicKey()
		unsigned := unsignedSolana(t, account)
		f.replies = []func(*gin.Context){func(gc *gin.Context) {
			tx, err := sol.TransactionFromBytes(unsigned)
			require.NoError(t, err)
			msg, err := tx.Message.MarshalBinary()
			require.NoError(t, err)
			sig, err := f.solKey.Sign(msg)
			require.NoError(t, err)
			tx.Signatures = []sol.Signature{sig}
			signed, err := tx.MarshalBinary()
			require.NoError(t, err)
			gc.JSON(http.StatusOK, gin.H{"transaction": base64.StdEncoding.EncodeToString(signed), "signature": sol.Signature{7}.String()})
		}}
		_, err := c.Solana(venue.Jupiter).SignTransaction(ctx, account.String(), unsigned)
		require.ErrorIs(t, err, venue.ErrUpstream)
	})
}

// TestSpotFeeFor checks the address's spot fee comes from the Solana lookup and is read again once it is old.
func TestSpotFeeFor(t *testing.T) {
	ctx := context.Background()
	c, f, _ := setup(t)
	f.spotFee = 25
	account := f.solKey.PublicKey().String()
	got, err := c.SpotFeeFor(ctx, account)
	require.NoError(t, err)
	require.Equal(t, 25, got)
	_, err = c.SpotFeeFor(ctx, account)
	require.NoError(t, err)
	require.Equal(t, 1, f.solLook, "kept while fresh")

	f.mu.Lock()
	f.spotFee = 0
	f.mu.Unlock()
	o, _ := c.solana.Load(account)
	c.solana.Store(account, cachedSolana{owner: o.(cachedSolana).owner, at: time.Now().Add(-builderTTL)})
	got, err = c.SpotFeeFor(ctx, account)
	require.NoError(t, err)
	require.Zero(t, got, "an old fee is read again")
	require.Equal(t, 2, f.solLook)
	_, err = c.Solana(venue.Jupiter).SignTransaction(ctx, account, unsignedSolana(t, f.solKey.PublicKey()))
	require.NoError(t, err)
	require.Equal(t, 2, f.solLook, "signing reuses the business and customer")
}

// TestBuilderFor checks the account's builder fee comes from the lookup and is read again once it is old.
func TestBuilderFor(t *testing.T) {
	ctx := context.Background()
	c, f, req := setup(t)
	f.builder = gin.H{"address": "0xb1", "fee": 50}
	got, err := c.BuilderFor(ctx, req.Account)
	require.NoError(t, err)
	require.Equal(t, &signer.BuilderFee{Address: "0xb1", Fee: 50}, got)
	_, err = c.BuilderFor(ctx, req.Account)
	require.NoError(t, err)
	require.Equal(t, 1, f.lookups, "kept while fresh")

	f.mu.Lock()
	f.builder = nil
	f.mu.Unlock()
	c.builders.Store(strings.ToLower(req.Account), cachedBuilder{fee: got, at: time.Now().Add(-builderTTL)})
	got, err = c.BuilderFor(ctx, req.Account)
	require.NoError(t, err)
	require.Nil(t, got, "an old fee is read again")
	require.Equal(t, 2, f.lookups)
	_, err = c.SignHyperliquid(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, f.lookups, "signing reuses the business and customer")
}

// TestConfig checks the wallet settings are refused when unsafe and optional when unset.
func TestConfig(t *testing.T) {
	ok := Config{URL: "https://wallet.internal", Audience: "w", Timeout: time.Second, Retries: 2, Backoff: time.Millisecond}
	require.NoError(t, ok.Validate())
	require.NoError(t, Config{}.Validate())
	for _, bad := range []string{"http://wallet.internal", "https://user:pw@wallet.internal", "https://wallet.internal?x=1", "wallet"} {
		c := ok
		c.URL = bad
		require.Error(t, c.Validate(), bad)
	}
	c := ok
	c.URL = "http://localhost:8081"
	require.NoError(t, c.Validate())
	c.Retries = 9
	require.Error(t, c.Validate())
	_, err := New(ok, nil, nil)
	require.ErrorIs(t, err, signer.ErrNotConfigured)
}

// TestRetryWaitIsCapped checks the pause between wallet retries doubles from the configured backoff and never passes maxRetryWait.
func TestRetryWaitIsCapped(t *testing.T) {
	c := &Client{backoff: time.Second}
	var got []time.Duration
	for attempt := 1; attempt <= 6; attempt++ {
		got = append(got, c.retryWait(attempt))
	}
	require.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, maxRetryWait, maxRetryWait, maxRetryWait}, got)
	c.backoff = time.Hour
	require.Equal(t, maxRetryWait, c.retryWait(1))
	c.backoff = 200 * time.Millisecond
	require.Equal(t, 3200*time.Millisecond, c.retryWait(5))
}

// ownership answers whether an address is app 7's customer wallet, comparing EVM addresses case-insensitively; app
// 500 answers as a broken wallet does.
func (f *fakeWallet) ownership(c *gin.Context) {
	if reply := f.next(nil); reply != nil {
		reply(c)
		return
	}
	if c.Param("app_id") == "7" && strings.EqualFold(c.Param("address"), f.account) {
		c.JSON(http.StatusOK, gin.H{"customer_id": "0196c0de-0000-7000-8000-000000000001", "address": f.account})
		return
	}
	c.JSON(http.StatusNotFound, gin.H{"error": gin.H{"code": "account_not_found", "message": "not found"}})
}

// TestAccountOf checks the ownership call names the customer only for the app's own customer wallet, says no on a 404, reads an older reply without policy fields as no policy, decodes the tier, country and trading policy of a newer one, and errors on every other answer so callers refuse instead of guessing.
func TestAccountOf(t *testing.T) {
	ctx := context.Background()
	c, f, req := setup(t)
	open := Trading{SpotEnabled: true, PerpsEnabled: true}
	acct, owned, err := c.AccountOf(ctx, 7, strings.ToLower(req.Account))
	require.NoError(t, err)
	require.True(t, owned)
	require.Equal(t, Account{CustomerID: "0196c0de-0000-7000-8000-000000000001", Trading: open}, acct, "an older wallet reply means no policy")
	_, owned, err = c.AccountOf(ctx, 8, req.Account)
	require.NoError(t, err)
	require.False(t, owned, "another app's customer")
	_, owned, err = c.AccountOf(ctx, 7, "0x0000000000000000000000000000000000000001")
	require.NoError(t, err)
	require.False(t, owned)
	_, owned, err = c.AccountOf(ctx, 0, req.Account)
	require.NoError(t, err)
	require.False(t, owned, "no app is never asked about")

	f.replies = []func(*gin.Context){func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"customer_id": "c1", "address": req.Account, "tier": 2, "country": "NG", "trading": gin.H{
			"spot_enabled": true, "perps_enabled": false, "max_leverage": "20", "leverage_caps": gin.H{"crypto": "50"}, "blocked": "perps", "venue_pins": gin.H{"perps": "phoenix"},
		}})
	}}
	acct, owned, err = c.AccountOf(ctx, 7, req.Account)
	require.NoError(t, err)
	require.True(t, owned)
	require.Equal(t, Account{CustomerID: "c1", Tier: 2, Country: "NG", Trading: Trading{
		SpotEnabled: true, MaxLeverage: "20", LeverageCaps: map[string]string{"crypto": "50"}, Blocked: BlockedPerps, VenuePins: map[string]string{ProductPerps: "phoenix"},
	}}, acct)
	f.replies = []func(*gin.Context){func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"customer_id": "c1", "tier": 1, "country": nil, "trading": gin.H{"spot_enabled": true, "perps_enabled": true, "max_leverage": nil, "blocked": ""}})
	}}
	acct, _, err = c.AccountOf(ctx, 7, req.Account)
	require.NoError(t, err)
	require.Equal(t, Account{CustomerID: "c1", Tier: 1, Trading: open}, acct, "nulls mean no country and no cap")

	f.replies = []func(*gin.Context){refuse(http.StatusInternalServerError, "boom"), refuse(http.StatusInternalServerError, "boom"), refuse(http.StatusInternalServerError, "boom")}
	_, _, err = c.AccountOf(ctx, 7, req.Account)
	require.ErrorIs(t, err, venue.ErrUpstream)
	f.replies = []func(*gin.Context){refuse(http.StatusForbidden, "forbidden")}
	_, _, err = c.AccountOf(ctx, 7, req.Account)
	require.ErrorIs(t, err, signer.ErrNotConfigured)
	f.replies = []func(*gin.Context){func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{}) }}
	_, _, err = c.AccountOf(ctx, 7, req.Account)
	require.ErrorIs(t, err, venue.ErrUpstream, "a yes must name the customer")
}

// mustSigner returns the routing service's token signer with a fresh key, which the fake wallet does not trust.
func mustSigner(t *testing.T) *auth.Signer {
	seed := make([]byte, ed25519.SeedSize)
	_, err := rand.Read(seed)
	require.NoError(t, err)
	s, err := auth.NewSigner("ultrafinance-routing-service", base64.StdEncoding.EncodeToString(seed), "k2")
	require.NoError(t, err)
	return s
}

// jsonInt writes n as a JSON number.
func jsonInt(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// fills answers the venue-fills route with one booked swap for the asked venue, account and limit, or 400 for an unknown venue.
func (f *fakeWallet) fills(c *gin.Context) {
	if c.Query("venue") == "bad" {
		c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"code": "bad_request", "message": "unknown venue"}})
		return
	}
	c.JSON(http.StatusOK, gin.H{"fills": []gin.H{{"venue": c.Query("venue"), "symbol": "SOL/USDC", "side": "buy", "size": "0.250000", "price": "180.5", "fee": "0.05",
		"order_id": "sig1", "trade_id": c.Query("account") + ":" + c.Query("limit"), "filled_at": "2026-12-09T10:00:00Z"}}})
}

// TestRecordedFills checks booked fills are read from the wallet service in the shared fill shape, and its refusals come back as errors.
func TestRecordedFills(t *testing.T) {
	client, _, _ := setup(t)
	fills, err := client.RecordedFills(context.Background(), venue.Jupiter, "Acct1", 25)
	require.NoError(t, err)
	require.Equal(t, []venue.Fill{{Venue: venue.Jupiter, Symbol: "SOL/USDC", OrderID: "sig1", TradeID: "Acct1:25", Side: venue.Buy, Price: "180.5", Size: "0.250000", Fee: "0.05", Time: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)}}, fills)
	_, err = client.RecordedFills(context.Background(), "bad", "Acct1", 25)
	require.Error(t, err)
}
