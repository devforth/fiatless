package xrploutbound

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	xrplassets "fiatless/internal/chainsync/xrpl/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A real third-party issuer: this deployment never holds its key.
const issuerAddress = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"

// Sixteen significant digits: XRPL's widest mantissa, and not representable in a float64.
const exactIssuedAmount = "9999999999999999"

type issuedFixture struct {
	*fixture
	issuedAssetID uuid.UUID
	revision      int64
	withdrawalID  uuid.UUID
}

func newIssuedFixture(t *testing.T, requiresAuthorization bool) *issuedFixture {
	t.Helper()
	return newIssuedFixtureOf(t, issuerAddress, requiresAuthorization)
}

func newIssuedFixtureOf(t *testing.T, issuer string, requiresAuthorization bool) *issuedFixture {
	t.Helper()
	f := newFixture(t)

	// Admission refuses an issuer without this row; written as ops.ApproveXRPLIssuer does.
	mustExec(t, f.db, `
		INSERT INTO xrpl_supported_issuers (
			blockchain_id, issuer_address, requires_authorization, approved_by, reason
		) VALUES (?, ?, ?, 'test', 'fixture issuer')`,
		f.blockchainID, issuer, requiresAuthorization)

	assetID, revision := f.admitIssued(t, "USD", issuer)
	issued := &issuedFixture{fixture: f, issuedAssetID: assetID, revision: revision}
	issued.seedIssuedAccount(t)
	issued.withdrawalID = issued.seedIssuedWithdrawal(t, exactIssuedAmount)
	return issued
}

// Admitted and enabled for withdrawals as an operator does it; returns the asset and the revision it made.
func (f *fixture) admitIssued(t *testing.T, currency, issuer string) (uuid.UUID, int64) {
	t.Helper()
	var coinID uuid.UUID
	if err := f.db.Raw(`
		SELECT chain.native_coin_id FROM chains AS chain
		  JOIN blockchains AS blockchain ON blockchain.chain_id = chain.id
		 WHERE blockchain.id = ?`, f.blockchainID).Row().Scan(&coinID); err != nil {
		t.Fatalf("load the native coin: %v", err)
	}

	asset, err := assets.NewXRPLIssued(currency, issuer)
	if err != nil {
		t.Fatalf("build the issued asset identity: %v", err)
	}
	admitted, err := provisioning.AdmitCanonicalAsset(context.Background(), f.db,
		provisioning.AdmitAsset{
			BlockchainID: f.blockchainID, Asset: asset,
			AmountModel: ledger.AmountModelXRPLDecimal, CoinID: coinID,
			Owner: "xrpl-outbound-test",
		}, xrplassets.Binding())
	if err != nil {
		t.Fatalf("admit the issued currency: %v", err)
	}
	if _, err := ops.EnableAsset(context.Background(), f.db, ops.EnableAssetRequest{
		BlockchainID: f.blockchainID, ChainAssetID: admitted.ChainAssetID,
		Withdraw: true, Operator: "test", Reason: "fixture",
		VerificationSource: "test",
	}); err != nil {
		t.Fatalf("enable the issued currency for withdrawals: %v", err)
	}
	return admitted.ChainAssetID, admitted.Revision
}

func (f *issuedFixture) seedIssuedAccount(t *testing.T) {
	t.Helper()
	accountID, auditID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (
			id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, 'active', now(), now())`,
		accountID, f.blockchainID, f.issuedAssetID)
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at
		) VALUES (?, 'admin_user', 'operator@example.test',
			'outbound.balance.adjustment', 'project_asset_account', ?,
			'{"safe":true}'::jsonb, now())`,
		auditID, uuid.NewString())
	mustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, f.blockchainID, f.issuedAssetID,
		exactIssuedAmount, exactIssuedAmount, auditID)
}

