package confirmationworker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func (f *treasuryFixture) custodyRow(t *testing.T, asset uuid.UUID) (position int64, balance string, source string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT position, trim_scale(treasury_balance)::text, source FROM treasury_custody
		 WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, asset).
		Row().Scan(&position, &balance, &source); err != nil {
		t.Fatalf("read the custody reading: %v", err)
	}
	return position, balance, source
}

func (f *treasuryFixture) evaluate(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE treasury_custody SET evaluated_at = NULL, unsettled_reason = NULL, treasury_counted = NULL
		WHERE blockchain_id = ?`, f.blockchainID)
	if err := treasurycustody.EvaluateDue(
		t.Context(), f.db, f.blockchainID, PostingPaths(), f.processor.reorgDepth); err != nil {
		t.Fatalf("evaluate the custody: %v", err)
	}
}

// Readers race each other and the worker: an older reading changes nothing, a new one clears the evaluation.
func TestACustodyReadingMovesForwardAndDropsItsEvaluation(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.readTreasury(t, f.assetID, 50, "5")
	f.evaluate(t)
	if got := f.evaluation(t, f.assetID); !got.Evaluated || got.Counted == nil {
		t.Fatalf("evaluation = %+v, want settled", got)
	}

	f.readTreasury(t, f.assetID, 40, "9")
	if position, balance, _ := f.custodyRow(t, f.assetID); position != 50 || balance != "5" {
		t.Fatalf("custody = %d/%s after an older reading, want 50/5", position, balance)
	}
	f.readTreasury(t, f.assetID, 50, "5")
	if got := f.evaluation(t, f.assetID); !got.Evaluated {
		t.Fatal("the same reading again dropped its evaluation")
	}
	f.readTreasury(t, f.assetID, 50, "6")
	if got := f.evaluation(t, f.assetID); got.Evaluated {
		t.Fatal("a different balance at one position kept the old evaluation")
	}
	f.evaluate(t)
	f.readTreasury(t, f.assetID, 60, "6")
	if got := f.evaluation(t, f.assetID); got.Evaluated {
		t.Fatal("a newer reading kept the old evaluation")
	}

	for _, reading := range []treasurycustody.Reading{
		{BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 70, Source: "node", TreasuryBalance: "-1"},
		{BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 70, Source: "node", TreasuryBalance: "1.0000001"},
		{BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 70, Source: "guess", TreasuryBalance: "1"},
		{BlockchainID: f.blockchainID, ChainAssetID: uuid.New(), Position: 70, Source: "node", TreasuryBalance: "1"},
	} {
		if err := treasurycustody.Record(t.Context(), f.db, reading); !errors.Is(err, treasurycustody.ErrInvalidReading) {
			t.Errorf("recording %+v = %v, want an invalid reading", reading, err)
		}
	}
	if position, balance, _ := f.custodyRow(t, f.assetID); position != 60 || balance != "6" {
		t.Fatalf("custody = %d/%s after refused readings, want 60/6", position, balance)
	}
}

// The schema holds both rules for any writer, and a count row must be the adjustment it credits.
func TestTheSchemaGuardsCustodyAndCounts(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	f.readTreasury(t, f.assetID, 50, "5")
	f.evaluate(t)
	err := f.db.Exec(`UPDATE treasury_custody SET position = 49 WHERE blockchain_id = ?`, f.blockchainID).Error
	assertPostgresRefusal(t, err, "55000", "treasury custody moves forward only")
	mustExec(t, f.db, `UPDATE treasury_custody SET treasury_balance = 7 WHERE blockchain_id = ?`, f.blockchainID)
	if got := f.evaluation(t, f.assetID); got.Evaluated {
		t.Fatal("a balance written by hand kept the evaluation of the old one")
	}
	for _, staked := range []string{"-1", "NaN", "Infinity"} {
		err := f.db.Exec(`UPDATE treasury_custody SET staked_balance = ?::numeric WHERE blockchain_id = ?`,
			staked, f.blockchainID).Error
		testutil.RequireRefusal(t, err, "23514", "ck_treasury_custody_staked", "stake "+staked)
	}

	f.readTreasury(t, f.assetID, 60, "7")
	count, err := f.countTreasury(t, f.assetID, 60, "7")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	insert := func(position int64, posting, audit any, gap string) error {
		return f.db.Exec(`
			INSERT INTO treasury_counts (
				blockchain_id, chain_asset_id, position, custody_balance, counted, gap, posting_id,
				audit_event_id, console_audit_event_id, reason, created_by
			) VALUES (?, ?, ?, ?::numeric + 1, 1, ?::numeric, ?, ?, ?, 'again', 'owner@example.test')`,
			f.blockchainID, f.assetID, position, gap, gap, posting, audit, f.consoleAudit(t, f.assetID, position, gap)).Error
	}
	assertPostgresRefusal(t, insert(55, *count.PostingID, *count.AuditEventID, "7"), "55000", "is not above the pin")
	// Another adjustment with its own audit event: only its amount differs from the gap.
	other, otherAudit := uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'operator:test', 'treasury.count', 'chain_asset', 'x', clock_timestamp())`,
		otherAudit)
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at
		) SELECT ?, ledger_account_id, blockchain_id, chain_asset_id, 'credit', 3, 'adjustment',
		         'operator_adjustment', ?, 'owner@example.test', clock_timestamp()
		    FROM ledger_postings WHERE id = ?`,
		other, otherAudit, *count.PostingID)
	assertPostgresRefusal(t, insert(70, other, otherAudit, "2"), "23514", "must be the adjustment that credits its gap")
	assertPostgresRefusal(t, insert(75, nil, nil, "2"), "23514", "must be the adjustment that credits its gap")
	testutil.RequireRefusal(t, insert(76, nil, nil, "-1"), "23514", "ck_treasury_counts_amounts", "a negative count")
	// A Count of zero credits nothing: no adjustment and no audit event of its own.
	testutil.RequireRefusal(t, insert(80, other, nil, "0"), "23514", "ck_treasury_counts_amounts",
		"a count of zero with an adjustment")
	testutil.RequireRefusal(t, insert(80, nil, otherAudit, "0"), "23514", "ck_treasury_counts_amounts",
		"a count of zero with an audit event")
	if err := insert(80, nil, nil, "0"); err != nil {
		t.Fatalf("a count of zero: %v", err)
	}
	err = f.db.Exec(`UPDATE treasury_counts SET reason = 'edited' WHERE id = ?`, count.ID).Error
	assertPostgresRefusal(t, err, "55000", "treasury counts are evidence and never change")
	err = f.db.Exec(`DELETE FROM treasury_counts WHERE id = ?`, count.ID).Error
	assertPostgresRefusal(t, err, "55000", "treasury counts are evidence and never change")
}

// Each root posting counts at its own position: the effect's block, the payout's inclusion, the count's reading;
// a reversal chain nets its root to nothing or to itself. Our other address is not the treasury.
// The settled payout lane's network, with its signer as the treasury at index 0 and our other address at 1.
func treasuryOnLane(t *testing.T, lane tronReorgFixture) *treasuryFixture {
	t.Helper()
	f := &treasuryFixture{
		db: lane.db, blockchainID: lane.blockchainID, assetID: lane.assetID, metaID: uuid.New(),
		walletID: uuid.New(), oursWalletID: uuid.New(), stream: "live:tron:canonical:v1",
		blocks: map[int64]uuid.UUID{},
		network: treasuryNetwork{
			namespace: "tron", decimals: 6, treasury: lane.signer.Address(), ours: tronTreasury.ours,
			foreign: tronTreasury.foreign,
		},
	}
	processor, err := NewProcessor(f.db, "treasury-lane-test")
	if err != nil {
		t.Fatal(err)
	}
	f.processor = processor
	if err := f.db.Raw(`
		SELECT head.policy_id, policy.version, policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.blockchainID).Row().Scan(&f.policyID, &f.policyVersion, &f.required); err != nil {
		t.Fatal(err)
	}
	testutil.SeedCustodyRoot(t, f.db, f.metaID, f.blockchainID, f.network.treasury)
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/195h/0h/0/0', now(), now()), (?, ?, ?, 1, 'm/44h/195h/0h/0/1', now(), now())`,
		f.walletID, f.network.treasury, f.metaID, f.oursWalletID, f.network.ours, f.metaID)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 1000 WHERE blockchain_id = ?`, f.blockchainID)
	return f
}

func TestCountedAttributesEachRootToItsPosition(t *testing.T) {
	t.Parallel()
	f := treasuryOnLane(t, seedSettledTronWithdrawal(t))

	post := func(position int64, address, amount string) uuid.UUID {
		id, _ := f.record(t, treasuryTransaction{position: position, effects: []treasuryEffect{{address: address, amount: amount}}})
		f.postAsOurs(t, id)
		return id
	}
	reverse := func(transactionID uuid.UUID) {
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			var root models.LedgerPosting
			if err := tx.Raw(`
				SELECT posting.* FROM ledger_postings posting
				  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
				  JOIN chain_events event ON event.id = effect.event_id
				 WHERE event.chain_transaction_id = ?`, transactionID).Scan(&root).Error; err != nil {
				return err
			}
			leaf, err := lockPostingChainLeaf(tx, root)
			if err != nil {
				return err
			}
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			auditID, err := appendChainEffectCycleAudit(tx, "treasury-attribution-test", transactionID, "tracker", nil,
				"ledger.chain_effects.reversed", "canonical_chain_reorg", now)
			if err != nil {
				return err
			}
			return appendExactPostingReversal(tx, "treasury-attribution-test", leaf, auditID, now)
		}); err != nil {
			t.Fatalf("reverse the posting: %v", err)
		}
	}
	post(10, f.network.treasury, "5")
	post(12, f.network.ours, "3")
	reverse(post(30, f.network.treasury, "7"))
	reapplied := post(32, f.network.treasury, "11")
	reverse(reapplied)
	f.postAsOurs(t, reapplied)

	counted := func(position int64) string {
		t.Helper()
		var evaluation treasurycustody.Evaluation
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			var err error
			evaluation, err = treasurycustody.Evaluate(tx, PostingPaths(), f.blockchainID, f.assetID, position, "")
			return err
		}); err != nil {
			t.Fatalf("evaluate at %d: %v", position, err)
		}
		if !evaluation.Settled() {
			t.Fatalf("position %d is not settled: %s", position, evaluation.Reason)
		}
		return evaluation.TreasuryCounted.String()
	}
	// The fixture's own funding is an adjustment no Count made: it counts at every position.
	for _, want := range []struct {
		position int64
		counted  string
	}{
		{9, "1000"}, {10, "1005"}, {29, "1005"}, {31, "1005"}, {32, "1016"},
		{41, "1016"}, {42, "1013.08"}, {59, "1013.08"},
	} {
		if got := counted(want.position); got != want.counted {
			t.Errorf("counted at %d = %s, want %s", want.position, got, want.counted)
		}
	}

	f.block(t, 60)
	if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
		BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 60, BlockHash: f.blockHash(60),
		Source: treasurycustody.SourceNode, TreasuryBalance: "1100",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.countTreasury(t, f.assetID, 60, "86.92"); err != nil {
		t.Fatalf("count: %v", err)
	}
	for position, want := range map[int64]string{59: "1013.08", 60: "1100", 61: "1100"} {
		if got := counted(position); got != want {
			t.Errorf("after the count, counted at %d = %s, want %s", position, got, want)
		}
	}
}

// A landed payout the ledger has not settled waits; one that paid after its withdrawal failed needs a person, unless the
// landing itself failed or moved nothing: then it posts only its fee.
func TestAPayoutInFlightBlocksTheCountAndNamesItself(t *testing.T) {
	t.Parallel()
	inFlight := func(t *testing.T, lane *tronReorgFixture) {
		lane.transactionID = observeTronInclusion(t, *lane, lane.broadcastPayout(t), 420_000)
	}
	for _, test := range []struct {
		name string
		land func(t *testing.T, lane *tronReorgFixture)
		want string
	}{
		{"landed and unsettled", inFlight, treasurycustody.ReasonPayoutUnsettled},
		{"landed after its withdrawal failed", func(t *testing.T, lane *tronReorgFixture) {
			inFlight(t, lane)
			testutil.PastThePayoutEndingRules(t, lane.db, func(tx *gorm.DB) {
				mustExec(t, tx, `
					UPDATE withdrawals
					   SET status = 'failed', failure_code = 'attempts_exhausted', failure_message = 'it failed',
					       completed_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, lane.withdrawalID)
			})
		}, treasurycustody.ReasonPayoutLandedAfterFailure},
		{"failed on chain", func(t *testing.T, lane *tronReorgFixture) {
			settleTronPayout(t, lane, 42, 420_000, false)
		}, ""},
		{"moved nothing", func(t *testing.T, lane *tronReorgFixture) {
			settleTronPayoutMoving(t, lane, "0")
			writeAsScanner(t, lane.db, lane.blockchainID, lane.payoutMovingAt(t, 45, 420_000, true, "0"))
			lane.confirmAt(t, 45)
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			lane := seedTronNetwork(t)
			test.land(t, &lane)
			f := treasuryOnLane(t, lane)
			var evaluation treasurycustody.Evaluation
			if err := f.db.Transaction(func(tx *gorm.DB) error {
				var err error
				evaluation, err = treasurycustody.Evaluate(tx, PostingPaths(), f.blockchainID, f.assetID, 50, "")
				return err
			}); err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if evaluation.Reason != test.want {
				t.Fatalf("reason = %q, want %q", evaluation.Reason, test.want)
			}
		})
	}
}

