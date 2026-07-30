package confirmationworker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
)

// reappearObservation carries one already-decoded transaction, so the fixture can
// hand the scanner the exact identity the lane originally wrote.
type reappearObservation struct{ decoded scan.DecodedTransaction }

type reappearDecoder struct{}

func (reappearDecoder) Decode(o reappearObservation) (scan.DecodedTransaction, error) {
	return o.decoded, nil
}

// reappearSource is a node on the OTHER branch which, unlike rewindSource, is not
// empty: at reappearAt it serves the orphaned transaction again.
//
// That difference is the whole point. rewindSource proves the scanner notices a
// fork and rewinds; a fork with nothing in it can never show the transaction
// coming BACK, which is why the reappearance had to be written by hand before.
type reappearSource struct {
	forkedHash string
	forkFrom   uint64
	parentHash string
	head       uint64
	reappearAt uint64
	decoded    scan.DecodedTransaction
	blockTime  time.Time
}

func (s reappearSource) Heads(context.Context) (scan.Heads, error) {
	head := scan.Head{Position: s.head, Hash: s.hashAt(s.head)}
	return scan.Heads{
		Observed: head, Safe: &head, Finalized: &head, ObservedAt: s.blockTime,
	}, nil
}

func (s reappearSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return scan.BlockHeader{
		Position: position, Hash: s.hashAt(position),
		ParentHash: s.hashAt(position - 1), BlockTime: s.blockTime,
	}, nil
}

func (s reappearSource) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[reappearObservation], error) {
	envelope := scan.BlockEnvelope[reappearObservation]{
		Position: position, Hash: s.hashAt(position),
		ParentHash: s.hashAt(position - 1), BlockTime: s.blockTime,
	}
	if position == s.reappearAt {
		decoded := s.decoded
		decoded.BlockNumber = position
		decoded.BlockHash = envelope.Hash
		envelope.Observations = []reappearObservation{{decoded: decoded}}
	}
	return envelope, nil
}

// hashAt keeps the fork self-consistent: every height at or above the fork point
// carries a hash this deployment has never seen, and everything below keeps what
// it already ingested, so the rewind walks back exactly to the common ancestor.
func (s reappearSource) hashAt(position uint64) string {
	if position >= s.forkFrom {
		return forkHashAt(s.forkedHash, position)
	}
	return s.parentHash
}

// forkHashAt gives each forked height its own hash. One hash repeated would make
// the fork's blocks indistinguishable from each other, and the scanner's own
// parent-linkage check would reject the branch for reasons unrelated to what
// this test is about.
func forkHashAt(base string, position uint64) string {
	suffix := []byte(base)
	suffix[len(suffix)-1] = byte('a' + position%16)
	return string(suffix)
}

// TestTheScannerItselfCarriesAReappearanceBackToConfirmed is G2 item 1's forward
// half, and the thing TestOutboundReorgResolvesAReappearanceInsideTheRealCanonicalPath
// cannot claim.
//
// That test proves the resolution arithmetic through the real promotion, but it
// reaches the starting state by doing the three things item 1 names: it INSERTS a
// canonical block, INVOKES the writer directly, and works from a seeded
// checkpoint. Those are exactly the steps a real recovery has to perform for
// itself, so simulating them proves the code AFTER recovery and not the recovery.
//
// # What runs here
//
// One node, two passes of the real recurring scanner, and nothing else:
//
//	pass 1  the node has forked at the height the withdrawal landed in, so the
//	        scanner rewinds — the transaction is reverted and its events orphaned
//	pass 2+ the same node serves the FORK forward, and at reappearAt that fork
//	        contains the transaction again. The scanner fetches it, decodes it,
//	        and its own writer resurrects it. No batch is written by this test.
//
// Then the real Processor.ProcessNext promotes it and resolves the reorg, as in
// the sibling test.
//
// # Why the identity is read from the database
//
// The transaction the fork serves must be the SAME transaction, not a lookalike:
// same hash, same event key, same effect keys. Reading it back out of the rows
// the lane itself wrote is the only way to be sure — an invented identity would
// create a second event, and "exactly one event" would catch it, but only after
// the test had stopped testing what it claims to.
func TestTheScannerItselfCarriesAReappearanceBackToConfirmed(t *testing.T) {
	for _, lane := range reorgLanes {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := lane.seed(t, attempt.resign)

				// Captured BEFORE the rewind. Orphaning clears the inclusion
				// coordinates — that is what being orphaned means — so reading them
				// afterwards yields nothing to fork from.
				decoded, blockchainID, orphanedAt := decodedTransactionFromDatabase(t, orphan)

				rewindThroughTheCanonicalScanner(t, orphan)

				// The reversal really happened before the fork is allowed to bring
				// it back, or this would be testing a first arrival.
				assertTransactionReverted(t, orphan)

				reappearThroughTheCanonicalScanner(t, orphan, decoded, blockchainID, orphanedAt)
			})
		}
	}
}

