package evmoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const injectedCaseRefusal = "the database refuses this lane item"

// Refuses every update of table's row id whose NEW matches when, as the row's own guard would; drop it to repair.
func refuseLaneItem(t *testing.T, db *gorm.DB, table string, id uuid.UUID, when string) (repair func()) {
	t.Helper()
	testutil.MustExec(t, db, `CREATE OR REPLACE FUNCTION test_refuse_lane_item() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION '`+injectedCaseRefusal+`' USING ERRCODE = '23514'; END $$`)
	testutil.MustExec(t, db, `CREATE TRIGGER test_refuse_lane_item BEFORE UPDATE ON `+table+`
		FOR EACH ROW WHEN (NEW.id = '`+id.String()+`'::uuid AND `+when+`) EXECUTE FUNCTION test_refuse_lane_item()`)
	return func() { testutil.MustExec(t, db, `DROP TRIGGER test_refuse_lane_item ON `+table) }
}

// One EVM network in db whose payout's send went unanswered: its reconciliation case waits for the lane.
func seedPendingCase(t *testing.T, db *gorm.DB, reference string) (networkID, caseID uuid.UUID) {
	t.Helper()
	fixture := seedPreparationNetwork(t, db, reference)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 3*time.Minute)
	seedNonceCursor(t, fixture, 7)
	prepared, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease,
		testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
			ObservedPendingNonce: 7, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1_000_000_000), MaxFeePerGas: big.NewInt(2_000_000_000),
			ProviderID: preparationProviderID,
		})
	if err != nil {
		t.Fatalf("prepare the payout on %s: %v", reference, err)
	}
	if err := fixture.store.MarkBroadcastAmbiguous(t.Context(), prepared, "provider_timeout_outcome_unknown"); err != nil {
		t.Fatalf("leave the send on %s unanswered: %v", reference, err)
	}
	if err := db.Raw(`SELECT id FROM outbound_reconciliation_cases WHERE signed_transaction_intent_id = ?`,
		prepared.SignedTransactionIntentID).Row().Scan(&caseID); err != nil {
		t.Fatalf("read the case on %s: %v", reference, err)
	}
	return fixture.blockchainID, caseID
}

func runtimeStore(t *testing.T, runtime *gorm.DB) *Store {
	t.Helper()
	store, err := NewStore(runtime)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// A case whose claim the database refused stayed first in line on every claim of its lane; now it waits for an
// operator after quarantine.Threshold claims, and the cases of the nine other networks are claimed.
func TestAReconciliationCaseWhoseClaimKeepsFailingIsSetAsideAndTheOthersAreClaimed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var networks, cases []uuid.UUID
	for index := range 10 {
		network, caseID := seedPendingCase(t, db, fmt.Sprint(8453+index))
		networks, cases = append(networks, network), append(cases, caseID)
	}
	poison := cases[6]
	repair := refuseLaneItem(t, db, "outbound_reconciliation_cases", poison, "NEW.status = 'running'")
	claimed := map[uuid.UUID]bool{}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := runtimeStore(t, runtime)
		refused := 0
		for claim := 0; claim < 20; claim++ {
			lease, err := store.ClaimReconciliationForNetworks(t.Context(), "reconciler", time.Minute, networks)
			if errors.Is(err, ErrNoReconciliationWork) {
				break
			}
			if err != nil && strings.Contains(err.Error(), injectedCaseRefusal) {
				refused++
				continue
			}
			if err != nil {
				t.Fatalf("claim %d: %v", claim, err)
			}
			claimed[lease.CaseID] = true
		}
		if refused != quarantine.Threshold || len(claimed) != 9 || claimed[poison] {
			t.Fatalf("%d claims refused and %d other cases claimed, want %d and nine", refused, len(claimed),
				quarantine.Threshold)
		}
		// A new process: only the database remembers the case.
		if _, err := runtimeStore(t, runtime).ClaimReconciliationForNetworks(t.Context(), "reconciler-2",
			time.Minute, networks); !errors.Is(err, ErrNoReconciliationWork) {
			t.Fatalf("after a restart the claim = %v, want the set-aside case passed by", err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/reconciliation_claim_refused SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, db, quarantine.Reconciliation, poison); got != want {
		t.Fatalf("the poison case is %s, want %s", got, want)
	}

	testutil.ReturnSetAside(t, db, poison)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := runtimeStore(t, runtime)
		if _, err := store.ClaimReconciliationForNetworks(t.Context(), "reconciler-3", time.Minute,
			networks); err == nil || !strings.Contains(err.Error(), injectedCaseRefusal) {
			t.Fatalf("the returned case's claim = %v, want it claimed and refused again", err)
		}
		if got := testutil.SetAsideState(t, db, quarantine.Reconciliation, poison); got !=
			"counting/1/reconciliation_claim_refused SQLSTATE 23514" {
			t.Fatalf("after the door the poison case is %s, want a new run", got)
		}
		repair()
		lease, err := store.ClaimReconciliationForNetworks(t.Context(), "reconciler-3", time.Minute, networks)
		if err != nil || lease.CaseID != poison {
			t.Fatalf("claim the repaired case = %s, %v", lease.CaseID, err)
		}
	})
	if got := testutil.SetAsideState(t, db, quarantine.Reconciliation, poison); got != "none" {
		t.Fatalf("the claimed case still carries %s", got)
	}
}

