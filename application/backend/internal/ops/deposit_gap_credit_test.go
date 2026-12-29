package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	gapReason = "found the internal transfer on the explorer"
	gapTxHash = "0x9c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccddeeff001122334455"
)

// An EVM customer address whose chain holds 8 where the ledger counts the 5 decoded at block 4: one open gap of 3,
// read at block 5.
type gapFixture struct {
	db                       *gorm.DB
	network, native, deposit uuid.UUID
	incident                 uuid.UUID
}

func gapBlockHash(position int64) string {
	return "0x" + strings.Repeat("0", 60) + string(rune('a'+position)) + "bcd"
}

func seedDepositGap(t *testing.T) *gapFixture {
	t.Helper()
	return seedGapOver(t, "5")
}

// As seedDepositGap, with decoded confirmed at the address (nothing for "0") and the chain holding 3 more.
func seedGapOver(t *testing.T, decoded string) *gapFixture {
	t.Helper()
	db := testutilDB(t)
	f := &gapFixture{db: db, network: uuid.New(), deposit: uuid.New()}
	f.native = provisioning.DeriveCanonicalAssetID(f.network, "native")
	coinID, chainID, suffix := uuid.New(), uuid.New(), f.network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Gap Coin', 'GAP')`,
		coinID, "gap-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Gap Chain', 'GAP', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Deposit gap test', 'GAP', 'testnet')`,
		f.network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: f.network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "deposit gap test", VerificationSource: "test",
	}}, "deposit-gap-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, f.network, "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA")
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/60h/0h/0/0', now(), now()), (?, ?, ?, 1, 'm/44h/60h/0h/0/1', now(), now())`,
		uuid.New(), "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", metaID,
		f.deposit, "0x2D23690a2960674D90E421DC123ed6FF022d5102", metaID)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by, history_sync_status, history_sync_completed_at
		) VALUES (?, ?, ?, 'customer-gap', 'default', ?, 'active', 'gap test', 'completed', now())`,
		f.deposit, f.network, f.deposit, "0x2D23690a2960674D90E421DC123ed6FF022d5102")
	for position := int64(4); position <= 5; position++ {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
			uuid.New(), f.network, position, gapBlockHash(position), gapBlockHash(position-1))
	}
	if decoded != "0" {
		f.confirmedDeposit(t, 4, decoded)
	}
	var chain string
	if err := db.Raw(`SELECT (?::numeric + 3)::text`, decoded).Row().Scan(&chain); err != nil {
		t.Fatal(err)
	}
	f.incident = f.openGap(t, "deposit_gap", chain, decoded)
	return f
}

// As the reconciliation records one.
func (f *gapFixture) openGap(t *testing.T, kind, chain, counted string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(`
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, block_hash, chain_balance,
				ledger_balance, delta
			) VALUES (?, ?, ?, ?, 5, ?, ?::numeric, ?::numeric, ?::numeric - ?::numeric)
			RETURNING id`, f.network, f.deposit, f.native, kind, gapBlockHash(5), chain, counted, chain, counted).
			Row().Scan(&id); err != nil {
			t.Fatalf("open the %s: %v", kind, err)
		}
	})
	return id
}

type consoleRow struct {
	action, target, delta, reason, txHash, age string
}

// The console's row for the person, as its door writes it before calling.
func (f *gapFixture) consoleAudit(t *testing.T, row consoleRow) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', ?, 'deposit_gap_incident', ?,
		        jsonb_build_object('expected_delta', ?::text, 'reason', ?::text, 'transaction', NULLIF(?::text, '')),
		        clock_timestamp() - ?::interval)`,
		id, row.action, row.target, row.delta, row.reason, row.txHash, row.age)
	return id
}

func (f *gapFixture) request(t *testing.T, incident uuid.UUID, delta, txHash string) CreditDepositGapRequest {
	t.Helper()
	return CreditDepositGapRequest{
		IncidentID: incident, ExpectedDelta: delta, Reason: gapReason, TxHash: txHash, Operator: "operator:console",
		ConsoleAuditEventID: f.consoleAudit(t, consoleRow{
			depositGapConsoleAction, incident.String(), delta, gapReason, txHash, "0 seconds"}),
	}
}

