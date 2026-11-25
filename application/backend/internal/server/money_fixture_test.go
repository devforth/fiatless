package server

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/assets"
	evmruntimeassets "fiatless/internal/chainsync/evm/runtimeassets"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
)

// 2, not 1: a confirming transaction needs 0 < current < required.
const moneyConfirmations = 2

const moneyTreasury = "0x00000000000000000000000000000000000000f0"

// Slack for a gauge aged by the database clock while the test runs.
const ageSlack = 60.0

// One provisioned EVM network whose native asset may be swept; every time is set in SQL, relative to now().
type moneyNetwork struct {
	db            *gorm.DB
	blockchainID  uuid.UUID
	coinID        uuid.UUID
	assetID       uuid.UUID
	revision      int64
	policyID      uuid.UUID
	policyVersion int64
	metaID        uuid.UUID
	seq           int
}

// The code seedMoneyNetwork gives the chain, which every per-network series names beside the id.
func (n *moneyNetwork) code() string { return "mny-" + n.blockchainID.String()[:8] }

type moneyWallet struct {
	walletID  uuid.UUID
	depositID uuid.UUID
	address   string
}

func moneyAddress(index int) string {
	return fmt.Sprintf("0x%040x", index)
}

// Each case seeds its own database, so a series from one case cannot satisfy another's assertion.
func evmMoneyNetwork(t *testing.T) (*gorm.DB, *moneyNetwork) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	return db, seedMoneyNetwork(t, db, "11155111")
}

func seedMoneyNetwork(t *testing.T, db *gorm.DB, reference string) *moneyNetwork {
	t.Helper()

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustSeed(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Money', 'MNY', true)`,
		coinID, "mny-"+suffix)
	mustSeed(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Money', 'MNY', ?, true)`, chainID, "mny-"+suffix, coinID)
	mustSeed(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Money not moving', 'MNY', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "eip155", Reference: reference,
		NativeDecimals: 6, RequiredConfirmations: moneyConfirmations, SweepEnabled: true,
		ProvisioningReason: "money not moving test", VerificationSource: "test",
	}}, "money-not-moving-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}

	n := &moneyNetwork{db: db, blockchainID: blockchainID, coinID: coinID, metaID: uuid.New()}
	if err := db.Raw(`SELECT id, registered_revision FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		blockchainID).Row().Scan(&n.assetID, &n.revision); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	if err := db.Raw(`SELECT policy_id, policy_version FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		blockchainID).Row().Scan(&n.policyID, &n.policyVersion); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	mustSeed(t, db, `INSERT INTO wallet_meta (id, main_wallet, last_index, blockchain_id) VALUES (?, ?, 0, ?)`,
		n.metaID, moneyTreasury, blockchainID)
	return n
}

// A second asset on the network, so a verdict about one asset can be told from a verdict about another.
func (n *moneyNetwork) admitToken(t *testing.T) uuid.UUID {
	t.Helper()
	token, err := assets.NewEVMERC20("0x00000000000000000000000000000000000000aa")
	if err != nil {
		t.Fatalf("build the token: %v", err)
	}
	admitted, err := provisioning.AdmitCanonicalAsset(context.Background(), n.db, provisioning.AdmitAsset{
		BlockchainID: n.blockchainID, Asset: token, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: n.coinID, Owner: "money-test",
	}, evmruntimeassets.Binding())
	if err != nil {
		t.Fatalf("admit the token: %v", err)
	}
	return admitted.ChainAssetID
}

func (n *moneyNetwork) next() int {
	n.seq++
	return n.seq
}

func (n *moneyNetwork) hash() string {
	return fmt.Sprintf("0x%064x", n.next())
}

// An active deposit wallet that asked for the native asset, so its credits carry its wallet id.
func (n *moneyNetwork) depositWallet(t *testing.T) moneyWallet {
	t.Helper()
	return n.allocatedWallet(t, 0)
}

