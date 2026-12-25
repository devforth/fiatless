package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// A network as ingestion leaves it: the treasury at wallets index 0, another of our addresses at index 1
// with no deposit wallet, and a live checkpoint that has processed everything up to position 999.
type treasuryFixture struct {
	db            *gorm.DB
	processor     *Processor
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	coinID        uuid.UUID
	metaID        uuid.UUID
	walletID      uuid.UUID
	oursWalletID  uuid.UUID
	network       treasuryNetwork
	stream        string
	policyID      uuid.UUID
	policyVersion int
	required      int
	blocks        map[int64]uuid.UUID
	generations   int
}

type treasuryNetwork struct {
	namespace, reference string
	decimals             int
	treasury, ours       string
	foreign              string
}

// Each family's own address spelling; for Bitcoin only the treasury's shape decides whether it posts.
var (
	tronTreasury = treasuryNetwork{
		namespace: "tron", reference: "0xcd8690dc", decimals: 6,
		treasury: "TEYN11aTrR9Vyuzzxra8fJbxotkGUFmq9o", ours: "TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH",
		foreign: "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb",
	}
	xrplTreasury = treasuryNetwork{
		namespace: "xrpl", reference: "1", decimals: 6,
		treasury: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", ours: "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe",
		foreign: "rN7n7otQDd6FczFgLdSqtcsAUxDkw6fzRH",
	}
	solanaTreasury = treasuryNetwork{
		namespace: "solana", reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1", decimals: 9,
		treasury: "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM", ours: "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T",
		foreign: "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU",
	}
	segwitTreasury = treasuryNetwork{
		namespace: "bip122", reference: "00000008819873e925422c1f", decimals: 8,
		treasury: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx", ours: "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0g",
		foreign: "tb1qm90ugl4d48jv8n6e5t9ln6t9zlpm5th68x4f8g",
	}
	taprootTreasury = treasuryNetwork{
		namespace: "bip122", reference: "00000008819873e925422c1f", decimals: 8,
		treasury: "tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c", ours: segwitTreasury.ours,
		foreign: segwitTreasury.foreign,
	}
	legacyTreasury = treasuryNetwork{
		namespace: "bip122", reference: "00000008819873e925422c1f", decimals: 8,
		treasury: "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn", ours: segwitTreasury.ours, foreign: segwitTreasury.foreign,
	}
	nestedSegwitTreasury = treasuryNetwork{
		namespace: "bip122", reference: "00000008819873e925422c1f", decimals: 8,
		treasury: "2MzQwSSnBHWHqSAqtTVQ6v47XtaisrJa1Vc", ours: segwitTreasury.ours, foreign: segwitTreasury.foreign,
	}
	evmTreasury = treasuryNetwork{
		namespace: "eip155", reference: "11155111", decimals: 18,
		treasury: "0x1111111111111111111111111111111111111111", ours: "0x2222222222222222222222222222222222222222",
		foreign: "0x3333333333333333333333333333333333333333",
	}
)

const treasuryProcessedPosition = 999

