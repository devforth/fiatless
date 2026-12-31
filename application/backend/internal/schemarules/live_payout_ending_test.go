package schemarules

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// One network of a family and its addresses: ours, and two that are not.
type endingNetwork struct {
	*liveFixture
	protocol, namespace, treasury, destination, stranger string
}

func seedEndingNetworks(t *testing.T) (*gorm.DB, []*endingNetwork) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	var networks []*endingNetwork
	for _, family := range []struct{ protocol, namespace, reference, treasury, deposit, destination, stranger string }{
		{"evm", "eip155", "11155111", "0x0000000000000000000000000000000000000a01", "0x0000000000000000000000000000000000000a02",
			"0x0000000000000000000000000000000000000a03", "0x0000000000000000000000000000000000000a04"},
		{"tron", "tron", "2b6653dc", "TEndingTreasury000000000000000001", "TEndingDeposit0000000000000000001",
			"TEndingDestination000000000000001", "TEndingStranger000000000000000001"},
		{"bitcoin", "bip122", "00000008819873e925422c1f", "tb1qendingtreasury", "tb1qendingdeposit",
			"tb1qendingdestination", "tb1qendingstranger"},
		{"xrpl", "xrpl", "1", "rEndingTreasury", "rEndingDeposit", "rEndingDestination", "rEndingStranger"},
		{"solana", "solana", "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", "EndingTreasury1111111111111111111",
			"EndingDeposit11111111111111111111", "EndingDestination1111111111111111", "EndingStranger1111111111111111111"},
	} {
		f := &liveFixture{accountID: uuid.New(), paymentFixture: seedPaymentFixtureOn(t, db,
			family.namespace, family.reference, family.treasury, family.deposit)}
		mustExec(t, db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
			f.accountID, f.blockchainID, f.assetID)
		f.adjust(t, db, "1000", f.adjustmentAudit(t))
		networks = append(networks, &endingNetwork{f, family.protocol, family.namespace, family.treasury,
			family.destination, family.stranger})
	}
	return db, networks
}

// The rows these tests stand on, in the order a delete takes them.
var endingTables = []string{"signed_transaction_intents", "evm_nonce_allocations", "evm_account_nonce_states",
	"withdrawal_reservations", "ledger_chain_transaction_roles", "withdrawals", "payment_holds", "chain_effects",
	"chain_events", "chain_transactions", "chain_blocks"}

