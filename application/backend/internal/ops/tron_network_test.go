package ops

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A provisioned Tron network; returns it and its native asset.
func seedTronNetwork(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'reconciliation resolution test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	// A distinct CAIP-2 reference per fixture: chain_runtime_identities is unique, and one test seeds two networks.
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x" + suffix,
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "reconciliation resolution test", VerificationSource: "test",
	}}, "ops-test"); err != nil {
		t.Fatalf("provision canonical configuration: %v", err)
	}

	var nativeAsset string
	if err := db.Raw(`
		SELECT id::text FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Scan(&nativeAsset).Error; err != nil {
		t.Fatalf("read provisioned native asset: %v", err)
	}
	assetID, err := uuid.Parse(nativeAsset)
	if err != nil {
		t.Fatalf("provisioning left no native asset: %q", nativeAsset)
	}
	return blockchainID, assetID
}