// As the API server runs it.
func (f *gapFixture) credit(t *testing.T, request CreditDepositGapRequest) (DepositGapCredit, bool, error) {
	t.Helper()
	var credit DepositGapCredit
	var credited bool
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		credit, credited, err = CreditDepositGap(context.Background(), runtime, request)
	})
	return credit, credited, err
}

func (f *gapFixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.Raw(query, args...).Row().Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestADepositGapIsCreditedOnceToItsCustomer(t *testing.T) {
	f := seedDepositGap(t)
	credit, credited, err := f.credit(t, f.request(t, f.incident, "3", gapTxHash))
	if err != nil || !credited {
		t.Fatalf("credit = %+v, %v, %v; want the gap credited", credit, credited, err)
	}
	if credit.ID != f.incident || credit.Delta != "3" || credit.CreditedBy != "owner@example.test" ||
		credit.Reason != gapReason || credit.TxHash == nil || *credit.TxHash != gapTxHash || credit.CreditedAt.IsZero() {
		t.Fatalf("credit = %+v, want incident %s's 3 credited by the console's person with the evidence", credit,
			f.incident)
	}
	if got := f.count(t, `
		SELECT count(*) FROM ledger_postings AS posting
		  JOIN audit_events AS audit ON audit.id = posting.audit_event_id
		 WHERE posting.id = ? AND posting.source_type = 'operator_adjustment' AND posting.direction = 'credit'
		   AND posting.amount = 3 AND NOT posting.at_treasury AND posting.chain_asset_id = ? AND audit.action = 'deposit_gap.credit'
		   AND audit.actor_id = 'owner@example.test' AND audit.target_id = ?`,
		credit.PostingID, f.native, f.incident.String()); got != 1 {
		t.Fatal("the credit is not one audited operator adjustment of the gap")
	}
	var payload string
	if err := f.db.Raw(`
		SELECT payload::text FROM outbox_events
		 WHERE event_type = 'wallet.deposit_credited' AND aggregate_type = 'deposit_wallet' AND aggregate_id = ?`,
		f.deposit.String()).Row().Scan(&payload); err != nil {
		t.Fatalf("read the merchant's event: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(payload), &data); err != nil {
		t.Fatal(err)
	}
	// One flat amount, the codes beside the ids.
	if data["credit_id"] != f.incident.String() || data["external_id"] != "customer-gap" ||
		data["tx_hash"] != gapTxHash || data["amount"] != "3" || data["asset_id"] != f.native.String() ||
		data["asset"] == nil || data["network"] == nil || len(data) != 9 {
		t.Fatalf("event data = %s, want the customer's credit of 3 by its credit_id", payload)
	}

	// Idempotent: a second call returns the first credit and writes nothing.
	again, credited, err := f.credit(t, f.request(t, f.incident, "3", ""))
	if err != nil || credited || again.PostingID != credit.PostingID || again.ConsoleAuditEventID != credit.ConsoleAuditEventID {
		t.Fatalf("second credit = %+v, %v, %v; want the first credit back", again, credited, err)
	}
	if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE chain_asset_id = ?`, f.native); got != 1 {
		t.Fatalf("%d postings after a second call, want 1", got)
	}
	if got := f.count(t, `SELECT count(*) FROM outbox_events WHERE event_type = 'wallet.deposit_credited'`); got != 1 {
		t.Fatalf("%d merchant events after a second call, want 1", got)
	}
}

// A payout of the gap's asset, settled and then taken off the chain by a reorg; it returns its transaction.
func (f *gapFixture) payoutOffChain(t *testing.T) uuid.UUID {
	t.Helper()
	names := map[string]any{"network": f.network, "asset": f.native, "payout": uuid.New(), "transaction": uuid.New(),
		"hash": "0x" + strings.Repeat("e1", 32)}
	testutil.MustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), @network, @asset)
		ON CONFLICT (chain_asset_id) DO NOTHING`, names)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
		       required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		       reverted_at, confirmation_calculated_at, scanner_stale)
		SELECT @transaction, @network, @hash, 'reverted', policy_id, 1, 1, 0, 1, 0, now(), now(), false
		  FROM confirmation_policy_heads WHERE blockchain_id = @network`, names)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			       fee_policy, status, next_attempt_at, chain_transaction_id, tx_hash, broadcast_at, completed_at,
			       requested_by, external_id)
			VALUES (@payout, @network, @asset, 1, 'address', '0x00000000000000000000000000000000000000be', 'normal',
			        'confirmed', NULL, @transaction, @hash, now(), now(), 'gap test', 'payout-off-chain')`, names)
	})
	testutil.WithTriggersDisabled(t, f.db, "ledger_postings", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			       source_type, withdrawal_id, created_by, effective_at)
			SELECT gen_random_uuid(), id, @network, @asset, 'debit', 1, 'principal', 'withdrawal_settlement', @payout,
			       'gap test', now()
			  FROM ledger_accounts WHERE chain_asset_id = @asset`, names)
	})
	return names["transaction"].(uuid.UUID)
}

// While a payout of the asset is off the chain the treasury holds its money again, so no gap is credited beside it.
func TestAGapIsCreditedOnlyOnceThePayoutOffChainLands(t *testing.T) {
	f := seedDepositGap(t)
	transaction := f.payoutOffChain(t)
	var refusal *DepositGapRefusal
	if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); credited || !errors.As(err, &refusal) ||
		refusal.Code != DepositGapPayoutOffChain {
		t.Fatalf("credit beside a payout off the chain = %v, %v, want the %s refusal", credited, err, DepositGapPayoutOffChain)
	}
	if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE source_type = 'operator_adjustment'`); got != 0 {
		t.Fatalf("a refused credit wrote %d postings", got)
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions AS transaction
		   SET state = 'confirmed', reverted_at = NULL, confirmed_at = now(), inclusion_block_id = block.id,
		       inclusion_position = block.position, inclusion_block_hash = block.block_hash, required_position = block.position,
		       current_confirmation_count = 1, remaining_confirmation_count = 0, progress_percent = 100,
		       confirmation_calculated_at = now(), updated_at = now()
		  FROM chain_blocks AS block
		 WHERE transaction.id = ? AND block.blockchain_id = transaction.blockchain_id AND block.position = 5`, transaction)
	if _, credited, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil || !credited {
		t.Fatalf("credit once the payout landed again = %v, %v", credited, err)
	}
}

// A credit without a transaction hash says so: tx_hash is null, never absent.
func TestADepositGapCreditNeedsNoTransactionHash(t *testing.T) {
	f := seedDepositGap(t)
	credit, credited, err := f.credit(t, f.request(t, f.incident, "3.000", ""))
	if err != nil || !credited || credit.TxHash != nil {
		t.Fatalf("credit = %+v, %v, %v; want it credited with no hash", credit, credited, err)
	}
	if got := f.count(t, `
		SELECT count(*) FROM outbox_events
		 WHERE event_type = 'wallet.deposit_credited' AND payload -> 'tx_hash' = 'null'::jsonb`); got != 1 {
		t.Fatal("the event names a transaction nobody gave, or leaves tx_hash out")
	}
}

func TestADepositGapCreditRefusesWhatTheOperatorDidNotSee(t *testing.T) {
	refusals := map[string]struct {
		prepare func(t *testing.T, f *gapFixture) CreditDepositGapRequest
		code    string
		invalid bool
	}{
		"the gap grew since": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			return f.request(t, f.incident, "2", "")
		}, DepositGapChanged, false},
		// A history walk recorded the deposit after the comparison: crediting the gap would count it twice.
		"the ledger moved since the gap was read": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			f.confirmedDeposit(t, 5, "3")
			return f.request(t, f.incident, "3", "")
		}, DepositGapChanged, false},
		// Counted once it confirms: crediting the gap now would count it twice.
		"a movement at the gap's block is still confirming": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			f.recordMovement(t, 5, "3", false, f.native)
			return f.request(t, f.incident, "3", "")
		}, DepositGapChanged, false},
		"the wallet's history is walked again": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			testutil.MustExec(t, f.db, `
				UPDATE deposit_wallets SET history_sync_status = 'running', history_sync_completed_at = NULL WHERE id = ?`,
				f.deposit)
			return f.request(t, f.incident, "3", "")
		}, DepositGapChanged, false},
		"the chain and the ledger agree again": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			testutil.MustExec(t, f.db, `
				UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp() WHERE id = ?`,
				f.incident)
			return f.request(t, f.incident, "3", "")
		}, DepositGapNotOpen, false},
		"the ledger counts more than the chain": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			testutil.MustExec(t, f.db, `
				UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp() WHERE id = ?`,
				f.incident)
			return f.request(t, f.openGap(t, "ledger_above_chain", "2", "5"), "3", "")
		}, DepositGapAlarm, false},
		"the block it was read at left the chain": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			testutil.MustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 5`,
				f.network)
			return f.request(t, f.incident, "3", "")
		}, DepositGapOrphaned, false},
		"another door's audit row": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request := f.request(t, f.incident, "3", "")
			request.ConsoleAuditEventID = f.consoleAudit(t, consoleRow{
				"admin_console.treasury.count", f.incident.String(), "3", gapReason, "", "0 seconds"})
			return request
		}, "", true},
		"a row for another gap": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request := f.request(t, f.incident, "3", "")
			request.ConsoleAuditEventID = f.consoleAudit(t, consoleRow{
				depositGapConsoleAction, uuid.NewString(), "3", gapReason, "", "0 seconds"})
			return request
		}, "", true},
		"a row for another amount": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request := f.request(t, f.incident, "3", "")
			request.ConsoleAuditEventID = f.consoleAudit(t, consoleRow{
				depositGapConsoleAction, f.incident.String(), "4", gapReason, "", "0 seconds"})
			return request
		}, "", true},
		"a row with another reason": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request := f.request(t, f.incident, "3", "")
			request.ConsoleAuditEventID = f.consoleAudit(t, consoleRow{
				depositGapConsoleAction, f.incident.String(), "3", "another reason", "", "0 seconds"})
			return request
		}, "", true},
		"a row with another transaction": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request := f.request(t, f.incident, "3", gapTxHash)
			request.ConsoleAuditEventID = f.consoleAudit(t, consoleRow{
				depositGapConsoleAction, f.incident.String(), "3", gapReason, "", "0 seconds"})
			return request
		}, "", true},
		"a stale row": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request := f.request(t, f.incident, "3", "")
			request.ConsoleAuditEventID = f.consoleAudit(t, consoleRow{
				depositGapConsoleAction, f.incident.String(), "3", gapReason, "", "10 minutes"})
			return request
		}, "", true},
		"a row no person wrote": {func(t *testing.T, f *gapFixture) CreditDepositGapRequest {
			request, written := f.request(t, f.incident, "3", ""), uuid.New()
			testutil.MustExec(t, f.db, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
				SELECT ?, 'system', actor_id, action, target_type, target_id, after_state, occurred_at
				  FROM audit_events WHERE id = ?`, written, request.ConsoleAuditEventID)
			request.ConsoleAuditEventID = written
			return request
		}, "", true},
	}
	for name, tc := range refusals {
		t.Run(name, func(t *testing.T) {
			f := seedDepositGap(t)
			_, credited, err := f.credit(t, tc.prepare(t, f))
			var refusal *DepositGapRefusal
			switch {
			case tc.invalid && !errors.Is(err, ErrInvalidDepositGapCredit):
				t.Fatalf("error = %v, want an invalid credit", err)
			case !tc.invalid && (!errors.As(err, &refusal) || refusal.Code != tc.code):
				t.Fatalf("error = %v, want the %s refusal", err, tc.code)
			case credited:
				t.Fatal("refused and credited")
			}
			if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE chain_asset_id = ?`, f.native); got != 0 {
				t.Fatalf("a refused credit wrote %d postings", got)
			}
			if got := f.count(t, `SELECT count(*) FROM outbox_events WHERE event_type = 'wallet.deposit_credited'`); got != 0 {
				t.Fatalf("a refused credit told the merchant %d times", got)
			}
		})
	}
	t.Run("no such gap", func(t *testing.T) {
		f := seedDepositGap(t)
		if _, _, err := f.credit(t, f.request(t, uuid.New(), "3", "")); !errors.Is(err, ErrDepositGapNotFound) {
			t.Fatalf("error = %v, want not found", err)
		}
	})
}

