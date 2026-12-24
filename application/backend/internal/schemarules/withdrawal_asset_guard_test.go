package schemarules

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Every case: an accepted row, one field broken, the exact refusal, then the unbroken row as control.

type withdrawalGuardRow struct {
	blockchainID uuid.UUID
	assetID      uuid.UUID
	amount       string
	destination  string
}

// Amount goes in as text: a float would not be the exact decimal the guard reads as amount::text.
func insertWithdrawalUnderGuard(db *gorm.DB, row withdrawalGuardRow) error {
	return db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, ?::numeric, 'address', ?,
			'normal', 'queued', now(), 'asset-guard-test', now(), now(), gen_random_uuid()::text)`,
		uuid.New(), row.blockchainID, row.assetID, row.amount, row.destination).Error
}

func requireWithdrawalAccepted(
	t *testing.T, db *gorm.DB, row withdrawalGuardRow, control string,
) {
	t.Helper()
	if err := insertWithdrawalUnderGuard(db, row); err != nil {
		t.Fatalf("control %q: the unbroken row was refused: %v", control, err)
	}
}

// Pins the scale the amount fixtures assume, so a changed asset cannot make them vacuous.
func requireChainAssetDecimals(t *testing.T, db *gorm.DB, assetID uuid.UUID, want int) {
	t.Helper()
	var got int
	if err := db.Raw(
		`SELECT decimals FROM chain_assets WHERE id = ?`, assetID,
	).Scan(&got).Error; err != nil {
		t.Fatalf("read the decimals of %s: %v", assetID, err)
	}
	if got != want {
		t.Fatalf("asset %s carries %d decimals, want %d: the fixture moved and "+
			"the amounts in this test no longer sit where they were chosen to sit",
			assetID, got, want)
	}
}

func TestWithdrawalAssetGuardRefusesAForeignOrOverpreciseWithdrawal(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)

	siblingBlockchainID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		SELECT ?, chain_id, 'Outbound EVM sibling', symbol, 'OUTBOUND_SIBLING'
		  FROM blockchains WHERE id = ?`,
		siblingBlockchainID, fixture.BlockchainID)

	requireChainAssetDecimals(t, db, fixture.TokenAssetID, 6)
	requireChainAssetDecimals(t, db, fixture.NativeAssetID, 18)

	valid := withdrawalGuardRow{
		blockchainID: fixture.BlockchainID,
		assetID:      fixture.TokenAssetID,
		amount:       "0.000001",
		destination:  "destination-address",
	}

	foreign := valid
	foreign.blockchainID = siblingBlockchainID

	overprecise := valid
	overprecise.amount = "0.0000001"

	for _, testCase := range []struct {
		name     string
		broken   withdrawalGuardRow
		sqlState string
		fragment string
	}{
		{
			name: "the asset belongs to another network", broken: foreign,
			sqlState: "23503",
			fragment: "withdrawal asset does not belong to requested blockchain",
		},
		{
			name: "the amount is one digit finer than the asset", broken: overprecise,
			sqlState: "23514",
			fragment: "outbound amount exceeds asset decimal precision",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			testutil.RequireRefusal(t,
				insertWithdrawalUnderGuard(db, testCase.broken),
				testCase.sqlState, testCase.fragment, testCase.name)
			requireWithdrawalAccepted(t, db, valid, testCase.name)
		})
	}

	// Control: the same amount is legal at 18 decimals, so the refusal above is about the pair.
	wider := valid
	wider.assetID = fixture.NativeAssetID
	wider.amount = overprecise.amount
	requireWithdrawalAccepted(t, db, wider, "seven fraction digits at 18 decimals")
}