// The Tron gate holds back what payouts in flight reserved, and so does the payable the overview reports.
func TestThePayableHoldsBackAPayoutInFlight(t *testing.T) {
	t.Parallel()
	lane := seedTronNetwork(t)
	execution, err := lane.store.Claim(t.Context(), "tron-worker", []uuid.UUID{lane.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the payout: %v", err)
	}
	if _, err := lane.store.PrepareSignedTransaction(t.Context(), execution.Lease, lane.signer,
		tronSigningRequest(time.Minute)); err != nil {
		t.Fatalf("sign the payout: %v", err)
	}
	f := treasuryOnLane(t, lane)
	f.readTreasury(t, f.assetID, 500, "20")
	handler := publicapi.NewTreasuryHandler(f.db, map[uuid.UUID]treasurycustody.PayoutCeiling{
		f.blockchainID: {Fee: bigInt(1_100_000), TokenFee: bigInt(1_100_000), LedgerFee: bigInt(1_100_000)},
	}, PostingPaths())
	// 20 less the 2.5 and 1.1 fee reserved in flight, less the next payout's own 1.1 fee.
	if body := string(getTreasury(t, handler)); !strings.Contains(body, `"payable":"15.3"`) {
		t.Fatalf("overview = %s, want 15.3 payable", body)
	}
	f.readTreasury(t, f.assetID, 600, "2000")
	// The ledger's 1000 less the same 3.6 held, less the fee.
	if body := string(getTreasury(t, handler)); !strings.Contains(body, `"payable":"995.3"`) {
		t.Fatalf("overview = %s, want 995.3 payable", body)
	}
}

// Staked TRX is shown apart. It is never in custody's amount or the gap, and a change of it alone
// keeps the reading's evaluation.
func TestStakedMoneyIsShownApart(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	record := func(position int64, staked string) error {
		t.Helper()
		f.block(t, position)
		return treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
			BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: position, BlockHash: f.blockHash(position),
			Source: treasurycustody.SourceNode, TreasuryBalance: "40", StakedBalance: staked,
		})
	}
	handler := publicapi.NewTreasuryHandler(f.db, nil, PostingPaths())
	if err := record(50, "3562.000000"); err != nil {
		t.Fatalf("record the reading: %v", err)
	}
	f.evaluate(t)
	native, _ := json.Marshal(overviewAsset(t, handler, f.assetID))
	if !strings.Contains(string(native), `"staked":"3562"`) || !strings.Contains(string(native), `"amount":"40"`) ||
		!strings.Contains(string(native), `"gap":"40"`) {
		t.Fatalf("asset = %s, want the 3562 staked apart from the 40 of custody and gap", native)
	}
	if err := record(50, "3000.000001"); err != nil {
		t.Fatalf("record the reading: %v", err)
	}
	if got := f.evaluation(t, f.assetID); !got.Evaluated {
		t.Fatal("a change of the staked amount alone dropped the reading's evaluation")
	}
	if got, _ := json.Marshal(overviewAsset(t, handler, f.assetID).Custody); !strings.Contains(string(got), `"staked":"3000.000001"`) {
		t.Fatalf("custody = %s, want the newer 3000.000001 staked", got)
	}
	if err := record(51, ""); err != nil {
		t.Fatalf("record the reading: %v", err)
	}
	if got := overviewAsset(t, handler, f.assetID).Custody.Staked; got != nil {
		t.Fatalf("staked = %s, want unknown when the reading has none", *got)
	}
	for _, staked := range []string{"-1", "1.0000001", "3 TRX"} {
		if err := record(52, staked); !errors.Is(err, treasurycustody.ErrInvalidReading) {
			t.Errorf("recording %q staked = %v, want an invalid reading", staked, err)
		}
	}
}