// As depositWallet, its address handed out allocatedAgo.
func (n *moneyNetwork) allocatedWallet(t *testing.T, allocatedAgo time.Duration) moneyWallet {
	t.Helper()
	index := n.next()
	wallet := moneyWallet{walletID: uuid.New(), depositID: uuid.New(), address: moneyAddress(index)}
	mustSeed(t, n.db, `INSERT INTO wallets (id, address, meta_id, index, derivation_path) VALUES (?, ?, ?, ?, ?)`,
		wallet.walletID, wallet.address, n.metaID, index, fmt.Sprintf("m/44h/0h/0h/0/%d", index))
	mustSeed(t, n.db, `
		WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address,
			status, next_attempt_at, completed_at, requested_by, created_at, updated_at
		)
		SELECT ?, ?, ?, ?, 'default', 'default', ?, 'active', NULL, stamp.at, 'money not moving test',
		       stamp.at - interval '1 hour', stamp.at
		  FROM stamp`,
		allocatedAgo.Seconds(), wallet.depositID, n.blockchainID, wallet.walletID,
		"customer-"+wallet.depositID.String(), wallet.address)
	mustSeed(t, n.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT ?, blockchain_id, chain_asset_id, allowlist_revision FROM chain_asset_states WHERE chain_asset_id = ?`,
		wallet.depositID, n.assetID)
	return wallet
}

func (n *moneyNetwork) sweepPolicy(t *testing.T) {
	t.Helper()
	mustSeed(t, n.db, `
		INSERT INTO chain_sweep_policies (
			chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, created_by, change_reason
		) VALUES (?, ?, 10, 1, 'money-test', 'money not moving test')`,
		n.assetID, n.blockchainID)
}

// A transaction stamped ago before now; inBlock only matters while detected. A reverted one had confirmed.
func (n *moneyNetwork) transaction(t *testing.T, hash, state string, inBlock bool, ago time.Duration) uuid.UUID {
	t.Helper()
	current, remaining, progress := 0, moneyConfirmations, 0
	inclusion, required, confirmedAt, revertedAt := "NULL", "NULL", "NULL", "NULL"
	switch state {
	case "confirmed":
		current, remaining, progress = moneyConfirmations, 0, 100
		inclusion, required, confirmedAt = "100", "101", "stamp.at"
	case "confirming":
		current, remaining, progress = 1, moneyConfirmations-1, 50
		inclusion, required = "100", "101"
	case "detected":
		if inBlock {
			inclusion, required = "100", "101"
		}
	case "reverted":
		confirmedAt, revertedAt = "stamp.at", "stamp.at"
	default:
		t.Fatalf("unsupported transaction state %q", state)
	}
	id := uuid.New()
	mustSeed(t, n.db, fmt.Sprintf(`
		WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, reverted_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		)
		SELECT ?, ?, ?, %s, ?, ?, ?, 'count', %d, ?, ?, ?, %s, %s, %s, now(), false, stamp.at, stamp.at
		  FROM stamp`, inclusion, moneyConfirmations, required, confirmedAt, revertedAt),
		ago.Seconds(), id, n.blockchainID, hash, state, n.policyID, n.policyVersion, current, remaining, progress)
	return id
}

// One effect on the wallet through an event with the given evidence; the ledger learned of it createdAgo.
func (n *moneyNetwork) effect(
	t *testing.T, transactionID uuid.UUID, wallet moneyWallet, kind, amount, eventStatus, finality string,
	createdAgo time.Duration,
) {
	t.Helper()
	key := fmt.Sprintf("money:%d", n.next())
	eventID := uuid.New()
	mustSeed(t, n.db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, 'transfer', 'indexer', ?, ?, ?, now())`,
		eventID, n.blockchainID, transactionID, key, key, eventStatus, finality, n.revision)
	mustSeed(t, n.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, ?, now() - make_interval(secs => ?))`,
		uuid.New(), n.blockchainID, eventID, key+":0", n.assetID, wallet.walletID, wallet.address,
		amount, amount, kind, createdAgo.Seconds())
}

// A deposit the ledger confirmed ago before now.
func (n *moneyNetwork) deposit(t *testing.T, wallet moneyWallet, ago time.Duration) {
	t.Helper()
	n.effect(t, n.transaction(t, n.hash(), "confirmed", true, ago), wallet, "balance_delta", "20",
		"canonical", "confirmed", ago)
}

// A payout created createdAgo; a broadcast one carries hash from broadcastAgo, a failed one finished then.
func (n *moneyNetwork) payout(t *testing.T, status string, createdAgo, broadcastAgo time.Duration, hash string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustSeed(t, n.db, `
		WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
			destination_type, destination_address, fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		)
		SELECT ?, ?, state.chain_asset_id, state.allowlist_revision, 'treasury', 1, '1', 'address', ?, 'normal',
		       'queued', 10, stamp.at, 'money not moving test', stamp.at, stamp.at
		  FROM stamp, chain_asset_states AS state
		 WHERE state.chain_asset_id = ?`,
		createdAgo.Seconds(), id, n.blockchainID, moneyTreasury, n.assetID)
	switch status {
	case "queued":
	case "failed":
		mustSeed(t, n.db, `
			UPDATE withdrawals
			   SET status = 'failed', next_attempt_at = NULL, failure_code = 'money_test',
			       failure_message = 'money not moving test', failure_retryable = false,
			       completed_at = now() - make_interval(secs => ?), updated_at = now()
			 WHERE id = ?`, broadcastAgo.Seconds(), id)
	case "broadcast":
		mustSeed(t, n.db, `
			UPDATE withdrawals
			   SET status = 'signing', attempt_count = 1, next_attempt_at = NULL,
			       last_attempt_at = now() - make_interval(secs => ?), lease_owner = 'money-test',
			       lease_acquired_at = now(), lease_expires_at = now() + interval '5 minutes',
			       lease_fencing_token = lease_fencing_token + 1, updated_at = now()
			 WHERE id = ?`, broadcastAgo.Seconds(), id)
		mustSeed(t, n.db, `
			UPDATE withdrawals
			   SET status = 'broadcast', tx_hash = ?, broadcast_at = now() - make_interval(secs => ?),
			       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = now()
			 WHERE id = ?`, hash, broadcastAgo.Seconds(), id)
	default:
		t.Fatalf("unsupported payout status %q", status)
	}
	return id
}

// A transaction the payout signed, as each Bitcoin version records one.
func (n *moneyNetwork) signedIntent(t *testing.T, withdrawalID uuid.UUID, hash string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, n.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
				protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
				serializer, signer_key_reference, signer_key_version, signed_by, signed_at
			) VALUES (?, ?, ?, ?, ?, 1, 'bitcoin', '{}', ?, convert_to(?, 'UTF8'), sha256(convert_to(?, 'UTF8')),
			          'money-test', 'money-test', '1', 'money-test', now())`,
			uuid.New(), withdrawalID, n.blockchainID, n.assetID, n.next(), hash, hash, hash)
	})
}

