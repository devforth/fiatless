package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
)

// A network's deposit counter: the last index its custody root handed out.
type depositCounter struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Name         string    `gorm:"column:name"`
	LastIndex    int64     `gorm:"column:last_index"`
}

// The counters of the networks that share the network's seed and path (repositories.LockDepositIndex), under its lock
// and row locks taken in one order, and the highest of them: the index the seed has handed out on any of them.
func lockSharedDepositCounters(tx *gorm.DB, blockchainID uuid.UUID) ([]depositCounter, int64, error) {
	sharers, err := repositories.LockDepositIndex(tx, blockchainID)
	if err != nil {
		return nil, 0, err
	}
	var counters []depositCounter
	if err := tx.Raw(`
		SELECT meta.blockchain_id, network.name || ' ' || network.network AS name, meta.last_index
		  FROM wallet_meta AS meta JOIN blockchains AS network ON network.id = meta.blockchain_id
		 WHERE meta.blockchain_id IN ? ORDER BY meta.id FOR UPDATE OF meta`, sharers).Scan(&counters).Error; err != nil {
		return nil, 0, fmt.Errorf("lock the network's deposit index: %w", err)
	}
	if !slices.ContainsFunc(counters, func(counter depositCounter) bool { return counter.BlockchainID == blockchainID }) {
		return nil, 0, nil
	}
	highest := counters[0].LastIndex
	for _, counter := range counters {
		highest = max(highest, counter.LastIndex)
	}
	return counters, highest, nil
}

const (
	DepositIndexNoAddresses = "network_hands_out_no_addresses"
	DepositIndexNotAbove    = "index_not_above_the_counter"
)

// Why raise-deposit-index refused: Code is stable, Message names the cause and the next step.
type DepositIndexRefusal struct {
	Code    string
	Message string
}

func (r *DepositIndexRefusal) Error() string { return r.Code + ": " + r.Message }

var ErrInvalidDepositIndex = errors.New("invalid deposit index raise")

type RaiseDepositIndexRequest struct {
	BlockchainID uuid.UUID
	// The highest index handed out or used on the network's seed; the next address is handed out above it.
	Index    int64
	Operator string
	Reason   string
}

type RaisedDepositIndex struct {
	BlockchainID uuid.UUID
	Index        int64
	Raised       []RaisedNetwork
}

type RaisedNetwork struct {
	BlockchainID uuid.UUID
	Name         string
	From, To     int64
	AuditEventID uuid.UUID
}

// raise-deposit-index: the next deposit address on the network, and on every network that shares its seed and path, is
// handed out above the index. It only raises; one audit row per network it raised.
func RaiseDepositIndex(ctx context.Context, db *gorm.DB, request RaiseDepositIndexRequest) (RaisedDepositIndex, error) {
	// The column is a signed int; a non-hardened derivation index stays below 2^31 too.
	if db == nil || request.BlockchainID == uuid.Nil || request.Index < 0 || request.Index > math.MaxInt32 {
		return RaisedDepositIndex{}, fmt.Errorf("%w: -network and an -index from 0 to %d are required",
			ErrInvalidDepositIndex, math.MaxInt32)
	}
	operator, err := terminalOperator(request.Operator)
	if err != nil {
		return RaisedDepositIndex{}, err
	}
	if err := terminalReason(request.Reason); err != nil {
		return RaisedDepositIndex{}, err
	}
	raised := RaisedDepositIndex{BlockchainID: request.BlockchainID, Index: request.Index}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		counters, highest, err := lockSharedDepositCounters(tx, request.BlockchainID)
		if err != nil {
			return err
		}
		if counters == nil {
			return &DepositIndexRefusal{Code: DepositIndexNoAddresses, Message: fmt.Sprintf(
				"network %s hands out no deposit addresses here: nothing to raise", request.BlockchainID)}
		}
		if request.Index <= highest {
			return &DepositIndexRefusal{Code: DepositIndexNotAbove, Message: fmt.Sprintf(
				"the network's seed has handed out index %d already, so its next address is above %d: nothing "+
					"changed; give an -index above %d to raise it", highest, request.Index, highest)}
		}
		raised.Raised, err = raiseCounters(tx, counters, request.Index, operator, map[string]any{"reason": request.Reason})
		return err
	})
	if err != nil {
		return RaisedDepositIndex{}, err
	}
	return raised, nil
}