// The overview's entry for asset.
func overviewAsset(t *testing.T, handler *publicapi.TreasuryHandler, asset uuid.UUID) treasurycustody.AssetOverview {
	t.Helper()
	body := getTreasury(t, handler)
	var overview struct {
		Networks []treasurycustody.NetworkOverview `json:"networks"`
	}
	if err := json.Unmarshal(body, &overview); err != nil {
		t.Fatal(err)
	}
	for _, network := range overview.Networks {
		for _, entry := range network.Assets {
			if entry.AssetID == asset {
				return entry
			}
		}
	}
	t.Fatalf("overview = %s, want asset %s", body, asset)
	return treasurycustody.AssetOverview{}
}

// The checker's P3: the gates read the chain now. A payout that landed above the reading has left the treasury, so
// the payable leaves it out; a credit above the reading waits for the reading that shows it.
func TestThePayableLeavesOutWhatLeftTheTreasuryAfterItsReading(t *testing.T) {
	t.Parallel()
	f := treasuryOnLane(t, seedSettledTronWithdrawal(t))
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		handler := publicapi.NewTreasuryHandler(runtime, map[uuid.UUID]treasurycustody.PayoutCeiling{
			f.blockchainID: {Fee: bigInt(1_100_000), TokenFee: bigInt(1_100_000), LedgerFee: bigInt(1_100_000)},
		}, PostingPaths())
		// Below the settled 2.5 payout and its 0.42 fee, which landed at 42.
		f.readTreasury(t, f.assetID, 41, "20")
		if got := overviewAsset(t, handler, f.assetID).Payable; got != "15.98" {
			t.Fatalf("payable = %s, want 20 less the 2.92 paid at 42, less the next payout's 1.1 fee", got)
		}
		// A reading at the payout's own block already shows it gone.
		if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
			BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 42, BlockHash: strings.Repeat("5b", 32),
			Source: treasurycustody.SourceNode, TreasuryBalance: "17.08",
		}); err != nil {
			t.Fatal(err)
		}
		if got := overviewAsset(t, handler, f.assetID).Payable; got != "15.98" {
			t.Fatalf("payable = %s, want the reading at the payout's block less the fee alone", got)
		}
		f.readTreasury(t, f.assetID, 60, "17.08")
		if got := overviewAsset(t, handler, f.assetID).Payable; got != "15.98" {
			t.Fatalf("payable = %s, want the reading past the payout less the fee", got)
		}
		credit, _ := f.record(t, treasuryTransaction{position: 70, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "5"},
		}})
		f.postAsOurs(t, credit)
		if got := overviewAsset(t, handler, f.assetID).Payable; got != "15.98" {
			t.Fatalf("payable = %s, want a credit above the reading left out until a reading shows it", got)
		}
	})
}

