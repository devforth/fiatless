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

type builtinEVMNodeAdmissionError struct{ cause error }

func (e *builtinEVMNodeAdmissionError) Error() string {
	return "built-in EVM node identity preflight failed"
}

func (e *builtinEVMNodeAdmissionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// admitBuiltinEVMSignerBinding reuses the same immutable custody gate as a
// dynamic EVM network. Built-ins are singleton admissions, while the shared
// implementation still supplies DB time, a transaction-scoped advisory lock,
// exact replay checks, and testnet-only auto-provisioning.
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
