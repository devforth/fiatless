package confirmationworker

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// defaultProjectID is the project migration 6 seeds.
var defaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// tronReorgFixture is a settled native Tron withdrawal: the smallest complete
// non-EVM outbound history a reorg can be projected onto.
type tronReorgFixture struct {
	db            *gorm.DB
	store         *tronoutbound.Store
	signer        *tronReorgSigner
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	withdrawalID  uuid.UUID
	accountID     uuid.UUID
	transactionID uuid.UUID
	txHash        string
}

// tronReorgSigner is a real secp256k1 key: the Tron builder verifies that the
// signature recovers to the expected sender, so a stub never reaches signing.
type tronReorgSigner struct {
	key     *ecdsa.PrivateKey
	address string
}

func (s *tronReorgSigner) Address() string { return s.address }

func (s *tronReorgSigner) Sign(digest []byte) ([]byte, error) {
	return crypto.Sign(digest, s.key)
}

// TestOutboundReorgOpensACaseOnANonEVMWithdrawal is the regression for a lane
// that was EVM-only by accident of a WHERE clause.
//
// The candidate query carried `intent.protocol = 'evm'`, so when a CONFIRMED
// withdrawal was orphaned on Tron nothing opened a case: the settlement debits
// stayed on the project's ledger for a payment that was no longer on the chain,
// the accounts that funded it stayed spendable, and no operator was told. The
// money was gone from the books and present on the network.
//
// The postings are asserted, not just the case row. A case with no reversal is
// the same silent loss wearing a row.
func TestOutboundReorgOpensACaseOnANonEVMWithdrawal(t *testing.T) {
	fixture := seedSettledTronWithdrawal(t)

	reverseTronOutbound(t, fixture, "tron-reorg-projector")

	var caseRow struct {
		ID                     uuid.UUID  `gorm:"column:id"`
		Status                 string     `gorm:"column:status"`
		TxHash                 string     `gorm:"column:tx_hash"`
		FormerWithdrawalStatus string     `gorm:"column:former_withdrawal_status"`
		FormerTransactionState string     `gorm:"column:former_transaction_state"`
		Generation             int64      `gorm:"column:generation"`
		NonceAllocationID      *uuid.UUID `gorm:"column:evm_nonce_allocation_id"`
	}
	if err := fixture.db.Raw(`
		SELECT id, status, tx_hash, former_withdrawal_status,
		       former_transaction_state, generation, evm_nonce_allocation_id
		  FROM outbound_canonical_reorg_cases
		 WHERE withdrawal_id = ?
	`, fixture.withdrawalID).Scan(&caseRow).Error; err != nil {
		t.Fatalf("read the reorg case: %v", err)
	}
	if caseRow.ID == uuid.Nil {
		t.Fatal("an orphaned confirmed Tron withdrawal opened no reorg case")
	}
	if caseRow.Status != "open" || caseRow.Generation != 1 ||
		caseRow.TxHash != fixture.txHash ||
		caseRow.FormerWithdrawalStatus != "confirmed" ||
		caseRow.FormerTransactionState != "confirmed" {
		t.Fatalf("reorg case = %+v", caseRow)
	}
	// A Tron intent owns no EVM nonce allocation, and the case must say so with
	// a NULL rather than with a zero UUID that references nothing.
	if caseRow.NonceAllocationID != nil {
		t.Fatalf("Tron reorg case carries nonce allocation %v, want NULL", *caseRow.NonceAllocationID)
	}

	// Both settlement debits are reversed, once each, by a credit of the exact
	// same amount on the exact same account.
	type reversalPair struct {
		Role              string          `gorm:"column:role"`
		DebitAmount       decimal.Decimal `gorm:"column:debit_amount"`
		CreditAmount      decimal.Decimal `gorm:"column:credit_amount"`
		CreditDirection   string          `gorm:"column:credit_direction"`
		CreditSource      string          `gorm:"column:credit_source"`
		SameAccount       bool            `gorm:"column:same_account"`
		LinkedToThisCase  bool            `gorm:"column:linked_to_this_case"`
		ReversalsOfDebit  int64           `gorm:"column:reversals_of_debit"`
		CreditIsReversal  bool            `gorm:"column:credit_is_reversal"`
		CreditAuditEvents int64           `gorm:"column:credit_audit_events"`
	}
	var pairs []reversalPair
	if err := fixture.db.Raw(`
		SELECT debit.role,
		       debit.amount AS debit_amount,
		       credit.amount AS credit_amount,
		       credit.direction AS credit_direction,
		       credit.source_type AS credit_source,
		       credit.project_asset_account_id = debit.project_asset_account_id
		           AS same_account,
		       EXISTS (
		           SELECT 1 FROM outbound_canonical_reorg_posting_links link
		            WHERE link.case_id = ? AND link.posting_id = credit.id
		              AND link.role = 'orphan_reversal'
		       ) AS linked_to_this_case,
		       (SELECT count(*) FROM project_asset_postings child
		         WHERE child.reverses_posting_id = debit.id) AS reversals_of_debit,
		       credit.role = 'reversal' AS credit_is_reversal,
		       (SELECT count(*) FROM audit_events audit
		         WHERE audit.id = credit.audit_event_id) AS credit_audit_events
		  FROM project_asset_postings debit
		  JOIN project_asset_postings credit
		    ON credit.reverses_posting_id = debit.id
		 WHERE debit.withdrawal_id = ?
		   AND debit.source_type = 'withdrawal_settlement'
		 ORDER BY debit.role
	`, caseRow.ID, fixture.withdrawalID).Scan(&pairs).Error; err != nil {
		t.Fatalf("read the reversal pairs: %v", err)
	}
	if len(pairs) != 2 {
		t.Fatalf("reversed settlement postings = %d, want the principal and the network fee", len(pairs))
	}
	for _, pair := range pairs {
		if !pair.CreditAmount.Equal(pair.DebitAmount) || pair.CreditDirection != "credit" ||
			pair.CreditSource != "reversal" || !pair.CreditIsReversal ||
			!pair.SameAccount || !pair.LinkedToThisCase ||
			pair.ReversalsOfDebit != 1 || pair.CreditAuditEvents != 1 {
			t.Fatalf("%s reversal = %+v", pair.Role, pair)
		}
	}
	// The two amounts must differ, or a reversal credited to the wrong role
	// would still balance and this assertion would not notice.
	if pairs[0].DebitAmount.Equal(pairs[1].DebitAmount) {
		t.Fatalf("the fixture's principal and fee are both %s, so a swapped "+
			"reversal would pass", pairs[0].DebitAmount)
	}

	// And the balance that funded the payment is fenced, not merely annotated.
	var account struct {
		Status     string  `gorm:"column:status"`
		ReasonCode *string `gorm:"column:status_reason_code"`
		Fences     int64   `gorm:"column:fences"`
	}
	if err := fixture.db.Raw(`
		SELECT account.status, account.status_reason_code,
		       (SELECT count(*) FROM outbound_canonical_reorg_account_fences fence
		         WHERE fence.case_id = ?
		           AND fence.project_asset_account_id = account.id) AS fences
		  FROM project_asset_accounts account
		 WHERE account.id = ?
	`, caseRow.ID, fixture.accountID).Scan(&account).Error; err != nil {
		t.Fatalf("read the fenced account: %v", err)
	}
	if account.Status != "frozen" || account.ReasonCode == nil ||
		*account.ReasonCode != outboundCanonicalReorgAccountReason ||
		account.Fences != 2 {
		t.Fatalf("funding account = %+v, want frozen by this lane with a principal "+
			"and a network-fee fence", account)
	}

	var events int64
	if err := fixture.db.Raw(`
		SELECT count(*) FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'withdrawal.reorg_detected'
	`, fixture.withdrawalID.String()).Scan(&events).Error; err != nil {
		t.Fatalf("read the outbox: %v", err)
	}
	if events != 1 {
		t.Fatalf("reorg_detected events = %d, want exactly one", events)
	}
}

