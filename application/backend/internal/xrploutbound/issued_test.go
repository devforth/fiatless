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

// issuerAddress is a real, checksum-valid classic address. It is a THIRD PARTY:
// this deployment never holds its key, it only holds its paper.
const issuerAddress = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"

// exactIssuedAmount is sixteen significant digits — the widest mantissa the
// XRPL protocol can hold, and a value float64 cannot represent. Every assertion
// on it below is really an assertion that nothing on the path from the
// withdrawal row to the signed Payment went through a float.
const exactIssuedAmount = "9999999999999999"

// issuedFixture is the native fixture plus one admitted, withdrawable issued
// currency and a withdrawal denominated in it.
type issuedFixture struct {
	*fixture
	issuedAssetID uuid.UUID
	revision      int64
	withdrawalID  uuid.UUID
}

func newIssuedFixture(t *testing.T, requiresAuthorization bool) *issuedFixture {
	t.Helper()
	f := newFixture(t)

	// The operator policy migration 92 refuses admission against. Written here
	// the way ops.ApproveXRPLIssuer writes it; internal/ops proves that path.
	mustExec(t, f.db, `
		INSERT INTO xrpl_supported_issuers (
			blockchain_id, issuer_address, requires_authorization, approved_by, reason
		) VALUES (?, ?, ?, 'test', 'fixture issuer')`,
		f.blockchainID, issuerAddress, requiresAuthorization)

	var coinID uuid.UUID
	if err := f.db.Raw(`
		SELECT chain.native_coin_id FROM chains AS chain
		  JOIN blockchains AS blockchain ON blockchain.chain_id = chain.id
		 WHERE blockchain.id = ?`, f.blockchainID).Row().Scan(&coinID); err != nil {
		t.Fatalf("load the native coin: %v", err)
	}

	asset, err := assets.NewXRPLIssued("USD", issuerAddress)
	if err != nil {
		t.Fatalf("build the issued asset identity: %v", err)
	}
	// The real admission path, with the runtime's own binding: it proves inside
	// its transaction that the revision it publishes actually loads.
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

	issued := &issuedFixture{
		fixture: f, issuedAssetID: admitted.ChainAssetID, revision: admitted.Revision,
	}
	issued.seedIssuedAccount(t)
	issued.withdrawalID = issued.seedIssuedWithdrawal(t, exactIssuedAmount)
	return issued
}

// seedIssuedAccount gives the project a balance in the issued currency, which
// the signing path holds against.
func (f *issuedFixture) seedIssuedAccount(t *testing.T) {
	t.Helper()
	accountID, auditID := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'active', now(), now())`,
		accountID, defaultProjectID, f.blockchainID, f.issuedAssetID)
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at
		) VALUES (?, ?, 'admin_user', 'operator@example.test',
			'outbound.balance.adjustment', 'project_asset_account', ?,
			'{"safe":true}'::jsonb, now())`,
		auditID, defaultProjectID, uuid.NewString())
	mustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, defaultProjectID, f.blockchainID, f.issuedAssetID,
		exactIssuedAmount, exactIssuedAmount, auditID)
}

func (f *issuedFixture) seedIssuedWithdrawal(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'treasury', ?::numeric, ?, 'address', ?,
			'normal', 'queued', 10, now(), 'xrpl-test',
			now() - interval '1 hour', now() - interval '1 hour')`,
		id, defaultProjectID, f.blockchainID, f.issuedAssetID, f.revision,
		amount, amount, destinationAddress)
	return id
}

// trustLine writes one observation the way the worker's own observer does.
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

// reserve records enough spendable XRP to pay a fee, unless told otherwise.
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

// payable is the state in which the issued withdrawal can actually be signed:
// both lines provisioned, and the treasury holding spendable XRP for the fee.
func (f *issuedFixture) payable(t *testing.T) {
	t.Helper()
	f.trustLine(t, treasuryAddress, exactIssuedAmount, exactIssuedAmount, false, false, true)
	f.trustLine(t, destinationAddress, "10000000000000000", "0", false, false, true)
	f.reserve(t, treasuryAddress, 20_000_000)
}

// claimIssued takes the lease on the issued withdrawal.
//
// The fixture also carries the native one from newFixture, and the queue orders
// by created_at, so the issued row is backdated to be first. The native row is
// deliberately left alone: admitting an asset republishes the allowlist, and a
// withdrawal booked against the superseded revision is no longer claimable —
// which is the schema working, not a fixture problem.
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

// TestAnIssuedWithdrawalSignsAnAmountObjectExactly.
//
// The shape of the Amount field is the whole difference between XRP and an IOU:
// a drops string versus a {currency, issuer, value} object. The value must
// arrive byte-for-byte as the withdrawal was booked — sixteen significant
// digits, which no float64 holds — and the row that records the signature must
// carry the same triple, because migration 94's trigger compares them.
func TestAnIssuedWithdrawalSignsAnAmountObjectExactly(t *testing.T) {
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
	// Out of scope, and it must stay that way: both of these let the ledger
	// deliver LESS than the value above, through a conversion or a short path.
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

// TestEveryTrustLineRefusalHasItsOwnName.
//
// Five different operator jobs — provision a line, ask the issuer to unfreeze,
// get authorized, hold more of the asset, raise the destination's limit — and
// each has to be named. A single "cannot pay" would tell an operator none of
// them, and every one of these conditions is PERMANENT, so a lane that
// discovered them by submitting would burn a fee per retry forever.
//
// Each case also asserts that NOTHING WAS SIGNED. That is the real property:
// the refusal has to happen before the key is touched.
func TestEveryTrustLineRefusalHasItsOwnName(t *testing.T) {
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
				// rippled deletes a line the moment limit and balance reach zero,
				// so this IS the closed state and the fix is the same: create it.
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

// TestAnUnobservedReserveIsNotSolvent.
//
// The fee is XRP even when the payment is not. An account can hold a perfectly
// good, unfrozen, authorized IOU balance and still be unable to move any of it
// because everything it has is inside its own reserve — a completely different
// operator fix from anything the trust line can tell them, which is why it is a
// separate sentinel. An account nobody has observed is refused too: "I have
// never looked" must not read as "go ahead".
func TestAnUnobservedReserveIsNotSolvent(t *testing.T) {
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

// TestTheDatabaseRefusesASignatureTheGoGuardWouldHaveLet.
//
// The Go check exists for the MESSAGE. The trigger is what makes the rule
// unskippable, and it has to hold on its own: a future caller that reaches
// insertXRPLIntent by another route must still be refused. This drives the row
// straight at the trigger with the evidence tables saying the line is not there.
func TestTheDatabaseRefusesASignatureTheGoGuardWouldHaveLet(t *testing.T) {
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
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, destination_tag,
			amount_drops, issued_currency, issued_issuer, issued_value, fee_drops
		) VALUES (?, ?, ?, ?, 8, 940, 900, ?, ?, NULL,
			NULL, 'USD', ?, ?::numeric, 12)`,
		signedIntentID, f.withdrawalID, defaultProjectID, f.blockchainID,
		treasuryAddress, destinationAddress, issuerAddress, exactIssuedAmount).Error
	if err == nil {
		t.Fatal("the trigger admitted a signature against a closed trust line")
	}
	if !strings.Contains(err.Error(), RefusalNotProvisioned) {
		t.Fatalf("the trigger must name the refusal, got %v", err)
	}
}

