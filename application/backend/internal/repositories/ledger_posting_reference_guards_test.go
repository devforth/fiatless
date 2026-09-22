package repositories_test

import (
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// What this file guards: public.validate_project_asset_posting_reference(),
// the AFTER INSERT constraint trigger on project_asset_postings. It is the only
// fence between a ledger posting and the thing it claims to be evidence for, so
// an arm it never exercises is an arm that admits a posting crediting or
// debiting the wrong account for the wrong amount.
//
// A refusal-arm sweep on 2026-09-22 found most of its RAISE arms unreached by
// the whole suite. Each case below names the arm it takes by the line Postgres
// reports for it, and logs the WHERE it actually got, so the two can be
// reconciled against the catalog rather than against this comment. Two arms are
// reachable by nobody and one needs a network no fixture here builds; each is
// recorded where it belongs rather than left looking like an oversight.
//
// SHAPE OF EVERY CASE. A refusal on its own proves nothing -- a misspelled
// column raises 42703 and "the write was refused" is satisfied -- so every
// negative here is paired with the SAME write with only the offending fact
// corrected. Where a full success is out of reach without a second chain's
// fixtures (the rent arms want a landed Solana intent), the control is that the
// corrected write is refused by the NEXT arm down, naming a different message:
// that still tells a real refusal from a typo, which is the whole point, and it
// is called out at the case.
//
// The trigger is DEFERRABLE INITIALLY DEFERRED, so it runs at COMMIT: a plain
// Create() reports it because the implicit transaction commits on return.

const postingGuardOtherSigner = "0xcccccccccccccccccccccccccccccccccccccccc"

func insertPosting(db *gorm.DB, posting models.ProjectAssetPosting) error {
	return db.Omit(clause.Associations).Create(&posting).Error
}

// TestChainEffectPostingMustMatchTheCanonicalEffect covers line 43,
// 'chain-effect posting must match one canonical confirmed exact effect'.
//
// The composite foreign key (chain_effect_id, blockchain_id, chain_asset_id)
// already pins WHICH effect; what only this arm checks is that the posting's
// magnitude and direction are the effect's.
func TestChainEffectPostingMustMatchTheCanonicalEffect(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	var effect models.ChainEffect
	if err := db.Where(
		"chain_asset_id = ? AND kind = ? AND amount > 0",
		fixture.TokenAssetID, models.ChainEffectKindBalanceDelta,
	).Take(&effect).Error; err != nil {
		t.Fatalf("load the canonical credit effect: %v", err)
	}

	posting := func(amount ledger.ExactAmount) models.ProjectAssetPosting {
		return models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: scenario.principalAccount.ID,
			BlockchainID: fixture.BlockchainID, ChainAssetID: fixture.TokenAssetID,
			Direction: models.ProjectAssetPostingDirectionCredit,
			Amount:    amount, RawAmount: amount.String(),
			Role:          models.ProjectAssetPostingRoleChainEffect,
			SourceType:    models.ProjectAssetPostingSourceChainEffect,
			ChainEffectID: &effect.ID, CreatedBy: "confirmation-worker",
			EffectiveAt: time.Now().UTC(),
		}
	}

	overstated, err := effect.Amount.Add(testutil.MustParseExactAmount("0.000001"))
	if err != nil {
		t.Fatalf("overstate the effect amount: %v", err)
	}
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, posting(overstated)),
		"23514", "chain-effect posting must match one canonical confirmed exact effect",
		"post a chain effect for more than the effect moved")
	t.Logf("arm 43 refused from %s", refusal.Where)

	// The control: the identical write at the effect's own amount.
	if err := insertPosting(db, posting(effect.Amount)); err != nil {
		t.Fatalf("post the chain effect at its exact amount: %v", err)
	}
}

// TestWithdrawalSettlementPostingMustBeADebit covers line 91,
// 'withdrawal settlement requires one confirmed chain transaction debit'.
//
// Nothing in the table's CHECK constraints ties a withdrawal settlement to a
// debit -- ck_project_asset_postings_source does not mention direction -- so a
// credit posting against a withdrawal reaches the trigger, and would otherwise
// CREDIT the account the payment left.
func TestWithdrawalSettlementPostingMustBeADebit(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	credited := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.ProjectAssetPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	credited.Direction = models.ProjectAssetPostingDirectionCredit
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, credited),
		"23514", "withdrawal settlement requires one confirmed chain transaction debit",
		"credit a project account for a withdrawal it paid out")
	t.Logf("arm 91 refused from %s", refusal.Where)

	// The control: the same settlement as a debit, holds consumed, succeeds.
	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the same withdrawal as a debit: %v", err)
	}
}