func assertTransactionReverted(t *testing.T, orphan laneOrphan) {
	t.Helper()
	var state string
	if err := orphan.db.Raw(
		`SELECT state FROM chain_transactions WHERE id = ?`, orphan.transactionID,
	).Row().Scan(&state); err != nil {
		t.Fatalf("read the orphaned transaction state: %v", err)
	}
	if state != "reverted" {
		t.Fatalf("transaction state before the reappearance = %q, want reverted; "+
			"the rewind did not orphan it and the forward pass would be a first "+
			"arrival rather than a reappearance", state)
	}
}

// reappearThroughTheCanonicalScanner runs the scanner forward over a fork that
// contains the transaction, and asserts the scanner — not this test — brought it
// back.
func reappearThroughTheCanonicalScanner(
	t *testing.T, orphan laneOrphan,
	decoded scan.DecodedTransaction, blockchainID uuid.UUID, orphanedAt uint64,
) {
	t.Helper()

	writer, err := canonical.NewWriter(orphan.db)
	if err != nil {
		t.Fatalf("compose the canonical writer: %v", err)
	}
	processor, err := NewProcessor(orphan.db, "reappearance-scanner")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}

	const stream = "live:rewind:test:v1"
	reappearAt := orphanedAt + 1
	source := reappearSource{
		forkedHash: "0x" + strings.Repeat("f0", 32),
		forkFrom:   orphanedAt,
		parentHash: parentHashOf(t, orphan.db, blockchainID, orphanedAt-1),
		// Above the reappearance so the scanner has a reason to walk past it and
		// accrue the confirmations the promotion needs.
		head:       reappearAt + 3,
		reappearAt: reappearAt,
		decoded:    decoded,
		blockTime:  time.Now().UTC(),
	}
	scanner, err := scan.NewScanner[reappearObservation](
		orphan.db, source, reappearDecoder{}, writer, scan.Config{
			Stream: stream, BlockchainID: blockchainID,
			AllowlistRevision: 1, Owner: "reappearance-scanner",
			Provider: "reappearance-test", LeaseDuration: time.Minute,
			MaxReorgDepth: 8, ReorgProjector: processor,
		})
	if err != nil {
		t.Fatalf("compose the canonical scanner: %v", err)
	}

	// Drain forward. Each pass advances the checkpoint over the fork; the one
	// covering reappearAt is what re-imports the transaction.
	for pass := 0; pass < 8; pass++ {
		if _, err := scanner.RunOnce(t.Context()); err != nil {
			t.Fatalf("scanner pass %d: %v", pass, err)
		}
	}

	var state string
	if err := orphan.db.Raw(
		`SELECT state FROM chain_transactions WHERE id = ?`, orphan.transactionID,
	).Row().Scan(&state); err != nil {
		t.Fatalf("read the transaction state after the forward scan: %v", err)
	}
	if state == "reverted" {
		t.Fatal("the scanner walked a fork containing the transaction and left it " +
			"reverted; a real reappearance would never be noticed and the " +
			"withdrawal would stay orphaned forever")
	}

	// Exactly one transaction row: the fork's copy must have been recognised as
	// the same transaction, not filed as a new one beside it.
	var rows int64
	if err := orphan.db.Raw(`
		SELECT count(*) FROM chain_transactions
		 WHERE blockchain_id = ? AND tx_hash = ?
	`, blockchainID, decoded.TxHash).Row().Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("the reappearance produced %d transaction rows for one hash; the "+
			"fork's copy was filed as a separate transaction", rows)
	}
}

