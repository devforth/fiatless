package chains

import (
	"context"
	"errors"
	"strings"

	"fiatless/internal/chainsync/bitcoin"

	"github.com/google/uuid"
)

// BitcoinTransactionReaders exposes only the node that passed canonical
// provisioning. The reader checks identity again in case the endpoint changed.
func (c *bitcoinChain) BitcoinTransactionReaders() map[uuid.UUID]bitcoin.TransactionReader {
	if c.bundle == nil || c.readNode == nil {
		return nil
	}
	return map[uuid.UUID]bitcoin.TransactionReader{
		c.bundle.NetworkID(): func(ctx context.Context, txHash, blockHash string) (bitcoin.TransactionFlow, error) {
			genesis, err := c.readNode.BlockHash(ctx, 0)
			if err != nil {
				return bitcoin.TransactionFlow{}, err
			}
			if strings.TrimPrefix(strings.ToLower(genesis), "0x") != c.chainParams().GenesisHash.String() {
				return bitcoin.TransactionFlow{}, errors.New("Bitcoin node network identity changed")
			}
			return c.readNode.TransactionFlow(ctx, txHash, blockHash)
		},
	}
}

func CollectBitcoinTransactionReaders(enabled []Chain) map[uuid.UUID]bitcoin.TransactionReader {
	readers := make(map[uuid.UUID]bitcoin.TransactionReader)
	for _, chain := range enabled {
		provider, ok := chain.(interface {
			BitcoinTransactionReaders() map[uuid.UUID]bitcoin.TransactionReader
		})
		if !ok {
			continue
		}
		for networkID, reader := range provider.BitcoinTransactionReaders() {
			if networkID != uuid.Nil && reader != nil {
				readers[networkID] = reader
			}
		}
	}
	return readers
}
