package schemarules

import (
	"fmt"
	"strings"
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
		"0.000021", "21000000000000", "0.001", true, true,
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
		"0.000021", "21000000000000", "0.001", true, true,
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

	landed := func(state string, confirmations int) {
		testutil.MustExec(t, db, `
			UPDATE chain_transactions
			   SET state = ?, current_confirmation_count = ?, remaining_confirmation_count = required_confirmation_count - ?,
			       progress_percent = 100 * ? / required_confirmation_count,
			       confirmed_at = CASE WHEN ? = 'confirmed' THEN now() END
			 WHERE id = ?`, state, confirmations, confirmations, confirmations, state, scenario.transaction.ID)
	}
	landed("detected", 0)
	testutil.RequireRefusal(t, settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	), "23514", "withdrawal settlement requires one confirmed chain transaction debit",
		"settle a withdrawal whose transaction is short of its depth")
	landed("confirmed", int(*scenario.transaction.RequiredConfirmationCount))

	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the same withdrawal as a debit: %v", err)
	}
}

func TestWithdrawalSettlementNeedsTheWithdrawalTransactionRole(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedSettlementWithoutTransactionRole(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true,
	)

	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertPosting(db, principal),
		"23514", "withdrawal settlement requires transaction visibility with the withdrawal role",
		"settle a withdrawal whose transaction its ledger cannot see")
	t.Logf("arm 101 refused from %s", refusal.Where)

	linkWithdrawalTransactionRole(t, db, scenario)
	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle once the transaction is visible: %v", err)
	}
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
				"0.000021", "21000000000000", "0.001", true, true,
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
				insertSettlementPosting(db, scenario, principal),
				"23514", "EVM principal settlement requires a successful bound-signer transaction",
				"settle a principal against a stranger's transaction")
			t.Logf("arm 119 refused from %s", refusal.Where)

			fee := newOutboundSettlementPosting(
				scenario.withdrawal, scenario.nativeAccount,
				models.LedgerPostingRoleNetworkFee, scenario.fee,
			)
			refusal = testutil.RequireRefusal(t,
				insertSettlementPosting(db, scenario, fee),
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
		"0.000021", "21000000000000", "0.001", true, true,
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

// EVM is the network's identity, not its chain code: a failed receipt cannot confirm the payout, and neither of its
// debits stands beside a confirmation the chain denies.
func TestAConfirmedEVMPayoutNeedsASuccessfulReceipt(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixtureNamed(t, db, "outbound-evm", "eip155")
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", false, false,
	)
	testutil.RequireRefusal(t, finishOutboundWithdrawal(db, scenario, true),
		"23514", "confirmed EVM withdrawal requires a successful receipt outcome",
		"confirm a payout whose receipt failed")
	confirmed := scenario
	confirmed.succeeded = true
	settle := func(scenario outboundSettlementScenario, principal bool) error {
		return settleOutboundScenario(db, scenario, principal, !principal,
			scenario.nativeAccount, fixture.NativeAssetID, scenario.fee)
	}
	testutil.RequireRefusal(t, settle(confirmed, true),
		"23514", "EVM principal settlement requires a successful bound-signer transaction",
		"charge a principal its failed receipt never moved")
	testutil.RequireRefusal(t, settle(confirmed, false),
		"23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
		"charge the fee of a failed receipt to a confirmed payout")
	if err := finishOutboundWithdrawal(db, scenario, false); err != nil {
		t.Fatalf("fail the payout its receipt failed: %v", err)
	}
}

