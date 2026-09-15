package confirmationworker

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	assetidentity "fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/xrploutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/ethereum/go-ethereum/crypto"
	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// reorgLane is one settled-withdrawal shape the reorg projection must handle.
// The five here are every lane that re-signs rather than rebroadcasts, plus the
// two SPL variants that differ only in whether the payment opened the
// destination's token account.
type reorgLane struct {
	name  string
	seed  func(*testing.T, bool) laneOrphan
	shape orphanShape
}

// reorgAttempt distinguishes a withdrawal that landed on its first signature
// from one that landed on a re-signature. They are different shapes in the
// database, not the same shape twice: every earlier attempt's reservations stay
// in the table forever, so a projection that reads holds across generations sees
// twice what the payment cost.
type reorgAttempt struct {
	name       string
	resign     bool
	generation int64
}

var reorgAttempts = []reorgAttempt{
	{name: "first attempt", resign: false, generation: 1},
	{name: "second attempt", resign: true, generation: 2},
}

var reorgLanes = []reorgLane{
	{
		name: "tron native",
		seed: seedSettledTronLane,
		shape: orphanShape{
			fencePurposes:   "network_fee,principal",
			settlementRoles: "network_fee,principal",
		},
	},
	{
		name: "solana native",
		seed: func(t *testing.T, resign bool) laneOrphan {
			return seedSettledSolanaLane(t, false, solanaRents(resign, 0)...)
		},
		shape: orphanShape{
			fencePurposes:   "network_fee,principal",
			settlementRoles: "network_fee,principal",
		},
	},
	{
		// The destination already holds the mint, so nothing is created and
		// the shape is the ordinary two. Kept next to the rent-bearing case
		// so a repair that made rent MANDATORY would be caught here.
		name: "solana spl without rent",
		seed: func(t *testing.T, resign bool) laneOrphan {
			return seedSettledSolanaLane(t, true, solanaRents(resign, 0)...)
		},
		shape: orphanShape{
			fencePurposes:   "network_fee,principal",
			settlementRoles: "network_fee,principal",
		},
	},
	{
		name: "solana spl with account rent",
		seed: func(t *testing.T, resign bool) laneOrphan {
			return seedSettledSolanaLane(t, true, solanaRents(resign, destinationRentLamports)...)
		},
		shape: orphanShape{
			fencePurposes:   "account_rent,network_fee,principal",
			settlementRoles: "network_fee,principal,rent",
		},
	},
	{
		name: "xrpl native",
		seed: seedSettledXRPLLane,
		shape: orphanShape{
			fencePurposes:   "network_fee,principal",
			settlementRoles: "network_fee,principal",
		},
	},
}

// TestOutboundReorgProjectsTheMatchedGenerationOnEveryLane is the regression for
// two defects that shared one cause: the projection read a withdrawal's holds
// and settlement roots as if a withdrawal were signed once and cost exactly two
// things.
//
// Neither is true off EVM. Tron, Solana and XRPL re-sign rather than rebroadcast,
// and every earlier attempt's reservations stay in the table forever — so a
// second-attempt payment carried four holds where the loader demanded two and the
// SQL fence guard demanded a fence for all four. And an SPL payment that opens a
// destination token account carries a THIRD hold and a third settlement root for
// its rent, which the fence purpose CHECK could not even name.
//
// Both failed the same way, and it is the worst way available: the projection
// raised inside the canonical scanner's rewind transaction, so the entire rewind
// rolled back. Not the withdrawal — the whole block. The chain could not rewind
// past it again, ever, and every deposit in the same rewind was lost with it.
//
// Each lane below is driven through its own real store: claim, sign, broadcast,
// observe, settle — and for the second attempt, through that lane's own recovery
// path, so the several generations exist because the lane made them.
func TestOutboundReorgProjectsTheMatchedGenerationOnEveryLane(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)
				projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")

				shape := lane.shape
				shape.signingGeneration = attempt.generation
				assertCanonicalOrphan(t, orphan.db, orphan.withdrawalID, shape)
			})
		}
	}
}

// laneOrphan is a settled withdrawal on some chain, ready to be orphaned.
type laneOrphan struct {
	db            *gorm.DB
	withdrawalID  uuid.UUID
	transactionID uuid.UUID
}

// orphanShape is what a projected orphan must own, by name rather than by count.
type orphanShape struct {
	// signingGeneration is the attempt whose holds and roots this case owns. It
	// is the whole point of the repair: on a re-signed withdrawal the other
	// generations' rows are still there and must be left alone.
	signingGeneration int64
	// fencePurposes and settlementRoles are comma-joined and sorted, so the
	// failure message shows what was actually fenced rather than a count.
	fencePurposes   string
	settlementRoles string
}

// projectCanonicalOrphan reverts one settled outbound transaction and projects
// the reorg in the scanner's own transaction, which is where ReverseReorgTx
// really runs — and, crucially, where a projection failure takes the whole
// rewind down with it.
func projectCanonicalOrphan(t *testing.T, db *gorm.DB, transactionID uuid.UUID, workerID string) {
	t.Helper()
	processor, err := NewProcessor(db, workerID)
	if err != nil {
		t.Fatal(err)
	}
	var now time.Time
	if err := db.Raw(`SELECT clock_timestamp()`).Row().Scan(&now); err != nil {
		t.Fatalf("read the database clock: %v", err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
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
		`, now, now, now, transactionID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("revert the transaction: rows=%d", result.RowsAffected)
		}
		if err := processor.ReverseReorgTx(t.Context(), tx, transactionID, now); err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE chain_events
			   SET status = 'orphaned', finality = 'provisional', updated_at = ?
			 WHERE chain_transaction_id = ?
		`, now, transactionID).Error
	}); err != nil {
		t.Fatalf("project the outbound reorg: %v", err)
	}
}

