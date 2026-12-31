package evmoutbound

import (
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Beside thousands of failed payouts another transaction's nonce proof ended, the claim reads the nonce of each repeat's
// failed payout by key, also before the first statistics, and the lane's log asks only the repeats what holds them.
func TestRepeatsOfDeadPayoutsReadEachNonceByKeyAndOnlyTheyAreAsked(t *testing.T) {
	t.Parallel()
	const failed, repeats, queued = 5_000, 20, 200
	r := evictedProof(t)
	r.prove(t, 2)
	r.fail(t)
	db, first := r.fixture.db, r.first.WithdrawalID
	// It repeats the first payout, and 19 of its copies repeat one each.
	waiting := createPreparationWithdrawal(t, r.fixture, r.fixture.tokenAssetID, "1.25")
	for _, copied := range []struct {
		table, own, where string
		source            any
		count             int
	}{
		{"withdrawals", `'id', md5('f' || n)::uuid, 'external_id', 'failed-' || n,
			'destination_address', '0x' || lpad(to_hex(n), 40, 'a')`, "id = ?", first, failed},
		{"evm_nonce_allocations", `'id', md5('a' || n)::uuid, 'withdrawal_id', md5('f' || n)::uuid, 'nonce', 1000 + n,
			'allocation_fencing_token', 1000 + n`, "withdrawal_id = ?", first, failed},
		{"signed_transaction_intents", `'id', md5('i' || n)::uuid, 'withdrawal_id', md5('f' || n)::uuid,
			'evm_nonce_allocation_id', md5('a' || n)::uuid, 'tx_hash', '0x' || md5('s' || n) || md5('s' || n),
			'signed_transaction_sha256', sha256(n::text::bytea)`, "withdrawal_id = ?", first, failed},
		{"evm_nonce_consumption_proofs", `'id', md5('p' || n)::uuid, 'nonce', 1000 + n, 'account_nonce', 1001 + n`,
			"nonce = ?", r.signed.Nonce(), failed},
		{"withdrawals", `'id', md5('q' || n)::uuid, 'external_id', 'queued-' || n,
			'destination_address', '0x' || lpad(to_hex(n), 40, CASE WHEN n < 20 THEN 'a' ELSE 'd' END)`, "id = ?",
			waiting, queued},
	} {
		testutil.WithTriggersDisabled(t, db, copied.table, func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `INSERT INTO `+copied.table+`
				SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
				  FROM `+copied.table+` AS one, generate_series(1, ?::int) AS n WHERE `+copied.where, copied.count, copied.source)
		})
	}
	testutil.NeverAnalyzed(t, db, "withdrawals", "signed_transaction_intents", "evm_nonce_allocations",
		"evm_nonce_consumption_proofs")

	// Nothing is funded, so the claim looks at every due payout.
	unfunded := treasuryBalance{blockchainID: r.fixture.blockchainID, atomic: big.NewInt(0), maximumFee: big.NewInt(1)}
	reading := treasuryReading{r.fixture.nativeAssetID: unfunded, r.fixture.tokenAssetID: unfunded}
	if err := db.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "evm_nonce_allocations")
		if _, err := (&Store{db: tx}).claimFundable(t.Context(), "scale", time.Minute, []uuid.UUID{r.fixture.blockchainID},
			reading); !errors.Is(err, ErrNoWithdrawal) {
			t.Fatalf("premise: the claim answered %v, want nothing to send", err)
		}
		if read := testutil.RowsRead(t, tx, "evm_nonce_allocations") - before; read == 0 || read > 2*failed {
			t.Errorf("the claim read %d nonces for %d repeats, want each by its key", read, repeats)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls := testutil.FunctionCalls(t, db, "payout_repeats_outflow", func(tx *gorm.DB) {
		(&Store{db: tx}).namePayoutSendHold(t.Context())
	}); calls == 0 || calls > repeats {
		t.Errorf("the log asked %d payouts what holds them, want only the %d repeats", calls, repeats)
	}
}