// A spend at the address names no wallet, so another key signs for it: the door refuses the gap by name. Below the
// address's history floor its earlier life nets, and a receipt naming no wallet never offsets a spend.
func TestADepositGapCreditBesideASpendNoWalletNamesIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		movement []string
		floor    bool
		want     string
	}{
		{"a spend", []string{"-2"}, false, "transaction 0x"},
		{"a spend beside a receipt of as much", []string{"2", "-2"}, false, "transaction 0x"},
		{"an earlier life spending more than it received", []string{"1", "-2"}, true,
			"before this install allocated the address, its movements that name no wallet spent 1 more"},
		{"an earlier life that netted", []string{"2", "-2"}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedGapOver(t, "0")
			if tc.floor {
				testutil.MustExec(t, f.db, `UPDATE deposit_wallets SET history_floor_position = 5 WHERE id = ?`,
					f.deposit)
			}
			for _, amount := range tc.movement {
				f.confirmedDeposit(t, 4, amount)
			}
			f.unname(t)
			credit, credited, err := f.credit(t, f.request(t, f.incident, "3", ""))
			if tc.want == "" {
				if err != nil || !credited || credit.Delta != "3" {
					t.Fatalf("credit = %+v, %v, %v; want the 3 credited", credit, credited, err)
				}
				return
			}
			var refusal *DepositGapRefusal
			if credited || !errors.As(err, &refusal) || refusal.Code != DepositGapUncountedSpend ||
				!strings.Contains(refusal.Message, tc.want) || !strings.Contains(refusal.Message, "alerts/deposits#ledgerabovechain") {
				t.Fatalf("credit = %v (credited %v), want the %s refusal naming %q", err, credited,
					DepositGapUncountedSpend, tc.want)
			}
			if got := f.count(t, `SELECT count(*) FROM ledger_postings WHERE chain_asset_id = ?`, f.native) +
				f.count(t, `SELECT count(*) FROM deposit_gap_incidents WHERE id = ? AND status <> 'open'`,
					f.incident); got != 0 {
				t.Fatalf("a refused credit posted or closed %d rows", got)
			}
		})
	}
}

