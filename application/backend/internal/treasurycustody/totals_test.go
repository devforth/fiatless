package treasurycustody

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// The sums the readers made before migration 138, over the whole history: what each kept total must agree with.
const (
	historyPostings = `
		WITH RECURSIVE roots AS (
		    SELECT root.id, event.block_position AS position
		      FROM chain_effects AS effect
		      CROSS JOIN LATERAL (
		            SELECT root.id, root.blockchain_id, root.chain_asset_id, root.source_type, root.reverses_posting_id
		              FROM project_asset_postings AS root WHERE root.chain_effect_id = effect.id
		            OFFSET 0) AS root
		      LEFT JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		     WHERE effect.chain_asset_id = @asset AND effect.address = @treasury
		       AND root.blockchain_id = @network AND root.chain_asset_id = @asset AND root.reverses_posting_id IS NULL
		       AND root.source_type = 'chain_effect'
		       AND NOT EXISTS (SELECT 1 FROM deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
		    UNION ALL
		    SELECT root.id,
		           CASE root.source_type
		               WHEN 'withdrawal_settlement' THEN landed.inclusion_position
		               WHEN 'operator_adjustment' THEN count.position
		           END
		      FROM project_asset_postings AS root
		      LEFT JOIN withdrawals AS withdrawal ON withdrawal.id = root.withdrawal_id
		      LEFT JOIN chain_transactions AS landed
		        ON landed.id = withdrawal.chain_transaction_id AND landed.blockchain_id = withdrawal.blockchain_id
		      LEFT JOIN treasury_counts AS count ON count.posting_id = root.id
		     WHERE root.blockchain_id = @network AND root.chain_asset_id = @asset AND root.reverses_posting_id IS NULL
		       AND root.source_type <> 'chain_effect'
		       AND NOT EXISTS (SELECT 1 FROM deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
		), chain AS (
		    SELECT roots.position, posting.id, posting.direction, posting.amount
		      FROM roots JOIN project_asset_postings AS posting ON posting.id = roots.id
		    UNION ALL
		    SELECT chain.position, reversal.id, reversal.direction, reversal.amount
		      FROM chain
		      JOIN project_asset_postings AS reversal ON reversal.reverses_posting_id = chain.id
		)
		SELECT trim_scale(COALESCE(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)
		                               FILTER (WHERE COALESCE(position, -1) <= @position), 0))::text AS counted,
		       trim_scale(LEAST(0, COALESCE(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)
		                                    FILTER (WHERE position > @position), 0)))::text AS taken
		  FROM chain`
	historyConfirmed = `
		SELECT trim_scale(COALESCE(sum(effect.amount), 0))::text
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		 WHERE effect.blockchain_id = @network AND effect.chain_asset_id = @asset AND effect.address = @address
		   AND effect.kind IN ('balance_delta', 'fee')
		   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		   AND event.block_position <= @position`
	historyDeposits = `
		SELECT trim_scale(COALESCE((
		           SELECT sum(effect.amount)
		             FROM wallets AS ours
		             JOIN chain_effects AS effect
		               ON effect.chain_asset_id = asset.id
		              AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(ours.address)
		                                        ELSE ours.address END
		             JOIN chain_events AS event
		               ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		            WHERE ours.meta_id = meta.id AND ours."index" <> 0
		              AND effect.kind IN ('balance_delta', 'fee')
		              AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
		              AND event.block_position <= @position), 0)
		        + COALESCE((
		           SELECT sum(gap.delta) FROM deposit_gap_incidents AS gap
		            WHERE gap.blockchain_id = meta.blockchain_id AND gap.chain_asset_id = asset.id
		              AND gap.status = 'credited' AND gap.position <= @position), 0))::text
		  FROM wallet_meta AS meta
		  LEFT JOIN chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
		  JOIN chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id AND asset.id = @asset
		 WHERE meta.blockchain_id = @network`
)

