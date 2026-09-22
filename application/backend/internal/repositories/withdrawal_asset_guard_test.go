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

// public.validate_withdrawal_asset_and_amount is BEFORE INSERT ON withdrawals
// FOR EACH ROW: the fence every withdrawal passes through, whichever lane,
// migration or psql session issued the INSERT. It carries seven RAISE arms and
// until this file the suite reached none of them, because every withdrawal
// fixture in the repo inserts a valid row.
//
// Every case below is built the same way: a row that is ACCEPTED, one field
// broken, the specific refusal asserted, then the unbroken row inserted to
// prove the refusal was about that field. Without that control the test passes
// when the row is refused for an unrelated reason -- a misspelled column raises
// 42703 and "the INSERT was refused" is satisfied.

// withdrawalGuardRow is the one row shape these tests build and then break.
type withdrawalGuardRow struct {
	blockchainID uuid.UUID
	assetID      uuid.UUID
	revision     int64
	amount       string
	destination  string
}

// insertWithdrawalUnderGuard writes one queued withdrawal.
//
// The amount travels as text into a numeric cast, never through a float.
// withdrawals_check requires raw_amount = amount::text, so a fixture value that
// does not survive numeric's text round trip fails the CONTROL insert -- which
// is how a bad fixture announces itself here instead of quietly proving
// nothing.
func insertWithdrawalUnderGuard(db *gorm.DB, row withdrawalGuardRow) error {
	return db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'treasury', ?::numeric, ?, 'address', ?,
			'normal', 'queued', now(), 'asset-guard-test', now(), now())`,
		uuid.New(), row.blockchainID, row.assetID, row.revision,
		row.amount, row.amount, row.destination).Error
}

// requireWithdrawalAccepted is the positive control half of every case.
func requireWithdrawalAccepted(
	t *testing.T, db *gorm.DB, row withdrawalGuardRow, control string,
) {
	t.Helper()
	if err := insertWithdrawalUnderGuard(db, row); err != nil {
		t.Fatalf("control %q: the unbroken row was refused: %v", control, err)
	}
}

// requireChainAssetDecimals pins the scale the amount fixtures were chosen
// against. A test that picks "eight fraction digits" for a six-decimal asset
// proves nothing once that asset silently becomes an eight-decimal one.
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

// TestWithdrawalAssetGuardRefusesAForeignStaleOrOverpreciseWithdrawal covers
// arms 1, 3 and 4: the three that need nothing but a different value in the
// withdrawal row itself.
func TestWithdrawalAssetGuardRefusesAForeignStaleOrOverpreciseWithdrawal(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	// A second network on the same chain, carrying no assets of its own. The
	// guard's SELECT joins on (chain_asset_id, blockchain_id), so an asset
	// addressed through the wrong network is invisible to it.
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
		revision:     1,
		amount:       "0.000001",
		destination:  "destination-address",
	}

	foreign := valid
	foreign.blockchainID = siblingBlockchainID

	stale := valid
	// The live revision is 1, so 2 is a withdrawal booked against an allowlist
	// this network has not published. 0 would be refused by
	// withdrawals_allowlist_revision_check instead, which is a different fence.
	stale.revision = 2

	overprecise := valid
	// Eight fraction digits against a six-decimal asset. The same value is
	// accepted at a wider scale -- proved below -- so what this refuses is the
	// PAIR (amount, decimals) and not the amount on its own.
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
			name: "the allowlist revision is stale", broken: stale,
			sqlState: "23514",
			fragment: "withdrawal allowlist revision is stale",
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

	// The eight-digit amount refused above is not intrinsically illegal: the
	// native asset carries 18 decimals and takes it. Without this the
	// over-precision case could be passing on the amount alone.
	wider := valid
	wider.assetID = fixture.NativeAssetID
	wider.amount = overprecise.amount
	requireWithdrawalAccepted(t, db, wider, "eight fraction digits at 18 decimals")
}

// setChainAssetWithdrawState moves one asset's state row and fails loudly when
// it moved nothing -- a WHERE that matches no row leaves the asset withdrawable
// and would make the refusal below unreachable for the wrong reason.
//
// deposit_enabled tracks withdraw_enabled because
// ck_chain_asset_states_capabilities forbids ANY capability on a non-active
// asset, so the two always move together in these fixtures.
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
		       deposit_enabled = ?, withdraw_enabled = ?, sweep_enabled = false,
		       updated_at = now()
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

// TestWithdrawalAssetGuardRefusesAnAssetThatIsNotWithdrawable covers arm 2,
// which has two causes on one RAISE: the state is not 'active', or withdrawals
// are switched off. Both are driven here.
func TestWithdrawalAssetGuardRefusesAnAssetThatIsNotWithdrawable(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	valid := withdrawalGuardRow{
		blockchainID: fixture.BlockchainID,
		assetID:      fixture.TokenAssetID,
		revision:     1,
		amount:       "0.000001",
		destination:  "destination-address",
	}
	// The row is good before anything is broken. Everything after this is a
	// statement about the asset's state and nothing else.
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
			// ck_chain_asset_states_capabilities forces withdraw_enabled false
			// alongside a non-active state, so this reaches the same arm through
			// its OTHER disjunct rather than in isolation. That redundancy is the
			// schema's, not this test's.
			name:  "the asset is quarantined",
			state: "quarantined", reasonCode: "guard_test",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.state != "active" {
				// The two causes cannot be separated: the state that would
				// isolate the left disjunct -- not active, yet still
				// withdrawable -- is itself unwritable. Measured here rather
				// than read off the constraint, because the redundancy in the
				// guard's OR is a fact about this schema and not about plpgsql.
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

// xrplIssuedGuardFixture is one XRPL network carrying one withdrawable issued
// currency -- the only shape in this schema whose amount_model is xrpl_decimal,
// and therefore the only one that reaches arms 5 and 6.
type xrplIssuedGuardFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	revision     int64
}

// xrplGuardIssuer is a real, checksum-valid classic address held by a third
// party; this deployment never holds its key.
const xrplGuardIssuer = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"

func seedXRPLIssuedGuardFixture(t *testing.T) xrplIssuedGuardFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'XRP', 'XRP', true)`, coinID, "xrp-"+suffix)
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

	// The operator policy chain_assets_xrpl_issuer_is_approved refuses admission
	// against.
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

	// Admission is inert by design. The state row is activated directly, the way
	// seedOutboundAssetFixture writes one: ops.EnableAsset would drag a canonical
	// checkpoint into a test about a BEFORE INSERT trigger.
	// The verification evidence goes on first: ck_chain_asset_states_verification
	// refuses an active row that carries none, and the two writes are not one
	// statement.
	testutil.MustExec(t, db, `
		UPDATE chain_asset_states
		   SET verified_position = 0, verification = '{"test":true}'::jsonb
		 WHERE chain_asset_id = ? AND blockchain_id = ?`,
		admitted.ChainAssetID, blockchainID)
	setChainAssetWithdrawState(t, db, admitted.ChainAssetID, blockchainID,
		"active", "", true)

	return xrplIssuedGuardFixture{
		db: db, blockchainID: blockchainID,
		assetID: admitted.ChainAssetID, revision: admitted.Revision,
	}
}