// sqlstate and message: a refused write passes on a typo otherwise.
func refusedAs(err error, state, message string) bool {
	return err != nil && strings.Contains(err.Error(), "(SQLSTATE "+state+")") && strings.Contains(err.Error(), message)
}

// The incident is evidence: the schema keeps a credit to exactly the gap it saw, and nothing reopens or deletes it.
func TestTheSchemaKeepsADepositGapIncidentHonest(t *testing.T) {
	f := seedDepositGap(t)
	credit, _, err := f.credit(t, f.request(t, f.incident, "3", ""))
	if err != nil {
		t.Fatal(err)
	}
	other := f.openGapOnToken(t)
	var token uuid.UUID
	if err := f.db.Raw(`SELECT chain_asset_id FROM deposit_gap_incidents WHERE id = ?`, other).
		Row().Scan(&token); err != nil {
		t.Fatal(err)
	}
	// Each probe differs from the token gap's own adjustment (5, its own audit row) in one respect only.
	shortPosting, shortAudit := f.adjustment(t, token, "4", false)
	nativePosting, nativeAudit := f.adjustment(t, f.native, "5", false)
	treasuryPosting, treasuryAudit := f.adjustment(t, token, "5", true)
	matchingPosting, matchingAudit := f.adjustment(t, token, "5", false)
	creditWith := `
		UPDATE deposit_gap_incidents
		   SET status = 'credited', closed_at = clock_timestamp(), posting_id = ?, audit_event_id = ?,
		       console_audit_event_id = ?, credited_by = 'someone', credit_reason = 'probe'
		 WHERE id = ?`
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for _, tc := range []struct {
			name, statement, state, message string
			args                            []any
		}{
			{"reopened", `UPDATE deposit_gap_incidents SET status = 'open', closed_at = NULL WHERE id = ?`,
				"55000", "is already credited", []any{f.incident}},
			{"deleted", `DELETE FROM deposit_gap_incidents WHERE id = ?`,
				"42501", "permission denied for table deposit_gap_incidents", []any{f.incident}},
			{"opened credited", `
				INSERT INTO deposit_gap_incidents (
					blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance,
					delta, status, closed_at
				) VALUES (?, ?, ?, 'deposit_gap', 5, 2, 1, 1, 'resolved', clock_timestamp())`,
				"23514", "a deposit gap incident opens open", []any{f.network, f.deposit, f.native}},
			{"credited with another adjustment", `
				UPDATE deposit_gap_incidents
				   SET status = 'credited', closed_at = clock_timestamp(), posting_id = ?, audit_event_id = ?,
				       console_audit_event_id = ?, credited_by = 'someone', credit_reason = 'reused'
				 WHERE id = ?`,
				"23514", "a deposit gap credit must be the adjustment that credits its gap",
				[]any{credit.PostingID, credit.AuditEventID, uuid.New(), other}},
			{"credited at another size", `
				UPDATE deposit_gap_incidents SET delta = 2, chain_balance = 7, status = 'credited' WHERE id = ?`,
				"55000", "a credited one its reading too", []any{other}},
			{"moved to another kind", `
				UPDATE deposit_gap_incidents SET kind = 'ledger_above_chain', chain_balance = 0, delta = -5 WHERE id = ?`,
				"55000", "a deposit gap incident keeps its wallet, asset and kind", []any{other}},
			{"a gap below zero", `UPDATE deposit_gap_incidents SET chain_balance = 4, delta = -1 WHERE id = ?`,
				"23514", "ck_deposit_gap_incidents_delta", []any{other}},
			{"credited with an adjustment of another amount", creditWith, "23514",
				"a deposit gap credit must be the adjustment that credits its gap",
				[]any{shortPosting, shortAudit, uuid.New(), other}},
			{"credited with another asset's adjustment", creditWith, "23514",
				"a deposit gap credit must be the adjustment that credits its gap",
				[]any{nativePosting, nativeAudit, uuid.New(), other}},
			{"credited with an adjustment another audit row backs", creditWith, "23514",
				"a deposit gap credit must be the adjustment that credits its gap",
				[]any{matchingPosting, shortAudit, uuid.New(), other}},
			{"credited with the treasury's adjustment", creditWith, "23514",
				"a deposit gap credit must be the adjustment that credits its gap",
				[]any{treasuryPosting, treasuryAudit, uuid.New(), other}},
		} {
			if err := runtime.Exec(tc.statement, tc.args...).Error; !refusedAs(err, tc.state, tc.message) {
				t.Errorf("%s: error = %v, want %s %q", tc.name, err, tc.state, tc.message)
			}
		}
		// The control: the gap's own adjustment is admitted, so each refusal above is its one difference.
		if err := runtime.Exec(creditWith, matchingPosting, matchingAudit, uuid.New(), other).Error; err != nil {
			t.Fatalf("the gap's own adjustment was refused: %v", err)
		}
	})
	if err := f.db.Exec(`DELETE FROM deposit_gap_incidents WHERE id = ?`, other).Error; !refusedAs(err, "55000",
		"deposit gap incidents are evidence and are never deleted") {
		t.Fatalf("the owner's delete: error = %v, want the evidence refusal", err)
	}
	// Credited to no gap, these two would be marked wrong.
	testutil.WithTriggersDisabled(t, f.db, "ledger_postings", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `DELETE FROM ledger_postings WHERE id IN (?, ?)`, shortPosting, nativePosting)
	})
}