type moneyCheckpoint struct {
	stream   string
	position int64
	blockID  uuid.UUID
}

// A live stream lagBlocks behind the node's head (ahead of it when negative), its last block blockAgo old.
func (n *moneyNetwork) checkpoint(t *testing.T, lagBlocks int64, blockAgo time.Duration, halted bool) moneyCheckpoint {
	t.Helper()
	blockID := uuid.New()
	// Its own stream and height, so one network can carry several.
	seq := n.next()
	checkpoint := moneyCheckpoint{
		stream: fmt.Sprintf("live:money:canonical:%d", seq), position: int64(seq) * 1000, blockID: blockID,
	}
	hash := fmt.Sprintf("0x%064x", checkpoint.position)
	mustSeed(t, n.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now() - make_interval(secs => ?), 'canonical', 'finalized')`,
		blockID, n.blockchainID, checkpoint.position, hash, fmt.Sprintf("0x%064x", checkpoint.position-1),
		blockAgo.Seconds())
	haltedAt, reason := "NULL", "NULL"
	if halted {
		haltedAt, reason = "clock_timestamp()", "'reorg deeper than policy'"
	}
	mustSeed(t, n.db, fmt.Sprintf(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason
		) VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, 'head', now(), now(), false, greatest(?, 0), %s, %s)`, haltedAt, reason),
		uuid.New(), n.blockchainID, checkpoint.stream, n.revision, checkpoint.position+1, blockID, hash,
		checkpoint.position+lagBlocks, lagBlocks)
	return checkpoint
}

