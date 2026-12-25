package schemarules

import (
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The posting trigger is deferred to COMMIT; a plain Create() still reports it via its implicit transaction.
// Every refusal is paired with the same write corrected, so a typo cannot pass as a refusal.

const postingGuardOtherSigner = "0xcccccccccccccccccccccccccccccccccccccccc"

func insertPosting(db *gorm.DB, posting models.LedgerPosting) error {
	return db.Omit(clause.Associations).Create(&posting).Error
}

func TestChainEffectPostingMustMatchTheCanonicalEffect(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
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

	posting := func(amount ledger.ExactAmount) models.LedgerPosting {
		return models.LedgerPosting{
			ID: uuid.New(), LedgerAccountID: scenario.principalAccount.ID,
			BlockchainID: fixture.BlockchainID, ChainAssetID: fixture.TokenAssetID,
			Direction:     models.LedgerPostingDirectionCredit,
			Amount:        amount,
			Role:          models.LedgerPostingRoleChainEffect,
			SourceType:    models.LedgerPostingSourceChainEffect,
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

	if err := insertPosting(db, posting(effect.Amount)); err != nil {
		t.Fatalf("post the chain effect at its exact amount: %v", err)
	}
}

func TestWithdrawalSettlementPostingMustBeADebit(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	credited := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	credited.Direction = models.LedgerPostingDirectionCredit
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, credited),
		"23514", "withdrawal settlement requires one confirmed chain transaction debit",
		"credit a ledger account for a withdrawal it paid out")
	t.Logf("arm 91 refused from %s", refusal.Where)

	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the same withdrawal as a debit: %v", err)
	}
}

// Reachable only while the withdrawal is still broadcast with its transaction linked; the fixture sits there.
func TestWithdrawalSettlementNeedsTheWithdrawalTransactionRole(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedSettlementWithoutTransactionRole(t, db, fixture, true)

	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, principal),
		"23514", "withdrawal settlement requires transaction visibility with the withdrawal role",
		"settle a withdrawal whose transaction its ledger cannot see")
	t.Logf("arm 101 refused from %s", refusal.Where)

	// Confirming belongs to the control: withdrawals_confirmation_guard refuses it while the row is missing.
	if err := db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
		ChainTransactionID: scenario.transaction.ID,
		BlockchainID:       fixture.BlockchainID,
		Role:               models.LedgerTransactionSourceWithdrawal,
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

