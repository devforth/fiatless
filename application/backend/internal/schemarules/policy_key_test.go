package schemarules

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A payment counts to what a policy of its own network asks, sits in a block of its own network, and starts at
// generation zero.
func TestAPaymentIsBoundToItsNetworksPolicyAndBlock(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := testutil.SeedConfirmationBlockchain(t, db, "policy-key-a", "MAINNET")
	other := testutil.SeedConfirmationBlockchain(t, db, "policy-key-b", "MAINNET")
	policy, othersPolicy := uuid.New(), uuid.New()
	testutil.CreateConfirmationPolicy(t, db, policy, network, 1, new(int64(19)))
	testutil.CreateConfirmationPolicy(t, db, othersPolicy, other, 1, new(int64(19)))
	blockID, hash, position := uuid.New(), "others-block", int64(10)
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: blockID, BlockchainID: other, Position: position, BlockHash: &hash, Status: models.ChainBlockStatusCanonical,
		Metadata: datatypes.JSON(`{}`), ParentHash: new("fixture-parent"), BlockTime: new(time.Now().UTC()),
	}).Error; err != nil {
		t.Fatalf("store the other network's block: %v", err)
	}
	store := func(payment models.ChainTransaction) error {
		return db.Omit(clause.Associations).Create(&payment).Error
	}

	stored := testutil.NewDetectedCountTransaction(network, policy, 1, 19, "stored")
	if err := store(stored); err != nil {
		t.Fatalf("store a payment under its network's policy: %v", err)
	}
	testutil.RequireRefusal(t, store(testutil.NewDetectedCountTransaction(network, othersPolicy, 1, 19, "others-policy")),
		"23503", "fk_chain_transactions_policy", "a payment under another network's policy")
	testutil.RequireRefusal(t, store(testutil.NewDetectedCountTransaction(network, policy, 1, 20, "one-above")),
		"23503", "fk_chain_transactions_policy", "a payment with a count one above its policy's")
	testutil.RequireRefusal(t, db.Exec(`UPDATE chain_transactions SET required_confirmation_count = 20,
		remaining_confirmation_count = 20 WHERE id = ?`, stored.ID).Error,
		"23503", "fk_chain_transactions_policy", "a stored payment's count raised past its policy's")

	placed := testutil.NewDetectedCountTransaction(network, policy, 1, 19, "others-block")
	placed.InclusionBlockID, placed.InclusionPosition, placed.InclusionBlockHash = &blockID, &position, &hash
	placed.RequiredPosition = new(position + 18)
	testutil.RequireRefusal(t, store(placed), "23514", "inclusion block position/hash differs",
		"a payment in another network's block")

	started := testutil.NewDetectedCountTransaction(network, policy, 1, 19, "generation-5")
	started.CanonicalityGeneration = 5
	testutil.RequireRefusal(t, store(started), "23514", "must start at zero", "a new payment at generation 5")
}

// A case names its own payout's signed transaction, and opens pending: one born resolved would read as an operator's
// ruling with no audit event behind it, and an XRPL payout held for one would be signed again.
func TestACaseNamesItsOwnPayoutsTransactionAndOpensPending(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	signed, another := f.signingWithdrawal(t, "case-test"), f.signingWithdrawal(t, "case-test")
	intent := uuid.New()
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		if err := storeIntent(t, f, tx, signed, "bitcoin", map[string]any{"id": intent}); err != nil {
			t.Fatalf("store the signed transaction: %v", err)
		}
	})
	open := func(withdrawal uuid.UUID, columns, values string) error {
		return f.db.Exec(`INSERT INTO outbound_reconciliation_cases (id, blockchain_id, withdrawal_id,
			signed_transaction_intent_id, reason_code, created_by, next_attempt_at, status`+columns+`)
			VALUES (gen_random_uuid(), ?, ?, ?, 'case_test', 'case-test', `+values+`)`, f.blockchainID, withdrawal, intent).Error
	}
	testutil.RequireRefusal(t, open(another, "", `now(), 'pending'`), "23503", "fk_outbound_reconciliation_intent",
		"a case that names another payout's signed transaction")
	testutil.RequireRefusal(t, open(signed, ", resolution_code, resolution_actor_id, resolved_at",
		`NULL, 'resolved', 'landed', 'nobody', clock_timestamp() + interval '1 second'`), "23514",
		"must start pending and unclaimed", "a case born resolved")
	if err := open(signed, "", `now(), 'pending'`); err != nil {
		t.Fatalf("open a case of the payout's own transaction: %v", err)
	}
}