// assertCanonicalOrphan checks the durable consequences, not that a row appeared.
// A case with no reversal is the same silent loss wearing a row.
func assertCanonicalOrphan(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, want orphanShape,
) {
	t.Helper()

	var caseRow struct {
		ID                uuid.UUID `gorm:"column:id"`
		Cases             int64     `gorm:"column:cases"`
		Status            string    `gorm:"column:status"`
		SigningGeneration int64     `gorm:"column:signing_generation"`
		FormerStatus      string    `gorm:"column:former_withdrawal_status"`
	}
	if err := db.Raw(`
		SELECT reorg.id, reorg.status, reorg.former_withdrawal_status,
		       intent.signing_generation,
		       (SELECT count(*) FROM outbound_canonical_reorg_cases other
		         WHERE other.withdrawal_id = reorg.withdrawal_id) AS cases
		  FROM outbound_canonical_reorg_cases reorg
		  JOIN signed_transaction_intents intent
		    ON intent.id = reorg.signed_transaction_intent_id
		 WHERE reorg.withdrawal_id = ?
	`, withdrawalID).Scan(&caseRow).Error; err != nil {
		t.Fatalf("read the reorg case: %v", err)
	}
	if caseRow.ID == uuid.Nil {
		t.Fatal("an orphaned confirmed withdrawal opened no reorg case")
	}
	if caseRow.Cases != 1 || caseRow.Status != "open" || caseRow.FormerStatus != "confirmed" {
		t.Fatalf("reorg case = %+v", caseRow)
	}
	// The case must name the intent that actually landed, which on a re-signed
	// withdrawal is the LATEST generation and never the first.
	if caseRow.SigningGeneration != want.signingGeneration {
		t.Fatalf("case is against signing generation %d, want %d",
			caseRow.SigningGeneration, want.signingGeneration)
	}

	// Every fence names a hold of that generation, and that hold is one the
	// settlement CONSUMED — an earlier attempt's hold is released, so this is
	// what distinguishes the two on lanes that re-sign to the same accounts.
	var fences struct {
		Purposes    *string `gorm:"column:purposes"`
		Unmatched   int64   `gorm:"column:unmatched"`
		Unfrozen    int64   `gorm:"column:unfrozen"`
		Uncovered   int64   `gorm:"column:uncovered"`
		OtherFenced int64   `gorm:"column:other_fenced"`
	}
	if err := db.Raw(`
		SELECT (SELECT string_agg(fence.purpose, ',' ORDER BY fence.purpose)
		          FROM outbound_canonical_reorg_account_fences fence
		         WHERE fence.case_id = ?) AS purposes,
		       (SELECT count(*)
		          FROM outbound_canonical_reorg_account_fences fence
		         WHERE fence.case_id = ?
		           AND NOT EXISTS (
		               SELECT 1 FROM withdrawal_reservations hold
		                WHERE hold.withdrawal_id = ?
		                  AND hold.generation = ?
		                  AND hold.status = 'consumed'
		                  AND hold.project_asset_account_id = fence.project_asset_account_id
		                  AND hold.purpose = fence.purpose
		           )) AS unmatched,
		       (SELECT count(*)
		          FROM outbound_canonical_reorg_account_fences fence
		          JOIN project_asset_accounts account
		            ON account.id = fence.project_asset_account_id
		         WHERE fence.case_id = ?
		           AND (account.status <> 'frozen' OR
		                account.status_reason_code IS DISTINCT FROM ?)) AS unfrozen,
		       (SELECT count(*)
		          FROM withdrawal_reservations hold
		         WHERE hold.withdrawal_id = ?
		           AND hold.generation = ?
		           AND NOT EXISTS (
		               SELECT 1 FROM outbound_canonical_reorg_account_fences fence
		                WHERE fence.case_id = ?
		                  AND fence.project_asset_account_id = hold.project_asset_account_id
		                  AND fence.purpose = hold.purpose
		           )) AS uncovered,
		       (SELECT count(*)
		          FROM outbound_canonical_reorg_account_fences fence
		         WHERE fence.case_id <> ?) AS other_fenced
	`, caseRow.ID, caseRow.ID, withdrawalID, want.signingGeneration, caseRow.ID,
		outboundCanonicalReorgAccountReason, withdrawalID, want.signingGeneration,
		caseRow.ID, caseRow.ID).Scan(&fences).Error; err != nil {
		t.Fatalf("read the fences: %v", err)
	}
	if fences.Purposes == nil || *fences.Purposes != want.fencePurposes {
		got := "<none>"
		if fences.Purposes != nil {
			got = *fences.Purposes
		}
		t.Fatalf("fenced purposes = %s, want %s", got, want.fencePurposes)
	}
	if fences.Unmatched != 0 || fences.Unfrozen != 0 || fences.Uncovered != 0 ||
		fences.OtherFenced != 0 {
		t.Fatalf("fence coverage = %+v, want every fence on a consumed hold of "+
			"generation %d and every such hold fenced", fences, want.signingGeneration)
	}

	// Every settlement debit is reversed exactly once, by a credit of the same
	// amount on the same account, linked to this case.
	type reversalPair struct {
		Role             string          `gorm:"column:role"`
		DebitAmount      decimal.Decimal `gorm:"column:debit_amount"`
		CreditAmount     decimal.Decimal `gorm:"column:credit_amount"`
		CreditDirection  string          `gorm:"column:credit_direction"`
		CreditSource     string          `gorm:"column:credit_source"`
		SameAccount      bool            `gorm:"column:same_account"`
		LinkedToThisCase bool            `gorm:"column:linked_to_this_case"`
		ReversalsOfDebit int64           `gorm:"column:reversals_of_debit"`
		CreditIsReversal bool            `gorm:"column:credit_is_reversal"`
		CreditAudits     int64           `gorm:"column:credit_audit_events"`
	}
	var pairs []reversalPair
	if err := db.Raw(`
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
	`, caseRow.ID, withdrawalID).Scan(&pairs).Error; err != nil {
		t.Fatalf("read the reversal pairs: %v", err)
	}
	roles := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		roles = append(roles, pair.Role)
	}
	if strings.Join(roles, ",") != want.settlementRoles {
		t.Fatalf("reversed settlement roles = %q, want %q",
			strings.Join(roles, ","), want.settlementRoles)
	}
	for _, pair := range pairs {
		if !pair.CreditAmount.Equal(pair.DebitAmount) || pair.CreditDirection != "credit" ||
			pair.CreditSource != "reversal" || !pair.CreditIsReversal ||
			!pair.SameAccount || !pair.LinkedToThisCase ||
			pair.ReversalsOfDebit != 1 || pair.CreditAudits != 1 {
			t.Fatalf("%s reversal = %+v", pair.Role, pair)
		}
	}
	// The amounts must all differ, or a reversal credited to the wrong role
	// would still balance and every assertion above would still pass.
	for index, pair := range pairs {
		for _, other := range pairs[index+1:] {
			if pair.DebitAmount.Equal(other.DebitAmount) {
				t.Fatalf("the fixture's %s and %s are both %s, so a swapped "+
					"reversal would pass", pair.Role, other.Role, pair.DebitAmount)
			}
		}
	}

	var events int64
	if err := db.Raw(`
		SELECT count(*) FROM outbox_events
		 WHERE aggregate_id = ? AND event_type = 'withdrawal.reorg_detected'
	`, withdrawalID.String()).Scan(&events).Error; err != nil {
		t.Fatalf("read the outbox: %v", err)
	}
	if events != 1 {
		t.Fatalf("reorg_detected events = %d, want exactly one", events)
	}
}