// seedOutboundSettlementScenario minus the ledger_chain_transaction_roles row; keep the two in step.
func seedSettlementWithoutTransactionRole(
	t *testing.T, db *gorm.DB, fixture testutil.OutboundAssetFixture, succeeded bool,
) outboundSettlementScenario {
	t.Helper()
	now := time.Now().UTC()
	if err := db.Omit(clause.Associations).Create(&models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "outbound-test",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: testutil.OutboundSettlementSigner,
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
	nativeAccount := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	testutil.CreditOutboundAccount(t, db, nativeAccount, testutil.MustParseExactAmount("10"))
	principalAccount := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	testutil.CreditOutboundAccount(t, db, principalAccount, testutil.MustParseExactAmount("100"))

	withdrawal := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, amount)
	fence := testutil.ClaimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	principalReservation := testutil.NewOutboundReservation(
		principalAccount, withdrawal,
		models.WithdrawalReservationPurposePrincipal, amount, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&principalReservation).Error; err != nil {
		t.Fatalf("create the principal hold: %v", err)
	}
	feeReservation := testutil.NewOutboundReservation(
		nativeAccount, withdrawal,
		models.WithdrawalReservationPurposeNetworkFee, feeHoldSize, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&feeReservation).Error; err != nil {
		t.Fatalf("create the fee hold: %v", err)
	}
	transaction, block := createConfirmedOutboundTransaction(
		t, db, fixture.BlockchainID, feeAmount, feeRaw, succeeded,
	)
	scenario := outboundSettlementScenario{
		fixture: fixture, principalAccount: principalAccount, nativeAccount: nativeAccount,
		withdrawal: withdrawal, principalReservation: principalReservation,
		feeReservation: feeReservation, transaction: transaction, block: block,
		principalRawAtomic: rawAtomic,
		fee:                testutil.MustParseExactAmount(feeAmount), feeRawAtomic: feeRaw,
	}
	insertOutboundCanonicalEvidence(t, db, scenario, true, true)
	// A fresh stamp, not `now` above: a payout is broadcast after it was created.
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

// The family is the network's runtime identity, whatever its chain code says.
func TestWithdrawalSettlementNeedsTheBoundSigner(t *testing.T) {
	t.Parallel()
	for _, code := range []string{"evm-8453", "outbound-evm"} {
		t.Run(code, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			fixture := testutil.SeedOutboundAssetFixtureNamed(t, db, code, "eip155")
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
				models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
			)
			refusal := testutil.RequireRefusal(t,
				insertPosting(db, principal),
				"23514", "EVM principal settlement requires a successful bound-signer transaction",
				"settle a principal against a stranger's transaction")
			t.Logf("arm 119 refused from %s", refusal.Where)

			fee := newOutboundSettlementPosting(
				scenario.withdrawal, scenario.nativeAccount,
				models.LedgerPostingRoleNetworkFee, scenario.fee,
			)
			refusal = testutil.RequireRefusal(t,
				insertPosting(db, fee),
				"23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
				"settle a fee against a stranger's transaction")
			t.Logf("arm 262 refused from %s", refusal.Where)

			setSender(testutil.OutboundSettlementSigner)
			if err := settleOutboundScenario(db, scenario, true, true,
				scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
			); err != nil {
				t.Fatalf("settle against the bound signer's transaction: %v", err)
			}
		})
	}
}

// A network without a runtime identity has no family, so no proof can pick its arm: it settles nothing.
func TestWithdrawalSettlementNeedsTheNetworksRuntimeIdentity(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixtureNamed(t, db, "evm-8453", "")
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)
	for _, posting := range []models.LedgerPosting{
		newOutboundSettlementPosting(scenario.withdrawal, scenario.principalAccount,
			models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount),
		newOutboundSettlementPosting(scenario.withdrawal, scenario.nativeAccount,
			models.LedgerPostingRoleNetworkFee, scenario.fee),
	} {
		testutil.RequireRefusal(t, insertPosting(db, posting),
			"23514", "withdrawal settlement requires a canonical runtime identity",
			fmt.Sprintf("settle a %s on a network with no runtime identity", posting.Role))
	}

	testutil.SeedRuntimeIdentity(t, db, fixture.BlockchainID, "eip155", "8453")
	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle once the network has its identity: %v", err)
	}
}

// EVM is the network's identity, not its chain code: a failed receipt cannot confirm the payout.
func TestAConfirmedEVMPayoutNeedsASuccessfulReceipt(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixtureNamed(t, db, "outbound-evm", "eip155")
	scenario := seedSettlementWithoutTransactionRole(t, db, fixture, false)
	if err := db.Omit(clause.Associations).Create(&models.LedgerChainTransactionRole{
		ChainTransactionID: scenario.transaction.ID, BlockchainID: fixture.BlockchainID,
		Role: models.LedgerTransactionSourceWithdrawal,
	}).Error; err != nil {
		t.Fatalf("link the withdrawal transaction role: %v", err)
	}
	testutil.RequireRefusal(t, finishOutboundWithdrawal(db, scenario.withdrawal.ID, scenario.transaction, true),
		"23514", "confirmed EVM withdrawal requires a successful receipt outcome",
		"confirm a payout whose receipt failed")
	if err := finishOutboundWithdrawal(db, scenario.withdrawal.ID, scenario.transaction, false); err != nil {
		t.Fatalf("fail the payout its receipt failed: %v", err)
	}
}

func TestWithdrawalFeeNeedsAWellFormedRawFee(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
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
		models.LedgerPostingRoleNetworkFee, scenario.fee,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, fee),
		"23514", "linked transaction fee raw/display values are inconsistent",
		"settle a fee whose atomic value is not an integer")
	t.Logf("arm 283 refused from %s", refusal.Where)

	setRawFee("21000000000000")
	if err := settleOutboundScenario(db, scenario, false, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the fee against a well-formed raw fee: %v", err)
	}
}

