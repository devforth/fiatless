package evm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/tokenmeta"
)

type Caller interface {
	CallContext(ctx context.Context, result any, method string, args ...any) error
}

const describeTimeout = 20 * time.Second

// geth's code for a reverted eth_call; other nodes use -32000 with "execution reverted", so the message is checked too.
const revertErrorCode = 3

type ERC20Describer struct{ caller Caller }

func NewERC20Describer(caller Caller) *ERC20Describer {
	return &ERC20Describer{caller: caller}
}

func (d *ERC20Describer) Describe(ctx context.Context, contract string) (tokenmeta.Description, error) {
	var none tokenmeta.Description
	asset, err := assets.NewEVMERC20(strings.TrimSpace(contract))
	if err != nil {
		return none, fmt.Errorf("%w: %v", tokenmeta.ErrInvalidContract, err)
	}
	canonical := strings.TrimPrefix(asset.Key().String(), "evm:erc20:")
	ctx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()

	// eth_call on a codeless account answers empty for every selector, so check for code first.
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

// nil when the contract gave no answer; a node error stays an error, it says nothing about the token.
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

func reverted(err error) bool {
	var coded gethrpc.Error
	if errors.As(err, &coded) && coded.ErrorCode() == revertErrorCode {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "revert")
}
