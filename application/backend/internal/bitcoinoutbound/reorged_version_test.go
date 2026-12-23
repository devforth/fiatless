package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Scanning, reverting and settling a payout's versions, as the scanner and the lane run them: as fiatless_runtime.
func TestAReorganisedOutVersionThePayoutDoesNotRecordOpensNoCase(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)

	if err := f.rewind(t, f.detectedIn(t, 20, first.TxID)); err != nil {
		t.Fatalf("reverting a version the payout does not record failed, which halts the chain: %v", err)
	}
	if got, want := f.reorgState(t), "broadcast tx="+second.TxID+" cases= account=active"; got != want {
		t.Fatalf("after the rewind the payout is %q, want %q", got, want)
	}
	f.observeSpend(t, second.TxID, []string{nonPalindromicTxID + ":0"})
	f.settleAsRuntime(t)
	if got, want := f.reorgState(t), "confirmed tx="+second.TxID+" cases= account=active"; got != want {
		t.Fatalf("after the recorded version landed the payout is %q, want %q", got, want)
	}
}

// Competing blocks can swap back and forth: the other version reorganised out leaves the recorded one's case as it was.
func TestAnotherVersionReorganisedOutBesideAnOpenCaseLeavesTheCase(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)

	if err := f.rewind(t, f.detectedIn(t, 20, second.TxID)); err != nil {
		t.Fatalf("revert the recorded version: %v", err)
	}
	if err := f.rewind(t, f.detectedIn(t, 21, first.TxID)); err != nil {
		t.Fatalf("reverting the other version beside the open case failed, which halts the chain: %v", err)
	}
	if got, want := f.reorgState(t),
		"broadcast tx="+second.TxID+" cases=open:"+second.TxID+" account=frozen"; got != want {
		t.Fatalf("after both reorgs the payout is %q, want %q", got, want)
	}
}

func TestSettlingByAnotherVersionEndsTheRecordedVersionsReorgCase(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)

	if err := f.rewind(t, f.detectedIn(t, 20, second.TxID)); err != nil {
		t.Fatalf("revert the recorded version: %v", err)
	}
	if got, want := f.reorgState(t),
		"broadcast tx="+second.TxID+" cases=open:"+second.TxID+" account=frozen"; got != want {
		t.Fatalf("after the recorded version was reverted the payout is %q, want %q", got, want)
	}
	// The other version spends the same coin, so the recorded one can never land.
	f.observeSpend(t, first.TxID, []string{nonPalindromicTxID + ":0"})
	f.settleAsRuntime(t)
	if got, want := f.reorgState(t), "confirmed tx="+first.TxID+
		" cases=resolved:"+codeOtherVersionConfirmed+":"+second.TxID+" account=active"; got != want {
		t.Fatalf("after the other version settled the payout is %q, want %q", got, want)
	}
	if got := f.scalar(t, `
		SELECT audit.actor_id || ' ' || audit.action FROM outbound_canonical_reorg_cases AS reorg_case
		  JOIN audit_events AS audit ON audit.action = 'withdrawal.canonical_reorg_superseded'
		   AND audit.target_id = reorg_case.withdrawal_id::text AND audit.metadata ->> 'case_id' = reorg_case.id::text
		 WHERE reorg_case.withdrawal_id = ?`, f.withdrawalID); got != "settler-1 withdrawal.canonical_reorg_superseded" {
		t.Fatalf("the case was closed by %q, want the settlement's audited supersession", got)
	}
	// The merchant sees the payout end by the version that landed.
	api, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := api.GetWithdrawal(context.Background(), f.withdrawalID)
	if err != nil || record.TxHash == nil {
		t.Fatalf("read the payout as the API does: %+v, %v", record, err)
	}
	if got, want := record.EffectiveStatus+" tx="+*record.TxHash, "confirmed tx="+first.TxID; got != want {
		t.Fatalf("the API shows the payout as %q, want %q", got, want)
	}

	// Nothing is left frozen: a later payout with its own coin goes out.
	f.fund(t, nonPalindromicTxID, 1, 400_000)
	later := f.seedWithdrawal(t, "0.001")
	worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("send the later payout: %v", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		later); got != "broadcast/1" {
		t.Fatalf("a later payout is %s, want broadcast/1", got)
	}
}