// Controls here are refusals by the next arm down: a settling rent posting needs a landed Solana intent.
func TestRentSettlementArms(t *testing.T) {
	t.Parallel()
	// Six decimals, the token's precision: more would be refused for precision and pass for the wrong reason.
	rentAmount := testutil.MustParseExactAmount("0.002039")

	t.Run("failed withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := testutil.SeedOutboundAssetFixture(t, db)
		scenario := seedOutboundSettlementScenario(
			t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
			"0.000021", "21000000000000", "0.001", false, false, true,
		)
		rent := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.nativeAccount,
			models.LedgerPostingRoleRent, rentAmount,
		)
		refusal := testutil.RequireRefusal(t,
			insertPosting(db, rent),
			"23514", "rent settlement requires a confirmed successful withdrawal",
			"charge rent for an account a failed payment never created")
		t.Logf("arm 317 refused from %s", refusal.Where)
	})

	t.Run("confirmed withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := testutil.SeedOutboundAssetFixture(t, db)
		scenario := seedOutboundSettlementScenario(
			t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
			"0.000021", "21000000000000", "0.001", true, true, true,
		)

		onToken := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.principalAccount,
			models.LedgerPostingRoleRent, rentAmount,
		)
		refusal := testutil.RequireRefusal(t,
			insertPosting(db, onToken),
			"23514", "withdrawal rent settlement must use the network native asset",
			"charge rent in the token being sent")
		t.Logf("arm 328 refused from %s", refusal.Where)

		onNative := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.nativeAccount,
			models.LedgerPostingRoleRent, rentAmount,
		)
		refusal = testutil.RequireRefusal(t,
			insertPosting(db, onNative),
			"23514", "rent settlement requires the landed intent that funded the account",
			"charge rent no signed intent ever funded")
		t.Logf("arm 352 refused from %s", refusal.Where)
	})
}

// An OP-stack L1 fee past its hold is posted as the chain charged it, beside the incident naming exactly the excess.
func TestAPayoutFeePastItsHoldIsPostedOnlyBesideItsIncident(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.00125", "1250000000000000", "0.001", true, true, true,
	)
	meta := models.WalletMeta{ID: uuid.New(), BlockchainID: fixture.BlockchainID}
	treasury := models.Wallet{
		ID: uuid.New(), Address: testutil.OutboundSettlementSigner, MetaID: meta.ID, DerivationPath: "m/44'/60'/0'/0/0",
	}
	for _, row := range []any{&meta, &treasury} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed the treasury wallet: %v", err)
		}
	}
	// The incident and the posting share a transaction, so a refused posting takes its incident with it.
	settled := func(excess string) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if excess != "" {
				if err := tx.Exec(`
					INSERT INTO treasury_incidents (
						blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind
					) VALUES (?, ?, ?, ?, ?::numeric, 'fee_hold_overrun')`,
					fixture.BlockchainID, scenario.transaction.ID, treasury.ID, fixture.NativeAssetID,
					excess).Error; err != nil {
					t.Fatalf("raise the incident: %v", err)
				}
			}
			return settleOutboundScenario(tx, scenario, true, true,
				scenario.nativeAccount, fixture.NativeAssetID, scenario.fee)
		})
	}

	const held = "reservation consumption must reference its matching settlement debit within the held amount"
	testutil.RequireRefusal(t, settled(""), "23514", held, "post a fee past its hold that no incident names")
	testutil.RequireRefusal(t, settled("-0.0003"), "23514", held,
		"post a fee past its hold beside an incident naming another excess")
	// The reservation guard refuses first; with it off in this private database, the posting guard refuses alone.
	toggle := func(state string) {
		if err := db.Exec(`ALTER TABLE withdrawal_reservations ` + state +
			` TRIGGER withdrawal_reservations_identity_guard`).Error; err != nil {
			t.Fatal(err)
		}
	}
	toggle("DISABLE")
	testutil.RequireRefusal(t, settled("-0.0003"), "23514",
		"withdrawal settlement posting requires one matching consumed reservation",
		"post a fee past its hold beside another excess, past the reservation guard")
	toggle("ENABLE")
	if err := settled("-0.00025"); err != nil {
		t.Fatalf("post the fee beside the incident naming its excess: %v", err)
	}
}

