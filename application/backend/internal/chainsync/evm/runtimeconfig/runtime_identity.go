package runtimeconfig

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const EVMRuntimeIdentityNamespace = "eip155"

// LoadEVMRuntimeIdentity resolves the explicitly provisioned, immutable
// UUID-to-protocol binding. It deliberately does not derive or seed a binding
// from application configuration or from the RPC endpoint being verified.
func LoadEVMRuntimeIdentity(ctx context.Context, db *gorm.DB, blockchainID uuid.UUID) (int64, error) {
	if ctx == nil {
		return 0, errors.New("EVM runtime identity requires a context")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if db == nil || blockchainID == uuid.Nil {
		return 0, errors.New("EVM runtime identity requires a database and blockchain ID")
	}

	var identity models.ChainRuntimeIdentity
	result := db.WithContext(ctx).Raw(`
		SELECT blockchain_id, namespace, reference, activated_at,
		       created_by, change_reason, created_at
		FROM chain_runtime_identities
		WHERE blockchain_id = ?
		  AND activated_at <= CURRENT_TIMESTAMP
	`, blockchainID).Scan(&identity)
	if result.Error != nil {
		return 0, fmt.Errorf("load EVM runtime identity for %s: %w", blockchainID, result.Error)
	}
	if result.RowsAffected != 1 || identity.BlockchainID != blockchainID {
		return 0, fmt.Errorf("EVM runtime identity for %s is missing or inactive", blockchainID)
	}
	if identity.Namespace != EVMRuntimeIdentityNamespace {
		return 0, fmt.Errorf(
			"EVM runtime identity for %s has namespace %q, want %q",
			blockchainID, identity.Namespace, EVMRuntimeIdentityNamespace,
		)
	}

	chainID, err := strconv.ParseInt(identity.Reference, 10, 64)
	if err != nil || chainID <= 0 || strconv.FormatInt(chainID, 10) != identity.Reference {
		return 0, fmt.Errorf(
			"EVM runtime identity for %s has noncanonical positive int64 reference %q",
			blockchainID, identity.Reference,
		)
	}
	return chainID, nil
}