// Runs fn as the owner past the triggers of endingTables: the states it writes are the lanes' own, reached there by a
// whole send.
func pastEndingTriggers(t *testing.T, db *gorm.DB, fn func(tx *gorm.DB)) {
	t.Helper()
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, table := range endingTables {
			mustExec(t, tx, `ALTER TABLE `+table+` DISABLE TRIGGER USER`)
			if err := testutil.EnableTotalsTriggers(tx, table); err != nil {
				return err
			}
		}
		fn(tx)
		mustExec(t, tx, `SET CONSTRAINTS ALL IMMEDIATE`)
		for _, table := range endingTables {
			mustExec(t, tx, `ALTER TABLE `+table+` ENABLE TRIGGER USER`)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (n *endingNetwork) hash() string {
	n.seq++
	switch n.protocol {
	case "evm":
		return fmt.Sprintf("0x%064x", n.seq)
	case "xrpl":
		return fmt.Sprintf("%064X", n.seq)
	case "solana":
		return strings.Repeat("5", 80) + strings.ReplaceAll(fmt.Sprintf("%07d", n.seq), "0", "z")
	}
	return fmt.Sprintf("%064x", n.seq)
}

// A row in status with a signed send that may still land, and its holds.
type liveSend struct {
	*endingNetwork
	id, own             uuid.UUID
	ownHash, kind, role string
	destination         string
}

var endingKinds = []string{"payout", "sweep", "gas_top_up", "held payment's return"}

func (n *endingNetwork) liveSend(t *testing.T, tx *gorm.DB, kind, status string) *liveSend {
	t.Helper()
	w := &liveSend{endingNetwork: n, id: uuid.New(), ownHash: n.hash(), kind: "sweep", role: "sweep", destination: n.treasury}
	row := map[string]any{"id": w.id, "network": n.blockchainID, "asset": n.assetID, "status": status, "wallet": nil,
		"source": nil, "fee": nil, "external": nil, "hold": nil, "chain": nil, "hash": nil, "reason": nil}
	switch kind {
	case "payout":
		w.kind, w.role, w.destination = "payout", "withdrawal", n.destination
		row["external"] = uuid.NewString()
	case "gas_top_up":
		w.kind, w.destination = "gas_top_up", n.depositAddress
	default:
		row["wallet"], row["source"], row["fee"] = n.depositID, n.depositAddress, 1000
	}
	if kind == "held payment's return" {
		hold := uuid.New()
		w.destination, row["hold"] = n.destination, hold
		mustExec(t, tx, `
			INSERT INTO payment_holds (id, blockchain_id, chain_transaction_id, deposit_wallet_id, chain_asset_id, amount,
			                           status, destination_address, answered_at)
			VALUES (?, ?, ?, ?, ?, 1, 'sending', ?, now())`,
			hold, n.blockchainID, n.landed(t, tx, n.hash(), "", ""), n.depositID, n.assetID, n.destination)
	}
	row["kind"], row["to"] = w.kind, w.destination
	switch status {
	case "needs_approval":
		row["reason"] = "database_restored"
	case "confirming":
		w.own = n.recordTransaction(t, tx, "detected", w.ownHash)
		row["chain"], row["hash"] = w.own, w.ownHash
	case "broadcast":
		row["hash"] = w.ownHash
	}
	mustExec(t, tx, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic,
			amount, destination_type, destination_address, payment_hold_id, fee_policy, status, next_attempt_at,
			requested_by, external_id, chain_transaction_id, tx_hash, broadcast_at, approval_reason, attempt_count,
			lease_fencing_token, last_attempt_at, lease_owner, lease_acquired_at, lease_expires_at)
		SELECT @id, @network, @asset, @kind, @wallet, @source, CAST(@fee AS numeric), 1, 'address', @to, @hold, 'normal',
		       @status, CASE WHEN @status = 'queued' THEN now() END, 'ending-test', @external, @chain, CAST(@hash AS text),
		       CASE WHEN CAST(@hash AS text) IS NOT NULL THEN now() END, @reason, 1, 1, now(), lease.owner,
		       lease.since, lease.since + interval '1 minute'
		  FROM (SELECT 1) AS one
		  LEFT JOIN (SELECT 'lane' AS owner, now() - interval '10 minutes' AS since) AS lease ON @status = 'signing'`, row)
	for purpose, amount := range map[string]string{"principal": "1", "network_fee": "0.1"} {
		if w.kind == "sweep" && purpose == "principal" {
			continue
		}
		mustExec(t, tx, `
			INSERT INTO withdrawal_reservations (id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id,
				purpose, amount, withdrawal_fencing_token, reservation_token, reserved_by)
			VALUES (?, ?, ?, ?, ?, ?, ?::numeric, 1, ?, 'lane')`,
			uuid.New(), w.id, n.accountID, n.blockchainID, n.assetID, purpose, amount, uuid.New())
	}
	terms := map[string]any{"tx_hash": w.ownHash}
	if n.protocol == "evm" {
		state, allocation := uuid.New(), uuid.New()
		sender := fmt.Sprintf("0x%040x", 0xb000+n.seq)
		mustExec(t, tx, `INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce) VALUES (?, ?, ?, 8)`,
			state, n.blockchainID, sender)
		mustExec(t, tx, `
			INSERT INTO evm_nonce_allocations (id, nonce_state_id, blockchain_id, address, withdrawal_id, nonce,
				allocation_fencing_token, withdrawal_fencing_token, allocated_by, status, signed_at, broadcast_at)
			VALUES (?, ?, ?, ?, ?, 7, 1, 1, 'lane', 'broadcast', now(), now())`,
			allocation, state, n.blockchainID, sender, w.id)
		terms["evm_nonce_allocation_id"] = allocation
	}
	if err := storeIntent(t, n.liveFixture, tx, w.id, n.protocol, terms); err != nil {
		t.Fatal(err)
	}
	return w
}

// A confirmed transaction that moves 1 from one address to another, or nothing.
func (n *endingNetwork) landed(t *testing.T, tx *gorm.DB, hash, from, to string) uuid.UUID {
	t.Helper()
	n.seq++
	id, block, event, blockHash := uuid.New(), uuid.New(), uuid.New(), fmt.Sprintf("ending-block-%d", n.seq)
	mustExec(t, tx, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, block_time)
		VALUES (?, ?, ?, ?, 'parent', 'canonical', now())`, block, n.blockchainID, 1000+n.seq, blockHash)
	mustExec(t, tx, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, recipient_address, metadata, fee, raw_fee,
			effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position, confirmed_at, confirmation_calculated_at,
			scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, NULLIF(?, ''), NULLIF(?, ''), '{"destination_tag": null}', 0.1, '100000',
		        ?, ?, 2, 2, 0, 100, ?, now(), now(), false)`,
		id, n.blockchainID, hash, block, 1000+n.seq, blockHash, to != "", from, to, n.policyID, n.policyVersion, 1001+n.seq)
	if to == "" {
		return id
	}
	kind := "transfer"
	if n.protocol == "evm" {
		kind = "evm_native_transfer"
	}
	mustExec(t, tx, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'node', 'canonical', 'finalized', ?, now())`,
		event, n.blockchainID, block, 1000+n.seq, blockHash, id, "ending:"+hash, hash, kind, n.revision)
	mustExec(t, tx, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
			raw_amount, kind)
		SELECT gen_random_uuid(), asset.blockchain_id, ?, 'effect-' || side.index, side.index, asset.id, side.address, side.amount,
		       trim_scale(side.amount * 10::numeric ^ asset.decimals)::text, 'balance_delta'
		  FROM chain_assets AS asset CROSS JOIN (VALUES (0, ?, -1::numeric), (1, ?, 1)) AS side (index, address, amount)
		 WHERE asset.id = ?`, event, from, to, n.assetID)
	return id
}

// What the api's role answers to the writes, committed together or not at all; nothing of them stays.
func asRuntime(t *testing.T, runtime *gorm.DB, writes ...string) error {
	t.Helper()
	tx := runtime.Begin()
	defer tx.Rollback()
	for index, write := range writes {
		if err := tx.Exec(write).Error; err != nil {
			if index == 0 && len(writes) > 1 {
				t.Fatalf("premise: %v", err)
			}
			return err
		}
	}
	return tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`).Error
}

