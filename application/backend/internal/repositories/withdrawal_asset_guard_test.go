package repositories_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	xrplruntimeassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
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
	fixture := seedOutboundAssetFixture(t, db)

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
	overprecise.amount = "0.00000001"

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
			name: "the amount is finer than the asset", broken: overprecise,
			sqlState: "23514",
			fragment: "withdrawal amount exceeds asset decimal precision",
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
	requireWithdrawalAccepted(t, db, wider, "eight fraction digits at 18 decimals")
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
		UPDATE chain_asset_states
		   SET state = ?, reason_code = NULLIF(?, ''),
		       deposit_enabled = ?, withdraw_enabled = ?, updated_at = now()
		 WHERE chain_asset_id = ? AND blockchain_id = ?`,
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
	fixture := seedOutboundAssetFixture(t, db)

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
					UPDATE chain_asset_states
					   SET state = ?, reason_code = ?, withdraw_enabled = true
					 WHERE chain_asset_id = ? AND blockchain_id = ?`,
					testCase.state, testCase.reasonCode,
					fixture.TokenAssetID, fixture.BlockchainID).Error,
					"23514", "ck_chain_asset_states_capabilities",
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

type xrplIssuedGuardFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
}

const xrplGuardIssuer = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"

func seedXRPLIssuedGuardFixture(t *testing.T) xrplIssuedGuardFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'XRP', 'XRP')`, coinID, "xrp-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL asset guard test', 'XRP', 'testnet')`,
		blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl asset guard test", VerificationSource: "test",
	}}, "xrpl-asset-guard-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}

	testutil.MustExec(t, db, `
		INSERT INTO xrpl_supported_issuers (
			blockchain_id, issuer_address, requires_authorization, approved_by, reason
		) VALUES (?, ?, false, 'test', 'asset guard fixture')`,
		blockchainID, xrplGuardIssuer)

	asset, err := assets.NewXRPLIssued("USD", xrplGuardIssuer)
	if err != nil {
		t.Fatalf("build the issued asset identity: %v", err)
	}
	admitted, err := provisioning.AdmitCanonicalAsset(context.Background(), db,
		provisioning.AdmitAsset{
			BlockchainID: blockchainID, Asset: asset,
			AmountModel: ledger.AmountModelXRPLDecimal, CoinID: coinID,
			Owner: "xrpl-asset-guard-test",
		}, xrplruntimeassets.Binding())
	if err != nil {
		t.Fatalf("admit the issued currency: %v", err)
	}

	// Verification first: an active row without it is refused, and these are two statements.
	testutil.MustExec(t, db, `
		UPDATE chain_asset_states
		   SET verified_position = 0, verification = '{"test":true}'::jsonb
		 WHERE chain_asset_id = ? AND blockchain_id = ?`,
		admitted.ChainAssetID, blockchainID)
	setChainAssetWithdrawState(t, db, admitted.ChainAssetID, blockchainID,
		"active", "", true)

	return xrplIssuedGuardFixture{
		db: db, blockchainID: blockchainID,
		assetID: admitted.ChainAssetID,
	}
}

// Each case pairs the value on the bound with one step past it: only that tells < from <=.
func TestWithdrawalAssetGuardHoldsTheXRPLCanonicalRange(t *testing.T) {
	t.Parallel()
	fixture := seedXRPLIssuedGuardFixture(t)

	row := func(amount string) withdrawalGuardRow {
		return withdrawalGuardRow{
			blockchainID: fixture.blockchainID, assetID: fixture.assetID, amount: amount,
			destination: xrplDestination,
		}
	}

	for _, testCase := range []struct {
		name      string
		onBound   string
		pastBound string
		fragment  string
	}{
		{
			name:      "sixteen significant digits is the widest mantissa",
			onBound:   strings.Repeat("9", 16),
			pastBound: strings.Repeat("9", 17),
			fragment:  "XRPL issued amount exceeds canonical significant-digit range",
		},
		{
			name: "an amount with no significant digits at all",
			// The BEFORE ROW trigger runs ahead of amount > 0, so this arm reports a zero withdrawal.
			onBound:   "1",
			pastBound: "0",
			fragment:  "XRPL issued amount exceeds canonical significant-digit range",
		},
		{
			name: "adjusted exponent 95 is the top of the range",
			// 96 integer digits => adjusted exponent 95; 97 => 96.
			onBound:   "1" + strings.Repeat("0", 95),
			pastBound: "1" + strings.Repeat("0", 96),
			fragment:  "XRPL issued amount exceeds canonical exponent range",
		},
		{
			name: "adjusted exponent -81 is the bottom of the range",
			// First significant digit at the 81st decimal place => -81; at the 82nd => -82.
			onBound:   "0." + strings.Repeat("0", 80) + "1",
			pastBound: "0." + strings.Repeat("0", 81) + "1",
			fragment:  "XRPL issued amount exceeds canonical exponent range",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			testutil.RequireRefusal(t,
				insertWithdrawalUnderGuard(fixture.db, row(testCase.pastBound)),
				"23514", testCase.fragment, testCase.name)
			requireWithdrawalAccepted(t, fixture.db, row(testCase.onBound), testCase.name)
		})
	}
}