// ── Tron ───────────────────────────────────────────────────────────────────

// seedSettledTronLane drives the real Tron lane to a confirmed withdrawal. When
// resign is set it first signs a transaction, has the node reject it, lets the
// reference-block window close and recovers — which is Tron's own re-sign path
// and leaves generation 1's holds released in place.
func seedSettledTronLane(t *testing.T, resign bool) laneOrphan {
	t.Helper()
	fixture := seedTronNetwork(t)

	if resign {
		execution, err := fixture.store.Claim(
			context.Background(), "tron-worker", []uuid.UUID{fixture.blockchainID}, time.Minute)
		if err != nil || execution == nil {
			t.Fatalf("claim the Tron withdrawal: %v", err)
		}
		// A window short enough to close inside the test, and a rejection so the
		// broadcast attempt is closed rather than left in flight.
		prepared, err := fixture.store.PrepareSignedTransaction(
			context.Background(), execution.Lease, fixture.signer, tronSigningRequest(100*time.Millisecond))
		if err != nil {
			t.Fatalf("sign the first Tron attempt: %v", err)
		}
		if _, err := fixture.store.Broadcast(context.Background(), prepared,
			func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
				return tronoutbound.SendRejected, "node-1", nil
			}); err != nil {
			t.Fatalf("reject the first Tron attempt: %v", err)
		}
		waitForTronExpiration(t, fixture.db, fixture.blockchainID, prepared.Expiration)
		if _, err := fixture.store.RecoverNext(context.Background(), "tron-recovery",
			[]uuid.UUID{fixture.blockchainID}, 0); err != nil {
			t.Fatalf("recover the expired Tron attempt: %v", err)
		}
	}

	execution, err := fixture.store.Claim(
		context.Background(), "tron-worker", []uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, tronSigningRequest(time.Minute))
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}

	fixture.txHash = prepared.TxHash
	fixture.transactionID = observeTronInclusion(t, fixture, prepared.TxHash, 420_000)
	if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	assertWithdrawalConfirmed(t, fixture.db, fixture.withdrawalID)
	return laneOrphan{
		db: fixture.db, withdrawalID: fixture.withdrawalID,
		transactionID: fixture.transactionID,
	}
}

func tronSigningRequest(window time.Duration) tronoutbound.SigningRequest {
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	return tronoutbound.SigningRequest{
		Reference:       tronoutbound.ReferenceBlock{Number: 1, ID: reference},
		ExpirationAfter: window,
		MaximumFeeSun:   big.NewInt(1_100_000),
		ProviderID:      "tron-node",
	}
}