func seedTreasuryNetwork(t *testing.T, network treasuryNetwork) *treasuryFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := &treasuryFixture{
		db: db, blockchainID: uuid.New(), coinID: uuid.New(), metaID: uuid.New(),
		walletID: uuid.New(), oursWalletID: uuid.New(), network: network,
		stream: "live:" + network.namespace + ":canonical:v1", blocks: map[int64]uuid.UUID{},
	}
	f.assetID = provisioning.DeriveCanonicalAssetID(f.blockchainID, "native")
	chainID, suffix := uuid.New(), f.blockchainID.String()[:8]
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Treasury Coin', 'TRC')`,
		f.coinID, "trc-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Treasury Chain', 'TRC', ?, true)`, chainID, network.namespace+"-"+suffix, f.coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Treasury funding test', 'TRC', 'testnet')`, f.blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: f.blockchainID, Namespace: network.namespace, Reference: network.reference,
		NativeDecimals: network.decimals, RequiredConfirmations: 1,
		ProvisioningReason: "treasury funding test", VerificationSource: "test",
	}}, "treasury-funding-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	if err := db.Raw(`
		SELECT head.policy_id, policy.version, policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.blockchainID).
		Row().Scan(&f.policyID, &f.policyVersion, &f.required); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	head := f.block(t, treasuryProcessedPosition)
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag
		) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now() - interval '1 hour', now(), false, 0)`,
		uuid.New(), f.blockchainID, f.stream, treasuryProcessedPosition+1, head,
		f.blockHash(treasuryProcessedPosition), treasuryProcessedPosition, f.blockHash(treasuryProcessedPosition))
	testutil.SeedCustodyRoot(t, db, f.metaID, f.blockchainID, network.treasury)
	mustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/0h/0h/0/0', now(), now()), (?, ?, ?, 1, 'm/44h/0h/0h/0/1', now(), now())`,
		f.walletID, network.treasury, f.metaID, f.oursWalletID, network.ours, f.metaID)
	processor, err := NewProcessor(db, "treasury-funding-test")
	if err != nil {
		t.Fatal(err)
	}
	f.processor = processor
	return f
}

// Binds the signer to another address, or another scheme, than its root's main wallet has.
func (f *treasuryFixture) bound(t *testing.T, scheme, address string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "chain_signer_bindings", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chain_signer_bindings SET derivation_scheme = ?, main_address = ? WHERE blockchain_id = ?`,
			scheme, address, f.blockchainID)
	})
}

func (f *treasuryFixture) blockHash(position int64) string {
	return fmt.Sprintf("%s-block-%d", f.blockchainID, position)
}

func (f *treasuryFixture) block(t *testing.T, position int64) uuid.UUID {
	t.Helper()
	if id, ok := f.blocks[position]; ok {
		return id
	}
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		id, f.blockchainID, position, f.blockHash(position), f.blockHash(position-1))
	f.blocks[position] = id
	return id
}

type treasuryEffect struct {
	address string
	amount  string // signed, in the asset's display units
	fee     bool
	asset   uuid.UUID
	wallet  *uuid.UUID
	key     string
}

// pending leaves the transaction for the cursor to confirm; stalled leaves it unconfirmed and unclaimed.
type treasuryTransaction struct {
	position int64
	hash     string
	pending  bool
	stalled  bool
	history  bool
	// Its receipt says it failed.
	failed  bool
	effects []treasuryEffect
}

func (f *treasuryFixture) record(t *testing.T, spec treasuryTransaction) (uuid.UUID, string) {
	t.Helper()
	hash := spec.hash
	if hash == "" {
		hash = strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	}
	blockID := f.block(t, spec.position)
	var processed any
	if spec.stalled {
		processed = treasuryProcessedPosition
	}
	txID, eventID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmation_calculated_at, scanner_stale, processed_position, scanner_lag,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', ?, ?, ?, ?, 0, ?, 0, now(),
			false, ?, 0, now(), now())`,
		txID, f.blockchainID, hash, blockID, spec.position, f.blockHash(spec.position), !spec.failed,
		f.policyID, f.policyVersion, f.required, f.required, processed)
	status, finality, source := "canonical", "confirmed", "node"
	if spec.pending || spec.stalled {
		finality = "provisional"
		if spec.history {
			status = "observed" // a history walk's; the live scanner writes 'canonical'
		}
	} else {
		// Through UPDATE: the canonicality generation advances only on a real transition.
		mustExec(t, f.db, `
			UPDATE chain_transactions
			   SET state = 'confirmed', confirmed_at = clock_timestamp(),
			       current_confirmation_count = required_confirmation_count,
			       remaining_confirmation_count = 0, progress_percent = 100, updated_at = clock_timestamp()
			 WHERE id = ?`, txID)
	}
	if spec.history {
		source = "indexer"
	}
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'treasury_fixture_transfer', ?, ?, ?, 1, now())`,
		eventID, f.blockchainID, blockID, spec.position, f.blockHash(spec.position), txID,
		"fixture:"+hash, hash, source, status, finality)
	for index, effect := range spec.effects {
		asset, kind, key := effect.asset, "balance_delta", effect.key
		if asset == uuid.Nil {
			asset = f.assetID
		}
		if effect.fee {
			kind = "fee"
		}
		if key == "" {
			key = fmt.Sprintf("%d:%s", index, effect.address)
		}
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				wallet_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?)`,
			uuid.New(), f.blockchainID, eventID, key, index, asset, effect.wallet, effect.address,
			effect.amount, effect.amount, kind)
	}
	return txID, hash
}