// Adoption runs ahead of every reconciliation tick, so a landed case it could not adopt came first every time.
func TestALandedPayoutWhoseAdoptionKeepsFailingIsSetAside(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
	repair := refuseLaneItem(t, fixture.db, "outbound_reconciliation_cases", fixture.caseID, "NEW.status = 'resolved'")
	adopt := func(store *Store) error {
		_, err := store.AdoptLandedWithdrawal(t.Context(), "adopter", time.Minute, []uuid.UUID{fixture.blockchainID})
		return err
	}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := runtimeStore(t, runtime)
		for round := 1; round <= quarantine.Threshold; round++ {
			// The lane names the refusal a conflict; the case records its SQLSTATE.
			if err := adopt(store); err == nil || errors.Is(err, ErrNothingLanded) {
				t.Fatalf("adoption %d = %v, want refused", round, err)
			}
		}
		if err := adopt(runtimeStore(t, runtime)); !errors.Is(err, ErrNothingLanded) {
			t.Fatalf("adoption after the case was set aside, in a new process = %v, want nothing landed", err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/landed_adoption_refused SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, fixture.db, quarantine.Reconciliation, fixture.caseID); got != want {
		t.Fatalf("the landed case is %s, want %s", got, want)
	}

	testutil.ReturnSetAside(t, fixture.db, fixture.caseID)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := adopt(runtimeStore(t, runtime)); err == nil || errors.Is(err, ErrNothingLanded) {
			t.Fatalf("the returned case's adoption = %v, want it taken and refused again", err)
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.Reconciliation, fixture.caseID); got !=
			"counting/1/landed_adoption_refused SQLSTATE 23514" {
			t.Fatalf("after the door the landed case is %s, want a new run", got)
		}
		repair()
		if err := adopt(runtimeStore(t, runtime)); err != nil {
			t.Fatalf("adopt the returned case: %v", err)
		}
	})
	if state := loadAdoptedPayout(t, fixture); state.CaseStatus != "resolved" || state.Withdrawal != "broadcast" {
		t.Fatalf("the returned payout is %+v, want adopted", state)
	}
	if got := testutil.SetAsideState(t, fixture.db, quarantine.Reconciliation, fixture.caseID); got != "none" {
		t.Fatalf("the adopted case still carries %s", got)
	}
}