// TestWithdrawalSettlementNeedsTheWithdrawalTransactionRole covers line 101,
// 'withdrawal settlement requires transaction visibility with the withdrawal
// role'.
//
// It is reachable through ONE window and the window is worth stating, because
// it is also the answer to why nothing had reached it. The row cannot be
// deleted (project_chain_transaction_roles_immutable), and a withdrawal cannot
// move to `confirming` or `confirmed` without it -- withdrawals_confirmation_guard
// raises 'withdrawal transaction has no visibility row with the withdrawal
// role' first. What that guard does not cover is a withdrawal still in
// `broadcast` whose confirmed chain transaction is already linked, which is
// exactly the state a settlement worker reads before it finishes the
// withdrawal. So this arm is the one that catches a settlement written in that
// window, and the fixture below sits in it deliberately.
func TestWithdrawalSettlementNeedsTheWithdrawalTransactionRole(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedSettlementWithoutTransactionRole(t, db, fixture)

	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.ProjectAssetPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, principal),
		"23514", "withdrawal settlement requires transaction visibility with the withdrawal role",
		"settle a withdrawal whose transaction its project cannot see")
	t.Logf("arm 101 refused from %s", refusal.Where)

	// The control: the same write once the visibility row exists. Confirming
	// the withdrawal is part of the control rather than the fixture -- it is
	// refused too while the row is missing, by withdrawals_confirmation_guard.
	if err := db.Omit(clause.Associations).Create(&models.ProjectChainTransactionRole{
		ChainTransactionID: scenario.transaction.ID,
		BlockchainID:       fixture.BlockchainID,
		Role:               models.ProjectTransactionSourceWithdrawal,
	}).Error; err != nil {
		t.Fatalf("link the withdrawal transaction role: %v", err)
	}
	if err := finishOutboundWithdrawal(db, scenario.withdrawal.ID, scenario.transaction, true); err != nil {
		t.Fatalf("finish the withdrawal from its receipt: %v", err)
	}
	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle once the transaction is visible: %v", err)
	}
}

// seedSettlementWithoutTransactionRole is seedOutboundSettlementScenario minus
// one insert: the project_chain_transaction_roles row. Everything else is the
// same sub-fixtures in the same order, so the only thing the settlement below
// is missing is the visibility the guard asks for.
func seedSettlementWithoutTransactionRole(
	t *testing.T, db *gorm.DB, fixture outboundAssetFixture,
) outboundSettlementScenario {
	t.Helper()
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "outbound-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: outboundSettlementSigner,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "posting-guard-test", ChangeReason: "settlement fixture", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create the signer binding: %v", err)
	}
	const (
		owner       = "evm-outbound-worker"
		amount      = "25.123456"
		rawAtomic   = "25123456"
		feeAmount   = "0.000021"
		feeRaw      = "21000000000000"
		feeHoldSize = "0.001"
	)
	nativeAccount := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	creditOutboundAccount(t, db, nativeAccount, testutil.MustParseExactAmount("10"))
	principalAccount := createOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	creditOutboundAccount(t, db, principalAccount, testutil.MustParseExactAmount("100"))

	withdrawal := createOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, amount)
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	principalReservation := newOutboundReservation(
		principalAccount, withdrawal,
		models.WithdrawalReservationPurposePrincipal, amount, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&principalReservation).Error; err != nil {
		t.Fatalf("create the principal hold: %v", err)
	}
	feeReservation := newOutboundReservation(
		nativeAccount, withdrawal,
		models.WithdrawalReservationPurposeNetworkFee, feeHoldSize, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&feeReservation).Error; err != nil {
		t.Fatalf("create the fee hold: %v", err)
	}
	transaction, block := createConfirmedOutboundTransaction(
		t, db, fixture.BlockchainID, feeAmount, feeRaw, true,
	)
	scenario := outboundSettlementScenario{
		fixture: fixture, principalAccount: principalAccount, nativeAccount: nativeAccount,
		withdrawal: withdrawal, principalReservation: principalReservation,
		feeReservation: feeReservation, transaction: transaction, block: block,
		principalRawAtomic: rawAtomic,
		fee:                testutil.MustParseExactAmount(feeAmount), feeRawAtomic: feeRaw,
	}
	insertOutboundCanonicalEvidence(t, db, scenario, true, true)
	// The broadcast half of finishOutboundWithdrawal, and only that half: it
	// links the confirmed transaction, which is what the settlement guard reads.
	// Confirming the withdrawal is left to the caller because
	// withdrawals_confirmation_guard refuses it while the visibility row is
	// missing, and that guard is not the one under test here.
	// A fresh stamp, not the `now` above: withdrawals_check3 wants
	// broadcast_at >= created_at and the withdrawal was created after it.
	broadcastAt := time.Now().UTC()
	if err := db.Table("withdrawals").Where("id = ?", withdrawal.ID).Updates(map[string]any{
		"status": models.WithdrawalStatusBroadcast, "chain_transaction_id": transaction.ID,
		"tx_hash": transaction.TxHash, "broadcast_at": broadcastAt, "lease_owner": nil,
		"lease_acquired_at": nil, "lease_expires_at": nil, "updated_at": broadcastAt,
	}).Error; err != nil {
		t.Fatalf("link the broadcast transaction: %v", err)
	}
	return scenario
}