// An operator adjustment of amount in asset, backed by an audit row of its own.
func (f *gapFixture) adjustment(t *testing.T, asset uuid.UUID, amount string, atTreasury bool) (posting, audit uuid.UUID) {
	t.Helper()
	credit, err := ledger.ParseExactAmount(amount)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if audit, err = recordAuditTx(tx, auditEntry{
			Operator: "someone", Action: "test.adjustment", TargetType: "test", TargetID: amount,
		}); err != nil {
			return err
		}
		posting, err = creditAdjustment(tx, f.network, asset, credit, atTreasury, audit, "someone", "probe")
		return err
	}); err != nil {
		t.Fatalf("make an adjustment of %s: %v", amount, err)
	}
	return posting, audit
}

// A second open gap, on an asset the wallet requested.
func (f *gapFixture) openGapOnToken(t *testing.T) uuid.UUID {
	t.Helper()
	token, coinID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Gap Token', 'GTK')`,
		coinID, "gtk-"+f.network.String()[:8])
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id,
			state, reason_code
		) VALUES (?, ?, 'evm_erc20:0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0', 'evm_erc20', 'atomic_integer', 6,
		          '{"contract_address":"0xaa8e23fb1079ea71e0a56f48a2aa51851d8433d0"}', 1, ?, 'pending_validation', 'test')`, token, f.network, coinID)
	var id uuid.UUID
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Raw(`
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance, delta
			) VALUES (?, ?, ?, 'deposit_gap', 5, 6, 1, 5) RETURNING id`, f.network, f.deposit, token).
			Row().Scan(&id); err != nil {
			t.Fatalf("open the token gap: %v", err)
		}
	})
	return id
}

// A confirmed deposit of amount at the customer's address in the block at position, as ingestion records one.
func (f *gapFixture) confirmedDeposit(t *testing.T, position int64, amount string) {
	t.Helper()
	f.recordMovement(t, position, amount, true, f.native)
}

// As confirmedDeposit, or detected and still confirming, in the native asset or another.
func (f *gapFixture) recordMovement(t *testing.T, position int64, amount string, confirmed bool, asset uuid.UUID) {
	t.Helper()
	txID, eventID := uuid.New(), uuid.New()
	hash := "0x" + strings.ReplaceAll(uuid.NewString()+uuid.NewString(), "-", "")
	state, current, remaining, progress, confirmedAt, status, finality := "detected", 0, 1, 0, "NULL", "canonical",
		"provisional"
	if confirmed {
		state, current, remaining, progress, confirmedAt, status, finality = "confirmed", 1, 0, 100, "now()", "canonical",
			"confirmed"
	}
	testutil.MustExec(t, f.db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at
		) SELECT ?, block.blockchain_id, ?, block.id, block.position, block.block_hash, ?, true,
		         head.policy_id, policy.version, 1, ?, ?, ?, block.position, %s, now(), false, 0, now(), now()
		    FROM chain_blocks AS block
		    JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE block.blockchain_id = ? AND block.position = ?`, confirmedAt),
		txID, hash, state, current, remaining, progress, f.network, position)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time
		) SELECT ?, blockchain_id, id, position, block_hash, ?, 'gap-test:' || ?, ?, 'transfer', 'node', ?, ?, 1, now()
		    FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		eventID, txID, hash, hash, status, finality, f.network, position)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'to', 0, ?, lower(?), ?::numeric, ?, 'balance_delta')`,
		uuid.New(), f.network, eventID, asset, "0x2D23690a2960674D90E421DC123ed6FF022d5102", amount, amount)
}

// Every movement at the customer's address names no wallet, so the ledger counts none.
func (f *gapFixture) unname(t *testing.T) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_effects SET wallet_id = NULL WHERE blockchain_id = ?`, f.network)
	})
}