// Our other address gains amount at position, posted as a sweep's link posts it: the ledger tracks the address from there.
func (f *treasuryFixture) track(t *testing.T, position int64, amount string) uuid.UUID {
	t.Helper()
	transactionID, _ := f.record(t, treasuryTransaction{position: position, effects: []treasuryEffect{
		{address: f.network.ours, amount: amount},
	}})
	f.postAsOurs(t, transactionID)
	return transactionID
}

// Posts the transaction's effects as an arm of ours does at confirmation, re-applying any a reorg reversed.
func (f *treasuryFixture) postAsOurs(t *testing.T, transactionID uuid.UUID) {
	t.Helper()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var effects []confirmedEffectRow
		if err := tx.Raw(`
			SELECT effect.id AS effect_id, effect.blockchain_id, effect.chain_asset_id, effect.amount::text AS amount,
			       effect.kind, event.event_time AS effective_at, effect.effect_index
			  FROM chain_effects effect JOIN chain_events event ON event.id = effect.event_id
			 WHERE event.chain_transaction_id = ?`, transactionID).Scan(&effects).Error; err != nil {
			return err
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		posted, err := f.processor.postEffects(tx, effects, now)
		if err != nil {
			return err
		}
		for _, effect := range posted {
			leaf := effect.leaf
			if leaf.Direction == effect.root.Direction {
				continue
			}
			auditID, err := appendChainEffectCycleAudit(tx, "treasury-funding-test", transactionID, "tracker", nil,
				"ledger.chain_effects.reapplied", "canonical_chain_reinclusion", now)
			if err != nil {
				return err
			}
			if err := appendExactPostingReversal(tx, "treasury-funding-test", leaf, auditID, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("post the transaction's effects as ours: %v", err)
	}
}

// Our other address as a customer's active deposit address; its native effects name no wallet.
func (f *treasuryFixture) depositAddress(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type,
			address, status, requested_by
		) VALUES (?, ?, ?, 'customer-ours', 'default', ?, 'active', 'treasury-funding-test')`,
		uuid.New(), f.blockchainID, f.oursWalletID, f.network.ours)
}

// What the chain holds at the treasury and our other address: the custody the ledger may not read above.
func (f *treasuryFixture) custody(t *testing.T, asset uuid.UUID) decimal.Decimal {
	t.Helper()
	var held decimal.Decimal
	if err := f.db.Raw(`
		SELECT COALESCE(sum(effect.amount), 0)
		  FROM chain_effects effect JOIN chain_events event ON event.id = effect.event_id
		 WHERE effect.chain_asset_id = ? AND effect.address IN (?, ?)
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')`,
		asset, f.network.treasury, f.network.ours).Row().Scan(&held); err != nil {
		t.Fatalf("read the custody: %v", err)
	}
	return held
}

// A completed walk of the treasury at revision, covering assets; the wallet reads completed.
func (f *treasuryFixture) completeHistory(t *testing.T, revision int64, assets ...uuid.UUID) {
	t.Helper()
	f.generations++
	completeTreasuryWalk(t, f.db, f.metaID, f.walletID, f.blockchainID, f.generations, revision, assets...)
}

