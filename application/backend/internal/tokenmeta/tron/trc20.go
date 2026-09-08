// Package tron describes a TRC-20 token by asking the contract itself, over
// the same node connection the runtime scans with.
package tron

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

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

// zeroOwner is the zero address (T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb) in
// Tron's 21-byte form: a constant call needs an owner, and it need not hold
// anything.
var zeroOwner = append([]byte{0x41}, make([]byte, 20)...)

// describeTimeout bounds the node calls together, so a hung node cannot pin
// the operator's request.
const describeTimeout = 20 * time.Second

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

	word, err := d.call(ctx, target, tokenmeta.SelectorDecimals)
	if err != nil {
		return none, err
	}
	decimals, ok := tokenmeta.DecodeUint8(word)
	if !ok {
		return none, fmt.Errorf("%w: %s does not answer decimals()", tokenmeta.ErrNotAToken, canonical)
	}
	symbol, err := d.call(ctx, target, tokenmeta.SelectorSymbol)
	if err != nil {
		return none, err
	}
	name, err := d.call(ctx, target, tokenmeta.SelectorName)
	if err != nil {
		return none, err
	}
	return tokenmeta.Description{
		Standard: models.AssetStandardTronTRC20, Contract: canonical,
		Name: tokenmeta.DecodeString(name), Symbol: tokenmeta.DecodeString(symbol), Decimals: decimals,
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
