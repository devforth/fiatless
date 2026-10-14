package chains

import (
	"context"

	"fiatless/internal/config"
	"fiatless/pkg/utils"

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
	mode config.Mode,
	blockchainID uuid.UUID,
	signerProfile string,
	mainAddress string,
	mainDerivationPath string,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return admitDynamicSignerBindings(ctx, db, mode, []preparedDynamicEVM{{
		runtime: dynamicEVMRuntime{
			blockchainID: blockchainID,
			slip44:       utils.EthereumCoinType,
			signer:       resolvedDynamicSigner{id: signerProfile},
		},
		mainAddress:        mainAddress,
		mainDerivationPath: mainDerivationPath,
	}})
}