// One landed case among ten whose adoption keeps rolling back is set aside; the nine others are adopted.
func TestALandedPayoutWhoseAdoptionKeepsFailingIsSetAsideAndTheOthersAreAdopted(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var networks, cases []uuid.UUID
	for index := range 10 {
		network, caseID := seedPendingCase(t, db, fmt.Sprint(8453+index))
		var landed string
		if err := db.Raw(`
			SELECT intent.tx_hash FROM outbound_reconciliation_cases AS reconciliation
			  JOIN signed_transaction_intents AS intent ON intent.id = reconciliation.signed_transaction_intent_id
			 WHERE reconciliation.id = ?`, caseID).Scan(&landed).Error; err != nil {
			t.Fatal(err)
		}
		landWithdrawalTransaction(t, db, network, landed, "detected")
		networks, cases = append(networks, network), append(cases, caseID)
	}
	poison := cases[6]
	refuseLaneItem(t, db, "outbound_reconciliation_cases", poison, "NEW.status = 'resolved'")
	adopted := map[uuid.UUID]bool{}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		refused := 0
		for round := 0; round < 20; round++ {
			withdrawalID, err := runtimeStore(t, runtime).AdoptLandedWithdrawal(t.Context(), "adopter", time.Minute,
				networks)
			if errors.Is(err, ErrNothingLanded) {
				break
			}
			if err != nil {
				refused++
				continue
			}
			adopted[withdrawalID] = true
		}
		if refused != quarantine.Threshold || len(adopted) != 9 {
			t.Fatalf("%d adoptions refused and %d payouts adopted, want %d and nine", refused, len(adopted),
				quarantine.Threshold)
		}
		// A new process: only the database remembers the case.
		if _, err := runtimeStore(t, runtime).AdoptLandedWithdrawal(t.Context(), "adopter-2", time.Minute,
			networks); !errors.Is(err, ErrNothingLanded) {
			t.Fatalf("after a restart adoption = %v, want the set-aside case passed by", err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/landed_adoption_refused SQLSTATE 23514", quarantine.Threshold)
	if got := testutil.SetAsideState(t, db, quarantine.Reconciliation, poison); got != want {
		t.Fatalf("the poison case is %s, want %s", got, want)
	}
	var broadcast int64
	if err := db.Raw(`
		SELECT count(*) FROM withdrawals AS withdrawal
		  JOIN outbound_reconciliation_cases AS reconciliation ON reconciliation.withdrawal_id = withdrawal.id
		 WHERE reconciliation.id IN ? AND reconciliation.id <> ? AND withdrawal.status = 'broadcast'`,
		cases, poison).Scan(&broadcast).Error; err != nil || broadcast != 9 {
		t.Fatalf("%d of the other nine payouts follow their landed bytes (%v), want nine", broadcast, err)
	}
}

// A payout the claim could not load rolled the claim back and was first in line again, so no one behind it was paid;
// now it waits for an operator after quarantine.Threshold claims, and the payouts of the nine other networks are
// claimed.
func TestAnEVMPayoutItsLaneCannotLoadIsSetAsideAndTheOthersAreClaimed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var payouts []uuid.UUID
	for index := range 10 {
		fixture := seedPreparationNetwork(t, db, fmt.Sprint(8453+index))
		payouts = append(payouts, createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25"))
	}
	poison := payouts[4]
	setDestination := func(destination string) {
		testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET destination_address = ? WHERE id = ?`, destination, poison)
		})
	}
	// Not EIP-55: the load refuses it, and nothing earlier did.
	setDestination(strings.ToLower(storeDestination))
	refusedLoad := func(err error) bool { return err != nil && strings.Contains(err.Error(), "EIP-55") }
	claimed := map[uuid.UUID]bool{}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := runtimeStore(t, runtime)
		refused := 0
		for claim := 0; claim < 20; claim++ {
			execution, err := store.claimAllNetworks(t.Context(), "evm-worker", time.Minute)
			if errors.Is(err, ErrNoWithdrawal) {
				break
			}
			if refusedLoad(err) {
				refused++
				continue
			}
			if err != nil {
				t.Fatalf("claim %d: %v", claim, err)
			}
			claimed[execution.Lease.WithdrawalID] = true
		}
		if refused != quarantine.Threshold || len(claimed) != 9 || claimed[poison] {
			t.Fatalf("%d claims refused and %d other payouts claimed, want %d and nine", refused, len(claimed),
				quarantine.Threshold)
		}
		// A new process: only the database remembers the case.
		if _, err := runtimeStore(t, runtime).claimAllNetworks(t.Context(), "evm-worker-2",
			time.Minute); !errors.Is(err, ErrNoWithdrawal) {
			t.Fatalf("after a restart the claim = %v, want the set-aside payout passed by", err)
		}
	})
	if got := testutil.SetAsideState(t, db, quarantine.Payout, poison); got !=
		fmt.Sprintf("operator_attention/%d/payout_claim_refused", quarantine.Threshold) {
		t.Fatalf("the poison is %s", got)
	}
	var state string
	if err := db.Raw(`SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, poison).
		Scan(&state).Error; err != nil || state != "queued/0" {
		t.Fatalf("the poison is %s (%v), want queued with no attempt spent", state, err)
	}

	testutil.ReturnSetAside(t, db, poison)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store := runtimeStore(t, runtime)
		if _, err := store.claimAllNetworks(t.Context(), "evm-worker-3", time.Minute); !refusedLoad(err) {
			t.Fatalf("the returned payout's claim = %v, want it claimed and refused again", err)
		}
		if got := testutil.SetAsideState(t, db, quarantine.Payout, poison); got != "counting/1/payout_claim_refused" {
			t.Fatalf("after the door the poison is %s, want a new run", got)
		}
		setDestination(storeDestination)
		execution, err := store.claimAllNetworks(t.Context(), "evm-worker-3", time.Minute)
		if err != nil || execution.Lease.WithdrawalID != poison {
			t.Fatalf("claim the repaired payout = %v", err)
		}
	})
	if got := testutil.SetAsideState(t, db, quarantine.Payout, poison); got != "none" {
		t.Fatalf("the claimed payout still carries %s", got)
	}
}

