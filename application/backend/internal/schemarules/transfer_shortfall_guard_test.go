package schemarules

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A fee-on-transfer token: the treasury paid the whole principal and the destination got less. The ledger posts what
// the treasury paid, and only beside the treasury incident naming exactly what the destination lacks.
func TestAShortPrincipalIsPostedOnlyBesideItsIncident(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, false, true,
	)
	now := time.Now().UTC()
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		ChainTransactionID: &scenario.transaction.ID, BlockID: &scenario.block.ID,
		BlockPosition: &scenario.block.Position, BlockHash: scenario.block.BlockHash,
		EventKey: "evm:" + scenario.transaction.TxHash + ":log:0", TxID: scenario.transaction.TxHash,
		EventKind: "evm_erc20_transfer", Source: models.ChainEventSourceNode, Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityConfirmed, AllowlistRevision: 1,
		EventTime: &now, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	destination := strings.ToLower(scenario.withdrawal.DestinationAddress)
	effects := []models.ChainEffect{
		{
			ID: uuid.New(), BlockchainID: fixture.BlockchainID, EventID: event.ID,
			EffectKey: "from:" + testutil.OutboundSettlementSigner, EffectIndex: 0, ChainAssetID: fixture.TokenAssetID,
			Address: testutil.OutboundSettlementSigner, Amount: testutil.MustParseExactAmount("-25.123456"), RawAmount: "-25123456",
			Kind: models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		},
		{
			ID: uuid.New(), BlockchainID: fixture.BlockchainID, EventID: event.ID,
			EffectKey: "to:" + destination, EffectIndex: 1, ChainAssetID: fixture.TokenAssetID,
			Address: destination, Amount: testutil.MustParseExactAmount("25"), RawAmount: "25000000",
			Kind: models.ChainEffectKindBalanceDelta, Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
		},
	}
	meta := models.WalletMeta{ID: uuid.New(), BlockchainID: fixture.BlockchainID}
	treasury := models.Wallet{
		ID: uuid.New(), Address: testutil.OutboundSettlementSigner, MetaID: meta.ID, DerivationPath: "m/44'/60'/0'/0/0",
	}
	for _, row := range []any{&event, &effects, &meta, &treasury} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed the short transfer: %v", err)
		}
	}
	// The incident and the postings share a transaction, so a refused posting takes its incident with it.
	settled := func(shortfall string) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if shortfall != "" {
				if err := tx.Exec(`
					INSERT INTO treasury_incidents (
						blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind
					) VALUES (?, ?, ?, ?, ?::numeric, 'transfer_shortfall')`,
					fixture.BlockchainID, scenario.transaction.ID, treasury.ID, fixture.TokenAssetID,
					shortfall).Error; err != nil {
					t.Fatalf("raise the incident: %v", err)
				}
			}
			return settleOutboundScenario(tx, scenario, true, true,
				scenario.nativeAccount, fixture.NativeAssetID, scenario.fee)
		})
	}

	const refused = "EVM principal settlement requires exact canonical paired transfer effects"
	testutil.RequireRefusal(t, settled(""), "23514", refused, "post a short principal no incident names")
	testutil.RequireRefusal(t, settled("-0.2"), "23514", refused,
		"post a short principal beside an incident naming another shortfall")
	if err := settled("-0.123456"); err != nil {
		t.Fatalf("post the principal beside the incident naming its shortfall: %v", err)
	}
}