// TestWithdrawalSettlementNeedsTheBoundSigner covers lines 119 and 262: the
// principal arm 'EVM principal settlement requires a successful bound-signer
// transaction' and the fee arm 'fee settlement requires a bound-signer
// confirmed or protocol-failed receipt'.
//
// Both say the same thing about money: the transaction being settled has to be
// one this system's own key sent. A transaction sent by someone else, landed on
// the same network, must not be able to consume a project's holds.
func TestWithdrawalSettlementNeedsTheBoundSigner(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	setSender := func(address string) {
		t.Helper()
		result := db.Exec(`UPDATE chain_transactions SET sender_address = ? WHERE id = ?`,
			address, scenario.transaction.ID)
		if result.Error != nil {
			t.Fatalf("set the transaction sender to %s: %v", address, result.Error)
		}
		if result.RowsAffected != 1 {
			t.Fatalf("setting the sender touched %d rows", result.RowsAffected)
		}
	}

	setSender(postingGuardOtherSigner)
	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.ProjectAssetPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, principal),
		"23514", "EVM principal settlement requires a successful bound-signer transaction",
		"settle a principal against a stranger's transaction")
	t.Logf("arm 119 refused from %s", refusal.Where)

	fee := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.nativeAccount,
		models.ProjectAssetPostingRoleNetworkFee, scenario.fee,
	)
	refusal = testutil.RequireRefusal(t,
		insertPosting(db, fee),
		"23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
		"settle a fee against a stranger's transaction")
	t.Logf("arm 262 refused from %s", refusal.Where)

	// The control: the same two postings once the sender is the bound signer
	// again, nothing else touched.
	setSender(outboundSettlementSigner)
	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle against the bound signer's transaction: %v", err)
	}
}

// TestWithdrawalFeeNeedsAWellFormedRawFee covers line 283, the first of the two
// arms that share the message 'linked transaction fee raw/display values are
// inconsistent'. Line 288 compares the two numbers and the suite already
// reaches it; line 283 is the earlier one that refuses a raw fee that is not an
// unsigned integer at all, which ck_chain_transactions_fee permits (it asks
// only that raw_fee be non-blank when fee is present).
func TestWithdrawalFeeNeedsAWellFormedRawFee(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	setRawFee := func(raw string) {
		t.Helper()
		result := db.Exec(`UPDATE chain_transactions SET raw_fee = ? WHERE id = ?`,
			raw, scenario.transaction.ID)
		if result.Error != nil {
			t.Fatalf("set the raw fee to %q: %v", raw, result.Error)
		}
		if result.RowsAffected != 1 {
			t.Fatalf("setting the raw fee touched %d rows", result.RowsAffected)
		}
	}

	setRawFee("21000000000000 wei")
	fee := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.nativeAccount,
		models.ProjectAssetPostingRoleNetworkFee, scenario.fee,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, fee),
		"23514", "linked transaction fee raw/display values are inconsistent",
		"settle a fee whose atomic value is not an integer")
	t.Logf("arm 283 refused from %s", refusal.Where)

	// The control: the same posting once the atomic value is an integer again.
	setRawFee("21000000000000")
	if err := settleOutboundScenario(db, scenario, false, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the fee against a well-formed raw fee: %v", err)
	}
}

// ARM 185, 'withdrawal network-fee settlement requires a canonical runtime
// identity', is NOT covered here and cannot be reached from any fixture in this
// package. It needs a network whose chain code is neither of the two legacy
// EVM codes nor evm-<id>, AND no chain_runtime_identities row. Three fences
// stand in the way, each of them deliberate:
//
//   - reject_chain_codec_identity_mutation makes chains.code immutable, so the
//     EVM fixture cannot be taken off the chain-code shortcut.
//   - reject_blockchain_codec_identity_mutation makes blockchains.chain_id
//     immutable, so it cannot be repointed at a non-EVM chains row either.
//   - reject_chain_runtime_identity_mutation refuses DELETE, and every non-EVM
//     fixture in this package builds its network through provisioning.Seed,
//     which always writes the identity.
//
// Reaching it means a purpose-built non-EVM network seeded without
// provisioning.Seed, with family-spelled hashes throughout. That is a fixture,
// not a fix, and it is recorded here rather than faked.