// One commit, as the enqueuer writes them: a job without its asset snapshot is refused at COMMIT.
func completeTreasuryWalk(
	t *testing.T, db *gorm.DB, metaID, walletID, blockchainID uuid.UUID, generation int, revision int64,
	assets ...uuid.UUID,
) {
	t.Helper()
	jobID := uuid.New()
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO history_backfill_jobs (
				id, wallet_id, blockchain_id, deposit_wallet_id, provider, stream, generation,
				frozen_upper_boundary, opaque_cursor, allowlist_revision, status,
				attempt_count, delivery_count, max_attempts, completed_at, created_at
			) VALUES (?, ?, ?, NULL, 'fixture', 'fixture_walk', ?, '{"position": 500}'::jsonb,
				'{}'::jsonb, ?, 'completed', 1, 1, 4, now(), now() - interval '1 hour')`,
			jobID, walletID, blockchainID, generation, revision).Error; err != nil {
			return err
		}
		for _, asset := range assets {
			if err := tx.Exec(`
				INSERT INTO history_backfill_job_assets (
					history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id
				) VALUES (?, NULL, ?, ?)`, jobID, blockchainID, asset).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed the treasury's completed walk: %v", err)
	}
	mustExec(t, db, `
		UPDATE wallet_meta SET history_sync_status = 'completed', history_sync_completed_at = now()
		 WHERE id = ?`, metaID)
}

// A new allowlist revision sends the treasury back to pending, as enrollment does.
func (f *treasuryFixture) rewalk(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE wallet_meta SET history_sync_status = 'pending', history_sync_completed_at = NULL
		 WHERE id = ?`, f.metaID)
}

// The re-walk ends as failHistoryStatus writes it, for example at Tronscan's 10,000-row ceiling.
func (f *treasuryFixture) failWalk(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE wallet_meta
		   SET history_sync_status = 'failed', history_sync_completed_at = NULL,
		       history_sync_failure_code = 'history_tron_coverage_incomplete',
		       history_sync_failure_message = 'the walk reached the provider ceiling'
		 WHERE id = ?`, f.metaID)
}

// Re-included the way the canonical writer resurrects a reverted transaction: the same event and effect rows.
func (f *treasuryFixture) reinclude(t *testing.T, transactionID uuid.UUID, position int64) {
	t.Helper()
	blockID := f.block(t, position)
	mustExec(t, f.db, `
		UPDATE chain_transactions
		   SET inclusion_block_id = ?, inclusion_position = ?, inclusion_block_hash = ?,
		       state = 'detected', confirmation_calculated_at = clock_timestamp(),
		       processed_position = NULL, scanner_stale = true, scanner_lag = NULL,
		       confirmed_at = NULL, reverted_at = NULL,
		       current_confirmation_count = 0, remaining_confirmation_count = required_confirmation_count,
		       progress_percent = 0, required_position = ? + required_confirmation_count - 1,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, blockID, position, f.blockHash(position), position, transactionID)
	mustExec(t, f.db, `
		UPDATE chain_events
		   SET block_id = ?, block_position = ?, block_hash = ?, status = 'canonical',
		       finality = 'provisional', updated_at = clock_timestamp()
		 WHERE chain_transaction_id = ? AND status = 'orphaned'`,
		blockID, position, f.blockHash(position), transactionID)
}

// Every incident states exactly the treasury movement the ledger posted for its transaction and asset.
func (f *treasuryFixture) requireIncidentsMatchPostings(t *testing.T) {
	t.Helper()
	var mismatches []string
	if err := f.db.Raw(`
		SELECT incident.kind || ' ' || trim_scale(incident.amount)::text || ' posted ' ||
		       COALESCE(trim_scale(posted.amount)::text, 'nothing')
		  FROM treasury_incidents incident
		  LEFT JOIN LATERAL (
		      SELECT sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END) AS amount
		        FROM ledger_postings posting
		        JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		        JOIN chain_events event ON event.id = effect.event_id
		       WHERE event.chain_transaction_id = incident.chain_transaction_id
		         AND effect.chain_asset_id = incident.chain_asset_id
		         AND effect.address = ?
		         AND posting.source_type = 'chain_effect') posted ON true
		 WHERE incident.blockchain_id = ? AND posted.amount IS DISTINCT FROM incident.amount`,
		f.network.treasury, f.blockchainID).Scan(&mismatches).Error; err != nil {
		t.Fatalf("compare incidents with postings: %v", err)
	}
	if len(mismatches) != 0 {
		t.Fatalf("incidents the ledger does not agree with: %q", mismatches)
	}
}