// waitForTronExpiration polls the DATABASE clock rather than Go's, then stamps
// the checkpoint's block with it. Since migration 31 the proof reads the CHAIN
// clock, the newest canonical block's block_time, not clock_timestamp(): a
// scanner that has not read past the expiration cannot prove absence. On a
// container the two clocks are not the same clock, so the block is stamped
// from the database's.
func waitForTronExpiration(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, expiration time.Time) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var passed bool
		if err := db.Raw(`SELECT clock_timestamp() > ?`, expiration).Row().Scan(&passed); err != nil {
			t.Fatalf("read the database clock: %v", err)
		}
		if passed {
			if err := db.Exec(`
				UPDATE chain_blocks
				   SET block_time = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints
				              WHERE blockchain_id = ? AND stream = 'live:tron:canonical:v1')`,
				blockchainID).Error; err != nil {
				t.Fatalf("stamp the checkpoint's block past the expiration: %v", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the Tron reference-block window never closed")
}

// ── Solana ─────────────────────────────────────────────────────────────────

// solanaRents repeats one rent across both attempts, which is the ordinary case:
// the destination's token account either exists throughout or does not.
func solanaRents(resign bool, rent int64) []int64 {
	if resign {
		return []int64{rent, rent}
	}
	return []int64{rent}
}

const (
	solanaSourcePubkey      = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	solanaDestinationPubkey = "3n1mGMhVXfgCLZrLTGDFrPeqZKgNBiRLpvSEVh4ANHrY"
	solanaBlockhash         = "EkSnNWid2cvwEVnVx9aBqawnmiCNiDgp3gUdkDPTKN1N"
	// solanaWatermarkSlot is deliberately nothing like the block heights below:
	// a slot and a block height are different counters.
	solanaWatermarkSlot = 500_000
	solanaDecimals      = 9
	// splDecimals is deliberately not nine, so a token amount scaled by the
	// native decimals would be four hundred times the payment.
	splDecimals = 6
	// destinationRentLamports is a cluster's rent-exempt minimum for a 165-byte
	// token account, and roughly four hundred times a signature fee.
	destinationRentLamports int64 = 2_039_280
)

type solanaReorgFixture struct {
	db            *gorm.DB
	store         *solanaoutbound.Store
	signer        *solanaReorgSigner
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	nativeAssetID uuid.UUID
	withdrawalID  uuid.UUID
}

// solanaReorgSigner returns distinct bytes per signing: two signings ARE two
// different transactions, and signed_transaction_intents is unique on the digest.
type solanaReorgSigner struct {
	address string
	seq     byte
}

func (s *solanaReorgSigner) Address() string { return s.address }

func (s *solanaReorgSigner) Sign(solanaoutbound.TransferPlan) (string, string, error) {
	s.seq++
	raw := make([]byte, 64)
	raw[0] = s.seq
	raw[63] = 0x7f
	return base64.StdEncoding.EncodeToString([]byte{1, s.seq}), base58.Encode(raw), nil
}

// seedSettledSolanaLane drives the real Solana lane to a confirmed withdrawal.
//
// rents carries one entry per attempt, in order, and a non-zero entry makes that
// attempt fund a destination token account — the third hold and the third
// settlement root. Two entries means the lane re-signs through its own recovery:
// the blockhash ages out, ingestion has read past the window, and generation 1's
// holds are released and left in place.
//
// The two entries need not agree, and in production they often will not: a token
// account that did not exist when the first attempt was signed may exist by the
// time the second is, because anybody may create it. That is a withdrawal whose
// generations cost DIFFERENT things.
func seedSettledSolanaLane(t *testing.T, spl bool, rents ...int64) laneOrphan {
	t.Helper()
	if len(rents) == 0 || len(rents) > 2 {
		t.Fatalf("a Solana lane fixture needs one rent per attempt, got %d", len(rents))
	}
	fixture := seedSolanaNetwork(t, spl)

	if len(rents) == 2 {
		execution, err := fixture.store.Claim(context.Background(), "solana-worker",
			[]uuid.UUID{fixture.blockchainID}, time.Minute)
		if err != nil || execution == nil {
			t.Fatalf("claim the Solana withdrawal: %v", err)
		}
		prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
			execution.Lease, fixture.signer, solanaSigningRequest(100_000, 100_100, rents[0]))
		if err != nil {
			t.Fatalf("sign the first Solana attempt: %v", err)
		}
		if (rents[0] > 0) != (prepared.RentReservationID != nil) {
			t.Fatalf("first attempt rent hold = %v, want it for rent %d",
				prepared.RentReservationID, rents[0])
		}
		if _, err := fixture.store.Broadcast(context.Background(), prepared,
			func(context.Context, string) (solanaoutbound.SendOutcome, string, error) {
				return solanaoutbound.SendAmbiguous, "", fmt.Errorf("connection reset")
			}); err != nil {
			t.Fatalf("hold the first Solana attempt: %v", err)
		}
		// Past the window, and ingestion has read past it too: the only state in
		// which this lane may conclude the transaction never landed.
		if err := fixture.store.RecoverExpired(context.Background(), "solana-recovery",
			[]uuid.UUID{fixture.blockchainID}, 100_101,
			solanaoutbound.IngestionHorizon{Slot: solanaWatermarkSlot, BlockHeight: 100_101},
			0); err != nil {
			t.Fatalf("recover the expired Solana attempt: %v", err)
		}
	}

	finalRent := rents[len(rents)-1]
	execution, err := fixture.store.Claim(context.Background(), "solana-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Solana withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, fixture.signer, solanaSigningRequest(100_200, 100_300, finalRent))
	if err != nil {
		t.Fatalf("sign the Solana withdrawal: %v", err)
	}
	if (finalRent > 0) != (prepared.RentReservationID != nil) {
		t.Fatalf("settled attempt rent hold = %v, want it for rent %d",
			prepared.RentReservationID, finalRent)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (solanaoutbound.SendOutcome, string, error) {
			return solanaoutbound.SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast the Solana withdrawal: %v", err)
	}
	transactionID := observeSolanaInclusion(t, fixture, prepared.TxHash, prepared.FeeLamports)
	if err := fixture.store.SettleNext(context.Background(), "solana-settler"); err != nil {
		t.Fatalf("settle the Solana withdrawal: %v", err)
	}
	assertWithdrawalConfirmed(t, fixture.db, fixture.withdrawalID)
	return laneOrphan{
		db: fixture.db, withdrawalID: fixture.withdrawalID, transactionID: transactionID,
	}
}

func solanaSigningRequest(height, lastValid uint64, rent int64) solanaoutbound.SigningRequest {
	return solanaoutbound.SigningRequest{
		Window: solanaoutbound.BlockhashWindow{
			Blockhash: solanaBlockhash, CurrentHeight: height,
			LastValidBlockHeight: lastValid,
		},
		FeeLamports: 5000, ProviderID: "solana-rpc",
		DestinationAccountRentLamports: rent,
	}
}

func seedSolanaNetwork(t *testing.T, spl bool) *solanaReorgFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Solana', 'SOL', true)`, coinID, "sol-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Solana reorg test', 'SOL', 'devnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "solana",
		Reference:      "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		NativeDecimals: solanaDecimals, RequiredConfirmations: 1,
		ProvisioningReason: "solana outbound reorg test", VerificationSource: "test",
	}}, "solana-reorg-test"); err != nil {
		t.Fatalf("provision the canonical Solana configuration: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'ed25519', 501, ?, 'm/44h/501h/0h', now(), 'test', 'fixture')`,
		blockchainID, solanaSourcePubkey)

	var nativeAssetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&nativeAssetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	fixture := &solanaReorgFixture{
		db: db, blockchainID: blockchainID, assetID: nativeAssetID,
		nativeAssetID: nativeAssetID,
		signer:        &solanaReorgSigner{address: solanaSourcePubkey},
	}
	seedSolanaCheckpoint(t, fixture)
	seedProjectAssetAccount(t, db, blockchainID, nativeAssetID, "solana-reorg-test")

	revision := int64(1)
	if spl {
		fixture.assetID = seedSPLAsset(t, fixture)
		seedProjectAssetAccount(t, db, blockchainID, fixture.assetID, "solana-reorg-test")
		revision = 2
	}
	fixture.withdrawalID = uuid.New()
	mustExec(t, db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'treasury', 2.5, '2.5', 'address', ?,
			'normal', 'queued', 10, now(), 'solana-reorg-test', now(), now())`,
		fixture.withdrawalID, defaultProjectID, blockchainID, fixture.assetID,
		revision, solanaDestinationPubkey)

	store, err := solanaoutbound.NewStore(db)
	if err != nil {
		t.Fatalf("build the Solana store: %v", err)
	}
	fixture.store = store
	return fixture
}

func seedSolanaCheckpoint(t *testing.T, fixture *solanaReorgFixture) {
	t.Helper()
	hash := "0x" + strings.Repeat("1", 64)
	blockID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, NULL, now(), 'canonical', 'confirmed', now(), now())`,
		blockID, fixture.blockchainID, solanaWatermarkSlot, hash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:solana:canonical:v1', ?, ?, ?, 1, 1, ?, ?,
			now(), clock_timestamp(), false, 0, now(), now())`,
		uuid.New(), fixture.blockchainID, solanaWatermarkSlot+1, blockID, hash,
		solanaWatermarkSlot, hash)
}

// seedSPLAsset publishes an allowlist revision carrying one SPL token AND adopts
// it on the scanner's checkpoint. Publishing without adopting is a chain-wide
// outage in production and, here, a spend gate that refuses every reservation.
func seedSPLAsset(t *testing.T, fixture *solanaReorgFixture) uuid.UUID {
	t.Helper()
	mint := solanago.NewWallet().PublicKey().String()
	identity, err := assetidentity.NewSolanaFungible(
		string(assetidentity.SolanaOriginalTokenProgram), mint)
	if err != nil {
		t.Fatalf("canonical SPL identity: %v", err)
	}
	assetKey := identity.Key().String()
	tokenID := provisioning.DeriveCanonicalAssetID(fixture.blockchainID, assetKey)

	var nativeIdentity, coinID string
	if err := fixture.db.Raw(`
		SELECT identity::text, coin_id::text FROM chain_assets WHERE id = ?
	`, fixture.nativeAssetID).Row().Scan(&nativeIdentity, &coinID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	manifest, err := json.Marshal([]map[string]any{
		{
			"asset_id": fixture.nativeAssetID, "asset_key": "native", "standard": "native",
			"amount_model": "atomic_integer", "decimals": solanaDecimals,
			"identity": json.RawMessage(nativeIdentity),
		},
		{
			"asset_id": tokenID, "asset_key": assetKey, "standard": "solana_spl",
			"amount_model": "atomic_integer", "decimals": splDecimals,
			"identity": identity.IdentityJSON(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(manifest)
	mustExec(t, fixture.db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash,
			created_by, activated_at, created_at
		) VALUES (?, 2, ?::jsonb, 2, ?, 'solana-reorg-test', now(), now() - interval '1 second')`,
		fixture.blockchainID, string(manifest), hex.EncodeToString(sum[:]))
	mustExec(t, fixture.db, `
		INSERT INTO chain_assets (
			id, coin_id, blockchain_id, asset_key, standard, amount_model,
			decimals, identity, registered_revision
		) VALUES (?, ?::uuid, ?, ?, 'solana_spl', 'atomic_integer', ?, ?::jsonb, 2)`,
		tokenID, coinID, fixture.blockchainID, assetKey, splDecimals,
		string(identity.IdentityJSON()))
	mustExec(t, fixture.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verification,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, false, 2, ?,
			'{"source":"test"}'::jsonb, now(), now())`,
		tokenID, fixture.blockchainID, solanaWatermarkSlot)
	mustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints SET allowlist_revision = 2,
		       updated_at = clock_timestamp()
		 WHERE blockchain_id = ?`, fixture.blockchainID)
	return tokenID
}