func (f *issuedFixture) seedIssuedWithdrawal(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'treasury', ?::numeric, ?, 'address', ?,
			'normal', 'queued', 10, now(), 'xrpl-test',
			now() - interval '1 hour', now() - interval '1 hour')`,
		id, f.blockchainID, f.issuedAssetID, f.revision,
		amount, amount, destinationAddress)
	return id
}

func (f *issuedFixture) trustLine(
	t *testing.T, address, limit, balance string, frozen, peerFrozen, authorized bool,
) {
	t.Helper()
	if err := f.store.RecordTrustLine(context.Background(), TrustLineObservation{
		BlockchainID: f.blockchainID, Address: address, ChainAssetID: f.issuedAssetID,
		Limit: limit, Balance: balance, Frozen: frozen, PeerFrozen: peerFrozen,
		Authorized: authorized, ObservedLedger: 1000,
	}); err != nil {
		t.Fatalf("record the trust line of %s: %v", address, err)
	}
}

// The treasury's line read again, its issuer's AccountRoot beside it.
func (f *issuedFixture) issuerSettings(t *testing.T, balance string, globalFreeze bool, transferRate uint32) {
	t.Helper()
	if err := f.store.RecordTrustLine(context.Background(), TrustLineObservation{
		BlockchainID: f.blockchainID, Address: treasuryAddress, ChainAssetID: f.issuedAssetID,
		Limit: exactIssuedAmount, Balance: balance, Authorized: true, ObservedLedger: 1001,
		IssuerGlobalFreeze: globalFreeze, IssuerTransferRate: transferRate,
	}); err != nil {
		t.Fatalf("record the issuer's settings: %v", err)
	}
}

func (f *issuedFixture) reserve(t *testing.T, address string, balanceDrops int64) {
	t.Helper()
	if err := f.store.RecordReserve(context.Background(), ReserveObservation{
		BlockchainID: f.blockchainID, Address: address, BalanceDrops: balanceDrops,
		OwnerCount: 1, BaseDrops: 10_000_000, IncrementDrops: 2_000_000,
		ObservedLedger: 1000,
	}); err != nil {
		t.Fatalf("record the reserve of %s: %v", address, err)
	}
}

func (f *issuedFixture) payable(t *testing.T) {
	t.Helper()
	f.trustLine(t, treasuryAddress, exactIssuedAmount, exactIssuedAmount, false, false, true)
	f.trustLine(t, destinationAddress, "10000000000000000", "0", false, false, true)
	f.reserve(t, treasuryAddress, 20_000_000)
}

// The issued row is backdated to be claimed first; the native row sits on a superseded revision.
func (f *issuedFixture) claimIssued(t *testing.T) *Execution {
	t.Helper()
	execution, err := f.store.Claim(context.Background(),
		"issued-worker", []uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if execution.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("claimed %s, want the issued withdrawal %s",
			execution.Lease.WithdrawalID, f.withdrawalID)
	}
	return execution
}

func (f *issuedFixture) prepare(t *testing.T, execution *Execution) (PreparedTransaction, error) {
	t.Helper()
	return f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
		SigningRequest{
			Account:      AccountState{Sequence: 7, ValidatedLedger: 900},
			LedgerWindow: 20, FeeDrops: 12, ProviderID: "rippled",
		})
}

func TestAnIssuedWithdrawalSignsAnAmountObjectExactly(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	f.payable(t)
	execution := f.claimIssued(t)

	if !execution.IsIssued() {
		t.Fatalf("standard = %q, want xrpl_issued", execution.Standard)
	}
	if execution.Amount != exactIssuedAmount {
		t.Fatalf("amount = %q, want %q", execution.Amount, exactIssuedAmount)
	}
	if execution.IssuedCurrency != "USD" || execution.IssuedIssuer != issuerAddress {
		t.Fatalf("identity = %s/%s, want USD/%s",
			execution.IssuedCurrency, execution.IssuedIssuer, issuerAddress)
	}
	if execution.AmountDrops != 0 {
		t.Fatalf("an issued currency has no drops, got %d", execution.AmountDrops)
	}

	if _, err := f.prepare(t, execution); err != nil {
		t.Fatalf("prepare: %v", err)
	}

	amount, ok := f.signer.seen["Amount"].(map[string]any)
	if !ok {
		t.Fatalf("Amount = %#v, want a {currency, issuer, value} object", f.signer.seen["Amount"])
	}
	if amount["currency"] != "USD" || amount["issuer"] != issuerAddress {
		t.Fatalf("signed Amount names %v/%v, want USD/%s",
			amount["currency"], amount["issuer"], issuerAddress)
	}
	if amount["value"] != exactIssuedAmount {
		t.Fatalf("signed value = %v, want %s — anything else means the amount "+
			"went through a float on the way here", amount["value"], exactIssuedAmount)
	}
	if _, present := f.signer.seen["SendMax"]; present {
		t.Fatal("a SendMax admits cross-currency delivery, which this lane does not do")
	}
	if _, present := f.signer.seen["Flags"]; present {
		t.Fatal("no flags are signed; tfPartialPayment would let the ledger deliver less")
	}

	var row struct {
		Currency string  `gorm:"column:issued_currency"`
		Issuer   string  `gorm:"column:issued_issuer"`
		Value    string  `gorm:"column:issued_value"`
		Drops    *int64  `gorm:"column:amount_drops"`
		Standard *string `gorm:"column:standard"`
	}
	if err := f.db.Raw(`
		SELECT issued_currency, issued_issuer, issued_value::text AS issued_value, amount_drops
		  FROM xrpl_transaction_intents WHERE withdrawal_id = ?`,
		f.withdrawalID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Drops != nil {
		t.Fatalf("an issued intent recorded %d drops; exactly one amount form per row", *row.Drops)
	}
	if row.Currency != "USD" || row.Issuer != issuerAddress || row.Value != exactIssuedAmount {
		t.Fatalf("intent recorded %s/%s/%s, want USD/%s/%s",
			row.Currency, row.Issuer, row.Value, issuerAddress, exactIssuedAmount)
	}
}

// Every condition is permanent, so each must be named, and refused before the key is touched.
func TestEveryTrustLineRefusalHasItsOwnName(t *testing.T) {
	t.Parallel()
	for name, testCase := range map[string]struct {
		requiresAuthorization bool
		arrange               func(t *testing.T, f *issuedFixture)
		wantCode              string
	}{
		"no line at all": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.trustLine(t, treasuryAddress, exactIssuedAmount, exactIssuedAmount, false, false, true)
				f.reserve(t, treasuryAddress, 20_000_000)
			},
			wantCode: RefusalNotProvisioned,
		},
		"a closed line reads as no line": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				// rippled deletes a line once limit and balance reach zero: this is the closed state.
				f.trustLine(t, destinationAddress, "0", "0", false, false, true)
			},
			wantCode: RefusalNotProvisioned,
		},
		"the issuer froze it": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.trustLine(t, destinationAddress, "1000", "0", false, true, true)
			},
			wantCode: RefusalIssuerFroze,
		},
		"this deployment froze it": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.trustLine(t, destinationAddress, "1000", "0", true, false, true)
			},
			wantCode: RefusalWeFroze,
		},
		"the issuer never authorized the holder": {
			requiresAuthorization: true,
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.trustLine(t, destinationAddress, "10000000000000000", "0", false, false, false)
			},
			wantCode: RefusalUnauthorized,
		},
		"the treasury does not hold enough": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.trustLine(t, treasuryAddress, exactIssuedAmount, "1", false, false, true)
			},
			wantCode: RefusalBalanceInsufficient,
		},
		"the destination's limit leaves no room": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.trustLine(t, destinationAddress, "1000", "999", false, false, true)
			},
			wantCode: RefusalNoRoom,
		},
		"the issuer froze the currency globally": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.issuerSettings(t, exactIssuedAmount, true, 0)
			},
			wantCode: RefusalGlobalFreeze,
		},
		// Named before the balance: no funding can pay it.
		"the issuer froze the currency globally and the line is short": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.issuerSettings(t, "1", true, 0)
			},
			wantCode: RefusalGlobalFreeze,
		},
		"the issuer charges a transfer fee": {
			arrange: func(t *testing.T, f *issuedFixture) {
				f.payable(t)
				f.issuerSettings(t, exactIssuedAmount, false, 1_002_000_000)
			},
			wantCode: RefusalTransferFee,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssuedFixture(t, testCase.requiresAuthorization)
			testCase.arrange(t, f)
			execution := f.claimIssued(t)
			f.signer.seen = nil

			_, err := f.prepare(t, execution)
			if !errors.Is(err, ErrTrustLineRefused) {
				t.Fatalf("want ErrTrustLineRefused, got %v", err)
			}
			if !strings.Contains(err.Error(), testCase.wantCode) {
				t.Fatalf("refusal %q does not name %s", err.Error(), testCase.wantCode)
			}
			if f.signer.seen != nil {
				t.Fatal("the key was used before the refusal; the fee is burned either way")
			}
		})
	}
}

func TestAnUnobservedReserveIsNotSolvent(t *testing.T) {
	t.Parallel()
	for name, arrange := range map[string]func(t *testing.T, f *issuedFixture){
		"never observed": func(t *testing.T, f *issuedFixture) {
			f.trustLine(t, treasuryAddress, exactIssuedAmount, exactIssuedAmount, false, false, true)
			f.trustLine(t, destinationAddress, "10000000000000000", "0", false, false, true)
		},
		"everything it has is reserve": func(t *testing.T, f *issuedFixture) {
			f.payable(t)
			// base 10 XRP + one object at 2 XRP, and it holds exactly that.
			f.reserve(t, treasuryAddress, 12_000_000)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newIssuedFixture(t, false)
			arrange(t, f)
			execution := f.claimIssued(t)
			f.signer.seen = nil

			_, err := f.prepare(t, execution)
			if !errors.Is(err, ErrReserveUnmet) {
				t.Fatalf("want ErrReserveUnmet, got %v", err)
			}
			if f.signer.seen != nil {
				t.Fatal("the key was used before the reserve refusal")
			}
		})
	}
}

// The Go check is for the message; the trigger must refuse on its own.
func TestTheDatabaseRefusesASignatureTheGoGuardWouldHaveLet(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	f.payable(t)
	execution := f.claimIssued(t)
	if _, err := f.prepare(t, execution); err != nil {
		t.Fatalf("prepare: %v", err)
	}

	// The same signed intent, replayed with the destination's line closed.
	mustExec(t, f.db, `
		UPDATE xrpl_trust_lines SET trust_limit = 0, balance = 0, observed_ledger = 2000
		 WHERE account_address = ? AND chain_asset_id = ?`,
		destinationAddress, f.issuedAssetID)

	var signedIntentID uuid.UUID
	if err := f.db.Raw(`
		SELECT signed_transaction_intent_id FROM xrpl_transaction_intents
		 WHERE withdrawal_id = ?`, f.withdrawalID).Row().Scan(&signedIntentID); err != nil {
		t.Fatal(err)
	}
	err := f.db.Exec(`
		INSERT INTO xrpl_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, destination_tag,
			amount_drops, issued_currency, issued_issuer, issued_value, fee_drops
		) VALUES (?, ?, ?, 8, 940, 900, ?, ?, NULL,
			NULL, 'USD', ?, ?::numeric, 12)`,
		signedIntentID, f.withdrawalID, f.blockchainID,
		treasuryAddress, destinationAddress, issuerAddress, exactIssuedAmount).Error
	if err == nil {
		t.Fatal("the trigger admitted a signature against a closed trust line")
	}
	if !strings.Contains(err.Error(), RefusalNotProvisioned) {
		t.Fatalf("the trigger must name the refusal, got %v", err)
	}
}

func TestTheDatabaseRefusesAnAmountTheWithdrawalIsNotFor(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	f.payable(t)
	execution := f.claimIssued(t)
	if _, err := f.prepare(t, execution); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	var signedIntentID uuid.UUID
	if err := f.db.Raw(`
		SELECT signed_transaction_intent_id FROM xrpl_transaction_intents
		 WHERE withdrawal_id = ?`, f.withdrawalID).Row().Scan(&signedIntentID); err != nil {
		t.Fatal(err)
	}

	const otherIssuer = "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn"
	err := f.db.Exec(`
		INSERT INTO xrpl_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, destination_tag,
			amount_drops, issued_currency, issued_issuer, issued_value, fee_drops
		) VALUES (?, ?, ?, 8, 940, 900, ?, ?, NULL,
			NULL, 'USD', ?, ?::numeric, 12)`,
		signedIntentID, f.withdrawalID, f.blockchainID,
		treasuryAddress, destinationAddress, otherIssuer, exactIssuedAmount).Error
	if err == nil || !strings.Contains(err.Error(), "but the withdrawal is for") {
		t.Fatalf("another issuer's USD must be refused by name, got %v", err)
	}
}

type issuedNode struct {
	account AccountState
	line    TrustLine
	asked   []string
}

func (n *issuedNode) AccountState(context.Context, string) (AccountState, error) {
	return n.account, nil
}

func (n *issuedNode) NetworkReserve(context.Context) (NetworkReserve, error) {
	return NetworkReserve{BaseDrops: 10_000_000, IncrementDrops: 2_000_000}, nil
}

func (n *issuedNode) TrustLine(
	_ context.Context, address, currency, issuer string,
) (TrustLine, error) {
	n.asked = append(n.asked, address+"|"+currency+"|"+issuer)
	return n.line, nil
}

func (n *issuedNode) Submit(context.Context, string) (SendOutcome, string, error) {
	return SendAccepted, "rippled-1", nil
}

// A node without simulate: the issuer and line state decide alone.
func (n *issuedNode) Simulate(context.Context, map[string]any) (string, error) { return "", nil }

func TestTheWorkerRefreshesTheEvidenceItRefusesAgainst(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	// No seeded evidence: the refusal must come from this cycle's node reads.
	node := &issuedNode{
		account: AccountState{
			Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1,
		},
		line: TrustLine{
			Present: true, Balance: exactIssuedAmount, Limit: exactIssuedAmount,
			PeerFrozen: true, Authorized: true, ObservedLedger: 900,
		},
	}
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
		Owner: "issued-worker", ProviderID: "rippled",
		NetworkIDs: []uuid.UUID{f.blockchainID}, LeaseDuration: 5 * time.Minute,
		LedgerWindow: 20, FeeDrops: 12,
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}

	// The issued withdrawal is the oldest queued row, so this is its cycle.
	cycleErr := worker.ProcessNext(context.Background())
	if got := f.scalar(t, `SELECT status || '/' || COALESCE(failure_code, '-') FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed/"+RefusalIssuerFroze {
		t.Fatalf("payout = %s (the cycle answered %v), want failed by the issuer's freeze", got, cycleErr)
	}

	wantAsked := treasuryAddress + "|USD|" + issuerAddress
	found := false
	for _, asked := range node.asked {
		if asked == wantAsked {
			found = true
		}
	}
	if !found {
		t.Fatalf("the worker asked %v; a line must be requested by its (currency, issuer) "+
			"pair or the node answers about a different asset", node.asked)
	}

	var frozen bool
	if err := f.db.Raw(`
		SELECT peer_frozen FROM xrpl_trust_lines
		 WHERE account_address = ? AND chain_asset_id = ?`,
		treasuryAddress, f.issuedAssetID).Row().Scan(&frozen); err != nil {
		t.Fatalf("the worker recorded no trust line: %v", err)
	}
	if !frozen {
		t.Fatal("the observation did not record the freeze it refused on")
	}
}

func TestTheIssuedCurrencySchemaIsInstalled(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	for _, relation := range []string{
		"xrpl_supported_issuers", "xrpl_trust_lines", "xrpl_account_reserves",
	} {
		if !issuedRelationExists(t, db, relation) {
			t.Fatalf("%s is missing after its migration was reapplied", relation)
		}
	}
	var callable bool
	if err := db.Raw(`
		SELECT count(*) = 1 FROM pg_proc
		 WHERE proname = 'xrpl_trust_line_refusal'`).Row().Scan(&callable); err != nil {
		t.Fatal(err)
	}
	if !callable {
		t.Fatal("the trust-line refusal predicate did not come back")
	}
}

func issuedRelationExists(t *testing.T, db *gorm.DB, relation string) bool {
	t.Helper()
	var exists bool
	if err := db.Raw(`SELECT to_regclass('public.' || ?) IS NOT NULL`, relation).
		Row().Scan(&exists); err != nil {
		t.Fatal(err)
	}
	return exists
}