func refusedMoneyWrite(t *testing.T, err error, what string) {
	t.Helper()
	var refusal *pgconn.PgError
	if !errors.As(err, &refusal) || (refusal.Code != "23514" && refusal.Code != "55000") {
		t.Errorf("%s: the database answered %v, want a refusal", what, err)
	}
}

// Each kind's row in each of statuses on every family, its send able to land, and then with that send gone.
func forEachLiveSend(t *testing.T, statuses []string, check func(t *testing.T, db, runtime *gorm.DB, w *liveSend)) {
	t.Helper()
	db, networks := seedEndingNetworks(t)
	runtime := testutil.RuntimeRoleDB(t, db)
	for _, n := range networks {
		for _, kind := range endingKinds {
			for _, status := range statuses {
				if status == "needs_approval" && kind != "payout" {
					continue
				}
				t.Run(n.protocol+"/"+kind+"/"+status, func(t *testing.T) {
					var w *liveSend
					pastEndingTriggers(t, db, func(tx *gorm.DB) { w = n.liveSend(t, tx, kind, status) })
					defer pastEndingTriggers(t, db, func(tx *gorm.DB) {
						for _, table := range endingTables[:7] {
							mustExec(t, tx, `DELETE FROM `+table)
						}
					})
					var dead bool
					if err := db.Raw(`SELECT payout_can_land_no_more(?)`, w.id).Scan(&dead).Error; err != nil || dead {
						t.Fatalf("premise: the send is read dead (%v, %v)", dead, err)
					}
					check(t, db, runtime, w)
				})
			}
		}
	}
}

func (w *liveSend) forgetTheSend(t *testing.T, db *gorm.DB) {
	t.Helper()
	pastEndingTriggers(t, db, func(tx *gorm.DB) {
		mustExec(t, tx, `DELETE FROM signed_transaction_intents WHERE withdrawal_id = ?`, w.id)
		mustExec(t, tx, `DELETE FROM evm_nonce_allocations WHERE withdrawal_id = ?`, w.id)
	})
}

func (w *liveSend) fail(code string) string {
	return fmt.Sprintf(`
		UPDATE withdrawals SET status = 'failed', failure_code = '%s', failure_message = 'ending test',
		       completed_at = clock_timestamp(), next_attempt_at = NULL, lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = '%s'`, code, w.id)
}

// The merchant reads failed and pays again, and a held payment's failed return makes room for a second one.
func TestAPayoutWhoseSendMayLandIsNotEndedAsFailed(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"needs_approval", "queued", "signing", "broadcast", "confirming"},
		func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
			for _, code := range []string{"signing_failed", "attempts_exhausted", "failed_by_operator"} {
				refusedMoneyWrite(t, asRuntime(t, runtime, w.fail(code)), "failed as "+code)
			}
			w.forgetTheSend(t, db)
			if err := asRuntime(t, runtime, w.fail("signing_failed")); err != nil {
				t.Fatalf("control: with nothing signed: %v", err)
			}
		})
}

// Only its own transaction's failure is the chain's word on a payout.
func TestAPayoutFailsOnChainOnlyOnItsOwnTransaction(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"broadcast", "confirming"}, func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
		var other uuid.UUID
		hash := w.hash()
		pastEndingTriggers(t, db, func(tx *gorm.DB) { other = w.landed(t, tx, hash, "", "") })
		refusedMoneyWrite(t, asRuntime(t, runtime, strings.Replace(w.fail("protocol_execution_failed"), "status = 'failed',",
			fmt.Sprintf("status = 'failed', chain_transaction_id = '%s', tx_hash = '%s',", other, hash), 1)),
			"failed on another's failed transaction")
	})
}

