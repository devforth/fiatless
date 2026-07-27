package client

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
)

// CanonicalHeaderAtHash reads and validates fee-planning header evidence at
// one exact canonical position/hash pair.
func (c *EthereumClient) CanonicalHeaderAtHash(
	ctx context.Context,
	hash common.Hash,
	expectedPosition int64,
) (position int64, baseFee *big.Int, err error) {
	ethClient, err := c.canonicalRPCClient()
	if err != nil {
		return 0, nil, err
	}
	if ctx == nil || hash == (common.Hash{}) || expectedPosition < 0 {
		return 0, nil, ErrInvalidCanonicalStateResponse
	}

	header, err := ethClient.HeaderByNumber(ctx, big.NewInt(expectedPosition))
	if err != nil {
		return 0, nil, canonicalStateRPCFailure(ctx, err)
	}
	if header == nil || header.Number == nil || header.Number.Sign() < 0 ||
		!header.Number.IsInt64() || header.Number.Int64() != expectedPosition ||
		header.Hash() != hash {
		return 0, nil, ErrInvalidCanonicalStateResponse
	}
	if header.BaseFee == nil {
		return header.Number.Int64(), nil, nil
	}
	if header.BaseFee.Sign() < 0 || header.BaseFee.BitLen() > 256 {
		return 0, nil, ErrInvalidCanonicalStateResponse
	}
	return header.Number.Int64(), new(big.Int).Set(header.BaseFee), nil
}
