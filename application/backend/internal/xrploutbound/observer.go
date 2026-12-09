package xrploutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"

	"github.com/google/uuid"
)

// The treasury's reads; none holds a key or submits.
type ReserveReader interface {
	AccountState(ctx context.Context, address string) (AccountState, error)
	NetworkReserve(ctx context.Context) (NetworkReserve, error)
	TrustLine(ctx context.Context, address, currency, issuer string) (TrustLine, error)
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
	absent := errors.Is(err, ErrAccountNotFound)
	if absent {
		err = recordAbsentCustody(ctx, o.store, o.treasury, o.networkIDs, AbsentAt(err))
	}
	if errors.Is(err, ErrLedgerAheadOfScanner) {
		logScannerWait(o.networkIDs, err)
		return nil
	}
	if err != nil || absent {
		return err
	}
	_, err = observeIssuedCustody(ctx, o.store, o.node, o.treasury, o.networkIDs)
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

// A treasury the validated ledger does not hold, never funded or deleted, has nothing of any asset there, so it reads 0
// at once rather than not read (owner, 11-24). An answer that named no ledger records nothing.
func recordAbsentCustody(
	ctx context.Context, store *Store, treasury string, networkIDs []uuid.UUID, absentAt uint32,
) error {
	if absentAt == 0 {
		return nil
	}
	read, err := issuedCurrencies(ctx, store, treasury, networkIDs)
	if err != nil {
		return err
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
	for _, asset := range read {
		absentLine := TrustLine{Balance: "0", ObservedLedger: absentAt}
		if err := recordLineCustody(ctx, store, treasury, asset, absentLine); err != nil {
			return fmt.Errorf("record the XRPL treasury's %s custody: %w", asset.Currency, err)
		}
	}
	return nil
}

// An issued currency's custody is the treasury's own line, which the gate reads too; an issuer holds none of its own.
// One line that cannot be read stops no other. Returns the lines read.
func observeIssuedCustody(
	ctx context.Context, store *Store, node ReserveReader, treasury string, networkIDs []uuid.UUID,
) (map[uuid.UUID]bool, error) {
	assets, err := issuedCurrencies(ctx, store, treasury, networkIDs)
	if err != nil {
		return nil, err
	}
	read := make(map[uuid.UUID]bool, len(assets))
	var failed []error
	for _, asset := range assets {
		line, err := observeLine(ctx, store, node, asset.BlockchainID, asset.ChainAssetID,
			treasury, asset.Currency, asset.Issuer)
		if err == nil {
			read[asset.ChainAssetID] = true
			err = recordLineCustody(ctx, store, treasury, asset, line)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("record the XRPL treasury's %s custody: %w", asset.Currency, err))
		}
	}
	return read, errors.Join(failed...)
}

// The treasury's active issued currencies, each but its own.
func issuedCurrencies(
	ctx context.Context, store *Store, treasury string, networkIDs []uuid.UUID,
) ([]dueIssuedAsset, error) {
	var assets []dueIssuedAsset
	if err := store.db.WithContext(ctx).Raw(`
		SELECT asset.blockchain_id, asset.id AS chain_asset_id,
		       asset.identity ->> 'currency' AS currency, asset.identity ->> 'issuer' AS issuer
		  FROM chain_assets AS asset
		 WHERE asset.blockchain_id IN ? AND asset.standard = 'xrpl_issued' AND asset.state = 'active'
		   AND asset.identity ->> 'currency' IS NOT NULL AND asset.identity ->> 'issuer' <> ?
		 ORDER BY asset.blockchain_id, asset.id`, networkIDs, treasury).Scan(&assets).Error; err != nil {
		return nil, fmt.Errorf("list the XRPL treasury's issued currencies: %w", err)
	}
	return assets, nil
}

func recordLineCustody(
	ctx context.Context, store *Store, treasury string, asset dueIssuedAsset, line TrustLine,
) error {
	balance, err := ledger.ParseExactAmount(line.Balance)
	if err != nil {
		return err
	}
	// A negative balance is owed to the issuer: the treasury holds none of the currency.
	if balance.Coefficient().Sign() < 0 {
		balance = ledger.ExactAmount{}
	}
	return treasuryreaders.Record(ctx, store.db, treasurycustody.Reading{
		BlockchainID: asset.BlockchainID, ChainAssetID: asset.ChainAssetID,
		Position: int64(line.ObservedLedger), Source: treasurycustody.SourceNode, TreasuryBalance: balance.String(),
		Treasury: treasury,
	})
}