// TestTheDatabaseRefusesAnAmountTheWithdrawalIsNotFor. Two issuers' USD are
// different money; a signature naming the wrong one would pay the customer in
// an asset nobody owes them.
func TestTheDatabaseRefusesAnAmountTheWithdrawalIsNotFor(t *testing.T) {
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
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			account_sequence, last_ledger_sequence, signed_at_ledger,
			source_address, destination_address, destination_tag,
			amount_drops, issued_currency, issued_issuer, issued_value, fee_drops
		) VALUES (?, ?, ?, ?, 8, 940, 900, ?, ?, NULL,
			NULL, 'USD', ?, ?::numeric, 12)`,
		signedIntentID, f.withdrawalID, defaultProjectID, f.blockchainID,
		treasuryAddress, destinationAddress, otherIssuer, exactIssuedAmount).Error
	if err == nil || !strings.Contains(err.Error(), "but the withdrawal is for") {
		t.Fatalf("another issuer's USD must be refused by name, got %v", err)
	}
}

// issuedNode answers the three questions an issued payment needs, and records
// that it was asked.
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
	return SendAccepted, "", nil
}

// TestTheWorkerRefreshesTheEvidenceItRefusesAgainst.
//
// A stale trust line is worse than none: it says "provisioned" about a line the
// issuer froze an hour ago, and the payment burns its fee. So the worker must
// read both ends from the chain in the SAME cycle it signs in — and it must ask
// for the line by the (currency, issuer) PAIR, because asking by the code alone
// would return some other issuer's line of the same name.
func TestTheWorkerRefreshesTheEvidenceItRefusesAgainst(t *testing.T) {
	f := newIssuedFixture(t, false)
	// Deliberately NO seeded evidence: everything the refusal reads must come
	// from this cycle's node reads.
	node := &issuedNode{
		account: AccountState{
			Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1,
		},
		// The node says the line is frozen by the issuer. Nothing in the database
		// says so yet, so a worker that skipped the refresh would sign.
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
	refusal := worker.ProcessNext(context.Background())
	if refusal == nil || !strings.Contains(refusal.Error(), RefusalIssuerFroze) {
		t.Fatalf("want the issuer's freeze named, got %v", refusal)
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

	// And the observation is durable, so the next cycle refuses on the same
	// evidence instead of asking again from nothing.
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

// TestIssuedCurrencyMigrationsRoundTrip.
//
// A down migration that does not parse is discovered during an incident, at the
// worst possible moment, by the person trying to roll back. This applies 94, 93
// and 92 downwards on a database with no issued asset — the state their guards
// permit — and puts them back.
func TestIssuedCurrencyMigrationsRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	testutil.ApplyDownMigrationsFrom(t, db, 92)
	if issuedRelationExists(t, db, "xrpl_supported_issuers") ||
		issuedRelationExists(t, db, "xrpl_trust_lines") ||
		issuedRelationExists(t, db, "xrpl_account_reserves") {
		t.Fatal("an XRPL issued-currency relation survived its own rollback")
	}

	testutil.ApplyUpMigrationsFrom(t, db, 92)
	for _, relation := range []string{
		"xrpl_supported_issuers", "xrpl_trust_lines", "xrpl_account_reserves",
	} {
		if !issuedRelationExists(t, db, relation) {
			t.Fatalf("%s is missing after its migration was reapplied", relation)
		}
	}
	// And the predicate the whole lane refuses against is callable again. It is
	// asked of pg_catalog rather than the file, because CREATE OR REPLACE hides
	// which definition is live.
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