// TestRentSettlementArms covers lines 317, 328 and 352 -- the whole 'rent'
// branch, which no test reached. Rent is the lamports an SPL payment funds a
// fresh destination token account with: real money leaving a project account
// with no chain effect of its own to compare against.
//
// The controls here are by NEXT ARM rather than by success: posting rent that
// settles needs a landed Solana intent, which needs that chain's fixtures. Each
// corrected write is refused further down the same branch, naming a different
// message, which is what separates a real arm from a typo.
func TestRentSettlementArms(t *testing.T) {
	// Six decimals: the token asset's precision, so the same amount is a legal
	// write against both accounts and only the ASSET differs between the two
	// cases below. A rent amount the token cannot express is refused by
	// 'outbound amount exceeds asset decimal precision' instead, which would
	// have made the token case pass for the wrong reason.
	rentAmount := testutil.MustParseExactAmount("0.002039")

	t.Run("failed withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		scenario := seedOutboundSettlementScenario(
			t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
			"0.000021", "21000000000000", "0.001", false, false, true,
		)
		rent := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.nativeAccount,
			models.ProjectAssetPostingRoleRent, rentAmount,
		)
		refusal := testutil.RequireRefusal(t,
			insertPosting(db, rent),
			"23514", "rent settlement requires a confirmed successful withdrawal",
			"charge rent for an account a failed payment never created")
		t.Logf("arm 317 refused from %s", refusal.Where)
	})

	t.Run("confirmed withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		scenario := seedOutboundSettlementScenario(
			t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
			"0.000021", "21000000000000", "0.001", true, true, true,
		)

		// Same write as the failed case, against a confirmed successful
		// withdrawal: past arm 317, refused by the asset arm below.
		onToken := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.principalAccount,
			models.ProjectAssetPostingRoleRent, rentAmount,
		)
		refusal := testutil.RequireRefusal(t,
			insertPosting(db, onToken),
			"23514", "withdrawal rent settlement must use the network native asset",
			"charge rent in the token being sent")
		t.Logf("arm 328 refused from %s", refusal.Where)

		// Same write with only the asset corrected: past arm 328, refused for
		// the evidence it has not got.
		onNative := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.nativeAccount,
			models.ProjectAssetPostingRoleRent, rentAmount,
		)
		refusal = testutil.RequireRefusal(t,
			insertPosting(db, onNative),
			"23514", "rent settlement requires the landed intent that funded the account",
			"charge rent no signed intent ever funded")
		t.Logf("arm 352 refused from %s", refusal.Where)
	})
}

// TestWithdrawalSettlementNeedsItsConsumedReservation covers line 380,
// 'withdrawal settlement posting requires one matching consumed reservation'.
//
// This is the arm that makes a settlement and the hold it releases one atomic
// fact. Without it a posting could debit an account whose hold stays active --
// the same money reserved twice -- and nothing else in the schema would notice,
// because the reservation carries the posting's id, not the other way round.
func TestWithdrawalSettlementNeedsItsConsumedReservation(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.ProjectAssetPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, principal),
		"23514", "withdrawal settlement posting requires one matching consumed reservation",
		"settle a principal while its hold stays active")
	t.Logf("arm 380 refused from %s", refusal.Where)

	// The control: the same posting, in one transaction with the hold it
	// consumes.
	if err := settleOutboundScenario(db, scenario, true, false,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the principal together with its hold: %v", err)
	}
}

// TestOperatorAdjustmentAuditArmIsTakenByTheForeignKey records that line 388,
// 'operator adjustment requires an audit event', CANNOT fire.
//
// project_asset_postings_audit_event_id_fkey references audit_events(id) and is
// not deferrable, so it is evaluated at statement time while this trigger is
// deferred to COMMIT: an adjustment citing an audit event that does not exist
// is refused with 23503 long before the arm runs, and nothing can delete an
// audit event out from under a posting either (ON DELETE RESTRICT). The arm is
// a belt on a fastened belt, not a hole -- and the property it was written for
// is still proven here, by the fence that actually holds it.
func TestOperatorAdjustmentAuditArmIsTakenByTheForeignKey(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	amount := testutil.MustParseExactAmount("1.5")
	adjustment := func(auditID uuid.UUID) models.ProjectAssetPosting {
		return models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: account.ID,
			BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
			Direction: models.ProjectAssetPostingDirectionCredit,
			Amount:    amount, RawAmount: amount.String(),
			Role:         models.ProjectAssetPostingRoleAdjustment,
			SourceType:   models.ProjectAssetPostingSourceOperatorAdjustment,
			AuditEventID: &auditID, CreatedBy: "operator@example.test",
			EffectiveAt: time.Now().UTC(),
		}
	}

	testutil.RequireRefusal(t,
		insertPosting(db, adjustment(uuid.New())),
		"23503", "project_asset_postings_audit_event_id_fkey",
		"adjust a balance citing an audit event that does not exist")

	// The control: the same write citing an audit event that does exist.
	if err := insertPosting(db, adjustment(
		createOutboundAudit(t, db, "outbound.balance.adjustment"),
	)); err != nil {
		t.Fatalf("adjust a balance with real provenance: %v", err)
	}
}