// The console's balance is the ledger's: a credited gap counts beside the decoded deposits, and alone it lists the
// wallet too.
func TestTheConsoleBalanceCountsACreditedGap(t *testing.T) {
	for decoded, want := range map[string]string{"0": "3", "5": "8"} {
		f := seedGapOver(t, decoded)
		if _, _, err := f.credit(t, f.request(t, f.incident, "3", "")); err != nil {
			t.Fatal(err)
		}
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
			var confirmed []string
			if err := console.Raw(`
				SELECT trim_scale(confirmed_amount)::text FROM wallet_asset_balances
				 WHERE wallet_id = ? AND chain_asset_id = ?`, f.deposit, f.native).Scan(&confirmed).Error; err != nil {
				t.Fatal(err)
			}
			if len(confirmed) != 1 || confirmed[0] != want {
				t.Fatalf("with %q decoded the console's balance rows are %v, want one of %s", decoded, confirmed, want)
			}
		})
	}
}

// The console lists gaps through the view; the table, with its credit evidence, stays the backend's.
func TestTheConsoleReadsDepositGapsOnlyThroughTheirView(t *testing.T) {
	f := seedDepositGap(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		var listed int64
		if err := console.Raw(`SELECT count(*) FROM deposit_gaps WHERE id = ? AND customer = 'customer-gap'`,
			f.incident).Row().Scan(&listed); err != nil || listed != 1 {
			t.Fatalf("the console's list = %d, %v; want the open gap by its customer", listed, err)
		}
		if err := console.Exec(`SELECT 1 FROM deposit_gap_incidents`).Error; !refusedAs(err, "42501",
			"permission denied for table deposit_gap_incidents") {
			t.Fatalf("the console read the incident table: %v", err)
		}
	})
}