// Only failures in a row count: a claim that loads the payout ends its run.
func TestAnEVMClaimThatLoadsItsPayoutEndsItsRunOfFailures(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	payout := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	setDestination := func(destination string) {
		testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET destination_address = ? WHERE id = ?`, destination, payout)
		})
	}
	setDestination(strings.ToLower(storeDestination))
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for claim := 1; claim < quarantine.Threshold; claim++ {
			if _, err := runtimeStore(t, runtime).claimAllNetworks(t.Context(), "evm-worker", time.Minute); err == nil ||
				!strings.Contains(err.Error(), "EIP-55") {
				t.Fatalf("claim %d = %v, want the payout's load refused", claim, err)
			}
		}
		if got := testutil.SetAsideState(t, fixture.db, quarantine.Payout, payout); got !=
			fmt.Sprintf("counting/%d/payout_claim_refused", quarantine.Threshold-1) {
			t.Fatalf("after %d refusals the payout is %s, want still counting", quarantine.Threshold-1, got)
		}
		setDestination(storeDestination)
		execution, err := runtimeStore(t, runtime).claimAllNetworks(t.Context(), "evm-worker", time.Minute)
		if err != nil || execution.Lease.WithdrawalID != payout {
			t.Fatalf("claim the repaired payout = %v", err)
		}
	})
	if got := testutil.SetAsideState(t, fixture.db, quarantine.Payout, payout); got != "none" {
		t.Fatalf("the claimed payout still carries %s", got)
	}
}

// A settlement the ledger refused was retried behind every other candidate, for good.
func TestAnEVMSettlementTheLedgerKeepsRefusingIsSetAside(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, true, true,
		"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	db := fixture.broadcast.db
	refused := fixture.broadcast.prepared.WithdrawalID
	settle := func(store *Store) error {
		_, err := store.ProcessNextCanonicalWithdrawalForNetworks(
			t.Context(), "settlement-worker", []uuid.UUID{fixture.transaction.BlockchainID})
		return err
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for pass := 1; pass <= quarantine.Threshold; pass++ {
			if err := settle(runtimeStore(t, runtime)); !errors.Is(err, outbound.ErrSettlementRefused) {
				t.Fatalf("pass %d = %v, want the wrong signer's payout refused", pass, err)
			}
		}
		if err := settle(runtimeStore(t, runtime)); !errors.Is(err, ErrNoCanonicalWithdrawal) {
			t.Fatalf("the pass after the payout was set aside = %v, want nothing to settle", err)
		}
	})
	if got := testutil.SetAsideState(t, db, quarantine.Payout, refused); !strings.HasPrefix(got,
		fmt.Sprintf("operator_attention/%d/%s", quarantine.Threshold, outbound.SettlementRefusedCode)) {
		t.Fatalf("the refused payout is %s", got)
	}
	testutil.ReturnSetAside(t, db, refused)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := settle(runtimeStore(t, runtime)); !errors.Is(err, outbound.ErrSettlementRefused) {
			t.Fatalf("the returned payout's settlement = %v, want it taken and refused again", err)
		}
	})
	if got := testutil.SetAsideState(t, db, quarantine.Payout, refused); !strings.HasPrefix(got, "counting/1/") {
		t.Fatalf("after the door the payout is %s, want a new run", got)
	}
}

// A broadcast ERC-20 payout on its own network, its transaction confirmed with its fee; credited "" is the whole amount.
func seedLandedPayout(t *testing.T, db *gorm.DB, reference, credited string) (networkID, withdrawalID uuid.UUID) {
	t.Helper()
	fixture := seedPreparationNetwork(t, db, reference)
	withdrawalID = createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalID, 3*time.Minute)
	seedNonceCursor(t, fixture, 7)
	prepared, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease,
		testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
			ObservedPendingNonce: 7, GasLimit: 65_000,
			MaxPriorityFeePerGas: big.NewInt(1_000_000_000), MaxFeePerGas: big.NewInt(2_000_000_000),
			ProviderID: preparationProviderID,
		})
	if err != nil {
		t.Fatalf("prepare the payout on %s: %v", reference, err)
	}
	if err := fixture.store.AcceptBroadcast(t.Context(), prepared, prepared.TxHash); err != nil {
		t.Fatalf("broadcast the payout on %s: %v", reference, err)
	}
	transactionID, blockID, policyID := uuid.New(), uuid.New(), uuid.New()
	blockHash := "0x" + strings.Repeat("c", 64)
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, required_confirmation_count, created_by, change_reason,
			activated_at, created_at
		) VALUES (?, ?, 1, 1, 'set-aside-test', 'settlement fixture', now(), now())`,
		policyID, fixture.blockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, status, created_at, updated_at, parent_hash, block_time)
		VALUES (?, ?, 100, ?, 'canonical', now(), now(), 'fixture-parent', now())`, blockID, fixture.blockchainID, blockHash)
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			succeeded, effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
			processed_position, confirmation_calculated_at, scanner_stale, fee, raw_fee, sender_address,
			recipient_address, confirmed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, 100, ?, 'confirmed', true, ?, 1, 1, 1, 0, 100, 100, 100, now(), false,
		          ?::numeric, ?, ?, ?, now(), now(), now())`,
		transactionID, fixture.blockchainID, prepared.TxHash, blockID, blockHash, policyID,
		settlementFeeAmount, settlementFeeAtomic, fixture.signerAddress, strings.ToLower(storeDestination))
	if credited == "" {
		testutil.RecordPayoutTransfer(t, db, transactionID)
	} else {
		testutil.RecordShortPayoutTransfer(t, db, transactionID, credited)
	}
	testutil.MustExec(t, db, `
		WITH fee AS (
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
				event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at
			) VALUES (gen_random_uuid(), ?, ?, 100, ?, ?, ?, ?, 'evm_transaction_fee', 'node', 'canonical',
			          'confirmed', 1, now(), now(), now())
			RETURNING id
		)
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), ?, fee.id, ?, 0, ?, ?, -(?::numeric), ?, 'fee' FROM fee`,
		fixture.blockchainID, blockID, blockHash, transactionID, "evm:"+prepared.TxHash+":fee", prepared.TxHash,
		fixture.blockchainID, "payer:"+fixture.signerAddress, fixture.nativeAssetID, fixture.signerAddress,
		settlementFeeAmount, "-"+settlementFeeAtomic)
	return fixture.blockchainID, withdrawalID
}