// A network of one asset whose treasury, two deposit addresses and a stranger move in blocks 1 to 40.
type totalsNetwork struct {
	db                 *gorm.DB
	rng                *rand.Rand
	network, native    uuid.UUID
	account, depositID uuid.UUID
	meta               uuid.UUID
	policyID           uuid.UUID
	policyVersion      int64
	mainWallet         string
	ours               []string
	stranger           string
	blocks             map[int64]uuid.UUID
	seq                int
	countAt            int64
	churns             int
	gapCredited        bool
	posted             []uuid.UUID
	spelled            func(string) string
}

func seedTotalsNetwork(t *testing.T, namespace, mainWallet string, ours []string, stranger string, seed uint64) *totalsNetwork {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	n := &totalsNetwork{
		db: db, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		network: uuid.New(), account: uuid.New(), mainWallet: mainWallet, ours: ours, stranger: stranger,
		blocks:  map[int64]uuid.UUID{},
		spelled: func(address string) string { return address },
	}
	if namespace == "eip155" {
		n.spelled = strings.ToLower
	}
	n.native = provisioning.DeriveCanonicalAssetID(n.network, "native")
	coinID, chainID, suffix := uuid.New(), uuid.New(), n.network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Totals Coin', 'TOT')`,
		coinID, "tot-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Totals Chain', 'TOT', ?, true)`, chainID, namespace+"-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Totals test', 'TOT', 'testnet')`,
		n.network, chainID)
	reference := map[string]string{"eip155": "11155111", "tron": "0xcd8690dc", "xrpl": "1",
		"solana": "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"}[namespace]
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: n.network, Namespace: namespace, Reference: reference, NativeDecimals: 6,
		RequiredConfirmations: 1, ProvisioningReason: "custody totals test", VerificationSource: "test",
	}}, "custody-totals-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	if err := db.Raw(`
		SELECT head.policy_id, head.policy_version FROM confirmation_policy_heads AS head WHERE head.blockchain_id = ?`,
		n.network).Row().Scan(&n.policyID, &n.policyVersion); err != nil {
		t.Fatalf("load the policy: %v", err)
	}
	metaID := uuid.New()
	n.meta = metaID
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, mainWallet, n.network)
	for index, address := range append([]string{mainWallet}, ours...) {
		testutil.MustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, uuid.New(), address, metaID, index, fmt.Sprintf("m/0/%d", index))
	}
	n.depositID = uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, requested_address_type,
		    actual_address_type, address, status, next_attempt_at, completed_at, requested_by)
		SELECT ?, ?, id, 'totals-customer', 'default', 'default', address, 'active', NULL, now(), 'custody-totals-test'
		  FROM wallets WHERE meta_id = ? AND "index" = 1`, n.depositID, n.network, metaID)
	testutil.MustExec(t, db, `INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
		n.account, n.network, n.native)
	for position := int64(1); position <= 40; position++ {
		n.blocks[position] = uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'confirmed')`,
			n.blocks[position], n.network, position, n.hash(position), n.hash(position-1))
	}
	// Postings here are the ledger's shapes without the lanes that make them: the reference check is the lanes'.
	testutil.MustExec(t, db, `ALTER TABLE project_asset_postings DISABLE TRIGGER project_asset_postings_reference_guard`)
	return n
}

func (n *totalsNetwork) hash(position int64) string {
	return fmt.Sprintf("%064x", position+0x70a1)
}