// reverseTronOutbound reverts the settled transaction and projects the reorg in
// the scanner's own transaction, which is where ReverseReorgTx really runs.
func reverseTronOutbound(t *testing.T, fixture tronReorgFixture, workerID string) {
	t.Helper()
	processor, err := NewProcessor(fixture.db, workerID)
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time
	if err := fixture.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&now); err != nil {
		t.Fatalf("read the database clock: %v", err)
	}
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		result := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL,
			       inclusion_position = NULL, inclusion_block_hash = NULL,
			       current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count,
			       progress_percent = 0, required_position = NULL,
			       processed_position = NULL, confirmation_calculated_at = ?,
			       scanner_stale = true, scanner_lag = NULL, reverted_at = ?,
			       updated_at = ?
			 WHERE id = ? AND state <> 'reverted'
		`, now, now, now, fixture.transactionID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("revert the transaction: rows=%d", result.RowsAffected)
		}
		if err := processor.ReverseReorgTx(t.Context(), tx, fixture.transactionID, now); err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE chain_events
			   SET status = 'orphaned', finality = 'provisional', updated_at = ?
			 WHERE chain_transaction_id = ?
		`, now, fixture.transactionID).Error
	}); err != nil {
		t.Fatalf("project the Tron outbound reorg: %v", err)
	}
}