func (w *liveSend) link(status string, transaction uuid.UUID, hash string) []string {
	return []string{fmt.Sprintf(`INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			VALUES ('%s', '%s', '%s')`, transaction, w.blockchainID, w.role),
		fmt.Sprintf(`UPDATE withdrawals SET status = '%s', chain_transaction_id = '%s', tx_hash = '%s',
			updated_at = clock_timestamp() WHERE id = '%s'`, status, transaction, hash, w.id)}
}

// The settlement's own statements on transaction.
func (w *liveSend) settle(transaction uuid.UUID, hash string) []string {
	writes := w.link("confirming", transaction, hash)
	if w.kind == "payout" {
		posting := uuid.New()
		writes = append(writes, fmt.Sprintf(`
			INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
				source_type, withdrawal_id, created_by, effective_at)
			VALUES ('%s', '%s', '%s', '%s', 'debit', 1, 'principal', 'withdrawal_settlement', '%s', 'ending-test',
			        clock_timestamp())`, posting, w.accountID, w.blockchainID, w.assetID, w.id),
			fmt.Sprintf(`UPDATE withdrawal_reservations SET status = 'consumed', settlement_posting_id = '%s',
				terminal_at = clock_timestamp(), updated_at = clock_timestamp()
				WHERE withdrawal_id = '%s' AND purpose = 'principal'`, posting, w.id))
	}
	return append(writes, w.release("fee_not_charged"), fmt.Sprintf(`UPDATE withdrawals SET status = 'confirmed',
		completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = '%s'`, w.id))
}

func (w *liveSend) release(code string) string {
	return fmt.Sprintf(`UPDATE withdrawal_reservations SET status = 'released', release_reason_code = '%s',
		released_by = 'ending-test', terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE status = 'active' AND withdrawal_id = '%s'`, code, w.id)
}

// A payout confirmed on another's payment reads paid while its own send may still land, or never does.
func TestAPayoutIsConfirmedOnlyOnItsOwnTransaction(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"broadcast", "confirming"}, func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
		for what, payer := range map[string]string{"a stranger's payment": w.stranger, "another of the treasury's": w.treasury} {
			var other uuid.UUID
			hash := w.hash()
			pastEndingTriggers(t, db, func(tx *gorm.DB) { other = w.landed(t, tx, hash, payer, w.destination) })
			refusedMoneyWrite(t, asRuntime(t, runtime, w.settle(other, hash)...), "confirmed on "+what)
		}
		if w.own != uuid.Nil {
			return
		}
		pastEndingTriggers(t, db, func(tx *gorm.DB) { w.own = w.landed(t, tx, w.ownHash, w.treasury, w.destination) })
		if err := asRuntime(t, runtime, w.settle(w.own, w.ownHash)...); err != nil {
			t.Fatalf("control: confirmed on its own transaction: %v", err)
		}
	})
}

// A live send without its holds lets another payout spend the same money.
func TestAPayoutWhoseSendMayLandKeepsItsHolds(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"needs_approval", "queued", "signing", "broadcast", "confirming"},
		func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
			for _, code := range []string{"attempts_exhausted", "expired_without_inclusion", "blockhash_expired_without_inclusion",
				"backup_restored", "protocol_execution_failed", "fee_not_charged", "posted_from_chain_effects", "any_other"} {
				refusedMoneyWrite(t, asRuntime(t, runtime, w.release(code)), "holds released as "+code)
			}
			w.forgetTheSend(t, db)
			if err := asRuntime(t, runtime, w.release("attempts_exhausted")); err != nil {
				t.Fatalf("control: with nothing signed: %v", err)
			}
		})
}

// The settlement reads the linked transaction as the payout's own.
func TestAPayoutIsLinkedOnlyToATransactionItSigned(t *testing.T) {
	t.Parallel()
	forEachLiveSend(t, []string{"broadcast", "confirming"}, func(t *testing.T, db, runtime *gorm.DB, w *liveSend) {
		var other uuid.UUID
		hash := w.hash()
		pastEndingTriggers(t, db, func(tx *gorm.DB) { other = w.landed(t, tx, hash, w.stranger, w.stranger) })
		refusedMoneyWrite(t, asRuntime(t, runtime, w.link("confirming", other, hash)...), "linked to a transaction it did not sign")
		if w.own != uuid.Nil {
			return
		}
		pastEndingTriggers(t, db, func(tx *gorm.DB) { w.own = w.landed(t, tx, w.ownHash, w.treasury, w.destination) })
		if err := asRuntime(t, runtime, w.link("confirming", w.own, w.ownHash)...); err != nil {
			t.Fatalf("control: linked to its own transaction: %v", err)
		}
	})
}