func (n *totalsNetwork) audit(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'system', 'custody-totals-test', 'ledger.adjustment', 'project_asset_account', ?, clock_timestamp())`,
		id, n.account.String())
	return id
}

func (n *totalsNetwork) amount() string {
	return fmt.Sprintf("%d.%06d", n.rng.IntN(5), 1+n.rng.IntN(999_999))
}

func (n *totalsNetwork) pick(values ...string) string { return values[n.rng.IntN(len(values))] }

// A transaction in the block at position, or in none, with one event and up to three effects in one statement.
func (n *totalsNetwork) movement(t *testing.T, db *gorm.DB) {
	t.Helper()
	n.seq++
	position := int64(1 + n.rng.IntN(40))
	txID, eventID := uuid.New(), uuid.New()
	txHash := fmt.Sprintf("%064x", 0xfeed0000+n.seq)
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, 'count', 1, 1, 0, 100, ?, now(), now(), false)`,
		txID, n.network, txHash, n.blocks[position], position, n.hash(position), n.policyID, n.policyVersion, position)
	var at any = position
	if n.rng.IntN(8) == 0 {
		at = nil
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind, source,
			status, finality, allowlist_revision, event_time)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'transfer', 'indexer', ?, ?, 1, now())`,
		eventID, n.network, at, n.hash(position), txID, "totals:"+txHash, txHash,
		n.pick("canonical", "canonical", "observed", "orphaned"), n.pick("confirmed", "finalized", "provisional"))
	var values []string
	var args []any
	for index := range 1 + n.rng.IntN(3) {
		address := n.spelled(n.pick(append([]string{n.mainWallet, n.stranger}, n.ours...)...))
		sign := n.pick("", "-")
		id := uuid.New()
		values = append(values, "(?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?)")
		args = append(args, id, n.network, eventID, fmt.Sprintf("totals:%d", index), index, n.native, address,
			sign+n.amount(), "raw", n.pick("balance_delta", "balance_delta", "fee", "utxo_created"))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		VALUES `+strings.Join(values, ", "), args...)
}

// Confirms, orphans or re-anchors events: one, several in one statement, or a whole reorged range.
func (n *totalsNetwork) moveEvents(t *testing.T, db *gorm.DB) {
	t.Helper()
	switch n.rng.IntN(4) {
	case 0:
		testutil.MustExec(t, db, `
			UPDATE chain_events SET status = 'canonical', finality = ?, updated_at = now()
			 WHERE id IN (SELECT id FROM chain_events WHERE blockchain_id = ? ORDER BY random() LIMIT 3)`,
			n.pick("confirmed", "finalized"), n.network)
	case 1:
		testutil.MustExec(t, db, `
			UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = now()
			 WHERE blockchain_id = ? AND block_position >= ?`, n.network, 30+n.rng.IntN(11))
	case 2:
		testutil.MustExec(t, db, `
			UPDATE chain_events SET block_position = ?, status = 'canonical', finality = 'confirmed', updated_at = now()
			 WHERE id = (SELECT id FROM chain_events WHERE blockchain_id = ? ORDER BY random() LIMIT 1)`,
			1+n.rng.IntN(40), n.network)
	default:
		testutil.MustExec(t, db, `
			UPDATE chain_events SET block_position = NULL, updated_at = now()
			 WHERE id = (SELECT id FROM chain_events WHERE blockchain_id = ? ORDER BY random() LIMIT 1)`, n.network)
	}
}

// Moves events in time, earlier or later: a movement's latest time follows its events either way.
func (n *totalsNetwork) retimeEvents(t *testing.T, db *gorm.DB) {
	t.Helper()
	testutil.MustExec(t, db, `
		UPDATE chain_events SET event_time = event_time + make_interval(mins => ?), updated_at = now()
		 WHERE id IN (SELECT id FROM chain_events WHERE blockchain_id = ? ORDER BY random() LIMIT 2)`,
		n.rng.IntN(121)-60, n.network)
}

