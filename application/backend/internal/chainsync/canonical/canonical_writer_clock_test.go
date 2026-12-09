package canonical_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical/canonicaltest"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type writerStamp struct {
	Name  string    `gorm:"column:name"`
	Stamp time.Time `gorm:"column:stamp"`
	Now   time.Time `gorm:"column:now"`
}

// Rows of (name, stamp), read with the database clock of the pool the writer used.
func readWriterStamps(t *testing.T, db *gorm.DB, query string, args ...any) []writerStamp {
	t.Helper()
	var stamps []writerStamp
	if err := db.Raw(`SELECT stamps.name, stamps.stamp, clock_timestamp() AS now FROM (`+query+`) AS stamps`, args...).
		Scan(&stamps).Error; err != nil {
		t.Fatal(err)
	}
	if len(stamps) == 0 {
		t.Fatal("no stamps read")
	}
	return stamps
}

// One write is one database instant: every stamp equals the first, at most a minute before the database's clock.
func wantOneDatabaseInstant(t *testing.T, write string, stamps []writerStamp) {
	t.Helper()
	first := stamps[0]
	if age := first.Now.Sub(first.Stamp); age < 0 || age > time.Minute {
		t.Errorf("%s: %s is %s from the database clock: stamped by the host's clock", write, first.Name, -age)
	}
	for _, stamp := range stamps[1:] {
		if !stamp.Stamp.Equal(first.Stamp) {
			t.Errorf("%s: %s = %s, but %s = %s: one write, two clocks", write, stamp.Name, stamp.Stamp, first.Name, first.Stamp)
		}
	}
}