// Nothing else notices a posting whose hold stays active: the reservation points at the posting, not back.
func TestWithdrawalSettlementNeedsItsConsumedReservation(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, principal),
		"23514", "withdrawal settlement posting requires one matching consumed reservation",
		"settle a principal while its hold stays active")
	t.Logf("arm 387 refused from %s", refusal.Where)

	if err := settleOutboundScenario(db, scenario, true, false,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the principal together with its hold: %v", err)
	}
}

// The foreign key alone holds an adjustment's audit event: the posting trigger has nothing of its own to check.
func TestOperatorAdjustmentAuditArmIsTakenByTheForeignKey(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)

	amount := testutil.MustParseExactAmount("1.5")
	adjustment := func(auditID uuid.UUID) models.LedgerPosting {
		return models.LedgerPosting{
			ID: uuid.New(), LedgerAccountID: account.ID,
			BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
			Direction:    models.LedgerPostingDirectionCredit,
			Amount:       amount,
			Role:         models.LedgerPostingRoleAdjustment,
			SourceType:   models.LedgerPostingSourceOperatorAdjustment,
			AuditEventID: &auditID, CreatedBy: "operator@example.test",
			EffectiveAt: time.Now().UTC(),
		}
	}

	testutil.RequireRefusal(t,
		insertPosting(db, adjustment(uuid.New())),
		"23503", "fk_ledger_postings_audit_event",
		"adjust a balance citing an audit event that does not exist")

	if err := insertPosting(db, adjustment(
		testutil.CreateOutboundAudit(t, db, "outbound.balance.adjustment"),
	)); err != nil {
		t.Fatalf("adjust a balance with real provenance: %v", err)
	}
}

func TestReversalMustInvertItsOriginal(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	account := testutil.CreateOutboundAccount(t, db, fixture, fixture.NativeAssetID)
	token := testutil.CreateOutboundAccount(t, db, fixture, fixture.TokenAssetID)
	original := testutil.CreditOutboundAccount(t, db, account, testutil.MustParseExactAmount("4"))

	reversal := func(amount ledger.ExactAmount) models.LedgerPosting {
		auditID := testutil.CreateOutboundAudit(t, db, "outbound.balance.reversal")
		return models.LedgerPosting{
			ID: uuid.New(), LedgerAccountID: account.ID,
			BlockchainID: account.BlockchainID, ChainAssetID: account.ChainAssetID,
			Direction:    models.LedgerPostingDirectionDebit,
			Amount:       amount,
			Role:         models.LedgerPostingRoleReversal,
			SourceType:   models.LedgerPostingSourceReversal,
			AuditEventID: &auditID, ReversesPostingID: &original.ID,
			CreatedBy: "operator@example.test", EffectiveAt: time.Now().UTC(),
		}
	}

	refusal := testutil.RequireRefusal(t,
		insertPosting(db, reversal(testutil.MustParseExactAmount("3"))),
		"23514", "reversal must exactly invert one posting of its account",
		"reverse a four-unit credit with a three-unit debit")
	t.Logf("arm 410 refused from %s", refusal.Where)

	elsewhere := reversal(original.Amount)
	elsewhere.LedgerAccountID, elsewhere.ChainAssetID = token.ID, token.ChainAssetID
	testutil.RequireRefusal(t, insertPosting(db, elsewhere),
		"23514", "reversal must exactly invert one posting of its account", "reverse the credit on another account")

	if err := insertPosting(db, reversal(original.Amount)); err != nil {
		t.Fatalf("reverse the credit exactly: %v", err)
	}
}