// observeSolanaInclusion ingests the confirmed transaction with the fee effect
// Solana attributes to its payer.
func observeSolanaInclusion(
	t *testing.T, fixture *solanaReorgFixture, txHash string, feeLamports int64,
) uuid.UUID {
	t.Helper()
	blockHash := "0x" + strings.Repeat("8c", 32)
	blockID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 11, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, fixture.blockchainID, blockHash, "0x"+strings.Repeat("8d", 32))

	policyID, required, version := confirmationPolicyHead(t, fixture.db, fixture.blockchainID)
	feeDisplay := decimal.NewFromInt(feeLamports).Shift(-solanaDecimals).String()
	txID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 11, ?, 'confirmed', true, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, fixture.blockchainID, txHash, blockID, blockHash, solanaSourcePubkey,
		feeDisplay, strconv.FormatInt(feeLamports, 10), policyID, version, required, required)

	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, 11, ?, ?, ?, ?, 'solana_transaction_fee', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, fixture.blockchainID, blockID, blockHash, txID,
		"solana:"+txHash+":fee", txHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), fixture.blockchainID, eventID, "payer:"+solanaSourcePubkey,
		fixture.nativeAssetID, solanaSourcePubkey, feeDisplay,
		"-"+strconv.FormatInt(feeLamports, 10))
	return txID
}

// ── XRPL ───────────────────────────────────────────────────────────────────

const (
	xrplTreasuryAddress    = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	xrplDestinationAddress = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
	xrplDecimals           = 6
)

type xrplReorgFixture struct {
	db           *gorm.DB
	store        *xrploutbound.Store
	signer       *xrplReorgSigner
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
}

// xrplReorgSigner returns a distinct hash per signing, in rippled's UPPERCASE
// bare hex — normalising it is the lane's job, not the signer's.
type xrplReorgSigner struct {
	address string
	seq     int
}

func (s *xrplReorgSigner) Address() string { return s.address }

func (s *xrplReorgSigner) Sign(map[string]any) (string, string, error) {
	s.seq++
	return fmt.Sprintf("120000%02x", s.seq), strings.ToUpper(fmt.Sprintf("%064x", s.seq)), nil
}