// As the runtime role, against a database whose clock is an hour off this host's either way: the confirmation
// worker and the rewind stamp the database's clock, and CHECKs compare their stamps with the writer's created_at.
func TestCanonicalWriterStampsEveryRowFromTheDatabaseClock(t *testing.T) {
	t.Parallel()
	for name, skew := range map[string]time.Duration{"host ahead": -time.Hour, "host behind": time.Hour} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			owner := testutil.NewPostgresDB(t)
			network := canonicaltest.NewNetwork(t, owner, "writer-db-clock")
			from, to := "0x"+strings.Repeat("31", 20), "0x"+strings.Repeat("32", 20)
			network.SeedWallet(t, to, true)
			const stream = "live:evm:canonical:v1"
			testutil.MustExec(t, owner, `
				INSERT INTO chain_sync_checkpoints (
					id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
					version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
					scanner_stale, scanner_lag, created_at, updated_at
				) VALUES (?, ?, ?, 101, ?, ?, 1, 1, 100, ?, now(), now(), false, 0, now(), now())`,
				uuid.New(), network.BlockchainID, stream, network.BlockID, network.BlockHash, network.BlockHash)
			db := testutil.SkewedClockDB(t, owner, testutil.PostgresRuntimeRole, skew)
			writer, err := canonical.NewWriter(db,
				canonical.WithAddressMode(network.BlockchainID, canonical.AddressCaseInsensitive))
			if err != nil {
				t.Fatal(err)
			}
			processor, err := confirmationworker.NewProcessor(db, "writer-db-clock")
			if err != nil {
				t.Fatal(err)
			}

			// A history page first: no block, no outcome, no fee.
			history := network.TransferBatch(t, "73", 3, from, to, "1000000000000000000")
			history.Source, history.Provider = models.ChainEventSourceIndexer, "indexer-db-clock"
			history.Status, history.ObservedAt = models.ChainEventStatusObserved, time.Time{}
			history.Transactions[0].Block.ID, history.Transactions[0].Succeeded = nil, nil
			history.Transactions[0].Events[0].ObservationKey = "history:" + history.Transactions[0].Events[0].EventKey
			if _, err := writer.Write(ctx, history); err != nil {
				t.Fatalf("write the history page: %v", err)
			}
			inserted := readWriterStamps(t, db, `
				SELECT 'chain_transactions.created_at' AS name, created_at AS stamp FROM chain_transactions WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_transactions.updated_at', updated_at FROM chain_transactions WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_transactions.confirmation_calculated_at', confirmation_calculated_at
				            FROM chain_transactions WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_events.created_at', created_at FROM chain_events WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_events.updated_at', updated_at FROM chain_events WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_effects.created_at', created_at FROM chain_effects WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_event_observations.first_observed_at', first_observed_at
				            FROM chain_event_observations WHERE blockchain_id = @b
				UNION ALL SELECT 'ledger_chain_transaction_roles.created_at', created_at
				            FROM ledger_chain_transaction_roles WHERE blockchain_id = @b`,
				map[string]any{"b": network.BlockchainID})
			if len(inserted) != 9 {
				t.Fatalf("read %d insert stamps, want 9 (two effects and an owned deposit's role)", len(inserted))
			}
			if err := processor.ProcessNext(ctx, network.BlockchainID, stream); err != nil {
				t.Fatalf("the confirmation worker refused the writer's row: %v", err)
			}
			wantOneDatabaseInstant(t, "insert", inserted)

			// The node's block anchors it and brings the receipt outcome and the fee.
			live := network.TransferBatch(t, "73", 3, from, to, "1000000000000000000")
			live.ObservedAt = time.Time{}
			fee, err := ledger.ExactAmountFromAtomic(big.NewInt(21000), 18)
			if err != nil {
				t.Fatal(err)
			}
			rawFee := "21000"
			live.Transactions[0].Fee, live.Transactions[0].RawFee = &fee, &rawFee
			live.Transactions[0].Events[0].ObservationKey = "live:" + live.Transactions[0].Events[0].EventKey
			if _, err := writer.Write(ctx, live); err != nil {
				t.Fatalf("write the node's block: %v", err)
			}
			wantOneDatabaseInstant(t, "anchor", readWriterStamps(t, db, `
				SELECT 'chain_transactions.updated_at' AS name, updated_at AS stamp
				  FROM chain_transactions WHERE blockchain_id = @b AND inclusion_block_id IS NOT NULL
				   AND succeeded AND fee IS NOT NULL
				UNION ALL SELECT 'chain_events.updated_at', updated_at FROM chain_events WHERE blockchain_id = @b
				UNION ALL SELECT 'live chain_event_observations.first_observed_at', first_observed_at
				            FROM chain_event_observations WHERE blockchain_id = @b AND provider = 'geth:test'`,
				map[string]any{"b": network.BlockchainID}))

			// The rewind reverts it on the database's clock, and the node re-includes it at block 101.
			testutil.MustExec(t, db, `
				WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
				UPDATE chain_events SET status = 'orphaned', updated_at = db_time.now
				  FROM db_time WHERE blockchain_id = ?`, network.BlockchainID)
			testutil.MustExec(t, db, `
				WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
				UPDATE chain_transactions
				   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
				       inclusion_block_hash = NULL, current_confirmation_count = 0,
				       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
				       required_position = NULL, processed_position = NULL, scanner_stale = true, scanner_lag = NULL,
				       confirmation_calculated_at = db_time.now, reverted_at = db_time.now, updated_at = db_time.now
				  FROM db_time WHERE blockchain_id = ?`, network.BlockchainID)
			now := time.Now().UTC().Truncate(time.Microsecond)
			testutil.MustExec(t, owner, `UPDATE chain_blocks SET status = 'orphaned', updated_at = ? WHERE id = ?`,
				now, network.BlockID)
			newBlockID, newBlockHash, parentHash := uuid.New(), "0x"+strings.Repeat("ef", 32), "0x"+strings.Repeat("01", 32)
			if err := owner.Omit(clause.Associations).Create(&models.ChainBlock{
				ID: newBlockID, BlockchainID: network.BlockchainID, Position: 101,
				BlockHash: &newBlockHash, ParentHash: &parentHash, BlockTime: &now,
				Status:   models.ChainBlockStatusCanonical,
				Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
			}).Error; err != nil {
				t.Fatal(err)
			}
			reincluded := network.TransferBatch(t, "73", 1, from, to, "1000000000000000000")
			reincluded.ObservedAt = time.Time{}
			reincluded.Transactions[0].Fee, reincluded.Transactions[0].RawFee = &fee, &rawFee
			reincluded.Transactions[0].Block = canonical.BlockReference{ID: &newBlockID, Position: 101, Hash: newBlockHash}
			reincluded.Transactions[0].Events[0].ObservationKey = newBlockHash + ":" + reincluded.Transactions[0].Events[0].EventKey
			if _, err := writer.Write(ctx, reincluded); err != nil {
				t.Fatalf("write the re-inclusion: %v", err)
			}
			wantOneDatabaseInstant(t, "re-inclusion", readWriterStamps(t, db, `
				SELECT 'chain_transactions.confirmation_calculated_at' AS name, confirmation_calculated_at AS stamp
				  FROM chain_transactions WHERE blockchain_id = @b AND state = 'detected' AND inclusion_position = 101
				UNION ALL SELECT 'chain_transactions.updated_at', updated_at FROM chain_transactions WHERE blockchain_id = @b
				UNION ALL SELECT 'chain_events.updated_at', updated_at FROM chain_events
				           WHERE blockchain_id = @b AND status = 'canonical' AND block_position = 101
				UNION ALL SELECT 'block 101 chain_event_observations.first_observed_at', first_observed_at
				            FROM chain_event_observations WHERE blockchain_id = @b AND block_position = 101`,
				map[string]any{"b": network.BlockchainID}))
		})
	}
}