// seedSettledTronWithdrawal drives the real Tron lane end to end — claim, sign,
// broadcast, observe, settle — so the ledger state a reorg is projected onto is
// the one the lane actually writes rather than one this test invented.
func seedSettledTronWithdrawal(t *testing.T) tronReorgFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tronaddress.NewTronAddressFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	signer := &tronReorgSigner{key: key, address: parsed.String()}

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	const decimals = 6
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	accountID, withdrawalID := uuid.New(), uuid.New()

	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Tron reorg test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0xcd8690dc",
		NativeDecimals: decimals, RequiredConfirmations: 20,
		ProvisioningReason: "tron outbound reorg test", VerificationSource: "test",
	}}, "tron-reorg-test"); err != nil {
		t.Fatalf("provision the canonical Tron configuration: %v", err)
	}

	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron-local', 'bip44', 195, ?, ?, now(),
			'tron-reorg-test', 'test binding', now())`,
		blockchainID, signer.Address(), "m/44'/195'/0'/0/0")

	mustExec(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, ?, 'active', '{"tron_reorg_test":true}'::jsonb)`,
		accountID, defaultProjectID, blockchainID, assetID)

	auditID := uuid.New()
	mustExec(t, db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, ?, 'system', 'tron-reorg-test', 'tron.balance.seed',
			'project_asset_account', ?, '{}'::jsonb, now(), now())`,
		auditID, defaultProjectID, accountID.String())
	mustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 100::numeric, '100', 'adjustment',
			'operator_adjustment', ?, 'tron-reorg-test', now(), now())`,
		uuid.New(), accountID, defaultProjectID, blockchainID, assetID, auditID)

	destination, err := tronaddress.NewTronAddressFromBytes(
		append(append([]byte{0x41}, make([]byte, 19)...), 0x22))
	if err != nil {
		t.Fatal(err)
	}
	// 2.5 TRX principal against a 0.42 TRX fee: the two settlement amounts must
	// differ so a reversal posted to the wrong role cannot pass unnoticed.
	mustExec(t, db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?,
			'normal', 'queued', now(), 'tron-reorg-test', now(), now())`,
		withdrawalID, defaultProjectID, blockchainID, assetID, destination.String())

	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, 'tron-block-1', 'tron-block-0', now(),
			'canonical', 'finalized', now(), now())`, blockID, blockchainID)
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 2, ?, 'tron-block-1', 1, 1, 1,
			'tron-block-1', now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID)

	store, err := tronoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	fixture := tronReorgFixture{
		db: db, store: store, signer: signer, blockchainID: blockchainID,
		assetID: assetID, withdrawalID: withdrawalID, accountID: accountID,
	}

	execution, err := store.Claim(
		context.Background(), "tron-worker", []uuid.UUID{blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	prepared, err := store.PrepareSignedTransaction(
		context.Background(), execution.Lease, signer, tronoutbound.SigningRequest{
			Reference:       tronoutbound.ReferenceBlock{Number: 1, ID: reference},
			ExpirationAfter: time.Minute,
			MaximumFeeSun:   big.NewInt(1_100_000),
			ProviderID:      "tron-node",
		})
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}

	fixture.txHash = prepared.TxHash
	fixture.transactionID = observeTronInclusion(t, fixture, prepared.TxHash, 420_000)

	if err := store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	var status string
	if err := db.Raw(`SELECT status FROM withdrawals WHERE id = ?`,
		withdrawalID).Row().Scan(&status); err != nil {
		t.Fatalf("read the settled withdrawal: %v", err)
	}
	if status != "confirmed" {
		t.Fatalf("the fixture withdrawal is %s, want confirmed", status)
	}
	return fixture
}

// observeTronInclusion ingests the confirmed transaction the signed intent
// named, with the fee effect Tron attributes to its payer.
func observeTronInclusion(
	t *testing.T, fixture tronReorgFixture, txHash string, feeSun int64,
) uuid.UUID {
	t.Helper()
	blockHash := "0x" + strings.Repeat("5b", 32)
	blockID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, fixture.blockchainID, blockHash, "0x"+strings.Repeat("5c", 32))

	var policyID uuid.UUID
	var required, version int
	if err := fixture.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, fixture.blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	txID := uuid.New()
	feeDisplay := decimal.NewFromInt(feeSun).Shift(-6).String()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', true, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, fixture.blockchainID, txHash, blockID, blockHash,
		fixture.signer.Address(), feeDisplay, strconv.FormatInt(feeSun, 10),
		policyID, version, required, required)

	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, fixture.blockchainID, blockID, blockHash, txID,
		"tron:"+txHash+":fee", txHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), fixture.blockchainID, eventID,
		"payer:"+fixture.signer.Address(), fixture.assetID,
		fixture.signer.Address(), feeDisplay,
		"-"+strconv.FormatInt(feeSun, 10))
	return txID
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %.60q: %v", query, err)
	}
}