// seedSettledXRPLLane drives the real XRPL lane to a confirmed withdrawal. The
// re-sign uses the lane's own requeue-on-rejection: a tem-class rejection proves
// the transaction never applied and never consumed the sequence, so the retry
// re-reads the SAME sequence — which migration 44 admits.
func seedSettledXRPLLane(t *testing.T, resign bool) laneOrphan {
	t.Helper()
	fixture := seedXRPLNetwork(t)

	if resign {
		execution, err := fixture.store.Claim(context.Background(), "xrpl-worker",
			[]uuid.UUID{fixture.blockchainID}, time.Minute)
		if err != nil || execution == nil {
			t.Fatalf("claim the XRPL withdrawal: %v", err)
		}
		prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
			execution.Lease, fixture.signer, xrplSigningRequest(7, 1000))
		if err != nil {
			t.Fatalf("sign the first XRPL attempt: %v", err)
		}
		if _, err := fixture.store.Broadcast(context.Background(), prepared, time.Second,
			func(context.Context, string) (xrploutbound.SendOutcome, string, error) {
				return xrploutbound.SendRejected, "", fmt.Errorf("temMALFORMED")
			}); err != nil {
			t.Fatalf("reject the first XRPL attempt: %v", err)
		}
		mustExec(t, fixture.db, `
			UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
			fixture.withdrawalID)
	}

	execution, err := fixture.store.Claim(context.Background(), "xrpl-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the XRPL withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, fixture.signer, xrplSigningRequest(7, 1005))
	if err != nil {
		t.Fatalf("sign the XRPL withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (xrploutbound.SendOutcome, string, error) {
			return xrploutbound.SendAccepted, "rippled-1", nil
		}); err != nil {
		t.Fatalf("broadcast the XRPL withdrawal: %v", err)
	}
	transactionID := observeXRPLInclusion(t, fixture, prepared.TxHash, prepared.FeeDrops)
	if err := fixture.store.SettleNext(context.Background(), "xrpl-settler"); err != nil {
		t.Fatalf("settle the XRPL withdrawal: %v", err)
	}
	assertWithdrawalConfirmed(t, fixture.db, fixture.withdrawalID)
	return laneOrphan{
		db: fixture.db, withdrawalID: fixture.withdrawalID, transactionID: transactionID,
	}
}

func xrplSigningRequest(sequence, ledger uint32) xrploutbound.SigningRequest {
	return xrploutbound.SigningRequest{
		Account:      xrploutbound.AccountState{Sequence: sequence, ValidatedLedger: ledger},
		LedgerWindow: 20, FeeDrops: 12, ProviderID: "rippled",
	}
}

func seedXRPLNetwork(t *testing.T) *xrplReorgFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'XRP', 'XRP', true)`, coinID, "xrp-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL reorg test', 'XRP', 'testnet')`, blockchainID, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: xrplDecimals, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl outbound reorg test", VerificationSource: "test",
	}}, "xrpl-reorg-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', now(), 'test', 'fixture')`,
		blockchainID, xrplTreasuryAddress)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	hash := "0x" + strings.Repeat("1", 64)
	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 0, ?, NULL, now(), 'canonical', 'confirmed', now(), now())`,
		blockID, blockchainID, hash)
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:xrpl:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID, hash, hash)

	seedProjectAssetAccount(t, db, blockchainID, assetID, "xrpl-reorg-test")

	withdrawalID := uuid.New()
	mustExec(t, db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			destination_tag, fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 12.5, '12.5', 'address', ?,
			42, 'normal', 'queued', 10, now(), 'xrpl-reorg-test', now(), now())`,
		withdrawalID, defaultProjectID, blockchainID, assetID, xrplDestinationAddress)

	store, err := xrploutbound.NewStore(db)
	if err != nil {
		t.Fatalf("build the XRPL store: %v", err)
	}
	return &xrplReorgFixture{
		db: db, store: store, signer: &xrplReorgSigner{address: xrplTreasuryAddress},
		blockchainID: blockchainID, assetID: assetID, withdrawalID: withdrawalID,
	}
}

// observeXRPLInclusion ingests the confirmed transaction with NO fee effect,
// which is what XRPL actually produces on a successful payment: the sender's
// delta is amount+fee as one balance change. The balance-change EVENT is still
// written, because the reorg projection needs the canonical inclusion evidence.
func observeXRPLInclusion(
	t *testing.T, fixture *xrplReorgFixture, txHash string, feeDrops int64,
) uuid.UUID {
	t.Helper()
	blockHash := "0x" + strings.Repeat("7a", 32)
	blockID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 7, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, fixture.blockchainID, blockHash, "0x"+strings.Repeat("7b", 32))

	policyID, required, version := confirmationPolicyHead(t, fixture.db, fixture.blockchainID)
	feeDisplay := decimal.NewFromInt(feeDrops).Shift(-xrplDecimals).String()
	txID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 7, ?, 'confirmed', true, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, fixture.blockchainID, txHash, blockID, blockHash, xrplTreasuryAddress,
		feeDisplay, strconv.FormatInt(feeDrops, 10), policyID, version, required, required)

	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, 7, ?, ?, ?, ?, 'xrpl_balance_change', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		uuid.New(), fixture.blockchainID, blockID, blockHash, txID,
		"xrpl:"+txHash+":payment", txHash)
	return txID
}

// ── shared seeding ─────────────────────────────────────────────────────────