// Solana's gate pays an SPL token from the treasury's associated token account alone, which no reading records;
// custody sums every token account the treasury owns. So nothing is payable, rather than more than the gate sends.
func TestNoSPLIsPayableWhileItsTokenAccountIsUnread(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, solanaTreasury)
	mint := "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"
	spl := provisioning.DeriveCanonicalAssetID(f.blockchainID, "solana:spl:"+mint)
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, reason_code
		) VALUES (?, ?, ?, ?, 'solana_spl', 'atomic_integer', 6, jsonb_build_object('mint', ?::text), 1, 'pending_validation', 'test')`,
		spl, f.blockchainID, f.coinID, "solana:spl:"+mint, mint)
	for asset, amount := range map[uuid.UUID]string{f.assetID: "1", spl: "3"} {
		audit := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
			VALUES (?, 'admin_user', 'operator:test', 'ledger.adjusted', 'chain_asset', ?, clock_timestamp())`,
			audit, asset.String())
		mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
			uuid.New(), f.blockchainID, asset)
		mustExec(t, f.db, `
			INSERT INTO ledger_postings (
				id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
				role, source_type, audit_event_id, created_by, effective_at
			) SELECT ?, account.id, account.blockchain_id, account.chain_asset_id, 'credit', ?::numeric,
			         'adjustment', 'operator_adjustment', ?, 'owner@example.test', clock_timestamp()
			    FROM ledger_accounts AS account WHERE account.chain_asset_id = ?`,
			uuid.New(), amount, audit, asset)
	}
	f.readTreasury(t, f.assetID, 50, "1")
	f.readTreasury(t, spl, 50, "5")
	handler := publicapi.NewTreasuryHandler(f.db, map[uuid.UUID]treasurycustody.PayoutCeiling{f.blockchainID: {
		Fee: bigInt(5_000), TokenFee: bigInt(5_000 + 2_039_280), LedgerFee: bigInt(5_000), Floor: bigInt(890_880),
	}}, PostingPaths())
	if got := overviewAsset(t, handler, f.assetID).Payable; got != "0.99910412" {
		t.Fatalf("SOL payable = %s, want 1 less its rent-exempt minimum and the fee", got)
	}
	if got := overviewAsset(t, handler, spl).Payable; got != "0" {
		t.Fatalf("SPL payable = %s, want nothing while its associated token account is unread", got)
	}
}

// Bitcoin needs no node: its complete walk's confirmed effects are its custody, read below anything unconfirmed.
func TestBitcoinCustodyIsItsRecordedEffects(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{{address: f.network.treasury, amount: "1"}}})
	f.record(t, treasuryTransaction{position: 20, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-0.3"}, {address: f.network.foreign, amount: "0.2999"},
	}})
	f.record(t, treasuryTransaction{position: 60, stalled: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "5"},
	}})
	f.record(t, treasuryTransaction{position: 70, effects: []treasuryEffect{{address: f.network.treasury, amount: "0.01"}}})
	f.block(t, 59)
	f.requireIdle(t)
	var readings int64
	if err := f.db.Raw(`SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&readings); err != nil || readings != 0 {
		t.Fatalf("%d readings before the walk completed (%v), want none", readings, err)
	}

	f.completeHistory(t, 1, f.assetID)
	f.requireIdle(t)
	position, balance, source := f.custodyRow(t, f.assetID)
	if position != 59 || balance != "0.7" || source != treasurycustody.SourceRecorded {
		t.Fatalf("custody = %d/%s/%s, want 0.7 recorded at 59, below the unconfirmed movement", position, balance, source)
	}
	var block string
	if err := f.db.Raw(`SELECT COALESCE(block_hash, '') FROM treasury_custody WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&block); err != nil || block != f.blockHash(59) {
		t.Fatalf("the custody at 59 names block %q (%v), want %q, by which a reorg of it shows", block, err, f.blockHash(59))
	}
	if got := f.evaluation(t, f.assetID); got.Reason != nil || got.Counted == nil || *got.Counted != "0" {
		t.Fatalf("evaluation = %+v, want settled with nothing counted", got)
	}
	if _, err := f.countTreasury(t, f.assetID, 59, "0.7"); err != nil {
		t.Fatalf("count the recorded custody: %v", err)
	}
}