// A payout reads confirmed only once the ledger was charged its principal, and failed on chain only where its
// transaction failed: a settlement that posts one half of either ends nothing.
func TestAPayoutEndsOnlyAsItsLedgerAndItsTransactionSay(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true,
	)
	// Another payout's debit is not this one's.
	testutil.SeedChargedPrincipal(t, db, testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.TokenAssetID, "1").ID)
	testutil.RequireRefusal(t, finishOutboundWithdrawal(db, scenario, true),
		"23514", "payout_confirmed_is_debited", "confirm a payout with no debit")
	testutil.RequireRefusal(t, settleOutboundScenario(db, scenario, false, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	), "23514", "payout_confirmed_is_debited", "confirm a payout its fee alone was posted for")
	failed := scenario
	failed.succeeded = false
	testutil.RequireRefusal(t, settleOutboundScenario(db, failed, false, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	), "23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
		"charge the fee of a paid payout to one that reads failed")
	testutil.RequireRefusal(t, db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if err := tx.Model(&testutil.WithdrawalReservation{}).Where("id = ?", scenario.principalReservation.ID).
			Updates(map[string]any{"status": models.WithdrawalReservationStatusReleased, "terminal_at": now,
				"release_reason_code": "test", "released_by": "test", "updated_at": now}).Error; err != nil {
			return err
		}
		return finishOutboundWithdrawal(tx, scenario, true)
	}), "23514", "payout_confirmed_is_debited", "confirm a payout whose principal was freed")
	testutil.RequireRefusal(t, finishOutboundWithdrawal(db, scenario, false),
		"23514", "payout_failed_on_chain", "fail on chain a payout its transaction paid")
	if err := settleOutboundScenario(db, scenario, true, true,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	); err != nil {
		t.Fatalf("settle the payout with both its debits: %v", err)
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
			"0.000021", "21000000000000", "0.001", false, false,
		)
		rent := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.nativeAccount,
			models.LedgerPostingRoleRent, rentAmount,
		)
		refusal := testutil.RequireRefusal(t,
			insertSettlementPosting(db, scenario, rent),
			"23514", "rent settlement requires a confirmed successful withdrawal",
			"charge rent for an account a failed payment never created")
		t.Logf("arm 317 refused from %s", refusal.Where)
	})

	t.Run("confirmed withdrawal", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := testutil.SeedOutboundAssetFixture(t, db)
		scenario := seedOutboundSettlementScenario(
			t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
			"0.000021", "21000000000000", "0.001", true, true,
		)

		onToken := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.principalAccount,
			models.LedgerPostingRoleRent, rentAmount,
		)
		refusal := testutil.RequireRefusal(t,
			insertSettlementPosting(db, scenario, onToken),
			"23514", "withdrawal rent settlement must use the network native asset",
			"charge rent in the token being sent")
		t.Logf("arm 328 refused from %s", refusal.Where)

		onNative := newOutboundSettlementPosting(
			scenario.withdrawal, scenario.nativeAccount,
			models.LedgerPostingRoleRent, rentAmount,
		)
		refusal = testutil.RequireRefusal(t,
			insertSettlementPosting(db, scenario, onNative),
			"23514", "rent settlement requires the landed intent that funded the account",
			"charge rent no signed intent ever funded")
		t.Logf("arm 352 refused from %s", refusal.Where)
	})
}