// seedProjectAssetAccount opens one funded project account. The credit is an
// audited operator adjustment because that is the only source that can put a
// balance there without a chain effect behind it.
func seedProjectAssetAccount(
	t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID, actor string,
) {
	t.Helper()
	accountID, auditID := uuid.New(), uuid.New()
	mustExec(t, db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'active', now(), now())`,
		accountID, defaultProjectID, blockchainID, assetID)
	mustExec(t, db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, ?, 'system', ?, 'outbound.balance.adjustment',
			'project_asset_account', ?, '{}'::jsonb, now(), now())`,
		auditID, defaultProjectID, actor, accountID.String())
	mustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 1000::numeric, '1000', 'adjustment',
			'operator_adjustment', ?, ?, now(), now())`,
		uuid.New(), accountID, defaultProjectID, blockchainID, assetID, auditID, actor)
}

func confirmationPolicyHead(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
) (uuid.UUID, int, int) {
	t.Helper()
	var policyID uuid.UUID
	var required, version int
	if err := db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	return policyID, required, version
}

func assertWithdrawalConfirmed(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	var status string
	if err := db.Raw(`SELECT status FROM withdrawals WHERE id = ?`,
		withdrawalID).Row().Scan(&status); err != nil {
		t.Fatalf("read the settled withdrawal: %v", err)
	}
	if status != string(models.WithdrawalStatusConfirmed) {
		t.Fatalf("the fixture withdrawal is %s, want confirmed", status)
	}
}

// seedTronNetwork is everything a Tron withdrawal needs except the signing.
func seedTronNetwork(t *testing.T) tronReorgFixture {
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
	withdrawalID := uuid.New()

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

	seedProjectAssetAccount(t, db, blockchainID, assetID, "tron-reorg-test")
	var accountID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE blockchain_id = ? AND chain_asset_id = ?
	`, blockchainID, assetID).Row().Scan(&accountID); err != nil {
		t.Fatalf("load the funded Tron account: %v", err)
	}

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
	return tronReorgFixture{
		db: db, store: store, signer: signer, blockchainID: blockchainID,
		assetID: assetID, withdrawalID: withdrawalID, accountID: accountID,
	}
}

// TestOutboundReorgResolvesAReappearanceOnEveryLane closes the other half of the
// projection, on the same five lanes and both attempts the orphan matrix covers.
//
// Opening the case is not the whole lane: when the very same signed transaction
// becomes canonical again the case must RESOLVE, and resolution is guarded by a
// count of compensating postings. That count was the literal 2, so a rent-bearing
// withdrawal — three debits reversed, three re-debited — could open a case it
// could never close, and its accounts stayed frozen forever with no operator
// action able to release them. A withdrawal whose accounts are frozen cannot be
// paid and cannot be refunded; it is money that has stopped moving in both
// directions.
//
// The count is the visible symptom of the same mistake the orphan direction had:
// treating "what this withdrawal cost" as a constant rather than as the roots of
// the generation that actually landed. So the reappearance is proved over every
// lane and both attempts, not only over the shape that first broke.
func TestOutboundReorgResolvesAReappearanceOnEveryLane(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)
				projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
				resolveCanonicalReappearance(t, orphan)
				assertCanonicalReappearance(
					t, orphan.db, orphan.withdrawalID,
					len(strings.Split(lane.shape.settlementRoles, ",")))
			})
		}
	}
}