// What the console reads: custody with our other addresses, the ledger, what a payout can take, and the state.
func TestTheTreasuryOverviewSaysWhatTheCountCanDo(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
	f.depositAddress(t)
	// On the ledger, never read.
	tokenAccount := uuid.New()
	mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
		tokenAccount, f.blockchainID, token)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{{address: f.network.treasury, amount: "40"}}})
	deposit, _ := f.record(t, treasuryTransaction{position: 12, effects: []treasuryEffect{
		{address: f.network.ours, amount: "2", wallet: &f.oursWalletID},
	}})
	f.postAsOurs(t, deposit)
	// Above the reading, so not yet in its custody.
	f.record(t, treasuryTransaction{position: 55, effects: []treasuryEffect{
		{address: f.network.ours, amount: "3", wallet: &f.oursWalletID},
	}})
	f.drain(t)
	f.readTreasury(t, f.assetID, 50, "40")
	f.evaluate(t)

	ceilings := map[uuid.UUID]treasurycustody.PayoutCeiling{f.blockchainID: {
		Fee: bigInt(10_000_000), TokenFee: bigInt(25_000_000), LedgerFee: bigInt(10_000_000),
	}}
	handler := publicapi.NewTreasuryHandler(f.db, ceilings, PostingPaths())
	body := getTreasury(t, handler)
	var overview struct {
		Networks []treasurycustody.NetworkOverview `json:"networks"`
	}
	if err := json.Unmarshal(body, &overview); err != nil {
		t.Fatal(err)
	}
	var native, trc20 *treasurycustody.AssetOverview
	for _, network := range overview.Networks {
		if network.NetworkID != f.blockchainID {
			continue
		}
		for index := range network.Assets {
			switch network.Assets[index].AssetID {
			case f.assetID:
				native = &network.Assets[index]
			case token:
				trc20 = &network.Assets[index]
			}
		}
	}
	if native == nil || trc20 == nil {
		t.Fatalf("overview = %s, want the network's native asset and its token", body)
	}
	if native.GapState != treasurycustody.GapCountable || native.Gap == nil || *native.Gap != "40" ||
		native.Counted == nil || *native.Counted != "0" || native.Custody == nil ||
		native.Custody.Amount != "42" || native.Custody.Deposits != "2" || native.Custody.Treasury != "40" {
		t.Fatalf("native = %+v, want 40 countable of a custody of 40 plus our deposit's 2", native)
	}
	if native.Ledger.Confirmed != "2" || native.Payable != "0" {
		t.Fatalf("native ledger = %+v payable %s, want the deposit's 2 and nothing payable past the 10 TRX fee",
			native.Ledger, native.Payable)
	}
	if trc20.GapState != treasurycustody.GapNotRead || trc20.Custody != nil {
		t.Fatalf("token = %+v, want not read", trc20)
	}

	if _, err := f.countTreasury(t, f.assetID, 50, "40"); err != nil {
		t.Fatalf("count: %v", err)
	}
	f.evaluate(t)
	body = getTreasury(t, handler)
	// The deposit's 2 is on the ledger but not in the treasury, which is what a payout spends.
	if !strings.Contains(string(body), `"gap_state":"none"`) || !strings.Contains(string(body), `"payable":"30"`) ||
		!strings.Contains(string(body), `"by":"owner@example.test"`) {
		t.Fatalf("overview after the count = %s, want no gap, the treasury's 40 less the 10 TRX fee payable, "+
			"and the count", body)
	}
	tokenPayable := func() string {
		var overview struct {
			Networks []treasurycustody.NetworkOverview `json:"networks"`
		}
		if err := json.Unmarshal(getTreasury(t, handler), &overview); err != nil {
			t.Fatal(err)
		}
		for _, network := range overview.Networks {
			for _, asset := range network.Assets {
				if asset.AssetID == token {
					return asset.Payable
				}
			}
		}
		t.Fatal("the overview lost the token")
		return ""
	}
	f.readTreasury(t, token, 50, "5")
	if got := tokenPayable(); got != "0" {
		t.Fatalf("token payable = %s with nothing on its account, want 0", got)
	}
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'operator:test', 'ledger.adjusted', 'chain_asset', 'x', clock_timestamp())`, audit)
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at
		) VALUES (?, ?, ?, ?, 'credit', 3, 'adjustment', 'operator_adjustment', ?, 'owner@example.test',
		          clock_timestamp())`,
		uuid.New(), tokenAccount, f.blockchainID, token, audit)
	if got := tokenPayable(); got != "3" {
		t.Fatalf("token payable = %s with 3 on its account and 5 in the treasury, want 3", got)
	}
	f.readTreasury(t, f.assetID, 60, "39")
	f.evaluate(t)
	if body = getTreasury(t, handler); !strings.Contains(string(body), `"gap_state":"negative"`) {
		t.Fatalf("overview with the ledger above the chain = %s, want a negative gap", body)
	}
	f.record(t, treasuryTransaction{position: 65, stalled: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "1"},
	}})
	f.readTreasury(t, f.assetID, 70, "40")
	if body = getTreasury(t, handler); !strings.Contains(string(body), `"not_settled_reason":"evaluating"`) {
		t.Fatalf("overview before the worker evaluates the reading = %s, want it evaluating", body)
	}
	f.evaluate(t)
	if body = getTreasury(t, handler); !strings.Contains(string(body), `"not_settled_reason":"movement_unconfirmed"`) {
		t.Fatalf("overview with an unconfirmed movement = %s, want it named", body)
	}
}

