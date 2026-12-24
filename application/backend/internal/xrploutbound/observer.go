package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"

	"github.com/google/uuid"
)

// The treasury's reads; none holds a key or submits.
type ReserveReader interface {
	AccountState(ctx context.Context, address string) (AccountState, error)
	NetworkReserve(ctx context.Context) (NetworkReserve, error)
}

// Keeps the treasury's reading fresh where no payout lane does: balances and the funding gate read it.
type ReserveObserver struct {
	store      *Store
	node       ReserveReader
	treasury   string
	networkIDs []uuid.UUID
}

const ReserveObserverTaskName = "canonical-xrpl-treasury-reserve"

var ErrInvalidObserver = errors.New("invalid XRPL reserve observer")

func NewReserveObserver(
	store *Store, node ReserveReader, treasury string, networkIDs []uuid.UUID,
) (*ReserveObserver, error) {
	treasury = strings.TrimSpace(treasury)
	if store == nil || node == nil || treasury == "" || len(networkIDs) == 0 {
		return nil, ErrInvalidObserver
	}
	return &ReserveObserver{store: store, node: node, treasury: treasury, networkIDs: networkIDs}, nil
}

// Asks the node only for a missing or stale reading; an account never funded has none to record.
func (o *ReserveObserver) Refresh(ctx context.Context) error {
	if o == nil || ctx == nil {
		return ErrInvalidObserver
	}
	needed, err := o.store.needsTreasuryRead(ctx, o.networkIDs, o.treasury, false)
	if err != nil || !needed {
		return err
	}
	_, _, err = observeReserve(ctx, o.store, o.node, o.treasury, o.networkIDs)
	if errors.Is(err, ErrAccountNotFound) {
		err = recordAbsentCustody(ctx, o.store, o.treasury, o.networkIDs, AbsentAt(err))
	}
	if errors.Is(err, ErrLedgerAheadOfScanner) {
		logScannerWait(o.networkIDs, err)
		return nil
	}
	return err
}

// Optional: a node outage already stops the scanner, and a stale reading moves no money.
func (o *ReserveObserver) Task() tasks.Task {
	delay := time.Minute
	return tasks.Task{
		Name: ReserveObserverTaskName, Timeout: time.Minute,
		CycleDelay: &delay, Do: o.Refresh, Optional: true,
	}
}

// Read at the validated ledger; the gate, the fence, /api/v1/balances and the funding gate all read it.
func observeReserve(
	ctx context.Context, store *Store, node ReserveReader, treasury string, networkIDs []uuid.UUID,
) (AccountState, NetworkReserve, error) {
	account, err := node.AccountState(ctx, treasury)
	if err != nil {
		return AccountState{}, NetworkReserve{}, err
	}
	reserve, err := node.NetworkReserve(ctx)
	if err != nil {
		return AccountState{}, NetworkReserve{}, fmt.Errorf("read the XRPL network reserve: %w", err)
	}
	for _, networkID := range networkIDs {
		// Both rows move forward only: a reading past the scanner's ledger would hold them there.
		if _, err := WindowStart(store.db.WithContext(ctx), networkID, account.ValidatedLedger); err != nil {
			return AccountState{}, NetworkReserve{}, err
		}
		if err := store.RecordReserve(ctx, ReserveObservation{
			BlockchainID: networkID, Address: treasury,
			BalanceDrops: account.BalanceDrops, OwnerCount: account.OwnerCount,
			BaseDrops: reserve.BaseDrops, IncrementDrops: reserve.IncrementDrops,
			ObservedLedger: account.ValidatedLedger,
		}); err != nil {
			return AccountState{}, NetworkReserve{}, err
		}
		// Custody is the whole balance, the reserve included.
		if err := treasuryreaders.RecordNative(ctx, store.db, networkID, treasury,
			int64(account.ValidatedLedger), big.NewInt(account.BalanceDrops)); err != nil {
			return AccountState{}, NetworkReserve{}, fmt.Errorf("record the XRPL treasury's custody: %w", err)
		}
	}
	return account, reserve, nil
}

// A treasury the validated ledger does not hold, never funded or deleted, has nothing there, so it reads 0 at once
// rather than not read. An answer that named no ledger records nothing.
func recordAbsentCustody(
	ctx context.Context, store *Store, treasury string, networkIDs []uuid.UUID, absentAt uint32,
) error {
	if absentAt == 0 {
		return nil
	}
	for _, networkID := range networkIDs {
		if _, err := WindowStart(store.db.WithContext(ctx), networkID, absentAt); err != nil {
			return err
		}
		if err := treasuryreaders.RecordNative(ctx, store.db, networkID, treasury, int64(absentAt),
			new(big.Int)); err != nil {
			return fmt.Errorf("record the XRPL treasury's custody: %w", err)
		}
	}
	return nil
}