// A wallet of ours comes at the stranger's address, whose history it then holds from the history before, moves away and
// back, and goes; then comes again, now over that history.
func (n *totalsNetwork) churnWallet(t *testing.T, db *gorm.DB) {
	t.Helper()
	n.churns++
	switch n.churns % 4 {
	case 1:
		testutil.MustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, 1000, 'm/0/1000', now(), now())`, uuid.New(), n.stranger, n.meta)
	case 2, 3:
		testutil.MustExec(t, db, `
			UPDATE wallets SET address = CASE WHEN address = ? THEN ? ELSE ? END WHERE meta_id = ? AND "index" = 1000`,
			n.stranger, n.stranger[:len(n.stranger)-1]+"9", n.stranger, n.meta)
	default:
		testutil.MustExec(t, db, `DELETE FROM wallets WHERE meta_id = ? AND "index" = 1000`, n.meta)
	}
}

// Posts an unposted effect as the ledger would: its sign is its direction.
func (n *totalsNetwork) postEffect(t *testing.T, db *gorm.DB) {
	t.Helper()
	id := uuid.New()
	result := db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, chain_effect_id, created_by, effective_at)
		SELECT ?, ?, effect.blockchain_id, effect.chain_asset_id, CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END,
		       abs(effect.amount), abs(effect.amount)::text, 'chain_effect', 'chain_effect', effect.id, 'custody-totals-test',
		       now()
		  FROM chain_effects AS effect
		 WHERE effect.id = (SELECT effect.id FROM chain_effects AS effect
		                     WHERE effect.blockchain_id = ?
		                       AND NOT EXISTS (SELECT 1 FROM project_asset_postings AS p WHERE p.chain_effect_id = effect.id)
		                     ORDER BY random() LIMIT 1)`,
		id, n.account, n.network)
	if result.Error != nil {
		t.Fatalf("post an effect: %v", result.Error)
	}
	if result.RowsAffected == 1 {
		n.posted = append(n.posted, id)
	}
}

// A payout settled from a transaction in a random block, or in none.
func (n *totalsNetwork) settle(t *testing.T, db *gorm.DB) {
	t.Helper()
	n.seq++
	withdrawal, landed := uuid.New(), uuid.New()
	position := int64(1 + n.rng.IntN(40))
	inclusion, block, hash, state := any(position), any(n.blocks[position]), any(n.hash(position)), "confirmed"
	confirmed, reverted := "now()", "NULL"
	if n.rng.IntN(5) == 0 {
		inclusion, block, hash, state, confirmed, reverted = nil, nil, nil, "reverted", "NULL", "now()"
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			reverted_at, confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, ?, true, ?, ?, 'count', 1, ?, ?, ?, ?, `+confirmed+`, `+reverted+`, now(), false)`,
		landed, n.network, fmt.Sprintf("%064x", 0xbeef0000+n.seq), block, inclusion, hash, state,
		n.policyID, n.policyVersion, map[string]int{"confirmed": 1}[state], 1-map[string]int{"confirmed": 1}[state],
		100*map[string]int{"confirmed": 1}[state], inclusion)
	amount := n.amount()
	// Confirmed as written, with no lane's events: the payout check after the test reads only what a lane wrote.
	testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, chain_transaction_id, tx_hash, broadcast_at,
				completed_at, requested_by, external_id)
			VALUES (?, ?, ?, 1, ?::numeric, ?, 'address', 'TTotalsPayoutDestination0000000001', 'normal',
			        'confirmed', NULL, ?, ?, now(), now(), 'custody-totals-test', gen_random_uuid()::text)`,
			withdrawal, n.network, n.native, amount, amount, landed, fmt.Sprintf("%064x", 0xbeef0000+n.seq))
	})
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, withdrawal_id, created_by, effective_at)
		VALUES (?, ?, ?, ?, 'debit', ?::numeric, ?, 'principal', 'withdrawal_settlement', ?, 'custody-totals-test', now())`,
		id, n.account, n.network, n.native, amount, amount, withdrawal)
	n.posted = append(n.posted, id)
}

// An adjustment, pinned by a Count at the next position or by none.
func (n *totalsNetwork) adjust(t *testing.T, db *gorm.DB) {
	t.Helper()
	id, audit, amount := uuid.New(), n.audit(t, db), n.amount()
	direction := "credit"
	counted := n.countAt < 40 && n.rng.IntN(2) == 0
	if !counted && n.rng.IntN(2) == 0 {
		direction = "debit"
	}
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at)
		VALUES (?, ?, ?, ?, ?, ?::numeric, ?, 'adjustment', 'operator_adjustment', ?, 'custody-totals-test', now())`,
		id, n.account, n.network, n.native, direction, amount, amount, audit)
	if counted {
		n.countAt += int64(1 + n.rng.IntN(5))
		n.countAt = min(n.countAt, 40)
		testutil.MustExec(t, db, `
			INSERT INTO treasury_counts (
				blockchain_id, chain_asset_id, position, treasury_custody, counted, gap, posting_id, audit_event_id,
				console_audit_event_id, reason, created_by)
			VALUES (?, ?, ?, ?::numeric + 1, 1, ?::numeric, ?, ?, ?, 'totals test', 'custody-totals-test')`,
			n.network, n.native, n.countAt, amount, amount, id, audit, n.audit(t, db))
	}
	n.posted = append(n.posted, id)
}

