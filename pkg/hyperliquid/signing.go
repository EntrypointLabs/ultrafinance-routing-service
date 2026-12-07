package hyperliquid

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/EntrypointLabs/ultrafinance-routing-service/pkg/signer"
)

// signature is a signature split into the three parts Hyperliquid expects.
type signature struct {
	R string `json:"r"`
	S string `json:"s"`
	V int    `json:"v"`
}

// typedField is one named, typed field in a structured message to be signed.
type typedField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// typedDomain identifies which app and chain a signed message is meant for.
type typedDomain struct {
	Name              string `json:"name"`
	Version           string `json:"version"`
	ChainID           int64  `json:"chainId"`
	VerifyingContract string `json:"verifyingContract"`
}

// typedData is a full structured message ready to be signed by a wallet.
type typedData struct {
	Types       map[string][]typedField `json:"types"`
	PrimaryType string                  `json:"primaryType"`
	Domain      typedDomain             `json:"domain"`
	Message     map[string]any          `json:"message"`
}

// PackAction encodes a trading action as the msgpack bytes Hyperliquid hashes, keeping the field order of the value given.
func PackAction(action any) ([]byte, error) {
	var buf bytes.Buffer
	enc := msgpack.NewEncoder(&buf)
	enc.UseCompactInts(true)
	if err := enc.Encode(action); err != nil {
		return nil, fmt.Errorf("hyperliquid: msgpack action: %w", err)
	}
	return buf.Bytes(), nil
}

// PackedActionHash returns the fingerprint Hyperliquid signs for already packed action bytes, a nonce and an optional vault.
func PackedActionHash(packed []byte, vaultAddress string, nonce int64) []byte {
	buf := append([]byte{}, packed...)
	buf = binary.BigEndian.AppendUint64(buf, uint64(nonce))
	if vaultAddress == "" {
		buf = append(buf, 0)
	} else {
		buf = append(buf, 1)
		buf = append(buf, common.HexToAddress(vaultAddress).Bytes()...)
	}
	return crypto.Keccak256(buf)
}

// PhantomAgentTypedData builds the structured message that Hyperliquid asks wallets to sign for a trading action.
func PhantomAgentTypedData(connectionID []byte, mainnet bool) ([]byte, error) {
	source := "b"
	if mainnet {
		source = "a"
	}
	return json.Marshal(typedData{
		Types: map[string][]typedField{
			"EIP712Domain": {
				{Name: "name", Type: "string"},
				{Name: "version", Type: "string"},
				{Name: "chainId", Type: "uint256"},
				{Name: "verifyingContract", Type: "address"},
			},
			"Agent": {
				{Name: "source", Type: "string"},
				{Name: "connectionId", Type: "bytes32"},
			},
		},
		PrimaryType: "Agent",
		Domain: typedDomain{
			Name:              "Exchange",
			Version:           "1",
			ChainID:           1337,
			VerifyingContract: common.Address{}.Hex(),
		},
		Message: map[string]any{
			"source":       source,
			"connectionId": hexutil.Encode(connectionID),
		},
	})
}

// signL1Action has the customer's wallet sign a trading action, through the wallet service, so Hyperliquid will accept it.
func (c *Client) signL1Action(ctx context.Context, account string, action any, nonce int64) (signature, error) {
	packed, err := PackAction(action)
	if err != nil {
		return signature{}, err
	}
	payload, err := PhantomAgentTypedData(PackedActionHash(packed, "", nonce), c.mainnet)
	if err != nil {
		return signature{}, err
	}
	sig, err := c.signer.SignHyperliquid(ctx, signer.HyperliquidRequest{Account: account, Action: packed, Nonce: nonce, TypedData: payload})
	if err != nil {
		return signature{}, err
	}
	return signature{R: sig.R, S: sig.S, V: sig.V}, nil
}
