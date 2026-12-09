package solana

import (
	"context"
	"errors"
	"fmt"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

type Balances interface {
	GetBalance(ctx context.Context, account solanago.PublicKey, commitment solanarpc.CommitmentType) (
		*solanarpc.GetBalanceResult, error)
}

const (
	freshnessPageSize = maximumPageSize
	freshnessPages    = 4
)

// Fresh: no signature at or below the floor, and no account that no listed signature explains. A first deposit
// creates the account after the floor; an account with no signature at all is older than the node's address index.
type Freshness struct {
	index    Discovery
	balances Balances
}

var _ historybackfill.FreshnessProbe = (*Freshness)(nil)

func NewFreshness(index Discovery, balances Balances) (*Freshness, error) {
	if index == nil || balances == nil {
		return nil, errors.New("Solana freshness probe requires the node's address index and balances")
	}
	return &Freshness{index: index, balances: balances}, nil
}

func (f *Freshness) Fresh(ctx context.Context, address string, floor int64) error {
	account, err := solanago.PublicKeyFromBase58(address)
	if err != nil {
		return historybackfill.PermanentFailure("history_solana_invalid_wallet", err)
	}
	signed, before := false, ""
	for range freshnessPages {
		page, err := f.index.SlotsForAddress(ctx, address, before, freshnessPageSize)
		if err != nil {
			return historybackfill.ProbeUnavailable(ctx, "history_solana", err)
		}
		for _, slot := range page.Slots {
			if slot <= floor {
				return historybackfill.UsedBefore(fmt.Errorf(
					"%s has a transaction at slot %d, at or below the floor %d", address, slot, floor))
			}
			signed = true
		}
		if page.Exhausted || len(page.Slots) == 0 {
			if signed {
				return nil
			}
			balance, err := f.balances.GetBalance(ctx, account, solanarpc.CommitmentFinalized)
			if err == nil && balance == nil {
				err = errors.New("the node answered no balance")
			}
			if err != nil {
				return historybackfill.ProbeUnavailable(ctx, "history_solana", err)
			}
			if balance.Value != 0 {
				return historybackfill.UsedBefore(fmt.Errorf(
					"%s holds %d lamports and no transaction the node lists explains them", address, balance.Value))
			}
			return nil
		}
		before = page.Next
	}
	return historybackfill.PermanentFailure("history_solana_address_too_busy", fmt.Errorf(
		"%s has more than %d transactions above the floor %d", address, freshnessPages*freshnessPageSize, floor))
}
