package solanatest

import (
	"context"
	"errors"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// LatestBlockhash answers getLatestBlockhash as a node at tip does: the newest block at or below it, named by its slot
// and its own blockhash.
func LatestBlockhash(ctx context.Context, tip uint64, getBlock GetBlock) (*solanarpc.GetLatestBlockhashResult, error) {
	for slot := tip; ; slot-- {
		block, err := getBlock(ctx, slot, &solanarpc.GetBlockOpts{TransactionDetails: solanarpc.TransactionDetailsNone})
		if err == nil && block != nil {
			latest := &solanarpc.GetLatestBlockhashResult{Value: &solanarpc.LatestBlockhashResult{
				Blockhash: block.Blockhash,
			}}
			latest.Context.Slot = slot
			return latest, nil
		}
		if slot == 0 {
			return nil, errors.New("solanatest: no block at or below the tip")
		}
	}
}