// Reverses a chain's newest posting.
func (n *totalsNetwork) reverse(t *testing.T, db *gorm.DB) {
	t.Helper()
	if len(n.posted) == 0 {
		return
	}
	var leaf struct {
		ID        uuid.UUID `gorm:"column:id"`
		Direction string    `gorm:"column:direction"`
		Amount    string    `gorm:"column:amount"`
	}
	root := n.posted[n.rng.IntN(len(n.posted))]
	if err := db.Raw(`
		WITH RECURSIVE chain AS (
		    SELECT id, direction, amount::text AS amount, 0 AS depth FROM project_asset_postings WHERE id = ?
		    UNION ALL
		    SELECT reversal.id, reversal.direction, reversal.amount::text, chain.depth + 1
		      FROM chain JOIN project_asset_postings AS reversal ON reversal.reverses_posting_id = chain.id)
		SELECT id, direction, amount FROM chain ORDER BY depth DESC LIMIT 1`, root).Scan(&leaf).Error; err != nil {
		t.Fatal(err)
	}
	direction := map[string]string{"credit": "debit", "debit": "credit"}[leaf.Direction]
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, reverses_posting_id, audit_event_id, created_by, effective_at)
		VALUES (?, ?, ?, ?, ?, ?::numeric, ?, 'reversal', 'reversal', ?, ?, 'custody-totals-test', now())`,
		uuid.New(), n.account, n.network, n.native, direction, leaf.Amount, leaf.Amount, leaf.ID, n.audit(t, db))
}

// Credits a deposit gap once: its adjustment leaves the treasury's count.
func (n *totalsNetwork) creditGap(t *testing.T, db *gorm.DB) {
	t.Helper()
	if n.gapCredited {
		return
	}
	n.gapCredited = true
	gap, posting, audit, delta := uuid.New(), uuid.New(), n.audit(t, db), n.amount()
	testutil.MustExec(t, db, `
		INSERT INTO deposit_gap_incidents (
			id, blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance, delta)
		VALUES (?, ?, ?, ?, 'deposit_gap', ?, ?::numeric, 0, ?::numeric)`,
		gap, n.network, n.depositID, n.native, 1+n.rng.IntN(40), delta, delta)
	if err := db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `
			INSERT INTO project_asset_postings (
				id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
				source_type, audit_event_id, created_by, effective_at)
			VALUES (?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment', 'operator_adjustment', ?, 'custody-totals-test',
			        now())`, posting, n.account, n.network, n.native, delta, delta, audit)
		return tx.Exec(`
			UPDATE deposit_gap_incidents
			   SET status = 'credited', closed_at = clock_timestamp(), posting_id = ?, audit_event_id = ?,
			       console_audit_event_id = ?, credited_by = 'custody-totals-test', credit_reason = 'totals test'
			 WHERE id = ?`, posting, audit, n.audit(t, tx), gap).Error
	}); err != nil {
		t.Fatalf("credit the gap: %v", err)
	}
	n.posted = append(n.posted, posting)
}

// An effect a writer moved to another address, or one deleted before anything posted it.
func (n *totalsNetwork) rewriteEffect(t *testing.T, db *gorm.DB) {
	t.Helper()
	if n.rng.IntN(2) == 0 {
		testutil.MustExec(t, db, `
			UPDATE chain_effects SET address = ?, amount = amount * 2
			 WHERE id = (SELECT id FROM chain_effects WHERE blockchain_id = ? ORDER BY random() LIMIT 1)`,
			n.spelled(n.pick(n.ours...)), n.network)
		return
	}
	testutil.MustExec(t, db, `
		DELETE FROM chain_effects
		 WHERE id = (SELECT effect.id FROM chain_effects AS effect
		              WHERE effect.blockchain_id = ?
		                AND NOT EXISTS (SELECT 1 FROM project_asset_postings AS p WHERE p.chain_effect_id = effect.id)
		              ORDER BY random() LIMIT 1)`, n.network)
}

// Moves the treasury to a deposit address of ours and back: its effects' postings change sides.
func (n *totalsNetwork) moveTreasury(t *testing.T, db *gorm.DB) {
	t.Helper()
	testutil.MustExec(t, db, `
		UPDATE wallet_meta SET main_wallet = CASE WHEN main_wallet = ? THEN ? ELSE ? END WHERE blockchain_id = ?`,
		n.mainWallet, n.ours[0], n.mainWallet, n.network)
}

func (n *totalsNetwork) treasury(t *testing.T) string {
	t.Helper()
	target, err := loadTarget(n.db, n.network, n.native)
	if err != nil {
		t.Fatal(err)
	}
	return target.Treasury
}

func (n *totalsNetwork) scalar(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
	return value
}

// Every reader agrees with the history it no longer reads at positions positions apart, and no total drifted.
func (n *totalsNetwork) requireAgreement(t *testing.T, step string, positions int64) {
	t.Helper()
	for _, check := range []string{"-- Addresses whose kept custody", "-- Treasuries whose kept count",
		"-- Movements whose kept row", "-- Payout landings the kept list", "-- Consolidation landings the kept list"} {
		var drifted []map[string]any
		if err := n.db.Raw(runbookSQL(t, check)).Scan(&drifted).Error; err != nil {
			t.Fatalf("%s: the runbook's check: %v", step, err)
		}
		if len(drifted) != 0 {
			t.Fatalf("%s: the runbook's check %q lists %v", step, check, drifted)
		}
	}
	treasury := n.treasury(t)
	addresses := append([]string{treasury, n.spelled(n.stranger)}, n.ours...)
	for position := int64(n.rng.IntN(int(positions))); position <= 41; position += positions {
		args := map[string]any{"network": n.network, "asset": n.native, "treasury": treasury, "position": position}
		var history struct {
			Counted string `gorm:"column:counted"`
			Taken   string `gorm:"column:taken"`
		}
		if err := n.db.Raw(historyPostings, args).Scan(&history).Error; err != nil {
			t.Fatal(err)
		}
		counted, err := treasuryCounted(n.db, treasury, n.network, n.native, position)
		if err != nil {
			t.Fatal(err)
		}
		taken := n.scalar(t, n.db, `
			SELECT trim_scale(LEAST(0, COALESCE((SELECT sum(above.amount) FROM (`+
			treasuryPostingsAbove("@network", "@asset", "@treasury", "@position")+`) AS above), 0)))::text`, args)
		if counted.String() != history.Counted || taken != history.Taken {
			t.Fatalf("%s: at %d the treasury counts %s and was taken %s above, the history says %s and %s",
				step, position, counted, taken, history.Counted, history.Taken)
		}
		for _, address := range addresses {
			address = n.spelled(address)
			want := n.scalar(t, n.db, historyConfirmed, map[string]any{
				"network": n.network, "asset": n.native, "address": address, "position": position})
			got := n.scalar(t, n.db, `
				SELECT trim_scale(COALESCE((SELECT confirmed FROM chain_address_balances
				                             WHERE blockchain_id = @network AND chain_asset_id = @asset AND address = @address), 0)
				       - COALESCE((`+confirmedAbove("@network", "@asset", "@address", "@position")+`), 0))::text`,
				map[string]any{"network": n.network, "asset": n.native, "address": address, "position": position})
			if got != want {
				t.Fatalf("%s: at %d %s holds %s, the history says %s", step, position, address, got, want)
			}
		}
		want := n.scalar(t, n.db, historyDeposits, args)
		testutil.MustExec(t, n.db, `DELETE FROM treasury_custody WHERE blockchain_id = ?`, n.network)
		if err := Record(context.Background(), n.db, Reading{
			BlockchainID: n.network, ChainAssetID: n.native, Position: position, Source: SourceNode, TreasuryBalance: "1",
		}); err != nil {
			t.Fatal(err)
		}
		var rows []overviewRow
		if err := n.db.Raw(overviewSQL).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			if row.NetworkID == n.network && row.AssetID == n.native && trimmed(row.Deposits) != want {
				t.Fatalf("%s: at %d the page's deposits are %s, the history says %s", step, position, row.Deposits, want)
			}
		}
	}
}

// The runbook's SQL block that starts at marker, through the end of its fence.
func runbookSQL(t *testing.T, marker string) string {
	t.Helper()
	runbook, err := os.ReadFile("../../../../docs/runbooks/lane-backlog-alerts.md")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(runbook), marker)
	block, _, found := strings.Cut(string(runbook)[max(start, 0):], "```")
	if start < 0 || !found {
		t.Fatalf("the runbook has no SQL block starting %q", marker)
	}
	return block
}