func getTreasury(t *testing.T, handler *publicapi.TreasuryHandler) []byte {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/api/v1/admin/treasury", nil)
	digest := sha256.Sum256([]byte("treasury-console-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(`[{"id":"console","sha256":%q,"scopes":["admin:chains"]}]`,
		hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate("treasury-console-secret")
	if !ok {
		t.Fatal("the console key did not authenticate")
	}
	request = request.WithContext(apiauth.WithPrincipal(request.Context(), principal))
	response := httptest.NewRecorder()
	if err := handler.Overview(response, request); err != nil {
		t.Fatalf("overview: %v", err)
	}
	if response.Code != http.StatusOK {
		t.Fatalf("overview status %d: %s", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury", "get", "200", response.Body.Bytes())
	return response.Body.Bytes()
}

// The body the handler sent, against the schema the spec documents for it.
func requireTheSpec(t *testing.T, path, method, status string, body []byte) {
	t.Helper()
	doc, err := testutil.LoadOpenAPIDocument("api/fiatless-operator.yaml")
	if err != nil {
		t.Fatal(err)
	}
	paths, _ := doc.Root["paths"].(map[string]any)
	item, _ := paths[path].(map[string]any)
	operation, _ := item[method].(map[string]any)
	responses, _ := operation["responses"].(map[string]any)
	response, _ := responses[status].(map[string]any)
	resolved, err := doc.Resolve(response)
	if err != nil {
		t.Fatal(err)
	}
	content, _ := resolved["content"].(map[string]any)
	media, _ := content["application/json"].(map[string]any)
	schema, _ := media["schema"].(map[string]any)
	if schema == nil {
		t.Fatalf("the spec documents no body for %s %s %s", method, path, status)
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatalf("the body is not JSON: %v", err)
	}
	if problems := doc.Validate(value, schema, "$"); len(problems) > 0 {
		t.Fatalf("%s %s %s breaks the spec:\n%s\n%s", method, path, status, strings.Join(problems, "\n"), body)
	}
}

func bigInt(value int64) *big.Int { return big.NewInt(value) }

// The idle tail evaluates a reading again once its evaluation is 30 seconds old, and not before.
func TestAnEvaluationIsRedoneOnceItIsStale(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	position := int64(treasuryProcessedPosition + 5)
	f.readTreasury(t, f.assetID, position, "5")
	evaluateDue := func() *string {
		t.Helper()
		if err := treasurycustody.EvaluateDue(
			t.Context(), f.db, f.blockchainID, PostingPaths(), f.processor.reorgDepth); err != nil {
			t.Fatalf("evaluate the custody: %v", err)
		}
		return f.evaluation(t, f.assetID).Reason
	}
	if got := evaluateDue(); got == nil || *got != treasurycustody.ReasonNotCovered {
		t.Fatalf("reason = %v above the scanner, want %s", got, treasurycustody.ReasonNotCovered)
	}
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = ? WHERE blockchain_id = ?`,
		position+1, f.blockchainID)
	if got := evaluateDue(); got == nil || *got != treasurycustody.ReasonNotCovered {
		t.Fatalf("reason = %v, want the fresh evaluation kept", got)
	}
	mustExec(t, f.db, `UPDATE treasury_custody SET evaluated_at = evaluated_at - interval '31 seconds'
		WHERE blockchain_id = ?`, f.blockchainID)
	if got := evaluateDue(); got != nil {
		t.Fatalf("reason = %s, want the stale evaluation redone and settled", *got)
	}
}

// A reader that moves the reading while the worker evaluates: the old evaluation must not land on the new one,
// whichever of its position, block or balance moved.
func TestAnEvaluationLandsOnlyOnTheReadingItRead(t *testing.T) {
	t.Parallel()
	for _, move := range []struct {
		name              string
		position          int64
		hash, moved       string
		balance, balance2 string
	}{
		{"a newer position", 50, "", "", "5", "5"},
		{"another block at the position", 50, "canonical", "a-fork's-block", "5", "5"},
		{"another balance at the position", 50, "", "", "5", "6"},
	} {
		t.Run(move.name, func(t *testing.T) {
			f := seedTreasuryNetwork(t, legacyTreasury)
			f.block(t, move.position)
			if move.hash == "canonical" {
				move.hash = f.blockHash(move.position)
			}
			record := func(position int64, hash, balance string) {
				t.Helper()
				if err := treasurycustody.Record(context.Background(), f.db, treasurycustody.Reading{
					BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: position, BlockHash: hash,
					Source: treasurycustody.SourceNode, TreasuryBalance: balance,
				}); err != nil {
					t.Errorf("record the reading: %v", err)
				}
			}
			record(move.position, move.hash, move.balance)
			position := move.position
			if move.name == "a newer position" {
				position = 60
			}
			paths := PostingPaths()
			owned := paths.Owned
			moved := false
			paths.Owned = func(scope string) string {
				if !moved {
					moved = true
					record(position, move.moved, move.balance2)
				}
				return owned(scope)
			}
			if err := treasurycustody.EvaluateDue(
				t.Context(), f.db, f.blockchainID, paths, f.processor.reorgDepth); err != nil {
				t.Fatalf("evaluate: %v", err)
			}
			if !moved {
				t.Fatal("the evaluation never read the owned arms, so the reading never moved under it")
			}
			if got := f.evaluation(t, f.assetID); got.Evaluated {
				t.Fatalf("evaluation = %+v: the old reading's evaluation landed on the moved one", got)
			}
		})
	}
}

// Every writer of the pin and the branch computes this key: a changed one splits the lock during a rolling deploy.
func TestTheCountLockKeyNeverChanges(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	held := f.db.Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := treasurycustody.LockExclusive(held, f.blockchainID); err != nil {
		t.Fatal(err)
	}
	var taken bool
	if err := f.db.Raw(`SELECT pg_try_advisory_xact_lock_shared(hashtextextended('fiatless:treasury_count:' || ?::text, 0))`,
		f.blockchainID).Row().Scan(&taken); err != nil {
		t.Fatal(err)
	}
	if taken {
		t.Fatal("the key 'fiatless:treasury_count:<network>' was free while a Count held its lock: the key changed")
	}
}

func postCount(t *testing.T, handler *publicapi.TreasuryHandler, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/treasury/counts", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	digest := sha256.Sum256([]byte("treasury-console-secret"))
	verifier, err := apiauth.NewVerifier(fmt.Sprintf(`[{"id":"console","sha256":%q,"scopes":["admin:chains"]}]`,
		hex.EncodeToString(digest[:])))
	if err != nil {
		t.Fatal(err)
	}
	principal, _ := verifier.Authenticate("treasury-console-secret")
	// The server's middleware sets both; this router has none.
	request = request.WithContext(reqctx.WithRequestID(
		apiauth.WithPrincipal(request.Context(), principal), "count-endpoint-test"))
	router := routes.NewRouter()
	handler.Register(router)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	return response
}

// The console branches on error.code and shows error.not_settled_reason; the 201 is the count row.
func TestTheCountEndpointAnswersAsTheSpecSays(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	handler := publicapi.NewTreasuryHandler(f.db, nil, PostingPaths())
	stalled, _ := f.record(t, treasuryTransaction{position: 40, stalled: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "2"},
	}})
	f.readTreasury(t, f.assetID, 50, "5")
	bodyOf := func(asset uuid.UUID, position int64, gap string) string {
		return fmt.Sprintf(`{"asset_id":%q,"position":%d,"expected_gap":%q,`+
			`"reason":"topped up from the exchange","console_audit_event_id":%q}`, asset, position, gap,
			f.consoleAudit(t, asset, position, gap))
	}
	body := func(position int64, gap string) string { return bodyOf(f.assetID, position, gap) }
	response := postCount(t, handler, body(50, "5"))
	if response.Code != http.StatusConflict ||
		!strings.Contains(response.Body.String(), `"code":"not_settled"`) ||
		!strings.Contains(response.Body.String(), `"not_settled_reason":"movement_unconfirmed"`) {
		t.Fatalf("status %d %s, want 409 not_settled naming its reason", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury/counts", "post", "409", response.Body.Bytes())

	confirmStalled(t, f, stalled)
	f.readTreasury(t, f.assetID, 60, "5")
	if response = postCount(t, handler, body(60, "5")); response.Code != http.StatusCreated {
		t.Fatalf("status %d %s, want 201", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury/counts", "post", "201", response.Body.Bytes())
	if response = postCount(t, handler, `{"asset_id":"`+f.assetID.String()+`"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("status %d %s, want 400 for a body without its fields", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury/counts", "post", "400", response.Body.Bytes())
	// Zero is a position, so a missing one is refused rather than read as zero.
	unplaced := strings.Replace(body(70, "5"), `"position":70,`, "", 1)
	if response = postCount(t, handler, unplaced); response.Code != http.StatusBadRequest {
		t.Fatalf("status %d %s, want 400 for a body without a position", response.Code, response.Body.String())
	}
	if response = postCount(t, handler, body(70, "-1")); response.Code != http.StatusBadRequest ||
		!strings.Contains(response.Body.String(), `"code":"invalid_request"`) {
		t.Fatalf("status %d %s, want 400 for a negative gap", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury/counts", "post", "400", response.Body.Bytes())
	if response = postCount(t, handler, bodyOf(uuid.New(), 70, "5")); response.Code != http.StatusNotFound {
		t.Fatalf("status %d %s, want 404 for an asset the network does not hold", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury/counts", "post", "404", response.Body.Bytes())
}

// While a confirmed payout is off chain the treasury holds its money again: the evaluation names it and no Count books
// it as new, even where the reorg came while the Count ran. Once it lands again the Count works.
func TestAPayoutOffChainBlocksTheCountUntilItLands(t *testing.T) {
	t.Parallel()
	t.Run("off chain before", func(t *testing.T) {
		lane := seedSettledTronWithdrawal(t)
		f := treasuryOnLane(t, lane)
		projectCanonicalOrphan(t, f.db, lane.transactionID, "reorg-projector")
		f.readTreasury(t, f.assetID, 60, "1100")
		f.evaluate(t)
		if got := f.evaluation(t, f.assetID); got.Reason == nil || *got.Reason != treasurycustody.ReasonPayoutOffChain {
			t.Fatalf("evaluation = %+v, want the payout off chain named", got)
		}
		_, err := f.countTreasury(t, f.assetID, 60, "102.92")
		requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonPayoutOffChain)

		reinclude(t, laneOrphan{db: f.db, withdrawalID: lane.withdrawalID, transactionID: lane.transactionID}, false)
		f.evaluate(t)
		if got := f.evaluation(t, f.assetID); got.Reason != nil {
			t.Fatalf("evaluation = %+v, want none once the payout landed again", got)
		}
		if _, err := f.countTreasury(t, f.assetID, 60, "102.92"); err != nil {
			t.Fatalf("the Count once the payout landed again: %v", err)
		}
	})
	t.Run("off chain during", func(t *testing.T) {
		lane := seedSettledTronWithdrawal(t)
		f := treasuryOnLane(t, lane)
		f.readTreasury(t, f.assetID, 60, "1100")
		paths := PostingPaths()
		owned := paths.Owned
		taken := false
		paths.Owned = func(scope string) string {
			if !taken {
				taken = true
				projectCanonicalOrphan(t, f.db, lane.transactionID, "reorg-projector")
			}
			return owned(scope)
		}
		_, err := ops.CountTreasury(t.Context(), f.db, f.countRequest(t, f.assetID, 60, "102.92"), paths)
		if !taken {
			t.Fatal("the count never read the owned arms, so no reorg came during it")
		}
		requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonPayoutOffChain)
		if got := f.adjustments(t, f.assetID); len(got) != 0 {
			t.Fatalf("adjustments = %q, want none while the payout is off chain", got)
		}
	})
}

// What a reorg gave the treasury back is not new money: a Count waits while a confirmed payout lands again as a failure,
// until a person fails it (which credits it), and while a failed one may charge its fee again or its landing at another
// fee waits for its confirmation.
func TestNoCountBooksWhatAReorgGaveBack(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name                   string
		succeeded              bool
		offChainGap            string
		feeSun                 int64
		landed, unconfirmedGap string
	}{
		{"a confirmed payout that lands again as a failure", true, "2.5", 420_000, "999.58", "2.5"},
		{"a failed payout that lands again cheaper", false, "0.42", 100_000, "999.9", "0.32"},
	} {
		t.Run(test.name, func(t *testing.T) {
			lane := seedTronNetwork(t)
			first := settleTronPayout(t, &lane, 42, 420_000, test.succeeded)
			f := treasuryOnLane(t, lane)
			waits := func(when, balance, gap string) {
				t.Helper()
				f.readTreasury(t, f.assetID, 90, balance)
				f.evaluate(t)
				if got := f.evaluation(t, f.assetID); got.Reason == nil || *got.Reason != treasurycustody.ReasonPayoutOffChain {
					t.Fatalf("%s the evaluation is %+v, want the payout named", when, got)
				}
				_, err := f.countTreasury(t, f.assetID, 90, gap)
				requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonPayoutOffChain)
			}
			lane.rewind(t, first.Block)
			mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 1000 WHERE blockchain_id = ?`, f.blockchainID)
			waits("off chain", "1000", test.offChainGap)
			writeAsScanner(t, f.db, f.blockchainID, lane.payoutAt(t, 70, test.feeSun, false))
			waits("landed and not confirmed", test.landed, test.unconfirmedGap)
			mustExec(t, f.db, `
				UPDATE chain_transactions
				   SET state = 'confirming', current_confirmation_count = 1,
				       remaining_confirmation_count = required_confirmation_count - 1,
				       progress_percent = 100 / required_confirmation_count
				 WHERE id = ?`, lane.transactionID)
			waits("landed and one block deep", test.landed, test.unconfirmedGap)
			lane.confirmAt(t, 70)
			mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 1000 WHERE blockchain_id = ?`, f.blockchainID)
			if test.succeeded {
				waits("landed as a failure", test.landed, test.unconfirmedGap)
				if _, err := opstest.Fail(t, f.db, lane.withdrawalID); err != nil {
					t.Fatalf("fail the payout that paid nobody: %v", err)
				}
			}
			f.readTreasury(t, f.assetID, 90, test.landed)
			f.evaluate(t)
			if got := f.evaluation(t, f.assetID); got.Reason != nil || got.Counted == nil || *got.Counted != test.landed {
				t.Fatalf("the evaluation is %+v, want %s counted, as the chain holds", got, test.landed)
			}
		})
	}
}

// A catch-up and a Count on one network: the Count waits for the catch-up and counts only what it left.
func TestACatchUpAndACountNeverBothCount(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{{address: f.network.treasury, amount: "100"}}})
	f.completeHistory(t, 1, f.assetID)
	f.readTreasury(t, f.assetID, 50, "100")
	request := f.countRequest(t, f.assetID, 50, "100")

	held := f.db.Begin()
	t.Cleanup(func() { held.Rollback() })
	if opened, err := f.processor.openTreasuryGateIn(held, f.blockchainID); err != nil || !opened {
		t.Fatalf("hold the catch-up: opened %t, %v", opened, err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := ops.CountTreasury(context.Background(), f.db, request, PostingPaths())
		result <- err
	}()
	waitForLockWait(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the catch-up: %v", err)
	}
	select {
	case err := <-result:
		requireCountRefusal(t, err, ops.CountNothingToCount, "")
	case <-time.After(30 * time.Second):
		t.Fatal("the count never returned")
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("balance = %s, want the backlog posted once", got)
	}
}

// A reversal below a Count's position reopens a gap the Count cannot take at the same reading.
func TestAGapAtAPinnedReadingWaitsForTheNextOne(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	credit, _ := f.record(t, treasuryTransaction{position: 45, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "1"},
	}})
	f.postAsOurs(t, credit)
	f.readTreasury(t, f.assetID, 50, "5")
	if _, err := f.countTreasury(t, f.assetID, 50, "4"); err != nil {
		t.Fatalf("count: %v", err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var root models.LedgerPosting
		if err := tx.Raw(`
			SELECT posting.* FROM ledger_postings posting
			  JOIN chain_effects effect ON effect.id = posting.chain_effect_id
			  JOIN chain_events event ON event.id = effect.event_id
			 WHERE event.chain_transaction_id = ?`, credit).Scan(&root).Error; err != nil {
			return err
		}
		now, err := dbclock.Wall(tx)
		if err != nil {
			return err
		}
		auditID, err := appendChainEffectCycleAudit(tx, "treasury-pin-test", credit, "tracker", nil,
			"ledger.chain_effects.reversed", "canonical_chain_reorg", now)
		if err != nil {
			return err
		}
		return appendExactPostingReversal(tx, "treasury-pin-test", root, auditID, now)
	}); err != nil {
		t.Fatalf("reverse the credit: %v", err)
	}
	f.evaluate(t)
	handler := publicapi.NewTreasuryHandler(f.db, nil, PostingPaths())
	if body := string(getTreasury(t, handler)); !strings.Contains(body, `"not_settled_reason":"awaiting_new_reading"`) {
		t.Fatalf("overview = %s, want the reopened gap to wait for a newer reading", body)
	}

	// A credit with no position counts everywhere: the ledger passes the pinned reading, which is an alarm.
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'operator:test', 'ledger.adjusted', 'chain_asset', 'x', clock_timestamp())`, audit)
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
			role, source_type, audit_event_id, created_by, effective_at
		) SELECT ?, ledger_account_id, blockchain_id, chain_asset_id, 'credit', 2, 'adjustment',
		         'operator_adjustment', ?, 'owner@example.test', clock_timestamp()
		    FROM ledger_postings WHERE source_type = 'operator_adjustment' AND blockchain_id = ?`,
		uuid.New(), audit, f.blockchainID)
	f.evaluate(t)
	if body := string(getTreasury(t, handler)); !strings.Contains(body, `"gap_state":"negative"`) {
		t.Fatalf("overview = %s, want a ledger above the pinned reading to stay negative", body)
	}
}