// resolveCanonicalReappearance makes the orphaned transaction canonical again —
// the same transaction, in the same block — and runs the production resolution
// inside one transaction, exactly as the canonical scanner does.
func resolveCanonicalReappearance(t *testing.T, orphan laneOrphan) {
	t.Helper()
	processor, err := NewProcessor(orphan.db, "reorg-projector")
	if err != nil {
		t.Fatal(err)
	}
	// Read from the database, never stamped here: the resolution compares this
	// instant against clock_timestamp() in its own guards, and an application
	// clock a few milliseconds off fails intermittently.
	var now time.Time
	if err := orphan.db.Raw(`SELECT clock_timestamp()`).Row().Scan(&now); err != nil {
		t.Fatalf("read the database clock: %v", err)
	}
	if err := orphan.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE chain_events
			   SET status = 'canonical', finality = 'finalized', updated_at = ?
			 WHERE chain_transaction_id = ?
		`, now, orphan.transactionID).Error; err != nil {
			return err
		}
		result := tx.Exec(`
			UPDATE chain_transactions AS transaction
			   SET state = 'confirmed', reverted_at = NULL, confirmed_at = ?,
			       inclusion_block_id = inclusion.block_id,
			       inclusion_position = inclusion.block_position,
			       inclusion_block_hash = inclusion.block_hash,
			       current_confirmation_count = transaction.required_confirmation_count,
			       remaining_confirmation_count = 0, progress_percent = 100,
			       confirmation_calculated_at = ?, scanner_stale = false,
			       scanner_lag = 0, updated_at = ?
			  FROM (
			       SELECT event.block_id, event.block_position, event.block_hash
			         FROM chain_events event
			        WHERE event.chain_transaction_id = ?
			        LIMIT 1
			  ) AS inclusion
			 WHERE transaction.id = ? AND transaction.state = 'reverted'
		`, now, now, now, orphan.transactionID, orphan.transactionID)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("re-include the transaction: rows=%d", result.RowsAffected)
		}
		var transaction models.ChainTransaction
		if err := tx.First(&transaction, "id = ?", orphan.transactionID).Error; err != nil {
			return err
		}
		return processor.resolveOutboundCanonicalReorg(t.Context(), tx, &transaction, now)
	}); err != nil {
		t.Fatalf("resolve the reappeared withdrawal: %v", err)
	}
}

// assertCanonicalReappearance requires the four things a resolution owes: every
// reversal paired with its own re-debit, no account left frozen, exactly one
// event, and a closed case. `compensations` is how many settlement roots the
// landing generation had — the number the old literal 2 got wrong.
func assertCanonicalReappearance(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, compensations int,
) {
	t.Helper()
	var resolution struct {
		Status      string `gorm:"column:status"`
		Reversals   int64  `gorm:"column:reversals"`
		Redebits    int64  `gorm:"column:redebits"`
		Unpaired    int64  `gorm:"column:unpaired"`
		StillFrozen int64  `gorm:"column:still_frozen"`
		Reconfirmed int64  `gorm:"column:reconfirmed"`
	}
	if err := db.Raw(`
		SELECT reorg.status,
		       (SELECT count(*) FROM outbound_canonical_reorg_posting_links link
		         WHERE link.case_id = reorg.id AND link.role = 'orphan_reversal') AS reversals,
		       (SELECT count(*) FROM outbound_canonical_reorg_posting_links link
		         WHERE link.case_id = reorg.id AND link.role = 'reappearance_redebit') AS redebits,
		       (SELECT count(*)
		          FROM outbound_canonical_reorg_posting_links orphan_link
		         WHERE orphan_link.case_id = reorg.id
		           AND orphan_link.role = 'orphan_reversal'
		           AND NOT EXISTS (
		               SELECT 1
		                 FROM outbound_canonical_reorg_posting_links redebit_link
		                 JOIN project_asset_postings redebit
		                   ON redebit.id = redebit_link.posting_id
		                WHERE redebit_link.case_id = reorg.id
		                  AND redebit_link.role = 'reappearance_redebit'
		                  AND redebit.reverses_posting_id = orphan_link.posting_id
		           )) AS unpaired,
		       (SELECT count(*)
		          FROM outbound_canonical_reorg_account_fences fence
		          JOIN project_asset_accounts account
		            ON account.id = fence.project_asset_account_id
		         WHERE fence.case_id = reorg.id
		           AND account.status <> 'active') AS still_frozen,
		       (SELECT count(*) FROM outbox_events event
		         WHERE event.aggregate_id = reorg.withdrawal_id::text
		           AND event.event_type = 'withdrawal.reconfirmed') AS reconfirmed
		  FROM outbound_canonical_reorg_cases reorg
		 WHERE reorg.withdrawal_id = ?
	`, withdrawalID).Scan(&resolution).Error; err != nil {
		t.Fatalf("read the resolution: %v", err)
	}
	if resolution.Status != "resolved" ||
		resolution.Reversals != int64(compensations) ||
		resolution.Redebits != int64(compensations) ||
		resolution.Unpaired != 0 || resolution.StillFrozen != 0 ||
		resolution.Reconfirmed != 1 {
		t.Fatalf("resolution = %+v, want a resolved case with %d paired "+
			"compensations, released accounts and exactly one reconfirmed event",
			resolution, compensations)
	}
}

// TestOutboundReorgFencesOnlyTheAttemptThatPaid is the case where the two
// generations of one withdrawal cost DIFFERENT things.
//
// The first attempt had to open the destination's token account and held its
// rent. That attempt expired without landing, and by the time the retry was
// signed the account existed — anybody may create it — so the transaction that
// actually landed paid no rent at all. Generation 1 therefore leaves an
// account_rent hold behind that generation 2 has no counterpart for.
//
// Reading the holds across all generations makes that withdrawal unprojectable:
// the case must fence a purpose it never spent, and the fence guard is deferred,
// so the refusal arrives at COMMIT and takes the scanner's whole rewind with it.
func TestOutboundReorgFencesOnlyTheAttemptThatPaid(t *testing.T) {
	orphan := seedSettledSolanaLane(t, true, destinationRentLamports, 0)

	// The fixture is only interesting if the two generations really do differ.
	var purposes string
	if err := orphan.db.Raw(`
		SELECT string_agg(hold.generation || ':' || hold.purpose, ' ' ORDER BY hold.generation, hold.purpose)
		  FROM withdrawal_reservations hold WHERE hold.withdrawal_id = ?
	`, orphan.withdrawalID).Row().Scan(&purposes); err != nil {
		t.Fatalf("read the holds: %v", err)
	}
	if purposes != "1:account_rent 1:network_fee 1:principal "+
		"2:network_fee 2:principal" {
		t.Fatalf("holds = %q, want a rent-bearing first attempt and a rent-free second", purposes)
	}

	projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
	assertCanonicalOrphan(t, orphan.db, orphan.withdrawalID, orphanShape{
		signingGeneration: 2,
		fencePurposes:     "network_fee,principal",
		settlementRoles:   "network_fee,principal",
	})

	// And the database refuses to be talked into the other reading. This fence
	// names the abandoned attempt's rent hold: a real reservation, on an account
	// this case has already frozen, for a purpose the case may carry — and still
	// money this transaction never spent.
	var fence struct {
		CaseID    uuid.UUID `gorm:"column:case_id"`
		ProjectID uuid.UUID `gorm:"column:project_id"`
		ChainID   uuid.UUID `gorm:"column:blockchain_id"`
		AssetID   uuid.UUID `gorm:"column:chain_asset_id"`
		AccountID uuid.UUID `gorm:"column:project_asset_account_id"`
	}
	if err := orphan.db.Raw(`
		SELECT reorg.id AS case_id, hold.project_id, hold.blockchain_id,
		       hold.chain_asset_id, hold.project_asset_account_id
		  FROM outbound_canonical_reorg_cases reorg
		  JOIN withdrawal_reservations hold
		    ON hold.withdrawal_id = reorg.withdrawal_id
		 WHERE reorg.withdrawal_id = ? AND hold.purpose = 'account_rent'
	`, orphan.withdrawalID).Scan(&fence).Error; err != nil {
		t.Fatalf("read the abandoned rent hold: %v", err)
	}
	if fence.CaseID == uuid.Nil || fence.AccountID == uuid.Nil {
		t.Fatalf("the fixture lost its abandoned rent hold: %+v", fence)
	}
	err := orphan.db.Exec(`
		INSERT INTO outbound_canonical_reorg_account_fences (
			case_id, project_asset_account_id, project_id, blockchain_id,
			chain_asset_id, purpose, created_at
		) VALUES (?, ?, ?, ?, ?, 'account_rent', clock_timestamp())`,
		fence.CaseID, fence.AccountID, fence.ProjectID, fence.ChainID,
		fence.AssetID).Error
	assertPostgresRefusal(t, err, "23514",
		"canonical reorg account fence must own a withdrawal reservation")
}

// assertPostgresRefusal insists on WHICH refusal. A negative database test that
// only checks "the write failed" passes on a misspelled column name.
func assertPostgresRefusal(t *testing.T, err error, code, message string) {
	t.Helper()
	if err == nil {
		t.Fatalf("the write was admitted, want refusal %s %q", code, message)
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Fatalf("refused with %v, want a PostgreSQL error", err)
	}
	if postgresError.Code != code || !strings.Contains(postgresError.Message, message) {
		t.Fatalf("refused with SQLSTATE %s %q, want %s containing %q",
			postgresError.Code, postgresError.Message, code, message)
	}
}