// A posting of an issued currency is held to the mantissa a payout is: the ledger's guard reads its amount's text.
func TestALedgerPostingHoldsTheXRPLCanonicalRange(t *testing.T) {
	t.Parallel()
	fixture := seedXRPLIssuedGuardFixture(t)
	account, audit := uuid.New(), uuid.New()
	testutil.MustExec(t, fixture.db, `INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id)
		VALUES (?, ?, ?)`, account, fixture.blockchainID, fixture.assetID)
	testutil.MustExec(t, fixture.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'system', 'xrpl-posting-guard-test', 'ledger.adjustment', 'project_asset_account', ?,
		        clock_timestamp())`, audit, account.String())
	post := func(amount string) error {
		return fixture.db.Exec(`
			INSERT INTO project_asset_postings (
				id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, role, source_type,
				audit_event_id, created_by, effective_at
			) VALUES (gen_random_uuid(), ?, ?, ?, 'credit', ?::numeric, 'adjustment', 'operator_adjustment', ?,
			          'xrpl-posting-guard-test', clock_timestamp())`,
			account, fixture.blockchainID, fixture.assetID, amount, audit).Error
	}
	testutil.RequireRefusal(t, post(strings.Repeat("9", 17)), "23514",
		"XRPL outbound amount exceeds canonical significant-digit range", "a posting of seventeen significant digits")
	if err := post(strings.Repeat("9", 16)); err != nil {
		t.Fatalf("control: a posting of sixteen significant digits was refused: %v", err)
	}
}

// Unreachable publicly, so this drops the CHECK on its own throwaway database to reach the ELSE arm.
func TestWithdrawalAssetGuardRefusesAnAmountModelItCannotEvaluate(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	const unknownModel = "fixed_point"
	const unknownKey = "evm:erc20:0x2222222222222222222222222222222222222222"
	unknownAssetID := uuid.New()
	admitUnknownModelAsset := func() error {
		return db.Exec(`
			INSERT INTO chain_assets (
				id, blockchain_id, asset_key, standard, amount_model, decimals,
				identity, registered_revision, coin_id, created_at
			) SELECT ?, blockchain_id, ?, 'evm_erc20', ?, 8,
			       '{"contract_address":"0x2222222222222222222222222222222222222222"}'::jsonb,
			       registered_revision, coin_id, now()
			  FROM chain_assets WHERE id = ?`,
			unknownAssetID, unknownKey, unknownModel, fixture.NativeAssetID).Error
	}

	// Match "amount_model", not a constraint name: two CHECKs fire and pg_dump may reorder them.
	testutil.RequireRefusal(t, admitUnknownModelAsset(), "23514", "amount_model",
		"admit an asset whose amount model this schema does not define")

	testutil.MustExec(t, db, `
		ALTER TABLE chain_assets
		    DROP CONSTRAINT chain_assets_amount_model_check,
		    DROP CONSTRAINT ck_chain_assets_amount_model`)
	if err := admitUnknownModelAsset(); err != nil {
		t.Fatalf("admit the unknown-model asset with its fences dropped: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled,
			withdraw_enabled,
			verified_position, verification, created_at, updated_at
		) VALUES (?, ?, 'active', false, true, 0,
			'{"test":true}'::jsonb, now(), now())`,
		unknownAssetID, fixture.BlockchainID)

	valid := withdrawalGuardRow{
		blockchainID: fixture.BlockchainID,
		assetID:      fixture.TokenAssetID,
		amount:       "0.000001",
		destination:  "destination-address",
	}
	broken := valid
	broken.assetID = unknownAssetID

	testutil.RequireRefusal(t, insertWithdrawalUnderGuard(db, broken),
		"23514", "unsupported withdrawal amount model "+unknownModel,
		"withdraw an asset whose amount model the guard cannot evaluate")
	requireWithdrawalAccepted(t, db, valid, "an asset the guard can evaluate")
}