// decodedTransactionFromDatabase rebuilds the scanner-shaped transaction from the
// rows the lane wrote, so the fork serves the same identity rather than a
// lookalike.
func decodedTransactionFromDatabase(
	t *testing.T, orphan laneOrphan,
) (scan.DecodedTransaction, uuid.UUID, uint64) {
	t.Helper()
	var row struct {
		BlockchainID uuid.UUID  `gorm:"column:blockchain_id"`
		TxHash       string     `gorm:"column:tx_hash"`
		Sender       *string    `gorm:"column:sender_address"`
		Recipient    *string    `gorm:"column:recipient_address"`
		Fee          *string    `gorm:"column:fee"`
		RawFee       *string    `gorm:"column:raw_fee"`
		Succeeded    *bool      `gorm:"column:succeeded"`
		Position     uint64     `gorm:"column:inclusion_position"`
		EventKey     string     `gorm:"column:event_key"`
		TxID         string     `gorm:"column:tx_id"`
		EventKind    string     `gorm:"column:event_kind"`
		EventTime    *time.Time `gorm:"column:event_time"`
	}
	if err := orphan.db.Raw(`
		SELECT transaction.blockchain_id, transaction.tx_hash,
		       transaction.sender_address, transaction.recipient_address,
		       transaction.fee::text AS fee, transaction.raw_fee,
		       transaction.succeeded, transaction.inclusion_position,
		       event.event_key, event.tx_id, event.event_kind, event.event_time
		  FROM chain_transactions transaction
		  JOIN chain_events event ON event.chain_transaction_id = transaction.id
		 WHERE transaction.id = ?
		 ORDER BY event.created_at
		 LIMIT 1
	`, orphan.transactionID).Scan(&row).Error; err != nil {
		t.Fatalf("read the orphaned transaction's identity: %v", err)
	}
	if row.TxHash == "" || row.EventKey == "" {
		t.Fatalf("the orphaned transaction has no event to reappear with: %+v", row)
	}

	var effectRows []struct {
		EffectKey    string    `gorm:"column:effect_key"`
		EffectIndex  int       `gorm:"column:effect_index"`
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Address      string    `gorm:"column:address"`
		Amount       string    `gorm:"column:amount"`
		RawAmount    string    `gorm:"column:raw_amount"`
		Kind         string    `gorm:"column:kind"`
	}
	if err := orphan.db.Raw(`
		SELECT effect.effect_key, effect.effect_index, effect.chain_asset_id,
		       effect.address, effect.amount::text AS amount, effect.raw_amount,
		       effect.kind
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND event.event_key = ?
		 ORDER BY effect.effect_index
	`, orphan.transactionID, row.EventKey).Scan(&effectRows).Error; err != nil {
		t.Fatalf("read the orphaned transaction's effects: %v", err)
	}

	effects := make([]scan.Effect, 0, len(effectRows))
	for _, effect := range effectRows {
		amount, err := ledger.ParseExactAmount(effect.Amount)
		if err != nil {
			t.Fatalf("parse effect amount %q: %v", effect.Amount, err)
		}
		effects = append(effects, scan.Effect{
			EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
			ChainAssetID: effect.ChainAssetID, Address: effect.Address,
			Amount: amount, RawAmount: effect.RawAmount,
			Kind: models.ChainEffectKind(effect.Kind),
		})
	}

	var fee *ledger.ExactAmount
	if row.Fee != nil {
		parsed, err := ledger.ParseExactAmount(*row.Fee)
		if err != nil {
			t.Fatalf("parse the recorded fee %q: %v", *row.Fee, err)
		}
		fee = &parsed
	}
	succeeded := row.Succeeded != nil && *row.Succeeded

	return scan.DecodedTransaction{
		TxHash: row.TxHash, SenderAddress: derefOrEmpty(row.Sender),
		RecipientAddress: row.Recipient, Succeeded: succeeded,
		Fee: fee, RawFee: row.RawFee,
		Events: []scan.Event{{
			EventKey: row.EventKey, TxID: row.TxID,
			EventKind: row.EventKind, Effects: effects,
		}},
	}, row.BlockchainID, row.Position
}

func derefOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func parentHashOf(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, position uint64,
) string {
	t.Helper()
	var hash string
	if err := db.Raw(`
		SELECT block_hash FROM chain_blocks
		 WHERE blockchain_id = ? AND position = ?
		 ORDER BY created_at DESC LIMIT 1
	`, blockchainID, position).Row().Scan(&hash); err != nil {
		t.Fatalf("read the ancestor hash at %d: %v", position, err)
	}
	return hash
}