// A stream provisioned before the scanner ever read the node's heads.
func (n *moneyNetwork) unobservedCheckpoint(t *testing.T) moneyCheckpoint {
	t.Helper()
	blockID := uuid.New()
	seq := n.next()
	checkpoint := moneyCheckpoint{
		stream: fmt.Sprintf("live:money:canonical:%d", seq), position: int64(seq) * 1000, blockID: blockID,
	}
	hash := fmt.Sprintf("0x%064x", checkpoint.position)
	mustSeed(t, n.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now() - interval '1 hour', 'canonical', 'finalized')`,
		blockID, n.blockchainID, checkpoint.position, hash, fmt.Sprintf("0x%064x", checkpoint.position-1))
	mustSeed(t, n.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position, last_block_id, last_block_hash
		) VALUES (?, ?, ?, ?, 1, ?, ?, ?)`,
		uuid.New(), n.blockchainID, checkpoint.stream, n.revision, checkpoint.position+1, blockID, hash)
	return checkpoint
}

// A sweep item of the native asset in its own session, created and last touched at the given ages.
func (n *moneyNetwork) sweepItem(
	t *testing.T, wallet moneyWallet, status, skipReason string, createdAgo, updatedAgo time.Duration,
) uuid.UUID {
	t.Helper()
	return n.sweepItemOf(t, wallet, n.assetID, status, skipReason, createdAgo, updatedAgo)
}

func (n *moneyNetwork) sweepItemOf(
	t *testing.T, wallet moneyWallet, assetID uuid.UUID, status, skipReason string, createdAgo, updatedAgo time.Duration,
) uuid.UUID {
	t.Helper()
	sessionID, itemID := uuid.New(), uuid.New()
	// Planned and completed: only one open session per asset may exist.
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_sessions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO evm_sweep_sessions (
				id, blockchain_id, chain_asset_id, request_token, allowlist_revision, sweep_policy_digest,
				treasury_address, planning_cutoff_at, status, completed_at, created_by, created_at, updated_at
			)
			SELECT ?, ?, ?, ?, ?, 'sha256:money-test', ?, stamp.at, 'planned', stamp.at, 'money-test',
			       stamp.at, stamp.at
			  FROM stamp`,
			createdAgo.Seconds(), sessionID, n.blockchainID, assetID, uuid.New(), n.revision, moneyTreasury)
	})
	var reason any
	if skipReason != "" {
		reason = skipReason
	}
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_items", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_sweep_items (
				id, session_id, blockchain_id, chain_asset_id, deposit_wallet_id, source_address,
				derivation_path, status, skip_reason_code, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'm/44h/0h/0h/0/1', ?, ?,
			          now() - make_interval(secs => ?), now() - make_interval(secs => ?))`,
			itemID, sessionID, n.blockchainID, assetID, wallet.depositID, wallet.address, status, reason,
			createdAgo.Seconds(), updatedAgo.Seconds())
	})
	return itemID
}