func raiseCounters(
	tx *gorm.DB, counters []depositCounter, index int64, operator string, metadata map[string]any,
) (raised []RaisedNetwork, err error) {
	for _, counter := range counters {
		audit, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "deposit_index.raise", TargetType: "blockchain",
			TargetID: counter.BlockchainID.String(), Before: map[string]any{"last_index": counter.LastIndex},
			After: map[string]any{"last_index": index}, Metadata: metadata,
		})
		if err != nil {
			return nil, err
		}
		if err := tx.Exec(`UPDATE wallet_meta SET last_index = ? WHERE blockchain_id = ? AND last_index < ?`,
			index, counter.BlockchainID, index).Error; err != nil {
			return nil, fmt.Errorf("raise the deposit index: %w", err)
		}
		raised = append(raised, RaisedNetwork{BlockchainID: counter.BlockchainID, Name: counter.Name,
			From: counter.LastIndex, To: index, AuditEventID: audit})
	}
	return raised, nil
}

// The operator raises the index first for a lost database that handed out more addresses than this since its backup, or,
// after an accept before it, more than one a second since that accept.
const restoredIndexJump = 1_000_000

// It never moves: the seconds since it put every accept's line above the ones before, on whichever copy.
var restoredIndexEpoch = time.Date(2026, time.December, 27, 0, 0, 0, 0, time.UTC)

// Where the accept of a recovery puts a seed's counter. Below the line of its own moment it takes the line, which no
// earlier accept of any copy reached; above it, a jump. The ceiling is the last index a path can hold.
// Thin: a counter just below the line moves only to it, so a lost database already past it needs its index raised first.
func restoredIndex(highest int64, now time.Time) int64 {
	next := restoredIndexJump + int64(now.Sub(restoredIndexEpoch)/time.Second)
	if highest >= next {
		next = highest + restoredIndexJump
	}
	return min(next, math.MaxInt32)
}

// Every seed's counters past what a lost database handed out.
func raiseRestoredIndexes(tx *gorm.DB, operator string, metadata map[string]any) (raised []RaisedNetwork, err error) {
	now, err := dbclock.Wall(tx)
	if err != nil {
		return nil, err
	}
	var networks []uuid.UUID
	if err := tx.Raw(`SELECT blockchain_id FROM wallet_meta ORDER BY blockchain_id`).Scan(&networks).Error; err != nil {
		return nil, fmt.Errorf("read the networks that hand out deposit addresses: %w", err)
	}
	for _, network := range networks {
		if slices.ContainsFunc(raised, func(done RaisedNetwork) bool { return done.BlockchainID == network }) {
			continue
		}
		counters, highest, err := lockSharedDepositCounters(tx, network)
		if err != nil {
			return nil, err
		}
		shared, err := raiseCounters(tx, counters, restoredIndex(highest, now), operator, metadata)
		if err != nil {
			return nil, err
		}
		raised = append(raised, shared...)
	}
	return raised, nil
}

func runRaiseDepositIndex(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("raise-deposit-index", flag.ContinueOnError)
	set.SetOutput(output)
	network := set.String("network", "", "network id")
	index := set.Int64("index", -1, "the highest index handed out or used on the seed")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "where the number comes from")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*network)
	if err != nil {
		return fmt.Errorf("-network must be a network uuid: %w", err)
	}
	raised, err := RaiseDepositIndex(ctx, db, RaiseDepositIndexRequest{
		BlockchainID: blockchainID, Index: *index, Operator: *operator, Reason: *reason,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, "the next deposit address is handed out above index %d on:\n", raised.Index)
	for _, network := range raised.Raised {
		fmt.Fprintf(output, "  %s (%s), raised from %d; audit event %s\n", network.Name, network.BlockchainID,
			network.From, network.AuditEventID)
	}
	if len(raised.Raised) > 1 {
		fmt.Fprintln(output, "These networks derive from one seed and path: an index is one address on each.")
	}
	return nil
}
