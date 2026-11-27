package sweeps

import (
	"context"
	"math/big"
)

// A source's balance at a Tron or Solana node's head, which serves no historical state: refused, never clamped, below
// what the ledger confirmed, since a lower head means the ledger believes in money the chain does not show.
func ReadHead(
	ctx context.Context, network ReferenceNetwork, node ReferenceNode, read func(context.Context) (*big.Int, error),
	confirmed *big.Int, nodeErr, behindErr error,
) (*big.Int, error) {
	if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, nodeErr); err != nil {
		return nil, err
	}
	head, err := read(ctx)
	if err != nil {
		return nil, err
	}
	if !validAtomic(head) {
		return nil, nodeErr
	}
	head = new(big.Int).Set(head)
	if !HeadCovers(head, confirmed) {
		return nil, behindErr
	}
	return head, nil
}

// A token source's head balances. Only the token is held to what the ledger confirmed: the native moves with top-ups
// and earlier fees. held, where not nil, reads all the source holds of the token beyond what token reads and the sweep
// moves (Solana's other token accounts): the source is not behind while that covers the ledger.
func ReadHeadToken(
	ctx context.Context, network ReferenceNetwork, node ReferenceNode,
	token, held, native func(context.Context) (*big.Int, error), confirmed *big.Int, nodeErr, behindErr error,
) (*big.Int, *big.Int, error) {
	if err := identifyReference(ctx, network.BlockchainID, network.Reference, node, nodeErr); err != nil {
		return nil, nil, err
	}
	tokenBalance, err := token(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !validAtomic(tokenBalance) {
		return nil, nil, nodeErr
	}
	tokenBalance = new(big.Int).Set(tokenBalance)
	if !HeadCovers(tokenBalance, confirmed) {
		if held == nil {
			return nil, nil, behindErr
		}
		// Not behind if the source holds the rest elsewhere: the plan moves what the head read holds, never more.
		all, err := held(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !validAtomic(all) {
			return nil, nil, nodeErr
		}
		if !HeadCovers(all, confirmed) {
			return nil, nil, behindErr
		}
	}
	nativeBalance, err := native(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !validAtomic(nativeBalance) {
		return nil, nil, nodeErr
	}
	return tokenBalance, new(big.Int).Set(nativeBalance), nil
}