// Every writer of effects, events and postings, in random order on two families' spellings, as the runtime writes
// them: after each, every kept total is its history's sum, and each reader at each position (a custody reading's
// balance, the treasury page's deposits and what the ledger took above its reading, the evaluation's count) agrees
// with the history sum it replaced, through reorgs, re-anchors, reversals, a credited gap and a moved treasury.
func TestEveryCustodyReaderAgreesWithTheHistoryAfterEveryWriter(t *testing.T) {
	for _, family := range []struct {
		namespace, main, stranger string
		ours                      []string
	}{
		{"tron", "TTotalsTreasury000000000000000001", "TTotalsStranger000000000000000001",
			[]string{"TTotalsDeposit0000000000000000001", "TTotalsDeposit0000000000000000002"}},
		{"eip155", "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", "0x00000000000000000000000000000000000Ab0de",
			[]string{"0x2D23690a2960674D90E421DC123ed6FF022d5102", "0x8Ba1f109551bD432803012645Ac136ddd64DBA72"}},
	} {
		t.Run(family.namespace, func(t *testing.T) {
			n := seedTotalsNetwork(t, family.namespace, family.main, family.ours, family.stranger, 28)
			writers := []struct {
				name  string
				write func(*testing.T, *gorm.DB)
			}{
				{"a movement", n.movement}, {"a movement", n.movement}, {"a movement", n.movement},
				{"events moving", n.moveEvents}, {"events moving", n.moveEvents},
				{"an effect posted", n.postEffect}, {"an effect posted", n.postEffect},
				{"a payout settled", n.settle}, {"an adjustment", n.adjust}, {"a reversal", n.reverse},
				{"a gap credited", n.creditGap}, {"an effect rewritten", n.rewriteEffect},
				{"the treasury moved", n.moveTreasury},
				{"events retimed", n.retimeEvents}, {"a wallet came, moved or went", n.churnWallet},
				{"a wallet came, moved or went", n.churnWallet},
			}
			testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				for step := range 70 {
					writer := writers[n.rng.IntN(len(writers))]
					writer.write(t, runtime)
					// Two random positions a step, and every position every fifteenth.
					apart := int64(21)
					if step%15 == 14 {
						apart = 1
					}
					n.requireAgreement(t, fmt.Sprintf("step %d, %s", step, writer.name), apart)
				}
			})
		})
	}
}
