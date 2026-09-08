// Package tron describes a TRC-20 token by asking the contract itself, over
// the same node connection the runtime scans with.
package tron

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/grpc"

	"fiatless/internal/assets"
	"fiatless/internal/models"
	"fiatless/internal/tokenmeta"
	"fiatless/pkg/blockchains/tron/address"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"
)

// ConstantCaller is the two node calls a description needs, in the shape of
// api.WalletClient so a TronClient's GetRawClient() satisfies it.
type ConstantCaller interface {
	GetContract(ctx context.Context, in *api.BytesMessage, opts ...grpc.CallOption) (*core.SmartContract, error)
	TriggerConstantContract(ctx context.Context, in *core.TriggerSmartContract, opts ...grpc.CallOption) (*api.TransactionExtention, error)
}

// The first four bytes of keccak256 of each TRC-20 getter's signature.
const (
	selectorDecimals = "313ce567" // decimals()
	selectorSymbol   = "95d89b41" // symbol()
	selectorName     = "06fdde03" // name()
)

// zeroOwner is the zero address (T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb) in
// Tron's 21-byte form: a constant call needs an owner, and it need not hold
// anything.
var zeroOwner = append([]byte{0x41}, make([]byte, 20)...)

// describeTimeout bounds the node calls together, so a hung node cannot pin
// the operator's request.
const describeTimeout = 20 * time.Second

// maxStringBytes caps a name or symbol; anything longer is not one.
const maxStringBytes = 100

// TRC20Describer is a tokenmeta.Describer for one Tron network.
type TRC20Describer struct{ caller ConstantCaller }

func NewTRC20Describer(caller ConstantCaller) *TRC20Describer {
	return &TRC20Describer{caller: caller}
}

// Describe validates the address through the constructor admission keys with,
// so what it accepts is exactly what admission can key, then asks the
// contract. decimals() is required; name() and symbol() are best effort.
func (d *TRC20Describer) Describe(ctx context.Context, contract string) (tokenmeta.Description, error) {
	var none tokenmeta.Description
	asset, err := assets.NewTronTRC20(strings.TrimSpace(contract))
	if err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	canonical := strings.TrimPrefix(asset.Key().String(), "tron:trc20:")
	target, err := address.NewTronAddressFromBase58(canonical)
	if err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	ctx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()

	found, err := d.caller.GetContract(ctx, &api.BytesMessage{Value: target.Bytes()})
	if err != nil {
		return none, fmt.Errorf("tron node: get contract: %w", err)
	}
	// A node answers an empty message, not an error, for an address that
	// holds no contract.
	if len(found.GetContractAddress()) == 0 && len(found.GetBytecode()) == 0 {
		return none, fmt.Errorf("%w: no contract at %s", tokenmeta.ErrNotAToken, canonical)
	}

	word, err := d.call(ctx, target, selectorDecimals)
	if err != nil {
		return none, err
	}
	decimals, ok := decodeUint8(word)
	if !ok {
		return none, fmt.Errorf("%w: %s does not answer decimals()", tokenmeta.ErrNotAToken, canonical)
	}
	symbol, err := d.call(ctx, target, selectorSymbol)
	if err != nil {
		return none, err
	}
	name, err := d.call(ctx, target, selectorName)
	if err != nil {
		return none, err
	}
	return tokenmeta.Description{
		Standard: models.AssetStandardTronTRC20, Contract: canonical,
		Name: decodeString(name), Symbol: decodeString(symbol), Decimals: decimals,
	}, nil
}

// call runs one constant getter and returns the contract's answer, or nil when
// it gave none (reverted, no such function, empty return). A node error is an
// error: it says nothing about the token.
func (d *TRC20Describer) call(ctx context.Context, target *address.TronAddress, selector string) ([]byte, error) {
	data, err := hex.DecodeString(selector)
	if err != nil {
		return nil, err
	}
	reply, err := d.caller.TriggerConstantContract(ctx, &core.TriggerSmartContract{
		OwnerAddress:    zeroOwner,
		ContractAddress: target.Bytes(),
		Data:            data,
	})
	if err != nil {
		return nil, fmt.Errorf("tron node: constant call %s: %w", selector, err)
	}
	if reply.GetResult() != nil && !reply.GetResult().GetResult() {
		return nil, nil
	}
	if results := reply.GetConstantResult(); len(results) > 0 {
		return results[0], nil
	}
	return nil, nil
}

// decodeUint8 reads a uint8 ABI word: exactly 32 bytes, the value in the last
// one and nothing above it. A missing, short or oversized answer is not a
// decimals value.
func decodeUint8(word []byte) (int, bool) {
	if len(word) != 32 {
		return 0, false
	}
	for _, b := range word[:31] {
		if b != 0 {
			return 0, false
		}
	}
	return int(word[31]), true
}

// decodeString reads an ABI string: dynamic (offset, length, bytes) first,
// then bytes32 for the tokens that predate the standard. Anything that is not
// printable UTF-8 of at most maxStringBytes is not a name, and yields "".
func decodeString(word []byte) string {
	if len(word) >= 64 {
		offset, ok := wordInt(word[:32])
		if !ok || offset+32 > len(word) {
			return ""
		}
		length, ok := wordInt(word[offset : offset+32])
		if !ok || offset+32+length > len(word) {
			return ""
		}
		return printable(word[offset+32 : offset+32+length])
	}
	if len(word) == 32 {
		return printable(bytes.TrimRight(word, "\x00"))
	}
	return ""
}

// wordInt reads a 32-byte word as a small non-negative int; a word with any
// of its upper 28 bytes set is too large to index a return buffer.
func wordInt(word []byte) (int, bool) {
	for _, b := range word[:28] {
		if b != 0 {
			return 0, false
		}
	}
	return int(binary.BigEndian.Uint32(word[28:])), true
}

func printable(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if text == "" || len(text) > maxStringBytes || !utf8.ValidString(text) ||
		strings.IndexFunc(text, unicode.IsControl) != -1 {
		return ""
	}
	return text
}
