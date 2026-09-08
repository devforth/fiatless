// Package evm describes an ERC-20 token by asking the contract itself, over
// the same JSON-RPC connection the runtime scans with.
package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"fiatless/internal/assets"
	"fiatless/internal/models"
	"fiatless/internal/tokenmeta"
)

// Caller is the one node call a description needs: the raw JSON-RPC method
// the canonical source already uses (chainevm.RawRPC), so an
// *eth_client.EthereumClient satisfies it.
type Caller interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

// describeTimeout bounds the node calls together, so a hung node cannot pin
// the operator's request.
const describeTimeout = 20 * time.Second

// revertErrorCode is the JSON-RPC error code geth gives an eth_call whose
// execution reverted; other nodes reuse -32000 with "execution reverted" in
// the message, so the message is checked too.
const revertErrorCode = 3

// ERC20Describer is a tokenmeta.Describer for one EVM network.
type ERC20Describer struct{ caller Caller }

func NewERC20Describer(caller Caller) *ERC20Describer {
	return &ERC20Describer{caller: caller}
}

// Describe validates the address through the constructor admission keys with,
// so what it accepts is exactly what admission can key, then asks the
// contract. decimals() is required; name() and symbol() are best effort.
func (d *ERC20Describer) Describe(ctx context.Context, contract string) (tokenmeta.Description, error) {
	var none tokenmeta.Description
	asset, err := assets.NewEVMERC20(strings.TrimSpace(contract))
	if err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	canonical := strings.TrimPrefix(asset.Key().String(), "evm:erc20:")
	ctx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()

	// An address with no code is an account, not a contract; eth_call on it
	// would answer empty for every selector and read like a broken token.
	var code hexutil.Bytes
	if err := d.caller.CallContext(ctx, &code, "eth_getCode", canonical, "latest"); err != nil {
		return none, fmt.Errorf("evm node: eth_getCode: %w", err)
	}
	if len(code) == 0 {
		return none, fmt.Errorf("%w: no contract at %s", tokenmeta.ErrNotAToken, canonical)
	}

	word, err := d.call(ctx, canonical, tokenmeta.SelectorDecimals)
	if err != nil {
		return none, err
	}
	decimals, ok := tokenmeta.DecodeUint8(word)
	if !ok {
		return none, fmt.Errorf("%w: %s does not answer decimals()", tokenmeta.ErrNotAToken, canonical)
	}
	symbol, err := d.call(ctx, canonical, tokenmeta.SelectorSymbol)
	if err != nil {
		return none, err
	}
	name, err := d.call(ctx, canonical, tokenmeta.SelectorName)
	if err != nil {
		return none, err
	}
	return tokenmeta.Description{
		Standard: models.AssetStandardEVMERC20, Contract: canonical,
		Name: tokenmeta.DecodeString(name), Symbol: tokenmeta.DecodeString(symbol), Decimals: decimals,
	}, nil
}

// call runs one getter through eth_call and returns the contract's answer, or
// nil when it gave none (reverted, no such function, empty return). A node
// error is an error: it says nothing about the token.
func (d *ERC20Describer) call(ctx context.Context, contract, selector string) ([]byte, error) {
	var out hexutil.Bytes
	err := d.caller.CallContext(ctx, &out, "eth_call",
		map[string]any{"to": contract, "data": "0x" + selector}, "latest")
	if err != nil {
		if reverted(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("evm node: eth_call %s: %w", selector, err)
	}
	return out, nil
}

// reverted reports whether an eth_call error is the contract's own refusal
// rather than the node's failure to answer.
func reverted(err error) bool {
	var coded gethrpc.Error
	if errors.As(err, &coded) && coded.ErrorCode() == revertErrorCode {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "revert")
}