// One payout among ten whose transfer paid nobody is refused until set aside; the nine others settle around it.
func TestAnEVMSettlementTheLedgerKeepsRefusingIsSetAsideAndTheOthersSettle(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var networks, payouts []uuid.UUID
	for index := range 10 {
		credited := ""
		if index == 3 {
			credited = "0"
		}
		network, payout := seedLandedPayout(t, db, fmt.Sprint(8453+index), credited)
		networks, payouts = append(networks, network), append(payouts, payout)
	}
	poison := payouts[3]
	settle := func(runtime *gorm.DB) error {
		_, err := runtimeStore(t, runtime).ProcessNextCanonicalWithdrawalForNetworks(
			t.Context(), "settlement-worker", networks)
		return err
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		refused := 0
		for pass := 0; pass < len(payouts)-1+quarantine.Threshold; pass++ {
			err := settle(runtime)
			if errors.Is(err, outbound.ErrSettlementRefused) && strings.Contains(err.Error(), poison.String()) {
				refused++
			} else if err != nil {
				t.Fatalf("pass %d: %v", pass, err)
			}
		}
		if refused != quarantine.Threshold {
			t.Fatalf("the poison was refused %d times, want %d", refused, quarantine.Threshold)
		}
		// A new process: only the database remembers the case.
		if err := settle(runtime); !errors.Is(err, ErrNoCanonicalWithdrawal) {
			t.Fatalf("after a restart the lane = %v, want the poison passed by", err)
		}
	})
	var settled string
	if err := db.Raw(`SELECT string_agg(DISTINCT status, ',') FROM withdrawals WHERE id IN ? AND id <> ?`,
		payouts, poison).Scan(&settled).Error; err != nil || settled != "confirmed" {
		t.Fatalf("the other nine are %s (%v), want all confirmed", settled, err)
	}
	want := fmt.Sprintf("operator_attention/%d/%s SQLSTATE 23514", quarantine.Threshold, outbound.SettlementRefusedCode)
	if got := testutil.SetAsideState(t, db, quarantine.Payout, poison); got != want {
		t.Fatalf("the poison is %s, want %s", got, want)
	}
}