// The settlement consumes the last version's holds, whichever version landed: a reorg takes either one back into a case.
func TestAReorgTakesBackAPayoutSettledByEitherVersion(t *testing.T) {
	t.Parallel()
	for name, landed := range map[string]int{"the cheaper first": 0, "the dearer second": 1} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			first, second := f.twoVersions(t)
			txID := []PreparedTransaction{first, second}[landed].TxID
			f.observeSpend(t, txID, []string{nonPalindromicTxID + ":0"})
			f.settleAsRuntime(t)
			balance := func() string {
				return f.scalar(t, `SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END))::text
					  FROM ledger_postings`)
			}
			if err := f.rewind(t, uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`,
				txID))); err != nil {
				t.Fatalf("reverting the settled version failed, which halts the chain: %v", err)
			}
			if got, want := f.reorgState(t)+" ledger="+balance(),
				"confirmed tx="+txID+" cases=open:"+txID+" account=frozen ledger=1"; got != want {
				t.Fatalf("after the rewind the payout is %q, want %q", got, want)
			}
		})
	}
}

// A reorg took the payout's block and another transaction took its coin: each door that ends the payout on that proof ends
// its reorg case too, lifts the case's freeze and ends the items its lanes set aside.
func TestEachSpentCoinsDoorEndsTheReorgAndSetAsideCasesOfItsPayout(t *testing.T) {
	t.Parallel()
	for name, code := range map[string]string{"failed": ops.SpentPayoutCode, "confirmed": ops.PaidPayoutCode} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.broadcastSigned(t, nonPalindromicTxID)
			version := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID)
			if err := f.rewind(t, f.detectedIn(t, 20, version)); err != nil {
				t.Fatalf("revert the payout's transaction: %v", err)
			}
			if got, want := f.reorgState(t), "broadcast tx="+version+" cases=open:"+version+" account=frozen"; got != want {
				t.Fatalf("after the reorg the payout is %q, want %q", got, want)
			}
			spender, door := foreignSpend, func() error { _, err := f.failSpent(t, true); return err }
			if name == "confirmed" {
				spender, door = paidElsewhere, func() error { _, err := f.settleSpent(t, true); return err }
				f.paidBy(t, spender, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury,
					sats: 900_000}}, 398_000)
			} else {
				f.observeSpend(t, spender, []string{nonPalindromicTxID + ":0"})
			}
			if _, err := f.store.ParkUnresolvableSigning(context.Background(), []uuid.UUID{f.blockchainID},
				"bitcoin-gate"); err != nil {
				t.Fatalf("park the payout: %v", err)
			}
			items := []quarantine.Item{
				{Lane: quarantine.Payout, ID: f.withdrawalID, BlockchainID: f.blockchainID},
				{Lane: quarantine.Reconciliation, BlockchainID: f.blockchainID, ID: uuid.MustParse(f.scalar(t,
					`SELECT id::text FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`, f.withdrawalID))},
			}
			for _, item := range items {
				if err := quarantine.SetAside(f.db, item, "claim_refused SQLSTATE 23514"); err != nil {
					t.Fatal(err)
				}
			}
			if err := door(); err != nil {
				t.Fatalf("end the payout whose coin was taken: %v", err)
			}
			want := name + " tx=" + map[bool]string{true: spender, false: version}[name == "confirmed"] +
				" cases=resolved:" + code + ":" + version + " account=active"
			if got := f.reorgState(t); got != want {
				t.Fatalf("after the door the payout is %q, want %q", got, want)
			}
			for _, item := range items {
				if got := testutil.SetAsideState(t, f.db, item.Lane, item.ID); got != "none" {
					t.Errorf("the ended payout's %s item is still %s", item.Lane, got)
				}
			}
		})
	}
}

// Two versions of one payout over one coin: the first answer is lost, the dearer second is accepted.
func (f *outboundFixture) twoVersions(t *testing.T) (first, second PreparedTransaction) {
	t.Helper()
	for index, rate := range []int64{10, 40} {
		claimed := f.claim(t)
		request := f.request()
		request.FeeRateSatPerVByte = rate
		prepared, err := f.store.PrepareSignedTransaction(context.Background(), claimed.Lease, f.signer, request)
		if err != nil {
			t.Fatalf("prepare at %d sat/vB: %v", rate, err)
		}
		outcome, answer := SendAmbiguous, errors.New("post to node: context deadline exceeded")
		if index == 1 {
			outcome, answer = SendAccepted, nil
		}
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) { return outcome, prepared.TxID, answer }); err != nil {
			t.Fatalf("broadcast at %d sat/vB: %v", rate, err)
		}
		if index == 0 {
			first = prepared
		} else {
			second = prepared
		}
	}
	if got, want := f.reorgState(t), "broadcast tx="+second.TxID+" cases= account=active"; got != want ||
		first.TxID == second.TxID {
		t.Fatalf("after two sends the payout is %q (versions %s, %s), want %q", got, first.TxID, second.TxID, want)
	}
	return first, second
}

// What the chain-neutral scanner writes for a detected transaction: a canonical block, the row and a live event.
func (f *outboundFixture) detectedIn(t *testing.T, position int, txHash string) uuid.UUID {
	t.Helper()
	blockID, blockHash := uuid.New(), fmt.Sprintf("%s%02x", strings.Repeat("d", 62), position)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("78", 32))
	var policyID uuid.UUID
	if err := f.db.Raw(`SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	transactionID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			required_position, confirmation_calculated_at, scanner_stale, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'detected', ?, 1, 1, 0, 1, 0, ?, now(), FALSE, '{}'::jsonb, now(), now())`,
		transactionID, f.blockchainID, txHash, blockID, position, blockHash, policyID, position)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, block_id, block_position, block_hash,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time, metadata,
			created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical', 'provisional', 1, now(),
			'{}'::jsonb, now(), now())`,
		uuid.New(), f.blockchainID, transactionID, blockID, position, blockHash, txHash, txHash)
	testutil.RecordPayoutTransfer(t, f.db, transactionID)
	return transactionID
}