// Nothing else notices a posting whose hold stays active: the reservation points at the posting, not back.
func TestWithdrawalSettlementNeedsItsConsumedReservation(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true,
	)

	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount,
		models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	refusal := testutil.RequireRefusal(t,
		insertSettlementPosting(db, scenario, principal),
		"23514", "withdrawal settlement posting requires one matching consumed reservation",
		"settle a principal while its hold stays active")
	t.Logf("arm 387 refused from %s", refusal.Where)

	resizeHold := func(by string) {
		testutil.WithTriggersDisabled(t, db, "withdrawal_reservations", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawal_reservations SET amount = amount + ?::numeric WHERE id = ?`,
				by, scenario.principalReservation.ID)
		})
	}
	resizeHold("-0.000001")
	testutil.RequireRefusal(t, settleOutboundScenario(db, scenario, true, false,
		scenario.nativeAccount, fixture.NativeAssetID, scenario.fee,
	), "23514", "withdrawal settlement posting requires one matching consumed reservation",
		"settle a principal its hold does not cover")
	resizeHold("0.000001")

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
	testutil.RequireRefusal(t, insertPosting(db, reversal(original.Amount)),
		"23505", "uq_ledger_postings_reversal", "reverse the credit a second time")
}

// The posting trigger has no arm for a source or role of no kind: the table's CHECK refuses both before it runs.
// Two CHECKs refuse an unknown source_type; the one named is declaration order (ck_ first in pg_dump).
func TestUnreachablePostingSourceArmsAreTheTableCheck(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
		"0.000021", "21000000000000", "0.001", true, true,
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

// Who paid a payout's fee is each family's own answer: its signer's address, case-folded on EVM alone, never a
// stranger's; a family with no answer of its own proves nobody. A payout failed on chain posts its fee alone.
func TestEachAccountFamilysFeeIsPaidByItsSigner(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	const stranger, otherCase, signer = "stranger", "the signer in capitals", "the signer"
	addresses := map[string]string{
		stranger: postingGuardOtherSigner, otherCase: strings.ToUpper(testutil.OutboundSettlementSigner),
		signer: testutil.OutboundSettlementSigner,
	}
	for namespace, settles := range map[string]string{
		"eip155": otherCase, "tron": signer, "solana": signer, "xrpl": signer, "cosmos": "",
	} {
		t.Run(namespace, func(t *testing.T) {
			fixture := testutil.SeedOutboundAssetFixtureNamed(t, db, "fee-"+namespace, namespace)
			scenario := seedOutboundSettlementScenario(
				t, db, fixture, fixture.TokenAssetID, "25.123456", "25123456",
				"0.000021", "21000000000000", "0.001", false, false,
			)
			for _, sender := range []string{stranger, otherCase, signer} {
				testutil.MustExec(t, db, `UPDATE chain_transactions SET sender_address = ? WHERE id = ?`,
					addresses[sender], scenario.transaction.ID)
				err := settleOutboundScenario(db, scenario, false, true,
					scenario.nativeAccount, fixture.NativeAssetID, scenario.fee)
				if sender == settles {
					if err != nil {
						t.Fatalf("settle the fee %s paid: %v", sender, err)
					}
					return
				}
				testutil.RequireRefusal(t, err,
					"23514", "fee settlement requires a bound-signer confirmed or protocol-failed receipt",
					"settle the fee "+sender+" paid")
			}
		})
	}
}

// The key and the unique name a debit once, for a hold of its own payout and account; the posting's check asks that
// the hold be of its purpose, which on a native payout one account cannot tell.
func TestAHoldIsConsumedOnlyByItsOwnDebit(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	scenario := seedOutboundSettlementScenario(
		t, db, fixture, fixture.NativeAssetID, "0.25", "250000000000000000",
		"0.000021", "21000000000000", "0.25", true, true,
	)
	const owner = "evm-outbound-worker"
	other := testutil.CreateOutboundWithdrawal(t, db, fixture, fixture.NativeAssetID, "0.25")
	othersHold := testutil.NewOutboundReservation(scenario.nativeAccount, other,
		models.WithdrawalReservationPurposePrincipal, "0.25", testutil.ClaimOutboundWithdrawal(t, db, other.ID, owner), owner)
	if err := db.Omit(clause.Associations).Create(&othersHold).Error; err != nil {
		t.Fatalf("hold the other payout's principal: %v", err)
	}
	principal := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.principalAccount, models.LedgerPostingRolePrincipal, scenario.withdrawal.Amount,
	)
	fee := newOutboundSettlementPosting(
		scenario.withdrawal, scenario.nativeAccount, models.LedgerPostingRoleNetworkFee, scenario.fee,
	)
	consumedBy := func(posting models.LedgerPosting, hold uuid.UUID) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if err := insertPosting(tx, posting); err != nil {
				return err
			}
			if err := consumeOutboundHold(tx, hold, posting.ID); err != nil {
				return err
			}
			return finishOutboundWithdrawal(tx, scenario, true)
		})
	}
	testutil.RequireRefusal(t, consumedBy(principal, othersHold.ID), "23503", "fk_withdrawal_reservations_settlement_posting",
		"consume one payout's hold by another's debit")
	const unmatched = "withdrawal settlement posting requires one matching consumed reservation"
	testutil.RequireRefusal(t, consumedBy(principal, scenario.feeReservation.ID), "23514", unmatched,
		"consume the fee's hold by the principal's debit")
	testutil.RequireRefusal(t, consumedBy(fee, scenario.principalReservation.ID), "23514", unmatched,
		"consume the principal's hold by the fee's debit")
	if err := consumedBy(principal, scenario.principalReservation.ID); err != nil {
		t.Fatalf("consume the principal's hold by its debit: %v", err)
	}
	testutil.RequireRefusal(t, consumeOutboundHold(db, othersHold.ID, principal.ID),
		"23505", "withdrawal_reservations_settlement_posting_id_key", "consume a second hold by one debit")
}
