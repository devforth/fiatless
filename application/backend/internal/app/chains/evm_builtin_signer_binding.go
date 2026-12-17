package chains

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	ethereumEnvSignerProfile = "ethereum-env"
	bscEnvSignerProfile      = "bsc-env"
)

func admitBuiltinEVMSignerBinding(
	ctx context.Context,
	db *gorm.DB,
	blockchainID uuid.UUID,
	signerProfile string,
	mainAddress string,
	mainDerivationPath string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return admitDynamicSignerBindings(ctx, db, []preparedDynamicEVM{{
		runtime: dynamicEVMRuntime{
			blockchainID: blockchainID,
			slip44:       wallet.EthereumCoinType,
			signer:       resolvedDynamicSigner{id: signerProfile},
		},
		mainAddress:        mainAddress,
		mainDerivationPath: mainDerivationPath,
	}})
}

// Records the halt an admission returned; the network keeps its scanner while its manager stays uninitialized.
func (c *evmChain) halted(chainID int64, err error, from string) bool {
	var halt *provisioning.TreasuryHalt
	if !errors.As(err, &halt) {
		return false
	}
	halt.Network = fmt.Sprintf("eip155:%d", chainID)
	halt.Reason = fmt.Errorf("%s: %w", from, halt.Reason)
	logHalt(halt)
	if c.halts == nil {
		c.halts = make(map[uuid.UUID]provisioning.TreasuryHalt)
	}
	c.halts[halt.BlockchainID] = *halt
	return true
}

func (c *evmChain) TreasuryHalts() []provisioning.TreasuryHalt {
	halts := make([]provisioning.TreasuryHalt, 0, len(c.halts))
	for _, halt := range c.halts {
		halts = append(halts, halt)
	}
	sort.Slice(halts, func(i, j int) bool { return halts[i].Network < halts[j].Network })
	return halts
}