// The leg a settlement parks when the chain includes the sweep and fails it. Its plan and hold would take a whole
// sweep to seed and the gauge reads neither, so this test's own database drops the two keys to them.
func (n *moneyNetwork) failedSweepLeg(t *testing.T, itemID uuid.UUID) {
	t.Helper()
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_leg_executions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			ALTER TABLE evm_sweep_leg_executions DROP CONSTRAINT fk_evm_sweep_leg_executions_fee,
			      DROP CONSTRAINT fk_evm_sweep_leg_executions_native_plan`)
		testutil.MustExec(t, tx, `
			INSERT INTO evm_sweep_leg_executions (
				id, evm_sweep_item_id, session_id, blockchain_id, chain_asset_id, fee_reservation_id, native_plan_id,
				plan_generation, leg_ordinal, kind, source_address, destination_address, status, attempt_count,
				attention_reason_code, attention_requested_at, created_by
			)
			SELECT ?, item.id, item.session_id, item.blockchain_id, item.chain_asset_id, ?, ?, 1, 0, 'native_transfer',
			       item.source_address, ?, 'operator_attention', 1, 'protocol_execution_failed', now(), 'money-test'
			  FROM evm_sweep_items AS item WHERE item.id = ?`, uuid.New(), uuid.New(), uuid.New(), moneyTreasury, itemID)
	})
}

// A wallet history job created createdAgo; a completed or dead one ended finishedAgo before now.
func (n *moneyNetwork) historyJob(t *testing.T, wallet moneyWallet, status string, createdAgo, finishedAgo time.Duration) {
	t.Helper()
	completedAt, nextAttemptAt := "NULL", "NULL"
	switch status {
	case "completed", "dead":
		completedAt = "now() - make_interval(secs => " + strconv.FormatFloat(finishedAgo.Seconds(), 'f', -1, 64) + ")"
	case "pending", "retry":
		nextAttemptAt = "now()"
	default:
		t.Fatalf("unsupported history job status %q", status)
	}
	testutil.WithTriggersDisabled(t, n.db, "history_backfill_jobs", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, fmt.Sprintf(`
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, provider, stream, generation, frozen_upper_boundary,
				boundary_captured_at, allowlist_revision, status, next_attempt_at, completed_at,
				created_at, updated_at, job_protocol, deposit_wallet_id
			)
			SELECT ?, ?, ?, 'money-test', 'money', ?, '{}', stamp.at, ?, ?, %s, %s, stamp.at, now(), 1, ?
			  FROM stamp`, nextAttemptAt, completedAt),
			createdAgo.Seconds(), uuid.New(), wallet.walletID, n.blockchainID, n.next(), n.revision, status,
			wallet.depositID)
	})
}

// A deposit wallet request still owed an address, created ago.
func (n *moneyNetwork) queuedAllocation(t *testing.T, ago time.Duration) {
	t.Helper()
	mustSeed(t, n.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, external_id, requested_address_type, status, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (?, ?, ?, 'default', 'queued', now(), 'money not moving test',
		          now() - make_interval(secs => ?), now())`,
		uuid.New(), n.blockchainID, fmt.Sprintf("customer-%d", n.next()), ago.Seconds())
}