// A serialization failure or a lost lease is back-pressure, never the payout's or the case's: it never counts.
func TestATransientFailureOrALostLeaseNeverCountsTowardSettingAnEVMItemAside(t *testing.T) {
	t.Parallel()
	serialization := func(err error) bool {
		var refusal *pgconn.PgError
		return errors.As(err, &refusal) && refusal.Code == "40001"
	}
	t.Run("payout claim", func(t *testing.T) {
		fixture := seedPreparationFixture(t)
		payout := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		lift := testutil.FailSetAsideClears(t, fixture.db)
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			for claim := 0; claim <= quarantine.Threshold; claim++ {
				if _, err := runtimeStore(t, runtime).claimAllNetworks(t.Context(), "evm-worker",
					time.Minute); !serialization(err) {
					t.Fatalf("claim %d = %v, want the serialization failure", claim, err)
				}
			}
			lift()
			if execution, err := runtimeStore(t, runtime).claimAllNetworks(t.Context(), "evm-worker",
				time.Minute); err != nil || execution.Lease.WithdrawalID != payout {
				t.Fatalf("claim once the database answers = %v", err)
			}
		})
		if got := testutil.SetAsideState(t, fixture.db, quarantine.Payout, payout); got != "none" {
			t.Fatalf("serialization failures left %s", got)
		}
	})
	t.Run("lease lost in the claim", func(t *testing.T) {
		fixture := seedPreparationFixture(t)
		payout := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			for claim := 0; claim <= quarantine.Threshold; claim++ {
				// A lease shorter than the claim itself expires before the payout loads.
				if _, err := runtimeStore(t, runtime).ClaimForNetworks(t.Context(), "evm-worker", time.Microsecond,
					[]uuid.UUID{fixture.blockchainID}); !errors.Is(err, ErrLeaseLost) {
					t.Fatalf("claim %d = %v, want the lease lost", claim, err)
				}
			}
		})
		if got := testutil.SetAsideState(t, fixture.db, quarantine.Payout, payout); got != "none" {
			t.Fatalf("lost leases left %s", got)
		}
	})
	t.Run("reconciliation claim", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		network, caseID := seedPendingCase(t, db, "8453")
		lift := testutil.FailSetAsideClears(t, db)
		testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			for claim := 0; claim <= quarantine.Threshold; claim++ {
				if _, err := runtimeStore(t, runtime).ClaimReconciliationForNetworks(t.Context(), "reconciler",
					time.Minute, []uuid.UUID{network}); !serialization(err) {
					t.Fatalf("claim %d = %v, want the serialization failure", claim, err)
				}
			}
			lift()
			if lease, err := runtimeStore(t, runtime).ClaimReconciliationForNetworks(t.Context(), "reconciler",
				time.Minute, []uuid.UUID{network}); err != nil || lease.CaseID != caseID {
				t.Fatalf("claim once the database answers = %v", err)
			}
		})
		if got := testutil.SetAsideState(t, db, quarantine.Reconciliation, caseID); got != "none" {
			t.Fatalf("serialization failures left %s", got)
		}
	})
}