// TestWithdrawalAssetGuardHoldsTheXRPLCanonicalRange covers arms 5 and 6.
//
// Every case is a PAIR: the value exactly ON the accepted bound and the value
// exactly one step past it. Fixtures that straddle a boundary -- one comfortably
// inside, one comfortably outside -- cannot tell `<` from `<=`, and the bound is
// the whole content of these two arms.
func TestWithdrawalAssetGuardHoldsTheXRPLCanonicalRange(t *testing.T) {
	fixture := seedXRPLIssuedGuardFixture(t)

	row := func(amount string) withdrawalGuardRow {
		return withdrawalGuardRow{
			blockchainID: fixture.blockchainID, assetID: fixture.assetID,
			revision: fixture.revision, amount: amount,
			destination: xrplDestination,
		}
	}

	for _, testCase := range []struct {
		name string
		// onBound is accepted; pastBound differs from it by exactly one digit
		// and is the same insert with only the amount corrected the wrong way.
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
			// The corrected value is the smallest thing that has one. Note the
			// guard beats withdrawals_amount_check (amount > 0) to it: a BEFORE
			// ROW trigger runs before the table's CHECK constraints, so this arm
			// is the one that reports a zero withdrawal.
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
			// The first significant digit at the 81st decimal place => -81; at
			// the 82nd => -82.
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

// TestWithdrawalAssetGuardRefusesAnAmountModelItCannotEvaluate covers arm 7,
// the ELSE.
//
// It is unreachable through the public surface: chain_assets_amount_model_check
// refuses the asset row that would carry an unknown model, so no INSERT into
// withdrawals can ever see one. Both halves are proved here -- first that the
// asset cannot be admitted, then, with that CHECK dropped in this test's own
// throwaway database, that the guard still refuses to guess. That second half
// is what a third amount model added to chain_assets without teaching this
// trigger about it would look like.
func TestWithdrawalAssetGuardRefusesAnAmountModelItCannotEvaluate(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)

	const unknownModel = "fixed_point"
	const unknownKey = "evm:erc20:0x2222222222222222222222222222222222222222"
	unknownAssetID := uuid.New()
	admitUnknownModelAsset := func() error {
		return db.Exec(`
			INSERT INTO chain_assets (
				id, blockchain_id, asset_key, standard, amount_model, decimals,
				identity, registered_revision, coin_id, created_at, updated_at
			) SELECT ?, blockchain_id, ?, 'evm_erc20', ?, 8,
			       '{"contract_address":"0x2222222222222222222222222222222222222222"}'::jsonb,
			       registered_revision, coin_id, now(), now()
			  FROM chain_assets WHERE id = ?`,
			unknownAssetID, unknownKey, unknownModel, fixture.NativeAssetID).Error
	}

	// "amount_model" rather than a constraint name: this row violates both
	// chain_assets_amount_model_check and ck_chain_assets_amount_model, and
	// which one reports is the order they were declared in, which pg_dump is
	// free to reshuffle.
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
			withdraw_enabled, sweep_enabled, allowlist_revision,
			verified_position, verification, created_at, updated_at
		) VALUES (?, ?, 'active', false, true, false, 1, 0,
			'{"test":true}'::jsonb, now(), now())`,
		unknownAssetID, fixture.BlockchainID)

	valid := withdrawalGuardRow{
		blockchainID: fixture.BlockchainID,
		assetID:      fixture.TokenAssetID,
		revision:     1,
		amount:       "0.000001",
		destination:  "destination-address",
	}
	broken := valid
	broken.assetID = unknownAssetID

	// The model is named in the refusal, so this also proves the arm reports
	// WHICH model it could not evaluate rather than that one existed.
	testutil.RequireRefusal(t, insertWithdrawalUnderGuard(db, broken),
		"23514", "unsupported withdrawal amount model "+unknownModel,
		"withdraw an asset whose amount model the guard cannot evaluate")
	requireWithdrawalAccepted(t, db, valid, "an asset the guard can evaluate")
}