type treasuryFundingStatus struct {
	Counted      bool       `gorm:"column:counted"`
	CountedSince *time.Time `gorm:"column:counted_since"`
	Reason       *string    `gorm:"column:reason"`
}

// What the console reads: whether the asset's treasury funding is counted, since when, or why not.
func (f *treasuryFixture) status(t *testing.T, asset uuid.UUID) treasuryFundingStatus {
	t.Helper()
	var rows []treasuryFundingStatus
	if err := f.db.Raw(`
		SELECT counted, counted_since, reason FROM treasury_funding_status
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, asset).Scan(&rows).Error; err != nil {
		t.Fatalf("read the treasury funding status: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("treasury funding status rows = %d, want one per network and asset", len(rows))
	}
	return rows[0]
}

func (f *treasuryFixture) requireReason(t *testing.T, asset uuid.UUID, want string) {
	t.Helper()
	status := f.status(t, asset)
	if status.Counted || status.CountedSince != nil || status.Reason == nil || *status.Reason != want {
		reason := "NULL"
		if status.Reason != nil {
			reason = *status.Reason
		}
		t.Fatalf("treasury funding status = counted %t since %v because %s, want not counted because %s",
			status.Counted, status.CountedSince, reason, want)
	}
}

// The XRPL payout lane's account_info reading of the treasury, as RecordReserve writes it.
func (f *treasuryFixture) readXRPLTreasury(t *testing.T, drops int64, ledger int64) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO xrpl_account_reserves (
			blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at
		) VALUES (?, ?, ?, 0, 1000000, 200000, ?, clock_timestamp())`,
		f.blockchainID, f.network.treasury, drops, ledger)
}

// Then the custody task's evaluation, as production runs it beside the drain.
func (f *treasuryFixture) drain(t *testing.T) DrainResult {
	t.Helper()
	result, err := Drain(t.Context(), f.processor, f.blockchainID, f.stream, 200)
	if err != nil {
		t.Fatalf("drain the confirmation worker: %v", err)
	}
	if result.Disposition != DrainCaughtUp {
		t.Fatalf("drain = %+v, want caught up", result)
	}
	f.evaluateCustody(t)
	return result
}

func (f *treasuryFixture) evaluateCustody(t *testing.T) {
	t.Helper()
	if err := f.processor.EvaluateCustody(t.Context(), f.blockchainID); err != nil {
		t.Fatalf("evaluate the custody: %v", err)
	}
}

// Postings the branch or any chain-effect arm made for this transaction's effects.
func (f *treasuryFixture) posted(t *testing.T, transactionID uuid.UUID) []string {
	t.Helper()
	var rows []string
	if err := f.db.Raw(`
		SELECT effect.address || ' ' || posting.direction || ' ' || trim_scale(posting.amount)::text
		  FROM ledger_postings posting
		  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND posting.source_type = 'chain_effect'
		 ORDER BY effect.effect_index`, transactionID).Scan(&rows).Error; err != nil {
		t.Fatalf("read the postings: %v", err)
	}
	return rows
}

// The ledger's confirmed balance of asset: every posting, whatever its source.
func (f *treasuryFixture) balance(t *testing.T, asset uuid.UUID) decimal.Decimal {
	t.Helper()
	var balance decimal.Decimal
	if err := f.db.Raw(`
		SELECT COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0)
		  FROM ledger_postings posting WHERE posting.chain_asset_id = ?`, asset).
		Row().Scan(&balance); err != nil {
		t.Fatalf("read the balance: %v", err)
	}
	return balance
}