// deposit_enabled moves with withdraw_enabled: no capability is allowed on a non-active asset.
func setChainAssetWithdrawState(
	t *testing.T,
	db *gorm.DB,
	assetID, blockchainID uuid.UUID,
	state, reasonCode string,
	enabled bool,
) {
	t.Helper()
	result := db.Exec(`
		UPDATE chain_assets
		   SET state = ?, reason_code = NULLIF(?, ''),
		       deposit_enabled = ?, withdraw_enabled = ?, updated_at = now()
		 WHERE id = ? AND blockchain_id = ?`,
		state, reasonCode, enabled, enabled, assetID, blockchainID)
	if result.Error != nil {
		t.Fatalf("move asset %s to %s: %v", assetID, state, result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("moving asset %s to %s touched %d rows, want exactly 1",
			assetID, state, result.RowsAffected)
	}
}

func TestWithdrawalAssetGuardRefusesAnAssetThatIsNotWithdrawable(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)

	valid := withdrawalGuardRow{
		blockchainID: fixture.BlockchainID,
		assetID:      fixture.TokenAssetID,
		amount:       "0.000001",
		destination:  "destination-address",
	}
	requireWithdrawalAccepted(t, db, valid, "baseline, asset active and withdrawable")

	for _, testCase := range []struct {
		name       string
		state      string
		reasonCode string
	}{
		{
			name:  "withdrawals are switched off on an active asset",
			state: "active", reasonCode: "",
		},
		{
			name:  "the asset is quarantined",
			state: "quarantined", reasonCode: "guard_test",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.state != "active" {
				// Not active yet withdrawable is unwritable, so the two disjuncts cannot be separated.
				testutil.RequireRefusal(t, db.Exec(`
					UPDATE chain_assets
					   SET state = ?, reason_code = ?, withdraw_enabled = true
					 WHERE id = ? AND blockchain_id = ?`,
					testCase.state, testCase.reasonCode,
					fixture.TokenAssetID, fixture.BlockchainID).Error,
					"23514", "ck_chain_assets_capabilities",
					"leave withdrawals on while moving the asset out of active")
			}
			setChainAssetWithdrawState(t, db, fixture.TokenAssetID,
				fixture.BlockchainID, testCase.state, testCase.reasonCode, false)
			testutil.RequireRefusal(t,
				insertWithdrawalUnderGuard(db, valid),
				"23514", "withdrawal asset is not active for withdrawals",
				testCase.name)

			setChainAssetWithdrawState(t, db, fixture.TokenAssetID,
				fixture.BlockchainID, "active", "", true)
			requireWithdrawalAccepted(t, db, valid, testCase.name)
		})
	}
}

// Unreachable publicly, so this drops the CHECK on its own throwaway database to reach the ELSE arm.
func TestWithdrawalAssetGuardRefusesAnAmountModelItCannotEvaluate(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)

	const unknownModel = "fixed_point"
	const unknownKey = "evm:erc20:0x2222222222222222222222222222222222222222"
	unknownAssetID := uuid.New()
	admitUnknownModelAsset := func() error {
		return db.Exec(`
			INSERT INTO chain_assets (
				id, blockchain_id, asset_key, standard, amount_model, decimals,
				identity, registered_revision, coin_id, created_at, state, withdraw_enabled, verified_position
			) SELECT ?, blockchain_id, ?, 'evm_erc20', ?, 8,
			       '{"contract_address":"0x2222222222222222222222222222222222222222"}'::jsonb,
			       registered_revision, coin_id, now(), 'active', true, 0
			  FROM chain_assets WHERE id = ?`,
			unknownAssetID, unknownKey, unknownModel, fixture.NativeAssetID).Error
	}

	// Match "amount_model", not a constraint name: two CHECKs fire and pg_dump may reorder them.
	testutil.RequireRefusal(t, admitUnknownModelAsset(), "23514", "amount_model",
		"admit an asset whose amount model this schema does not define")

	testutil.MustExec(t, db, `
		ALTER TABLE chain_assets
		    DROP CONSTRAINT ck_chain_assets_amount_model_known,
		    DROP CONSTRAINT ck_chain_assets_amount_model`)
	if err := admitUnknownModelAsset(); err != nil {
		t.Fatalf("admit the unknown-model asset with its fences dropped: %v", err)
	}
	valid := withdrawalGuardRow{
		blockchainID: fixture.BlockchainID,
		assetID:      fixture.TokenAssetID,
		amount:       "0.000001",
		destination:  "destination-address",
	}
	broken := valid
	broken.assetID = unknownAssetID

	testutil.RequireRefusal(t, insertWithdrawalUnderGuard(db, broken),
		"23514", "unsupported outbound amount model "+unknownModel,
		"withdraw an asset whose amount model the guard cannot evaluate")
	requireWithdrawalAccepted(t, db, valid, "an asset the guard can evaluate")
}