// The credit waits for a comparison holding the wallet's lock: one that read the ledger before the credit would
// otherwise follow the gap after it and open the credited money again.
func TestADepositGapCreditWaitsForAComparisonInProgress(t *testing.T) {
	f := seedDepositGap(t)
	request := f.request(t, f.incident, "3", "")
	comparison := f.db.Begin()
	defer comparison.Rollback()
	if err := depositrecon.LockWallet(comparison, f.deposit); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		credited bool
		err      error
	}
	done := make(chan outcome, 1)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// Released before the role is reset, which waits for the credit's connection.
		defer comparison.Rollback()
		go func() {
			_, credited, err := CreditDepositGap(context.Background(), runtime, request)
			done <- outcome{credited, err}
		}()
		var finished *outcome
		for deadline := time.Now().Add(20 * time.Second); finished == nil; time.Sleep(20 * time.Millisecond) {
			if advisoryWaiters(t, f.db) > 0 {
				break
			}
			select {
			case early := <-done:
				finished = &early
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("the credit neither waited nor finished")
			}
		}
		// The comparison follows the open gap it read, as depositrecon's raise does.
		testutil.MustExec(t, comparison, `
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, block_hash, chain_balance,
				ledger_balance, delta
			) VALUES (?, ?, ?, 'deposit_gap', 5, ?, 8, 5, 3)
			ON CONFLICT (deposit_wallet_id, chain_asset_id) WHERE status = 'open' DO UPDATE
			   SET last_seen_at = clock_timestamp()`, f.network, f.deposit, f.native, gapBlockHash(5))
		if err := comparison.Commit().Error; err != nil {
			t.Fatal(err)
		}
		if finished == nil {
			result := <-done
			finished = &result
		}
		if finished.err != nil || !finished.credited {
			t.Fatalf("credit = %v, %v; want the gap credited after the comparison", finished.credited, finished.err)
		}
	})
	var statuses []string
	if err := f.db.Raw(`
		SELECT status FROM deposit_gap_incidents WHERE deposit_wallet_id = ? AND chain_asset_id = ? ORDER BY detected_at`,
		f.deposit, f.native).Scan(&statuses).Error; err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0] != "credited" {
		t.Fatalf("incidents %v, want the one gap credited and nothing reopened", statuses)
	}
}

// Sessions waiting on an advisory lock in this database; pg_locks shows another role's wait, pg_stat_activity does not.
func advisoryWaiters(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var waiting int64
	if err := db.Raw(`
		SELECT count(*) FROM pg_locks
		 WHERE locktype = 'advisory' AND NOT granted
		   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).
		Row().Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	return waiting
}
