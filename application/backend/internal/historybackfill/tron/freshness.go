package tron

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/grpc"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

type AccountReader interface {
	GetAccount(ctx context.Context, in *core.Account, opts ...grpc.CallOption) (*core.Account, error)
}

type FloorBlocks interface {
	GetBlockByNum(ctx context.Context, number int64) (*api.BlockExtention, error)
}

// Fresh: no account, or one activated after the floor. java-tron stamps a new account with the newest applied
// block's time, and a block's transactions run before it is applied, so an activation in block A reads A-1's time:
// at or after the floor block's own time only when A follows the floor.
type Freshness struct {
	accounts AccountReader
	blocks   FloorBlocks
}

var _ historybackfill.FreshnessProbe = (*Freshness)(nil)

func NewFreshness(accounts AccountReader, blocks FloorBlocks) (*Freshness, error) {
	if accounts == nil || blocks == nil {
		return nil, errors.New("Tron freshness probe requires the node's accounts and blocks")
	}
	return &Freshness{accounts: accounts, blocks: blocks}, nil
}

func (f *Freshness) Fresh(ctx context.Context, address string, floor int64) error {
	owner, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		return historybackfill.PermanentFailure("history_tron_invalid_wallet", err)
	}
	account, err := f.accounts.GetAccount(ctx, &core.Account{Address: owner.Bytes()})
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_tron", err)
	}
	if len(account.GetAddress()) == 0 {
		return nil
	}
	block, err := f.blocks.GetBlockByNum(ctx, floor)
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_tron", err)
	}
	raw := block.GetBlockHeader().GetRawData()
	if raw == nil || raw.GetNumber() != floor || raw.GetTimestamp() <= 0 {
		return historybackfill.ProbeUnavailable(ctx, "history_tron", fmt.Errorf("the node has no block %d", floor))
	}
	if account.GetCreateTime() >= raw.GetTimestamp() {
		return nil
	}
	return historybackfill.UsedBefore(fmt.Errorf("the Tron account %s was activated at %d ms, before block %d at %d ms",
		address, account.GetCreateTime(), floor, raw.GetTimestamp()))
}
