package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// n earlier confirmed payments, each 1 wei of the native coin from a stranger to address, in the network's first
// block, as the scanner and this lane leave them: nothing queued as late work.
func earlierDust(t *testing.T, f evmCustomers, address string, n int) {
	t.Helper()
	var block struct {
		ID, Hash string
		Position int64
	}
	if err := f.db.Raw(`SELECT id::text AS id, block_hash AS hash, position FROM chain_blocks
		WHERE blockchain_id = ? AND status = 'canonical' ORDER BY position LIMIT 1`, f.blockchainID).
		Scan(&block).Error; err != nil || block.ID == "" {
		t.Fatalf("the network's first block: %v", err)
	}
	var policy struct {
		ID                string
		Version, Required int
	}
	if err := f.db.Raw(`
		SELECT head.policy_id::text AS id, policy.version, policy.required_confirmation_count AS required
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.blockchainID).Scan(&policy).Error; err != nil || policy.ID == "" {
		t.Fatalf("the network's confirmation policy: %v", err)
	}
	stranger, to := strings.ToLower(f.stranger), strings.ToLower(address)
	mustExec(t, f.db, `
		WITH paid AS (
		    INSERT INTO chain_transactions (
		        id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
		        succeeded, effective_policy_id, effective_policy_version,
		        required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
		        progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag,
		        sender_address, created_at, updated_at)
		    SELECT gen_random_uuid(), ?, '0xfeed' || lpad(to_hex(n), 60, '0'), ?::uuid, ?, ?, 'confirmed', true,
		           ?::uuid, ?, ?, ?, 0, 100, now() - interval '1 hour', now() - interval '1 hour', false, 0, ?,
		           now() - interval '2 hours' + n * interval '1 microsecond', now() - interval '1 hour'
		      FROM generate_series(1, ?) AS n
		    RETURNING id, tx_hash),
		event AS (
		    INSERT INTO chain_events (
		        id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
		        event_kind, source, status, finality, allowlist_revision, event_time)
		    SELECT gen_random_uuid(), ?, ?::uuid, ?, ?, paid.id, 'evm:' || paid.tx_hash || ':native:root', paid.tx_hash,
		           'evm_native_transfer', 'node', 'canonical', 'confirmed', 1, now() - interval '2 hours'
		      FROM paid
		    RETURNING id)
		INSERT INTO chain_effects (
		    id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount,
		    raw_amount, kind)
		SELECT gen_random_uuid(), ?, event.id, side.key, side.idx, ?, NULL, side.address, side.amount, side.raw,
		       'balance_delta'
		  FROM event
		 CROSS JOIN (VALUES ('from:' || ?::text, 0, ?::text, -0.000000000000000001, '-1'),
		                    ('to:' || ?::text, 1, ?::text, 0.000000000000000001, '1')) AS side (key, idx, address, amount, raw)`,
		f.blockchainID, block.ID, block.Position, block.Hash, policy.ID, policy.Version, policy.Required,
		policy.Required, stranger, n, f.blockchainID, block.ID, block.Position, block.Hash, f.blockchainID, f.native,
		stranger, stranger, to, to)
	mustExec(t, f.db, `DELETE FROM late_work_transactions WHERE blockchain_id = ?`, f.blockchainID)
}

// Statistics taken now and kept: whatever is written next is planned on estimates that predate it.
func keepStatistics(t *testing.T, db *gorm.DB) {
	t.Helper()
	mustExec(t, db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects", "chain_blocks",
		"ledger_postings", "ledger_chain_transaction_roles", "deposit_wallets",
		"wallets", "unrequested_arrival_incidents", "unrequested_arrival_payments", "unrequested_arrival_dismissals",
		"late_work_transactions", "outbox_events"} {
		mustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
}

// The open incident's amount at the deposit wallet and asset, and what its payments' shares add up to.
func incidentShares(t *testing.T, db *gorm.DB, deposit, asset uuid.UUID) (amount, shares string) {
	t.Helper()
	if err := db.Raw(`
		SELECT trim_scale(incident.amount)::text,
		       COALESCE((SELECT trim_scale(sum(share.amount))::text FROM unrequested_arrival_payments AS share
		                  WHERE share.incident_id = incident.id), 'none')
		  FROM unrequested_arrival_incidents AS incident
		 WHERE incident.deposit_wallet_id = ? AND incident.chain_asset_id = ? AND incident.status = 'open'`,
		deposit, asset).Row().Scan(&amount, &shares); err != nil {
		t.Fatalf("the open incident: %v", err)
	}
	return amount, shares
}

// After 100,000 earlier 1-wei payments to a token-only address, on statistics older than them, the next one and an
// honest deposit behind it confirm in the first EVM run: the confirmation follows its own payment only.
func TestAHundredThousandEarlierDustArrivalsDoNotHoldBackTheNextConfirmation(t *testing.T) {
	testutil.Budget(t)
	earlier := dustCount(100_000)
	f := seedEVMCustomersOn(t, "97")
	target := seedCustomers(t, f, "c9", 1, f.token)[0]
	var deposit uuid.UUID
	if err := f.db.Raw(`SELECT id FROM deposit_wallets WHERE address = ?`, target).Row().Scan(&deposit); err != nil {
		t.Fatal(err)
	}
	attacker, honest := strings.ToLower(target), strings.ToLower(f.customerB)
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12}, stamp: stampEVM,
		prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second),
		payload: []chainevm.Observation{
			{TxHash: fmt.Sprintf("0x%064x", 0xa77ac4), From: f.stranger, To: &attacker, ValueAtomic: "1",
				FeeAtomic: "21000000000000", Input: "0x", Succeeded: true},
			{TxHash: fmt.Sprintf("0x%064x", 0x40e57), From: "0x" + strings.Repeat("4e", 20), To: &honest,
				ValueAtomic: "50000000000000000", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}}}
	_, run := bscScanner(t, f, node)
	keepStatistics(t, f.db)
	earlierDust(t, f, target, earlier)
	pass := func() time.Duration {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		started := time.Now()
		if err := depositrecon.RaiseArrivals(ctx, runtimeConnection(t, f.db), f.blockchainID); err != nil {
			t.Fatalf("the raise pass, inside its one-minute cycle: %v", err)
		}
		return time.Since(started)
	}
	raised := pass()
	units := fmt.Sprintf("0.%018d", earlier)
	if amount, shares := incidentShares(t, f.db, deposit, f.native); amount != strings.TrimRight(units, "0") ||
		shares != amount {
		t.Fatalf("premise: the pass left the incident at %s (shares %s), want %d wei", amount, shares, earlier)
	}

	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)

	lane := runtimeConnection(t, f.db)
	var mu sync.Mutex
	var statements []string
	capture := func(db *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		statements = append(statements, db.Statement.SQL.String())
	}
	if err := lane.Callback().Raw().After("gorm:raw").Register("capture-raw", capture); err != nil {
		t.Fatal(err)
	}
	if err := lane.Callback().Row().After("gorm:row").Register("capture-row", capture); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(lane, "dust-history")
	if err != nil {
		t.Fatal(err)
	}
	results := confirmWithin(t, evmConfirmation(processor, f.blockchainID), 1, func() bool {
		return postedFor(t, f.db, f.blockchainID, fmt.Sprintf("0x%064x", 0xa77ac4)).State == "confirmed" &&
			postedFor(t, f.db, f.blockchainID, fmt.Sprintf("0x%064x", 0x40e57)).State == "confirmed"
	})
	if results[0].Disposition != DrainCaughtUp {
		t.Errorf("the run ended %+v, want both confirmed inside it", results[0])
	}
	follows, recounts := 0, 0
	for _, statement := range statements {
		if strings.Contains(statement, "WITH share AS MATERIALIZED") {
			follows++
		}
		if strings.Contains(statement, "target AS MATERIALIZED") {
			recounts++
		}
	}
	if follows == 0 || recounts != 0 {
		t.Fatalf("the confirmations followed %d payments and recounted %d addresses in full; want each payment's own "+
			"follow and no recount", follows, recounts)
	}
	if got := postedFor(t, f.db, f.blockchainID, fmt.Sprintf("0x%064x", 0x40e57)); got.Roots != 1 {
		t.Fatalf("the honest deposit posted %+v, want its credit once", got)
	}
	// The 1 wei's follow and the deposit's customers read a handful of rows, not every event.
	transactionOf := func(hash string) uuid.UUID {
		var id uuid.UUID
		if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
			f.blockchainID, hash).Row().Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	dust, deposited := transactionOf(fmt.Sprintf("0x%064x", 0xa77ac4)), transactionOf(fmt.Sprintf("0x%064x", 0x40e57))
	for name, read := range map[string]func(tx *gorm.DB) error{
		"the 1 wei's follow": func(tx *gorm.DB) error { return followUnrequestedArrivals(tx, dust) },
		"the deposit's customers": func(tx *gorm.DB) error {
			_, err := statusOutboxStatement(tx, deposited, "confirmed")
			return err
		},
	} {
		rolledBack := errors.New("rolled back")
		var effects, events int64
		if err := lane.Transaction(func(tx *gorm.DB) error {
			effectsBefore, eventsBefore := effectAndEventReads(t, tx)
			if err := read(tx); err != nil {
				return err
			}
			effects, events = effectAndEventReads(t, tx)
			effects, events = effects-effectsBefore, events-eventsBefore
			return rolledBack
		}); !errors.Is(err, rolledBack) {
			t.Fatalf("%s: %v", name, err)
		}
		if effects > 20 || events > 20 {
			t.Errorf("%s read %d effects and %d events at %d earlier arrivals, want at most 20 each", name, effects,
				events, earlier)
		}
	}
	want := strings.TrimRight(fmt.Sprintf("0.%018d", earlier+1), "0")
	if amount, shares := incidentShares(t, f.db, deposit, f.native); amount != want || shares != want {
		t.Fatalf("the incident holds %s (shares %s), want every wei: %s", amount, shares, want)
	}
	var seen string
	if err := f.db.Raw(`SELECT last_seen_at::text FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ?
		AND status = 'open'`, deposit).Row().Scan(&seen); err != nil {
		t.Fatal(err)
	}
	again := pass()
	var after string
	if err := f.db.Raw(`SELECT last_seen_at::text FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ?
		AND status = 'open'`, deposit).Row().Scan(&after); err != nil || after != seen {
		t.Fatalf("the next pass rewrote the incident (last seen %s, then %s, %v): the follow left it stale", seen,
			after, err)
	}
	t.Logf("%d earlier arrivals: the pass counted them in %s and found nothing stale after in %s",
		earlier, raised.Round(time.Millisecond), again.Round(time.Millisecond))
}

// Each cut passes the write over for twice its last wait, from a minute to at most 16; once its wait is over it is
// written again, and it is forgotten once its last wait is long over.
func TestACutWriteWaitsTwiceAsLongEachTimeUpToSixteenMinutes(t *testing.T) {
	t.Parallel()
	processor, id, now := &Processor{}, uuid.New(), time.Now()
	for cut, want := range []time.Duration{1, 2, 4, 8, 16, 16} {
		if until := processor.deferWrite(id, now); until.Sub(now) != want*time.Minute {
			t.Fatalf("cut %d passes the write over for %s, want %s", cut+1, until.Sub(now), want*time.Minute)
		}
	}
	if passed := processor.passedOver(now.Add(15 * time.Minute)); len(passed) != 1 || passed[0] != id {
		t.Fatalf("inside its wait the write is passed over %v, want it", passed)
	}
	if passed := processor.passedOver(now.Add(17 * time.Minute)); len(passed) != 0 || len(processor.deferred) != 1 {
		t.Fatalf("just after its wait the write is passed over %v and %d kept, want it written again and its wait "+
			"kept", passed, len(processor.deferred))
	}
	if passed := processor.passedOver(now.Add(33 * time.Minute)); len(passed) != 0 || len(processor.deferred) != 0 {
		t.Fatalf("long after its wait %v is passed over and %d kept, want none", passed, len(processor.deferred))
	}
}

// The scanner's rewind projects each reverted payment in its own transaction: with every plan priced past JIT's
// thresholds, as stale statistics price them, the projection still compiles none.
func TestAReorgProjectionCompilesNoPlan(t *testing.T) {
	f := seedTronUnrequested(t)
	var available bool
	if err := f.db.Raw(`SELECT pg_jit_available()`).Row().Scan(&available); err != nil || !available {
		t.Skipf("this server has no JIT to compile with (%v)", err)
	}
	dust := f.confirm(t, 20, f.stranger, trxTransfer(f.addresses["t1"], "1"))
	mustExec(t, f.db, `UPDATE chain_transactions SET state = 'reverted', inclusion_block_id = NULL,
		inclusion_position = NULL, inclusion_block_hash = NULL, processed_position = NULL, scanner_stale = true,
		scanner_lag = NULL, required_position = NULL, current_confirmation_count = 0,
		remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
		reverted_at = clock_timestamp(), confirmation_calculated_at = clock_timestamp(),
		updated_at = clock_timestamp() WHERE id = ?`, dust)
	lane := runtimeConnection(t, f.db)
	processor, err := NewProcessor(lane, "reorg-projection")
	if err != nil {
		t.Fatal(err)
	}
	var took time.Duration
	var plan string
	rolledBack := errors.New("rolled back")
	if err := lane.Transaction(func(tx *gorm.DB) error {
		for _, threshold := range []string{"jit_above_cost", "jit_inline_above_cost", "jit_optimize_above_cost"} {
			if err := tx.Exec("SET LOCAL " + threshold + " = 0").Error; err != nil {
				return err
			}
		}
		began := time.Now()
		if err := processor.ReverseReorgTx(t.Context(), tx, dust, time.Now().UTC()); err != nil {
			return err
		}
		took = time.Since(began)
		if err := tx.Raw("EXPLAIN (ANALYZE, FORMAT JSON) "+unrequestedPairsSQL, dust).Row().Scan(&plan); err != nil {
			return err
		}
		return rolledBack
	}); !errors.Is(err, rolledBack) {
		t.Fatalf("project the reverted payment: %v", err)
	}
	if compiled := strings.Contains(plan, `"JIT"`); compiled || took > 500*time.Millisecond {
		t.Fatalf("one reverted payment's projection took %s and its follow compiles %v; want no plan compiled", took,
			compiled)
	}
}

// A write cut at its lease (its address's arrival lock held elsewhere) waits behind the younger deposit and is
// written again once nothing younger waits: it confirms when the lock is free, never dropped.
func TestAConfirmationCutAtItsLeaseWaitsBehindYoungerOnes(t *testing.T) {
	f := seedEVMCustomersOn(t, "97")
	target := seedCustomers(t, f, "c9", 1, f.token)[0]
	var deposit uuid.UUID
	if err := f.db.Raw(`SELECT id FROM deposit_wallets WHERE address = ?`, target).Row().Scan(&deposit); err != nil {
		t.Fatal(err)
	}
	unrequested, honest := strings.ToLower(target), strings.ToLower(f.customerB)
	slow := chainevm.Observation{TxHash: fmt.Sprintf("0x%064x", 0x5104), From: f.stranger, To: &unrequested,
		ValueAtomic: "1", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	younger := chainevm.Observation{TxHash: fmt.Sprintf("0x%064x", 0x40e57), From: "0x" + strings.Repeat("4e", 20),
		To: &honest, ValueAtomic: "50000000000000000", FeeAtomic: "21000000000000", Input: "0x", Succeeded: true}
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12}, stamp: stampEVM,
		prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second),
		payload: []chainevm.Observation{slow}}
	_, run := bscScanner(t, f, node)
	node.move("a", 12)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 12, 6, run, bscLeaseWait)
	node.carry(13, 15, younger)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 13, 6, run, bscLeaseWait)

	// The slow payment's follow waits on its address's arrival lock while another session holds it.
	holder := f.db.Begin()
	if err := holder.Exec(`SELECT pg_advisory_xact_lock(hashtextextended('fiatless:unrequested_arrival:' || ?::text, 0))`,
		deposit).Error; err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			holder.Rollback()
			released = true
		}
	}
	defer release()
	processor, err := NewProcessor(runtimeConnection(t, f.db), "cut-and-wait")
	if err != nil {
		t.Fatal(err)
	}
	processor.writeLease = time.Second
	states := func() (string, string) {
		return postedFor(t, f.db, f.blockchainID, slow.TxHash).State,
			postedFor(t, f.db, f.blockchainID, younger.TxHash).State
	}
	drain := func() (DrainResult, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		return Drain(ctx, processor, f.blockchainID, chainevm.Stream, 100)
	}
	result, err := drain()
	if slowState, youngerState := states(); !errors.Is(err, ErrWriteInterrupted) || slowState == "confirmed" ||
		youngerState == "confirmed" || !strings.Contains(err.Error(), "younger transactions confirm first") {
		t.Fatalf("the first run, the older write held: %+v, %v (%s, %s); want it cut and named", result, err,
			slowState, youngerState)
	}
	waitUntilClaimable(t, f.db, f.blockchainID, slow.TxHash)
	result, err = drain()
	if slowState, youngerState := states(); youngerState != "confirmed" || slowState == "confirmed" {
		t.Fatalf("the next run, the older write still held: %+v, %v (%s, %s); want the younger deposit confirmed",
			result, err, slowState, youngerState)
	}
	release()
	waitUntilClaimable(t, f.db, f.blockchainID, slow.TxHash)
	result, err = drain()
	if slowState, _ := states(); err != nil || slowState != "confirmed" {
		t.Fatalf("with nothing younger waiting and the lock free: %+v, %v (%s); want the cut one confirmed",
			result, err, slowState)
	}
	if amount, shares := incidentShares(t, f.db, deposit, f.native); amount != "0.000000000000000001" ||
		shares != amount {
		t.Fatalf("the incident holds %s (shares %s), want the 1 wei", amount, shares)
	}
}