// TestReversalMustInvertItsOriginal covers line 403, 'reversal must exactly
// invert one posting and have audit provenance'.
//
// project_asset_postings_reverses_posting_id_fkey pins that the original
// EXISTS; nothing but this arm pins that the reversal is its inverse, and that
// it belongs to the same account. A reversal for the wrong
// magnitude is how a ledger silently stops balancing.
func TestReversalMustInvertItsOriginal(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	account := createOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	original := creditOutboundAccount(t, db, account, testutil.MustParseExactAmount("4"))

	reversal := func(amount ledger.ExactAmount) models.ProjectAssetPosting {
		auditID := createOutboundAudit(t, db, "outbound.balance.reversal")
		return models.ProjectAssetPosting{
			ID: uuid.New(), ProjectAssetAccountID: account.ID,
			BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
			Direction: models.ProjectAssetPostingDirectionDebit,
			Amount:    amount, RawAmount: amount.String(),
			Role:         models.ProjectAssetPostingRoleReversal,
			SourceType:   models.ProjectAssetPostingSourceReversal,
			AuditEventID: &auditID, ReversesPostingID: &original.ID,
			CreatedBy: "operator@example.test", EffectiveAt: time.Now().UTC(),
		}
	}

	refusal := testutil.RequireRefusal(t,
		insertPosting(db, reversal(testutil.MustParseExactAmount("3"))),
		"23514", "reversal must exactly invert one posting and have audit provenance",
		"reverse a four-unit credit with a three-unit debit")
	t.Logf("arm 403 refused from %s", refusal.Where)

	// The control: the same write for the amount it claims to reverse.
	if err := insertPosting(db, reversal(original.Amount)); err != nil {
		t.Fatalf("reverse the credit exactly: %v", err)
	}
}

// TestUnreachablePostingSourceArmsAreTheTableCheck records the two arms of this
// function that CANNOT fire, and which fence takes each. Both are CASE ELSE
// arms over a column whose value set is already closed by a CHECK evaluated at
// INSERT time, while the trigger is deferred to COMMIT: the CHECK always wins.
//
//   - line 356 'unsupported withdrawal settlement posting role %'
//     taken by ck_project_asset_postings_source, whose withdrawal_settlement
//     arm admits only principal, network_fee and rent.
//   - line 407 'unsupported project asset posting source %'
//     also taken by ck_project_asset_postings_source. An unknown source_type
//     violates project_asset_postings_source_type_check too, and which of the
//     two names the refusal is declaration order, not meaning: pg_dump prints
//     ck_ first, so ck_ is what the error says. The assertion below pins the
//     one this schema actually reports.
//
// They are dead code, not holes. This test fails if that ever stops being true,
// which is the only way the report above can be kept honest.
func TestUnreachablePostingSourceArmsAreTheTableCheck(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	adjustmentRole := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.ProjectAssetPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	adjustmentRole.Role = models.ProjectAssetPostingRoleAdjustment
	testutil.RequireRefusal(t,
		insertPosting(db, adjustmentRole),
		"23514", "ck_project_asset_postings_source",
		"settle a withdrawal under a role the CASE has no branch for")

	err := db.Exec(`
		INSERT INTO project_asset_postings
		    (id, project_asset_account_id, blockchain_id, chain_asset_id, direction,
		     amount, raw_amount, role, source_type, created_by, effective_at)
		VALUES (?, ?, ?, ?, 'credit', 1, '1', 'adjustment', 'mystery_source',
		        'posting-guard-test', now())
	`, uuid.New(), scenario.nativeAccount.ID, fixture.BlockchainID,
		fixture.NativeAssetID).Error
	testutil.RequireRefusal(t, err,
		"23514", "ck_project_asset_postings_source",
		"post from a source the CASE has no branch for")
}