type treasuryIncident struct {
	TransactionID uuid.UUID       `gorm:"column:chain_transaction_id"`
	WalletID      uuid.UUID       `gorm:"column:wallet_id"`
	AssetID       uuid.UUID       `gorm:"column:chain_asset_id"`
	Amount        decimal.Decimal `gorm:"column:amount"`
	Kind          string          `gorm:"column:kind"`
}

func (f *treasuryFixture) incidents(t *testing.T) []treasuryIncident {
	t.Helper()
	var rows []treasuryIncident
	if err := f.db.Raw(`
		SELECT chain_transaction_id, wallet_id, chain_asset_id, amount, kind
		  FROM treasury_incidents WHERE blockchain_id = ? ORDER BY detected_at, id`, f.blockchainID).
		Scan(&rows).Error; err != nil {
		t.Fatalf("read the incidents: %v", err)
	}
	return rows
}

// The asset's gate: the block it opened at, and whether it has opened.
func (f *treasuryFixture) gate(t *testing.T, asset uuid.UUID) (int64, bool) {
	t.Helper()
	var positions []int64
	if err := f.db.Raw(`
		SELECT opened_position FROM treasury_funding_gates WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.blockchainID, asset).Scan(&positions).Error; err != nil {
		t.Fatalf("read the gate: %v", err)
	}
	if len(positions) == 0 {
		return 0, false
	}
	return positions[0], true
}

// A token of this network, registered at revision; a revision above 1 is created on the way.
func (f *treasuryFixture) token(t *testing.T, key string, revision int64) uuid.UUID {
	t.Helper()
	id := provisioning.DeriveCanonicalAssetID(f.blockchainID, key)
	if revision > 1 {
		mustExec(t, f.db, `
			INSERT INTO asset_allowlist_revisions (
				blockchain_id, revision, manifest, content_hash, created_by, activated_at
			) VALUES (?, ?, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
			          jsonb_build_object('asset_id', ?::text)), ?, 'treasury-funding-test', now())
			ON CONFLICT DO NOTHING`,
			f.blockchainID, revision, f.assetID, id, fmt.Sprintf("sha256:treasury-%s-%d", f.blockchainID, revision))
	}
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, reason_code
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), ?, 'pending_validation', 'test')`,
		id, f.blockchainID, f.coinID, key, key, revision)
	return id
}

// A payout reserving amount of the native asset, through the reservation trigger's own balance check.
func (f *treasuryFixture) reserve(t *testing.T, amount string) error {
	t.Helper()
	withdrawalID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount,
			destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by, external_id
		) VALUES (?, ?, ?, ?::numeric, 'address', ?, 'normal', 'queued',
			clock_timestamp(), 'treasury-funding-test', gen_random_uuid()::text)`,
		withdrawalID, f.blockchainID, f.assetID, amount, f.network.foreign)
	mustExec(t, f.db, `
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'treasury-funding-test',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '5 minutes',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, withdrawalID)
	return f.db.Exec(`
		INSERT INTO withdrawal_reservations (
			id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose,
			amount, withdrawal_fencing_token, reservation_token, reserved_by
		) SELECT ?, ?, account.id, account.blockchain_id, account.chain_asset_id, 'principal',
		         ?::numeric, 1, ?, 'treasury-funding-test'
		    FROM ledger_accounts account WHERE account.chain_asset_id = ?`,
		uuid.New(), withdrawalID, amount, uuid.New(), f.assetID).Error
}

// ProcessNext reports ErrNoTransaction when the idle path found nothing, the catch-up included.
func (f *treasuryFixture) requireIdle(t *testing.T) {
	t.Helper()
	if err := f.processor.ProcessNext(t.Context(), f.blockchainID, f.stream); !errors.Is(err, ErrNoTransaction) {
		t.Fatalf("an idle pass = %v, want ErrNoTransaction", err)
	}
	f.evaluateCustody(t)
}