// A deposit wallet request that failed ago, with no address.
func (n *moneyNetwork) failedAllocation(t *testing.T, ago time.Duration) {
	t.Helper()
	mustSeed(t, n.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, external_id, requested_address_type, status, next_attempt_at, requested_by,
			failure_code, failure_message, failure_retryable, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, 'default', 'failed', NULL, 'money not moving test', 'money_test',
		          'money not moving test', false, now() - make_interval(secs => ?),
		          now() - make_interval(secs => ?) - interval '1 hour', now())`,
		uuid.New(), n.blockchainID, fmt.Sprintf("customer-%d", n.next()), ago.Seconds(), ago.Seconds())
}

// size finished rows in every money table, a month old: a gauge that reads them reads the network's history.
func (n *moneyNetwork) history(t *testing.T, size int) {
	t.Helper()
	seed := n.blockchainID.String()
	address := `'0x' || lpad(to_hex(1000000 + i), 40, '0')`
	mustSeed(t, n.db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path)
		SELECT md5(? || ':wallet:' || i)::uuid, `+address+`, ?, 1000000 + i, 'm/44h/0h/0h/0/' || (1000000 + i)
		  FROM generate_series(1, ?) AS i`, seed, n.metaID, size)
	mustSeed(t, n.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address,
			status, next_attempt_at, completed_at, requested_by, created_at, updated_at
		)
		SELECT md5(? || ':deposit:' || i)::uuid, ?, md5(? || ':wallet:' || i)::uuid, 'history-' || i, 'default',
		       'default', `+address+`, 'active', NULL, now() - interval '30 days', 'money history',
		       now() - interval '31 days', now() - interval '30 days'
		  FROM generate_series(1, ?) AS i`, seed, n.blockchainID, seed, size)
	mustSeed(t, n.db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_position, state,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, required_position,
			confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		)
		SELECT md5(? || ':tx:' || i)::uuid, ?, '0x' || lpad(to_hex(1000000 + i), 64, '0'), 100, 'confirmed',
		       ?, ?, 'count', %d, %d, 0, 100, %d, now() - interval '30 days', now(), false,
		       now() - interval '30 days', now() - interval '30 days'
		  FROM generate_series(1, ?) AS i`, moneyConfirmations, moneyConfirmations, 100+moneyConfirmations-1),
		seed, n.blockchainID, n.policyID, n.policyVersion, size)
	mustSeed(t, n.db, `
		INSERT INTO chain_events (
			id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		)
		SELECT md5(? || ':event:' || i)::uuid, ?, md5(? || ':tx:' || i)::uuid, 'history:' || i, 'history:' || i,
		       'transfer', 'indexer', 'canonical', 'confirmed', ?, now() - interval '30 days'
		  FROM generate_series(1, ?) AS i`, seed, n.blockchainID, seed, n.revision, size)
	mustSeed(t, n.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		)
		SELECT md5(? || ':effect:' || i)::uuid, ?, md5(? || ':event:' || i)::uuid, 'history:' || i || ':0', 0, ?,
		       md5(? || ':wallet:' || i)::uuid, `+address+`, 20, '20', 'balance_delta', now() - interval '30 days'
		  FROM generate_series(1, ?) AS i`, seed, n.blockchainID, seed, n.assetID, seed, size)
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
				destination_type, destination_address, fee_policy, status, max_attempts, next_attempt_at,
				failure_code, failure_message, failure_retryable, requested_by, completed_at, created_at, updated_at
			)
			SELECT md5(? || ':payout:' || i)::uuid, ?, state.chain_asset_id, state.allowlist_revision, 'treasury',
			       1, '1', 'address', ?, 'normal', 'failed', 10, NULL, 'money_test', 'money history', false,
			       'money history', now() - interval '30 days', now() - interval '31 days', now() - interval '30 days'
			  FROM generate_series(1, ?) AS i, chain_asset_states AS state
			 WHERE state.chain_asset_id = ?`, seed, n.blockchainID, moneyTreasury, size, n.assetID)
	})
	testutil.WithTriggersDisabled(t, n.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
				protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
				serializer, signer_key_reference, signer_key_version, signed_by, signed_at
			)
			SELECT md5(? || ':intent:' || i)::uuid, md5(? || ':payout:' || i)::uuid, ?, ?, 1, 1, 'bitcoin', '{}',
			       '0x' || lpad(to_hex(2000000 + i), 64, '0'), convert_to('history:' || i, 'UTF8'),
			       sha256(convert_to(? || ':history:' || i, 'UTF8')), 'money-test', 'money-test', '1', 'money-test',
			       now()
			  FROM generate_series(1, ?) AS i`, seed, seed, n.blockchainID, n.assetID, seed, size)
	})
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_sessions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_sweep_sessions (
				id, blockchain_id, chain_asset_id, request_token, allowlist_revision, sweep_policy_digest,
				treasury_address, planning_cutoff_at, status, completed_at, created_by, created_at, updated_at
			) VALUES (md5(? || ':session')::uuid, ?, ?, md5(? || ':request')::uuid, ?, 'sha256:money-test', ?,
			          now() - interval '30 days', 'planned', now() - interval '30 days', 'money-test',
			          now() - interval '30 days', now() - interval '30 days')`,
			seed, n.blockchainID, n.assetID, seed, n.revision, moneyTreasury)
	})
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_items", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_sweep_items (
				id, session_id, blockchain_id, chain_asset_id, deposit_wallet_id, source_address,
				derivation_path, status, created_at, updated_at
			)
			SELECT md5(? || ':item:' || i)::uuid, md5(? || ':session')::uuid, ?, ?, md5(? || ':deposit:' || i)::uuid,
			       `+address+`, 'm/44h/0h/0h/0/1', 'settled', now() - interval '30 days', now() - interval '30 days'
			  FROM generate_series(1, ?) AS i`, seed, seed, n.blockchainID, n.assetID, seed, size)
	})
	testutil.WithTriggersDisabled(t, n.db, "history_backfill_jobs", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, provider, stream, generation, frozen_upper_boundary,
				boundary_captured_at, allowlist_revision, status, next_attempt_at, completed_at,
				created_at, updated_at, job_protocol, deposit_wallet_id
			)
			SELECT md5(? || ':job:' || i)::uuid, md5(? || ':wallet:' || i)::uuid, ?, 'money-test', 'money', 1, '{}',
			       now() - interval '31 days', ?, 'completed', NULL, now() - interval '30 days',
			       now() - interval '31 days', now() - interval '30 days', 1, md5(? || ':deposit:' || i)::uuid
			  FROM generate_series(1, ?) AS i`, seed, seed, n.blockchainID, n.revision, seed, size)
	})
}