// What scan.Scanner.rewind does to an affected transaction, in one transaction; its error halts the chain.
func (f *outboundFixture) rewind(t *testing.T, transactionID uuid.UUID) error {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(f.db, "bitcoin-reorg-scanner")
	if err != nil {
		t.Fatal(err)
	}
	var rewound error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		rewound = runtime.Transaction(func(tx *gorm.DB) error {
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE chain_transactions
				   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
				       inclusion_block_hash = NULL, current_confirmation_count = 0,
				       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
				       required_position = NULL, processed_position = NULL, confirmation_calculated_at = ?,
				       scanner_stale = true, scanner_lag = NULL, reverted_at = ?, updated_at = ?
				 WHERE id = ?`, now, now, now, transactionID).Error; err != nil {
				return err
			}
			if err := processor.ReverseReorgTx(context.Background(), tx, transactionID, now); err != nil {
				return err
			}
			return tx.Exec(`UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
				 WHERE chain_transaction_id = ?`, now, transactionID).Error
		})
	})
	return rewound
}

func (f *outboundFixture) settleAsRuntime(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SettleNext(context.Background(), "settler-1"); err != nil {
			t.Fatalf("settle: %v", err)
		}
	})
}

func (f *outboundFixture) reorgState(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || ' tx=' || COALESCE(w.tx_hash, '-') ||
		       ' cases=' || COALESCE((SELECT string_agg(status || COALESCE(':' || superseded_reason_code, '') ||
		                                               ':' || tx_hash, ',' ORDER BY generation)
		                               FROM outbound_canonical_reorg_cases WHERE withdrawal_id = w.id), '') ||
		       ' account=' || (SELECT string_agg(status, ',') FROM ledger_accounts
		                        WHERE blockchain_id = w.blockchain_id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID)
}