// The posting trigger has no arm for a source or role of no kind: the table's CHECK refuses both before it runs.
// Two CHECKs refuse an unknown source_type; the one named is declaration order (ck_ first in pg_dump).
func TestUnreachablePostingSourceArmsAreTheTableCheck(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)

	adjustmentRole := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	adjustmentRole.Role = models.LedgerPostingRoleAdjustment
	testutil.RequireRefusal(t,
		insertPosting(db, adjustmentRole),
		"23514", "ck_ledger_postings_source",
		"settle a withdrawal under a role the CASE has no branch for")

	err := db.Exec(`
		INSERT INTO ledger_postings
		    (id, ledger_account_id, blockchain_id, chain_asset_id, direction,
		     amount, role, source_type, created_by, effective_at)
		VALUES (?, ?, ?, ?, 'credit', 1, 'adjustment', 'mystery_source',
		        'posting-guard-test', now())
	`, uuid.New(), scenario.nativeAccount.ID, fixture.BlockchainID,
		fixture.NativeAssetID).Error
	testutil.RequireRefusal(t, err,
		"23514", "ck_ledger_postings_source",
		"post from a source the CASE has no branch for")
}

// Each account family's fee sender proof: the bound signer's own address, case-folded on EVM alone, never a missing one.
func TestEachAccountFamilyProvesItsFeeSenderByItsOwnSpelling(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	for _, c := range []struct {
		family, sender, signer string
		want                   bool
	}{
		{"evm", "0xAbCd00", "0xabcd00", true},
		{"evm", "0xabcd00", "0xabcd01", false},
		{"tron", "TAbcd", "TAbcd", true},
		{"tron", "TAbcd", "Tabcd", false},
		{"solana", "Abcd", "Abcd", true},
		{"solana", "Abcd", "abcd", false},
		{"xrpl", "rAbcd", "rAbcd", true},
		{"xrpl", "rAbcd", "rabcd", false},
	} {
		var proved, unbound bool
		if err := db.Raw(`SELECT public.`+c.family+`_withdrawal_fee_sender_proved(?, ?)`, c.sender, c.signer).
			Scan(&proved).Error; err != nil {
			t.Fatalf("%s proves %s against %s: %v", c.family, c.sender, c.signer, err)
		}
		if proved != c.want {
			t.Errorf("%s proves a fee sent by %s for the signer %s: %v, want %v", c.family, c.sender, c.signer, proved,
				c.want)
		}
		if err := db.Raw(`SELECT public.`+c.family+`_withdrawal_fee_sender_proved(?, NULL)`, c.sender).
			Scan(&unbound).Error; err != nil || unbound {
			t.Errorf("%s proves a fee sent by %s with no bound signer: %v, %v", c.family, c.sender, unbound, err)
		}
	}
}

// The fee posting's family dispatch fails closed: a namespace with no sender proof of its own proves no sender, even
// one that reads as the bound signer.
func TestAFeeOnAFamilyWithNoSenderProofIsRefused(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true, true,
	)
	fee := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.nativeAccount, models.LedgerPostingRoleNetworkFee, scenario.fee,
	)
	judge := func(namespace string) error {
		return db.Exec(`
			SELECT public.validate_withdrawal_fee_posting(
			           jsonb_populate_record(NULL::public.ledger_postings, jsonb_build_object(
			               'withdrawal_id', ?::uuid, 'blockchain_id', ?::uuid, 'chain_asset_id', ?::uuid,
			               'amount', ?::numeric)),
			           'confirmed', NULL, spend.id, spend.fee, spend.raw_fee, spend.sender_address, ?, ?)
			  FROM chain_transactions AS spend WHERE spend.id = ?`,
			*fee.WithdrawalID, fee.BlockchainID, fee.ChainAssetID, fee.Amount.String(), namespace,
			testutil.OutboundSettlementSigner, scenario.transaction.ID).Error
	}
	if err := judge("eip155"); err != nil {
		t.Fatalf("judge the EVM fee of the bound signer's transaction: %v", err)
	}
	testutil.RequireRefusal(t, judge("cosmos"),
		"23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
		"settle a fee on a network whose family has no sender proof")
}