// count sweep items that are no verdict, one session each, as a wallet the planner keeps re-enrolling leaves.
func (n *moneyNetwork) laneBusySkips(t *testing.T, wallet moneyWallet, count int, ago time.Duration) {
	t.Helper()
	seed := wallet.depositID.String()
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_sessions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO evm_sweep_sessions (
				id, blockchain_id, chain_asset_id, request_token, allowlist_revision, sweep_policy_digest,
				treasury_address, planning_cutoff_at, status, completed_at, created_by, created_at, updated_at
			)
			SELECT md5(? || ':busy-session:' || i)::uuid, ?, ?, md5(? || ':busy-request:' || i)::uuid, ?,
			       'sha256:money-test', ?, stamp.at, 'planned', stamp.at, 'money-test', stamp.at, stamp.at
			  FROM generate_series(1, ?) AS i, stamp`,
			ago.Seconds(), seed, n.blockchainID, n.assetID, seed, n.revision, moneyTreasury, count)
	})
	testutil.WithTriggersDisabled(t, n.db, "evm_sweep_items", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			WITH stamp AS (SELECT now() - make_interval(secs => ?) AS at)
			INSERT INTO evm_sweep_items (
				id, session_id, blockchain_id, chain_asset_id, deposit_wallet_id, source_address,
				derivation_path, status, skip_reason_code, created_at, updated_at
			)
			SELECT md5(? || ':busy-item:' || i)::uuid, md5(? || ':busy-session:' || i)::uuid, ?, ?, ?, ?,
			       'm/44h/0h/0h/0/1', 'skipped', 'address_lane_busy', stamp.at, stamp.at
			  FROM generate_series(1, ?) AS i, stamp`,
			ago.Seconds(), seed, seed, n.blockchainID, n.assetID, wallet.depositID, wallet.address, count)
	})
}

// The rendered value of one series, labels in rendered (sorted) order; false when the series is absent.
func gaugeValue(rendered, series string) (float64, bool) {
	for _, line := range strings.Split(rendered, "\n") {
		if value, ok := strings.CutPrefix(line, series+" "); ok {
			parsed, err := strconv.ParseFloat(value, 64)
			return parsed, err == nil
		}
	}
	return 0, false
}

func requireGauge(t *testing.T, rendered, series string, want, slack float64) {
	t.Helper()
	got, ok := gaugeValue(rendered, series)
	if !ok {
		t.Fatalf("%s is not exported:\n%s", series, rendered)
	}
	if got < want-slack || got > want+slack {
		t.Fatalf("%s = %v, want %v (±%v)", series, got, want, slack)
	}
}

func requireNoGauge(t *testing.T, rendered, series string) {
	t.Helper()
	if got, ok := gaugeValue(rendered, series); ok {
		t.Fatalf("%s = %v, want no series", series, got)
	}
}

// Scrapes as fiatless_runtime, so a missing grant fails the test that reads the table.
func renderAsRuntime(t *testing.T, ownerDB *gorm.DB, ready readinessCheck) string {
	t.Helper()
	rendered, err := newMetricsCollector(openRuntimeDatabase(t, ownerDB), nil, ready).render(context.Background())
	if err != nil {
		t.Fatalf("render metrics as the runtime role: %v", err)
	}
	return rendered
}
