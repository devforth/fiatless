package canonical

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrInvalidBatch       = errors.New("invalid canonical ingestion batch")
	ErrContentConflict    = errors.New("canonical event content conflict")
	ErrAmbiguousOwnership = errors.New("ambiguous controlled wallet ownership")
)

// Chosen from trusted network configuration, never from a decoder observation.
type AddressMode uint8

const (
	AddressExact AddressMode = iota
	// EVM hex only; never for case-sensitive base58 addresses.
	AddressCaseInsensitive
)

type Option func(*Writer) error

func WithAddressMode(blockchainID uuid.UUID, mode AddressMode) Option {
	return func(writer *Writer) error {
		if blockchainID == uuid.Nil {
			return fmt.Errorf("%w: address-mode blockchain ID is required", ErrInvalidBatch)
		}
		if mode != AddressExact && mode != AddressCaseInsensitive {
			return fmt.Errorf("%w: unsupported address mode %d", ErrInvalidBatch, mode)
		}
		writer.addressModes[blockchainID] = mode
		return nil
	}
}

// One block's content came in different from what is stored: the batch must roll back whole, and the network halts.
type ContentConflictError struct {
	BlockchainID uuid.UUID
	EventKey     string
	// The first field that differs, as stored and as Provider now reports it at Block.
	Field, Stored, Incoming string
	Block                   BlockReference
	Provider                string
}

func (e *ContentConflictError) Error() string {
	return fmt.Sprintf("%s: network=%s event=%q block=%d hash=%s provider=%s: %s is stored as %q and came in as %q",
		ErrContentConflict, e.BlockchainID, e.EventKey, e.Block.Position, e.Block.Hash, e.Provider, e.Field, e.Stored,
		e.Incoming)
}

func (e *ContentConflictError) Unwrap() error { return ErrContentConflict }

func newContentConflict(batch preparedBatch, transaction *Transaction, eventKey string, found difference) error {
	return &ContentConflictError{BlockchainID: batch.BlockchainID, EventKey: eventKey, Field: found.field,
		Stored: found.stored, Incoming: found.incoming, Block: transaction.Block, Provider: batch.Provider}
}

type Writer struct {
	db           *gorm.DB
	addressModes map[uuid.UUID]AddressMode
}

// Exact address matching is the default; EVM networks must opt into AddressCaseInsensitive.
func NewWriter(db *gorm.DB, options ...Option) (*Writer, error) {
	if db == nil {
		return nil, errors.New("canonical writer database is required")
	}
	writer := &Writer{db: db, addressModes: make(map[uuid.UUID]AddressMode)}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("canonical writer option cannot be nil")
		}
		if err := option(writer); err != nil {
			return nil, err
		}
	}
	return writer, nil
}

// WriteTx in a transaction of its own.
func (w *Writer) Write(ctx context.Context, batch Batch) (Result, error) {
	if w == nil || w.db == nil {
		return Result{}, errors.New("canonical writer is not initialized")
	}
	var result Result
	err := w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		result, err = w.WriteTx(ctx, tx, batch)
		return err
	})
	return result, err
}

// On any error the caller must roll tx back.
func (w *Writer) WriteTx(ctx context.Context, tx *gorm.DB, batch Batch) (Result, error) {
	if w == nil || w.db == nil || tx == nil {
		return Result{}, errors.New("canonical writer and transaction are required")
	}
	prepared, err := w.prepare(batch)
	if err != nil {
		return Result{}, err
	}
	return w.writePrepared(ctx, tx.WithContext(ctx), prepared)
}

type preparedBatch struct {
	Batch
	mode AddressMode
}

func (w *Writer) prepare(batch Batch) (preparedBatch, error) {
	if batch.BlockchainID == uuid.Nil || batch.AllowlistRevision <= 0 {
		return preparedBatch{}, fmt.Errorf("%w: blockchain and positive allowlist revision are required", ErrInvalidBatch)
	}
	batch.Provider = strings.TrimSpace(batch.Provider)
	if batch.Provider == "" || len(batch.Provider) > 100 {
		return preparedBatch{}, fmt.Errorf("%w: provider must contain 1..100 characters", ErrInvalidBatch)
	}
	if !batch.Source.Valid() || !batch.Status.Valid() || !batch.Finality.Valid() {
		return preparedBatch{}, fmt.Errorf("%w: invalid source, status, or finality", ErrInvalidBatch)
	}
	if batch.Source == models.ChainEventSourceIndexer && batch.Status != models.ChainEventStatusObserved {
		return preparedBatch{}, fmt.Errorf("%w: an indexer cannot assert canonical event status", ErrInvalidBatch)
	}
	mode := w.addressModes[batch.BlockchainID]
	seenTransactions := make(map[string]struct{}, len(batch.Transactions))
	seenEvents := make(map[string]struct{})
	var err error
	for transactionIndex := range batch.Transactions {
		transaction := &batch.Transactions[transactionIndex]
		transaction.TxHash = strings.TrimSpace(transaction.TxHash)
		transaction.Block.Hash = strings.TrimSpace(transaction.Block.Hash)
		if transaction.TxHash == "" || transaction.Block.Position < 0 || transaction.Block.Hash == "" ||
			transaction.TransactionIndex < 0 {
			return preparedBatch{}, fmt.Errorf("%w: transaction %d has incomplete identity/coordinates", ErrInvalidBatch, transactionIndex)
		}
		if _, duplicate := seenTransactions[transaction.TxHash]; duplicate {
			return preparedBatch{}, fmt.Errorf("%w: duplicate transaction %q", ErrInvalidBatch, transaction.TxHash)
		}
		seenTransactions[transaction.TxHash] = struct{}{}
		if batch.Source == models.ChainEventSourceNode {
			if transaction.Block.ID == nil || *transaction.Block.ID == uuid.Nil {
				return preparedBatch{}, fmt.Errorf("%w: node transaction %q requires an authoritative block ID", ErrInvalidBatch, transaction.TxHash)
			}
		} else if transaction.Block.ID != nil {
			return preparedBatch{}, fmt.Errorf("%w: indexer transaction %q cannot supply an authoritative block ID", ErrInvalidBatch, transaction.TxHash)
		}
		if (transaction.Fee == nil) != (transaction.RawFee == nil) {
			return preparedBatch{}, fmt.Errorf("%w: transaction %q fee and raw fee must be paired", ErrInvalidBatch, transaction.TxHash)
		}
		if transaction.Fee != nil {
			zero := ledger.ExactAmount{}
			if transaction.Fee.Cmp(zero) < 0 || strings.TrimSpace(*transaction.RawFee) == "" {
				return preparedBatch{}, fmt.Errorf("%w: transaction %q has invalid fee", ErrInvalidBatch, transaction.TxHash)
			}
			rawFee := strings.TrimSpace(*transaction.RawFee)
			transaction.RawFee = &rawFee
		}
		if transaction.SenderAddress != nil {
			address, normalizeErr := normalizeAddress(mode, *transaction.SenderAddress)
			if normalizeErr != nil {
				return preparedBatch{}, fmt.Errorf("%w: transaction %q sender: %v", ErrInvalidBatch, transaction.TxHash, normalizeErr)
			}
			transaction.SenderAddress = &address
		}
		if transaction.RecipientAddress != nil {
			address, normalizeErr := normalizeAddress(mode, *transaction.RecipientAddress)
			if normalizeErr != nil {
				return preparedBatch{}, fmt.Errorf("%w: transaction %q recipient: %v", ErrInvalidBatch, transaction.TxHash, normalizeErr)
			}
			transaction.RecipientAddress = &address
		}
		transaction.Metadata, err = canonicalObject(transaction.Metadata)
		if err != nil {
			return preparedBatch{}, fmt.Errorf("%w: transaction %q metadata: %v", ErrInvalidBatch, transaction.TxHash, err)
		}
		if len(transaction.Events) == 0 {
			return preparedBatch{}, fmt.Errorf("%w: transaction %q has no monetary events", ErrInvalidBatch, transaction.TxHash)
		}

		for eventIndex := range transaction.Events {
			event := &transaction.Events[eventIndex]
			event.EventKey = strings.TrimSpace(event.EventKey)
			event.TxID = strings.TrimSpace(event.TxID)
			event.EventKind = strings.TrimSpace(event.EventKind)
			if event.EventKey == "" || event.TxID != transaction.TxHash || event.EventKind == "" {
				return preparedBatch{}, fmt.Errorf("%w: transaction %q event %d has incomplete or inconsistent identity", ErrInvalidBatch, transaction.TxHash, eventIndex)
			}
			if _, duplicate := seenEvents[event.EventKey]; duplicate {
				return preparedBatch{}, fmt.Errorf("%w: duplicate event key %q", ErrInvalidBatch, event.EventKey)
			}
			// A retired event's key could otherwise be taken back by the batch that retires it.
			if strings.Contains(event.EventKey, supersededKey) {
				return preparedBatch{}, fmt.Errorf("%w: event key %q holds the suffix of a retired event", ErrInvalidBatch, event.EventKey)
			}
			seenEvents[event.EventKey] = struct{}{}
			if event.EventTime != nil {
				utc := event.EventTime.UTC().Truncate(time.Microsecond)
				event.EventTime = &utc
			}
			event.Metadata, err = canonicalObject(event.Metadata)
			if err != nil {
				return preparedBatch{}, fmt.Errorf("%w: event %q metadata: %v", ErrInvalidBatch, event.EventKey, err)
			}
			seenEffectKeys := make(map[string]struct{}, len(event.Effects))
			seenEffectIndexes := make(map[int]struct{}, len(event.Effects))
			for effectIndex := range event.Effects {
				effect := &event.Effects[effectIndex]
				effect.EffectKey = strings.TrimSpace(effect.EffectKey)
				effect.RawAmount = strings.TrimSpace(effect.RawAmount)
				if effect.EffectKey == "" || effect.EffectIndex < 0 || effect.ChainAssetID == uuid.Nil ||
					effect.RawAmount == "" || effect.Amount.IsZero() || !effect.Kind.Valid() {
					return preparedBatch{}, fmt.Errorf("%w: event %q effect %d is incomplete", ErrInvalidBatch, event.EventKey, effectIndex)
				}
				if _, duplicate := seenEffectKeys[effect.EffectKey]; duplicate {
					return preparedBatch{}, fmt.Errorf("%w: event %q has duplicate effect key %q", ErrInvalidBatch, event.EventKey, effect.EffectKey)
				}
				if _, duplicate := seenEffectIndexes[effect.EffectIndex]; duplicate {
					return preparedBatch{}, fmt.Errorf("%w: event %q has duplicate effect index %d", ErrInvalidBatch, event.EventKey, effect.EffectIndex)
				}
				seenEffectKeys[effect.EffectKey] = struct{}{}
				seenEffectIndexes[effect.EffectIndex] = struct{}{}
				effect.Address, err = normalizeAddress(mode, effect.Address)
				if err != nil {
					return preparedBatch{}, fmt.Errorf("%w: event %q effect %q address: %v", ErrInvalidBatch, event.EventKey, effect.EffectKey, err)
				}
				effect.Metadata, err = canonicalObject(effect.Metadata)
				if err != nil {
					return preparedBatch{}, fmt.Errorf("%w: event %q effect %q metadata: %v", ErrInvalidBatch, event.EventKey, effect.EffectKey, err)
				}
			}
			sort.Slice(event.Effects, func(left, right int) bool {
				if event.Effects[left].EffectIndex != event.Effects[right].EffectIndex {
					return event.Effects[left].EffectIndex < event.Effects[right].EffectIndex
				}
				return event.Effects[left].EffectKey < event.Effects[right].EffectKey
			})
		}
		sort.Slice(transaction.Events, func(left, right int) bool {
			return transaction.Events[left].EventKey < transaction.Events[right].EventKey
		})
	}
	sort.Slice(batch.Transactions, func(left, right int) bool {
		leftTx, rightTx := batch.Transactions[left], batch.Transactions[right]
		if leftTx.Block.Position != rightTx.Block.Position {
			return leftTx.Block.Position < rightTx.Block.Position
		}
		if leftTx.TransactionIndex != rightTx.TransactionIndex {
			return leftTx.TransactionIndex < rightTx.TransactionIndex
		}
		return leftTx.TxHash < rightTx.TxHash
	})
	return preparedBatch{Batch: batch, mode: mode}, nil
}

func normalizeAddress(mode AddressMode, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("address is required")
	}
	if mode == AddressCaseInsensitive {
		value = strings.ToLower(value)
	}
	return value, nil
}

func canonicalObject(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage(`{}`), nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	if object == nil {
		return nil, errors.New("metadata must be a JSON object")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("metadata contains trailing JSON")
	}
	canonical, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	return canonical, nil
}

type assetSpec struct {
	ID          uuid.UUID
	AmountModel ledger.AmountModel
	Decimals    *int
	Allowed     bool
}

// PolicySnapshot is a network's active confirmation policy.
type PolicySnapshot struct {
	ID                        uuid.UUID
	Version                   int64
	RequiredConfirmationCount *int64
}

func (w *Writer) writePrepared(ctx context.Context, tx *gorm.DB, batch preparedBatch) (Result, error) {
	assetSpecs, err := loadAssetSpecs(tx, batch.BlockchainID, batch.AllowlistRevision, batch.Transactions)
	if err != nil {
		return Result{}, err
	}
	if err := validateExactEffects(batch.Transactions, assetSpecs); err != nil {
		return Result{}, err
	}
	policy, err := LoadActivePolicy(tx, batch.BlockchainID)
	if err != nil {
		return Result{}, fmt.Errorf("load active confirmation policy: %w", err)
	}
	if policy.ID == uuid.Nil {
		return Result{}, fmt.Errorf("%w: blockchain %s has no active confirmation policy", ErrInvalidBatch, batch.BlockchainID)
	}
	if len(batch.Transactions) == 0 {
		return Result{}, nil
	}
	// One database instant per batch: CHECKs compare the worker's and the rewind's database stamps with created_at.
	now, err := dbclock.Wall(tx)
	if err != nil {
		return Result{}, err
	}

	var result Result
	stored, err := w.ensureTransactions(tx, batch, policy, now, &result)
	if err != nil {
		return Result{}, err
	}
	if err := w.ensureEvents(ctx, tx, batch, stored, now, &result); err != nil {
		return Result{}, err
	}
	if err := keepPendingOwnSpends(tx, stored); err != nil {
		return Result{}, err
	}
	return result, nil
}

// For customer_payments, which reads a pending payment's verdicts by key; the batch holds each payment's row. Under a
// savepoint, so a judgement that fails never costs the batch: the console judges a payment with no verdict from its
// effects, and goes on by the older verdict of one that has it until a batch writes that payment again or it confirms.
func keepPendingOwnSpends(tx *gorm.DB, stored []models.ChainTransaction) error {
	ids := make([]string, len(stored))
	for index := range stored {
		ids[index] = stored[index].ID.String()
	}
	if err := tx.SavePoint("keep_pending_own_spends").Error; err != nil {
		return fmt.Errorf("mark the pending own-spend keep: %w", err)
	}
	for chunk := range slices.Chunk(ids, insertChunk) {
		if err := tx.Exec(sqlfrag.JudgePendingOwnSpends, "{"+strings.Join(chunk, ",")+"}").Error; err != nil {
			applog.L().Warn("the pending payments' own-spend verdicts were not kept: the console reads a payment with "+
				"none more slowly, and may list our own transfer as a customer's by an older one until it confirms",
				"error", err)
			if err := tx.RollbackTo("keep_pending_own_spends").Error; err != nil {
				return fmt.Errorf("undo the pending own-spend keep: %w", err)
			}
			return nil
		}
	}
	return nil
}

// Rows per INSERT: a statement binds at most 65535 parameters, and chain_transactions has 32 columns.
const insertChunk = 1000

// Inserts records a chunk per statement, skipping any that meet an incumbent, and reports which it wrote.
func insertFresh[T any](tx *gorm.DB, records []T, id func(*T) uuid.UUID, conflict ...string) ([]bool, error) {
	written := make([]bool, len(records))
	if len(records) == 0 {
		return written, nil
	}
	columns := make([]clause.Column, len(conflict))
	for index, name := range conflict {
		columns[index] = clause.Column{Name: name}
	}
	create := tx.Clauses(clause.OnConflict{Columns: columns, DoNothing: true}).Omit(clause.Associations).
		CreateInBatches(&records, insertChunk)
	if create.Error != nil {
		return nil, create.Error
	}
	if create.RowsAffected == int64(len(records)) {
		for index := range written {
			written[index] = true
		}
		return written, nil
	}
	// Ids are minted here, so a stored one is a row this call wrote.
	ids := make([]uuid.UUID, len(records))
	for index := range records {
		ids[index] = id(&records[index])
	}
	stored := make(map[uuid.UUID]bool, len(records))
	for chunk := range slices.Chunk(ids, insertChunk) {
		var found []uuid.UUID
		if err := tx.Model(new(T)).Where("id IN ?", chunk).Pluck("id", &found).Error; err != nil {
			return nil, err
		}
		for _, value := range found {
			stored[value] = true
		}
	}
	for index := range records {
		written[index] = stored[ids[index]]
	}
	return written, nil
}

// New transactions go in together; one already stored is reconciled on its own.
func (w *Writer) ensureTransactions(
	tx *gorm.DB, batch preparedBatch, policy PolicySnapshot, now time.Time, result *Result,
) ([]models.ChainTransaction, error) {
	records := make([]models.ChainTransaction, len(batch.Transactions))
	for index := range batch.Transactions {
		record, err := newTransactionRecord(batch, policy, &batch.Transactions[index], now)
		if err != nil {
			return nil, err
		}
		records[index] = record
	}
	written, err := insertFresh(tx, records, func(record *models.ChainTransaction) uuid.UUID { return record.ID },
		"blockchain_id", "tx_hash")
	if err != nil {
		return nil, fmt.Errorf("insert chain transactions: %w", err)
	}
	for index := range records {
		if written[index] {
			result.TransactionsCreated++
			continue
		}
		stored, created, err := w.ensureTransaction(tx, batch, policy, &batch.Transactions[index], now)
		if err != nil {
			return nil, err
		}
		if created {
			result.TransactionsCreated++
		}
		records[index] = stored
	}
	return records, nil
}

// One incoming event, and the row this batch wrote for it or the stored row it agrees with.
type eventWrite struct {
	transaction int
	incoming    *Event
	record      models.ChainEvent
	written     bool
	// Stored, and agreeing with its stored copy.
	matched bool
	effects []models.ChainEffect
	// The orphaned event under this key that the incoming one replaces.
	supersedes uuid.UUID
}

// New and superseding events go in, agreeing ones are reconciled, and one that differs in its own block is a conflict.
func (w *Writer) ensureEvents(
	ctx context.Context, tx *gorm.DB, batch preparedBatch, stored []models.ChainTransaction, now time.Time,
	result *Result,
) error {
	var writes []eventWrite
	for transactionIndex := range batch.Transactions {
		incoming := &batch.Transactions[transactionIndex]
		for eventIndex := range incoming.Events {
			event := &incoming.Events[eventIndex]
			writes = append(writes, eventWrite{transaction: transactionIndex, incoming: event,
				record: newEventRecord(batch, &stored[transactionIndex], incoming, event, now)})
		}
	}
	records := make([]models.ChainEvent, len(writes))
	for index := range writes {
		records[index] = writes[index].record
	}
	written, err := insertFresh(tx, records, func(record *models.ChainEvent) uuid.UUID { return record.ID },
		"blockchain_id", "event_key")
	if err != nil {
		return fmt.Errorf("insert chain events: %w", err)
	}
	for index := range writes {
		writes[index].written = written[index]
	}
	if err := matchStoredEvents(tx, batch, stored, writes); err != nil {
		return err
	}
	if err := supersedeOrphanedEvents(tx, writes, now); err != nil {
		return err
	}
	var named []Effect
	for _, write := range writes {
		if !write.written && !write.matched {
			// Another writer took or freed its key since the insert: no conflict, and the caller writes the block again.
			return fmt.Errorf("stored chain event %q changed while its block was written", write.incoming.EventKey)
		}
		named = append(named, write.incoming.Effects...)
	}
	owners, err := w.resolveOwners(ctx, tx, batch, named)
	if err != nil {
		return err
	}
	owner := func(effect Effect) (*ownershipRow, error) {
		return owners[ownerKey{address: effect.Address, asset: effect.ChainAssetID}], nil
	}
	type anchor struct {
		transaction int
		eventTime   time.Time
		timeless    bool
	}
	var effects []models.ChainEffect
	reanchored := make(map[anchor][]uuid.UUID)
	attach := make(map[uuid.UUID][]uuid.UUID)
	owned := make([]bool, len(stored))
	for index := range writes {
		write := &writes[index]
		transaction := &batch.Transactions[write.transaction]
		if write.written {
			result.EventsCreated++
			for _, effect := range write.incoming.Effects {
				var walletID *uuid.UUID
				if ownership, _ := owner(effect); ownership != nil {
					walletID = &ownership.WalletID
					owned[write.transaction] = true
					result.WalletEffects++
				}
				effects = append(effects, newEffectRecord(batch, write.record.ID, effect, walletID, now))
			}
		} else {
			if reanchors(batch, &write.record, &stored[write.transaction], transaction) {
				key := anchor{transaction: write.transaction, timeless: write.incoming.EventTime == nil}
				if !key.timeless {
					key.eventTime = *write.incoming.EventTime
				}
				reanchored[key] = append(reanchored[key], write.record.ID)
			}
			walletCount, isOwned, err := reconcileOwners(write.effects, write.incoming, owner, attach)
			if err != nil {
				return err
			}
			result.WalletEffects += walletCount
			owned[write.transaction] = owned[write.transaction] || isOwned
		}
	}
	if len(effects) != 0 {
		if err := tx.Omit(clause.Associations).CreateInBatches(&effects, insertChunk).Error; err != nil {
			return fmt.Errorf("insert chain effects: %w", err)
		}
		result.EffectsCreated += len(effects)
	}
	for key, ids := range reanchored {
		transaction := &batch.Transactions[key.transaction]
		var eventTime *time.Time
		if !key.timeless {
			eventTime = &key.eventTime
		}
		for chunk := range slices.Chunk(ids, insertChunk) {
			if err := tx.Model(&models.ChainEvent{}).Where("id IN ?", chunk).
				Updates(reanchorUpdates(batch, &stored[key.transaction], transaction, eventTime, now)).Error; err != nil {
				return fmt.Errorf("re-anchor canonical events of %q: %w", transaction.TxHash, err)
			}
		}
	}
	if err := attachWallets(tx, attach); err != nil {
		return err
	}
	// Without it a first-seen deposit gets no visibility row and its credit is never posted.
	var roles []models.LedgerChainTransactionRole
	for index, isOwned := range owned {
		if isOwned {
			roles = append(roles, models.LedgerChainTransactionRole{
				ChainTransactionID: stored[index].ID, BlockchainID: batch.BlockchainID,
				Role: models.LedgerTransactionSourceDeposit, CreatedAt: now,
			})
		}
	}
	if len(roles) != 0 {
		create := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "chain_transaction_id"}, {Name: "role"}},
			DoNothing: true,
		}).Omit(clause.Associations).CreateInBatches(&roles, insertChunk)
		if create.Error != nil {
			return fmt.Errorf("attach transaction visibility: %w", create.Error)
		}
		result.LedgerLinksCreated += int(create.RowsAffected)
	}
	return nil
}

// Locks the stored events in key order and marks those that agree with their copy, and the orphans to replace.
func matchStoredEvents(
	tx *gorm.DB, batch preparedBatch, stored []models.ChainTransaction, writes []eventWrite,
) error {
	var keys []string
	for _, write := range writes {
		if !write.written {
			keys = append(keys, write.record.EventKey)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	incumbents := make(map[string]models.ChainEvent, len(keys))
	var ids []uuid.UUID
	for chunk := range slices.Chunk(keys, insertChunk) {
		var rows []models.ChainEvent
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("blockchain_id = ? AND event_key IN ?", batch.BlockchainID, chunk).
			Order("event_key").Find(&rows).Error; err != nil {
			return fmt.Errorf("reload chain events: %w", err)
		}
		for _, row := range rows {
			incumbents[row.EventKey] = row
			ids = append(ids, row.ID)
		}
	}
	effects := make(map[uuid.UUID][]models.ChainEffect, len(ids))
	for chunk := range slices.Chunk(ids, insertChunk) {
		var effectRows []models.ChainEffect
		if err := tx.Where("blockchain_id = ? AND event_id IN ?", batch.BlockchainID, chunk).
			Order("event_id, effect_index, effect_key").Find(&effectRows).Error; err != nil {
			return fmt.Errorf("load effects of stored events: %w", err)
		}
		for _, row := range effectRows {
			effects[row.EventID] = append(effects[row.EventID], row)
		}
	}
	for index := range writes {
		write := &writes[index]
		incumbent, found := incumbents[write.record.EventKey]
		if write.written || !found {
			continue
		}
		storedTransaction, transaction := &stored[write.transaction], &batch.Transactions[write.transaction]
		said, returned := incumbent.RewoundFrom[transaction.Block.Hash]
		was := models.ChainTransaction{SenderAddress: transaction.SenderAddress, RecipientAddress: transaction.RecipientAddress,
			Succeeded: said.Succeeded, Fee: said.Fee, RawFee: said.RawFee}
		if !transactionEnvelopeMatches(&was, transaction) {
			return newContentConflict(batch, transaction, write.incoming.EventKey, transactionDifference(&was, transaction))
		}
		if eventHeaderMatches(&incumbent, storedTransaction, write.incoming) &&
			effectsMatch(effects[incumbent.ID], write.incoming) {
			write.record, write.effects, write.matched = incumbent, effects[incumbent.ID], true
			continue
		}
		if returned || !supersedes(batch, &incumbent, storedTransaction, transaction) {
			return newContentConflict(batch, transaction, write.incoming.EventKey,
				eventDifference(&incumbent, effects[incumbent.ID], storedTransaction, write.incoming))
		}
		write.supersedes = incumbent.ID
	}
	return nil
}

// A node batch, or a walk of the block the transaction is stored in, replaces an orphaned event of the same
// transaction, unless its block already gave that event.
func supersedes(
	batch preparedBatch, incumbent *models.ChainEvent, storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
) bool {
	return incumbent.Status == models.ChainEventStatusOrphaned &&
		incumbent.ChainTransactionID != nil && *incumbent.ChainTransactionID == storedTransaction.ID &&
		(batch.Source == models.ChainEventSourceNode || sameInclusion(storedTransaction, incomingTransaction))
}

// A retired event's key: its own key, this suffix and its id.
const supersededKey = "#superseded:"

// A re-inclusion re-derives what its block decided (a fee, a transfer); the orphans keep their postings, retired.
func supersedeOrphanedEvents(tx *gorm.DB, writes []eventWrite, now time.Time) error {
	var retired []uuid.UUID
	var records []models.ChainEvent
	var replacing []*eventWrite
	for index := range writes {
		if write := &writes[index]; write.supersedes != uuid.Nil {
			retired = append(retired, write.supersedes)
			records = append(records, write.record)
			replacing = append(replacing, write)
		}
	}
	for chunk := range slices.Chunk(retired, insertChunk) {
		retire := tx.Model(&models.ChainEvent{}).Where("id IN ? AND status = ?", chunk, models.ChainEventStatusOrphaned).
			Updates(map[string]any{"event_key": gorm.Expr("event_key || ?::text || id::text", supersededKey), "updated_at": now})
		if retire.Error != nil {
			return fmt.Errorf("retire superseded events: %w", retire.Error)
		}
		if retire.RowsAffected != int64(len(chunk)) {
			return fmt.Errorf("retire superseded events: %d of %d changed concurrently",
				int64(len(chunk))-retire.RowsAffected, len(chunk))
		}
	}
	written, err := insertFresh(tx, records, func(record *models.ChainEvent) uuid.UUID { return record.ID },
		"blockchain_id", "event_key")
	if err != nil {
		return fmt.Errorf("insert superseding chain events: %w", err)
	}
	for index, write := range replacing {
		write.written = written[index]
	}
	return nil
}

func loadAssetSpecs(tx *gorm.DB, blockchainID uuid.UUID, revision int64, transactions []Transaction) (map[uuid.UUID]assetSpec, error) {
	ids := make([]uuid.UUID, 0)
	seen := make(map[uuid.UUID]struct{})
	for _, transaction := range transactions {
		for _, event := range transaction.Events {
			for _, effect := range event.Effects {
				if _, exists := seen[effect.ChainAssetID]; !exists {
					seen[effect.ChainAssetID] = struct{}{}
					ids = append(ids, effect.ChainAssetID)
				}
			}
		}
	}
	if len(ids) == 0 {
		var count int64
		if err := tx.Table("asset_allowlist_revisions").
			Where("blockchain_id = ? AND revision = ?", blockchainID, revision).
			Count(&count).Error; err != nil {
			return nil, fmt.Errorf("load allowlist revision: %w", err)
		}
		if count != 1 {
			return nil, fmt.Errorf("%w: blockchain %s has no allowlist revision %d", ErrInvalidBatch, blockchainID, revision)
		}
		return map[uuid.UUID]assetSpec{}, nil
	}
	type row struct {
		ID          uuid.UUID
		AmountModel ledger.AmountModel
		Decimals    *int
		Allowed     bool
	}
	var rows []row
	result := tx.Raw(`
		SELECT asset.id,
		       asset.amount_model,
		       asset.decimals,
		       EXISTS (
		           SELECT 1
		             FROM jsonb_array_elements(revision.manifest) AS item
		            WHERE item->>'asset_id' = asset.id::text
		       ) AS allowed
		  FROM chain_assets AS asset
		  JOIN asset_allowlist_revisions AS revision
		    ON revision.blockchain_id = asset.blockchain_id
		   AND revision.revision = ?
		 WHERE asset.blockchain_id = ?
		   AND asset.id IN ?
	`, revision, blockchainID, ids).Scan(&rows)
	if result.Error != nil {
		return nil, fmt.Errorf("load canonical assets: %w", result.Error)
	}
	if len(rows) != len(ids) {
		return nil, fmt.Errorf("%w: an effect asset is missing from blockchain %s revision %d", ErrInvalidBatch, blockchainID, revision)
	}
	specs := make(map[uuid.UUID]assetSpec, len(rows))
	for _, row := range rows {
		if !row.Allowed {
			return nil, fmt.Errorf("%w: asset %s is absent from allowlist revision %d", ErrInvalidBatch, row.ID, revision)
		}
		specs[row.ID] = assetSpec(row)
	}
	return specs, nil
}

func validateExactEffects(transactions []Transaction, specs map[uuid.UUID]assetSpec) error {
	for _, transaction := range transactions {
		for _, event := range transaction.Events {
			for _, effect := range event.Effects {
				spec := specs[effect.ChainAssetID]
				switch spec.AmountModel {
				case ledger.AmountModelAtomicInteger:
					if spec.Decimals == nil || *spec.Decimals < 0 || *spec.Decimals > 255 {
						return fmt.Errorf("%w: asset %s has invalid integer decimals", ErrInvalidBatch, spec.ID)
					}
					atomic := new(big.Int)
					if _, ok := atomic.SetString(effect.RawAmount, 10); !ok || atomic.String() != effect.RawAmount {
						return fmt.Errorf("%w: effect %q raw atomic amount is not canonical", ErrInvalidBatch, effect.EffectKey)
					}
					amount, err := ledger.ExactAmountFromAtomic(atomic, uint32(*spec.Decimals))
					if err != nil || amount.Cmp(effect.Amount) != 0 {
						return fmt.Errorf("%w: effect %q exact amount differs from raw atomic amount", ErrInvalidBatch, effect.EffectKey)
					}
				default:
					return fmt.Errorf("%w: asset %s has unsupported amount model %q", ErrInvalidBatch, spec.ID, spec.AmountModel)
				}
			}
		}
	}
	return nil
}

// LoadActivePolicy reads the policy the network's head names, or one with no ID when it names none. Both rows stay
// locked FOR SHARE until tx ends, so a policy change waits for its reader.
func LoadActivePolicy(tx *gorm.DB, blockchainID uuid.UUID) (PolicySnapshot, error) {
	var snapshot PolicySnapshot
	err := tx.Raw(`
		SELECT policy.id,
		       policy.version,
		       policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id
		   AND policy.version = head.policy_version
		   AND policy.blockchain_id = head.blockchain_id
		 WHERE head.blockchain_id = ?
		 FOR SHARE OF head, policy
	`, blockchainID).Scan(&snapshot).Error
	return snapshot, err
}

func newTransactionRecord(
	batch preparedBatch, policy PolicySnapshot, incoming *Transaction, now time.Time,
) (models.ChainTransaction, error) {
	position := incoming.Block.Position
	blockHash := incoming.Block.Hash
	metadata := datatypes.JSON(append([]byte(nil), incoming.Metadata...))
	record := models.ChainTransaction{
		ID:                       uuid.New(),
		BlockchainID:             batch.BlockchainID,
		TxHash:                   incoming.TxHash,
		InclusionBlockID:         incoming.Block.ID,
		InclusionPosition:        &position,
		InclusionBlockHash:       &blockHash,
		State:                    models.ChainTransactionStateDetected,
		Succeeded:                incoming.Succeeded,
		EffectivePolicyID:        policy.ID,
		EffectivePolicyVersion:   policy.Version,
		ConfirmationCalculatedAt: now,
		ScannerStale:             true,
		Fee:                      incoming.Fee,
		RawFee:                   incoming.RawFee,
		SenderAddress:            incoming.SenderAddress,
		RecipientAddress:         incoming.RecipientAddress,
		Metadata:                 metadata,
		CreatedAt:                now,
		UpdatedAt:                now,
	}
	if policy.RequiredConfirmationCount == nil || *policy.RequiredConfirmationCount <= 0 ||
		position > math.MaxInt64-*policy.RequiredConfirmationCount+1 {
		return models.ChainTransaction{}, fmt.Errorf("%w: invalid count confirmation snapshot", ErrInvalidBatch)
	}
	zero := int64(0)
	progress := int16(0)
	remaining := *policy.RequiredConfirmationCount
	requiredPosition := position + remaining - 1
	record.RequiredConfirmationCount = &remaining
	record.CurrentConfirmationCount = &zero
	record.RemainingConfirmationCount = &remaining
	record.ProgressPercent = &progress
	record.RequiredPosition = &requiredPosition
	return record, nil
}

func (w *Writer) ensureTransaction(
	tx *gorm.DB,
	batch preparedBatch,
	policy PolicySnapshot,
	incoming *Transaction,
	now time.Time,
) (models.ChainTransaction, bool, error) {
	record, err := newTransactionRecord(batch, policy, incoming, now)
	if err != nil {
		return models.ChainTransaction{}, false, err
	}
	create := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "blockchain_id"}, {Name: "tx_hash"}},
		DoNothing: true,
	}).Omit(clause.Associations).Create(&record)
	if create.Error != nil {
		return models.ChainTransaction{}, false, fmt.Errorf("insert chain transaction %q: %w", incoming.TxHash, create.Error)
	}
	if create.RowsAffected == 1 {
		return record, true, nil
	}

	var incumbent models.ChainTransaction
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("blockchain_id = ? AND tx_hash = ?", batch.BlockchainID, incoming.TxHash).
		First(&incumbent).Error; err != nil {
		return models.ChainTransaction{}, false, fmt.Errorf("reload chain transaction %q: %w", incoming.TxHash, err)
	}
	reincluded, err := reinclusion(tx, batch, &incumbent, incoming)
	if err != nil {
		return models.ChainTransaction{}, false, err
	}
	if transactionEnvelopeMatches(&incumbent, incoming) {
		if err := reconcileTransactionOutcome(tx, &incumbent, incoming, now); err != nil {
			return models.ChainTransaction{}, false, err
		}
		if err := reconcileTransactionFee(tx, &incumbent, incoming, now); err != nil {
			return models.ChainTransaction{}, false, err
		}
		if err := w.reconcileTransactionInclusion(tx, policy, &incumbent, incoming, reincluded, false, now); err != nil {
			return models.ChainTransaction{}, false, err
		}
		return incumbent, false, nil
	}
	// A fee and an outcome belong to an inclusion: a reverted transaction's new block charges its own.
	if reincluded != nil && incumbent.State == models.ChainTransactionStateReverted &&
		optionalStringEqual(incumbent.SenderAddress, incoming.SenderAddress) &&
		optionalStringEqual(incumbent.RecipientAddress, incoming.RecipientAddress) {
		if err := w.reconcileTransactionInclusion(tx, policy, &incumbent, incoming, reincluded, true, now); err != nil {
			return models.ChainTransaction{}, false, err
		}
		return incumbent, false, nil
	}
	return models.ChainTransaction{}, false, newContentConflict(batch, incoming, incoming.Events[0].EventKey,
		transactionDifference(&incumbent, incoming))
}

// A missing outcome or fee is absent evidence, compatible with a known value;
// only two known values that differ are a conflict.
func transactionEnvelopeMatches(incumbent *models.ChainTransaction, incoming *Transaction) bool {
	if incumbent == nil ||
		!optionalStringEqual(incumbent.SenderAddress, incoming.SenderAddress) ||
		!optionalStringEqual(incumbent.RecipientAddress, incoming.RecipientAddress) ||
		(incumbent.Succeeded != nil && incoming.Succeeded != nil && *incumbent.Succeeded != *incoming.Succeeded) {
		return false
	}
	if incumbent.Fee != nil && incoming.Fee != nil && incumbent.Fee.Cmp(*incoming.Fee) != 0 {
		return false
	}
	if incumbent.RawFee != nil && incoming.RawFee != nil && *incumbent.RawFee != *incoming.RawFee {
		return false
	}
	return true
}

// Every update here names updated_at: gorm would otherwise stamp it with the host's clock.
func reconcileTransactionFee(tx *gorm.DB, incumbent *models.ChainTransaction, incoming *Transaction, now time.Time) error {
	if incumbent.Fee != nil || incoming.Fee == nil || incoming.RawFee == nil {
		return nil
	}
	update := tx.Model(&models.ChainTransaction{}).Where("id = ? AND fee IS NULL", incumbent.ID).
		Updates(map[string]any{"fee": *incoming.Fee, "raw_fee": *incoming.RawFee, "updated_at": now})
	if update.Error != nil {
		return fmt.Errorf("persist chain transaction %q fee: %w", incoming.TxHash, update.Error)
	}
	if update.RowsAffected != 1 {
		return fmt.Errorf("persist chain transaction %q fee: transaction changed concurrently", incoming.TxHash)
	}
	fee, rawFee := *incoming.Fee, *incoming.RawFee
	incumbent.Fee, incumbent.RawFee = &fee, &rawFee
	return nil
}

func reconcileTransactionOutcome(tx *gorm.DB, incumbent *models.ChainTransaction, incoming *Transaction, now time.Time) error {
	if incumbent.Succeeded != nil || incoming.Succeeded == nil {
		return nil
	}
	update := tx.Model(&models.ChainTransaction{}).Where("id = ? AND succeeded IS NULL", incumbent.ID).
		Updates(map[string]any{"succeeded": *incoming.Succeeded, "updated_at": now})
	if update.Error != nil {
		return fmt.Errorf("persist chain transaction %q receipt outcome: %w", incoming.TxHash, update.Error)
	}
	if update.RowsAffected != 1 {
		return fmt.Errorf("persist chain transaction %q receipt outcome: transaction changed concurrently", incoming.TxHash)
	}
	outcome := *incoming.Succeeded
	incumbent.Succeeded = &outcome
	return nil
}

func sameInclusion(incumbent *models.ChainTransaction, incoming *Transaction) bool {
	return incumbent.InclusionPosition != nil && incumbent.InclusionBlockHash != nil &&
		*incumbent.InclusionPosition == incoming.Block.Position &&
		*incumbent.InclusionBlockHash == incoming.Block.Hash
}

// The block to re-include the incumbent in, nil for none. A node batch re-includes it when the reorg handler reverted
// it, or orphaned its events elsewhere; a walk only a reverted one, in a block the scanner holds canonical, or in one it
// keeps no row of: the page's fence let that one through, as it does for a payment never seen.
func reinclusion(
	tx *gorm.DB, batch preparedBatch, incumbent *models.ChainTransaction, incoming *Transaction,
) (*BlockReference, error) {
	block := incoming.Block
	if batch.Source != models.ChainEventSourceNode {
		if incumbent.State != models.ChainTransactionStateReverted {
			return nil, nil
		}
		var stored []models.ChainBlock
		if err := tx.Where("blockchain_id = ? AND position = ? AND block_hash = ?", batch.BlockchainID, block.Position,
			block.Hash).Find(&stored).Error; err != nil {
			return nil, fmt.Errorf("find the scanner's block of transaction %q: %w", incoming.TxHash, err)
		}
		if len(stored) > 0 {
			if stored[0].Status != models.ChainBlockStatusCanonical {
				return nil, nil
			}
			block.ID = &stored[0].ID
		}
		return &block, nil
	}
	if incumbent.State == models.ChainTransactionStateReverted {
		return &block, nil
	}
	if sameInclusion(incumbent, incoming) {
		return nil, nil
	}
	var orphanedEvents int64
	if err := tx.Model(&models.ChainEvent{}).
		Where("chain_transaction_id = ? AND status = ?", incumbent.ID, models.ChainEventStatusOrphaned).
		Count(&orphanedEvents).Error; err != nil {
		return nil, fmt.Errorf("check reorg state for transaction %q: %w", incoming.TxHash, err)
	}
	if orphanedEvents == 0 {
		return nil, nil
	}
	return &block, nil
}

// replaceEnvelope takes the incoming fee and outcome: the re-inclusion's block, reincluded, charged them. A re-inclusion
// waits for the policy in force when that asks for more than the count it was detected under.
func (w *Writer) reconcileTransactionInclusion(
	tx *gorm.DB,
	policy PolicySnapshot,
	incumbent *models.ChainTransaction,
	incoming *Transaction,
	reincluded *BlockReference,
	replaceEnvelope bool,
	now time.Time,
) error {
	if reincluded == nil {
		// Coordinates are provenance: the incumbent keeps its inclusion until the reorg handler orphans it.
		if sameInclusion(incumbent, incoming) && incumbent.InclusionBlockID == nil && incoming.Block.ID != nil {
			if err := tx.Model(&models.ChainTransaction{}).Where("id = ?", incumbent.ID).
				Updates(map[string]any{"inclusion_block_id": *incoming.Block.ID, "updated_at": now}).Error; err != nil {
				return fmt.Errorf("anchor chain transaction %q: %w", incoming.TxHash, err)
			}
			incumbent.InclusionBlockID = incoming.Block.ID
		}
		return nil
	}

	updates := map[string]any{
		"inclusion_block_id":         reincluded.ID,
		"inclusion_position":         reincluded.Position,
		"inclusion_block_hash":       reincluded.Hash,
		"state":                      models.ChainTransactionStateDetected,
		"confirmation_calculated_at": now,
		"processed_position":         nil,
		"scanner_stale":              true,
		"scanner_lag":                nil,
		"confirmed_at":               nil,
		"reverted_at":                nil,
		"updated_at":                 now,
	}
	if replaceEnvelope && incoming.Fee != nil {
		updates["fee"], updates["raw_fee"] = *incoming.Fee, *incoming.RawFee
	}
	if replaceEnvelope && incoming.Succeeded != nil {
		updates["succeeded"] = *incoming.Succeeded
	}
	if incumbent.RequiredConfirmationCount == nil || *incumbent.RequiredConfirmationCount <= 0 {
		return fmt.Errorf("%w: invalid incumbent count confirmation snapshot", ErrInvalidBatch)
	}
	remaining := *incumbent.RequiredConfirmationCount
	if policy.RequiredConfirmationCount != nil && *policy.RequiredConfirmationCount > remaining {
		remaining = *policy.RequiredConfirmationCount
		updates["effective_policy_id"], updates["effective_policy_version"] = policy.ID, policy.Version
		updates["required_confirmation_count"] = remaining
	}
	if incoming.Block.Position > math.MaxInt64-remaining+1 {
		return fmt.Errorf("%w: invalid incumbent count confirmation snapshot", ErrInvalidBatch)
	}
	updates["current_confirmation_count"] = int64(0)
	updates["remaining_confirmation_count"] = remaining
	updates["progress_percent"] = int16(0)
	updates["required_position"] = incoming.Block.Position + remaining - 1
	if err := tx.Model(&models.ChainTransaction{}).Where("id = ?", incumbent.ID).Updates(updates).Error; err != nil {
		return fmt.Errorf("resurrect chain transaction %q: %w", incoming.TxHash, err)
	}
	return tx.First(incumbent, "id = ?", incumbent.ID).Error
}

func optionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func newEventRecord(
	batch preparedBatch, chainTransaction *models.ChainTransaction, incomingTransaction *Transaction, incoming *Event,
	now time.Time,
) models.ChainEvent {
	position := incomingTransaction.Block.Position
	blockHash := incomingTransaction.Block.Hash
	blockID := incomingTransaction.Block.ID
	if blockID == nil && sameInclusion(chainTransaction, incomingTransaction) {
		blockID = chainTransaction.InclusionBlockID // a walk names no block: the scanner's row of it, where one is held
	}
	transactionID := chainTransaction.ID
	return models.ChainEvent{
		ID:                 uuid.New(),
		BlockchainID:       batch.BlockchainID,
		ChainTransactionID: &transactionID,
		BlockID:            blockID,
		BlockPosition:      &position,
		BlockHash:          &blockHash,
		EventKey:           incoming.EventKey,
		TxID:               incoming.TxID,
		EventKind:          incoming.EventKind,
		Source:             batch.Source,
		Status:             batch.Status,
		Finality:           batch.Finality,
		AllowlistRevision:  batch.AllowlistRevision,
		EventTime:          incoming.EventTime,
		Metadata:           datatypes.JSON(append([]byte(nil), incoming.Metadata...)),
		CreatedAt:          now,
		UpdatedAt:          now,
	}
}

func newEffectRecord(batch preparedBatch, eventID uuid.UUID, effect Effect, walletID *uuid.UUID, now time.Time) models.ChainEffect {
	return models.ChainEffect{
		ID: uuid.New(), BlockchainID: batch.BlockchainID, EventID: eventID,
		EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
		ChainAssetID: effect.ChainAssetID, WalletID: walletID,
		Address: effect.Address, Amount: effect.Amount, RawAmount: effect.RawAmount,
		Kind: effect.Kind, Metadata: datatypes.JSON(append([]byte(nil), effect.Metadata...)),
		CreatedAt: now,
	}
}

// A node batch re-anchors a stored event it sees at the same coordinates, or one a reorg orphaned; a history walk only
// the latter, once its transaction is stored in the block the walk read.
func reanchors(
	batch preparedBatch, incumbent *models.ChainEvent, storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
) bool {
	if batch.Source != models.ChainEventSourceNode {
		return incumbent.Status == models.ChainEventStatusOrphaned && sameInclusion(storedTransaction, incomingTransaction)
	}
	sameCoordinates := incumbent.BlockPosition != nil && incumbent.BlockHash != nil &&
		*incumbent.BlockPosition == incomingTransaction.Block.Position &&
		*incumbent.BlockHash == incomingTransaction.Block.Hash
	return sameCoordinates || incumbent.Status == models.ChainEventStatusOrphaned
}

func reanchorUpdates(
	batch preparedBatch, storedTransaction *models.ChainTransaction, incomingTransaction *Transaction,
	eventTime *time.Time, now time.Time,
) map[string]any {
	blockID := incomingTransaction.Block.ID
	if blockID == nil {
		blockID = storedTransaction.InclusionBlockID
	}
	updates := map[string]any{
		"block_id":       blockID,
		"block_position": incomingTransaction.Block.Position,
		"block_hash":     incomingTransaction.Block.Hash,
		"status":         batch.Status,
		"finality":       batch.Finality,
		"event_time":     eventTime,
		"updated_at":     now,
	}
	if blockID == nil {
		updates["source"] = batch.Source // the scanner's events name its block, so one in a block without a row is the walk's
	}
	return updates
}

type ownershipRow struct {
	WalletID        uuid.UUID
	DepositWalletID uuid.UUID
}

type ownerKey struct {
	address string
	asset   uuid.UUID
}

// Every effect's controlling wallet, nil where none, one query per chunk of addresses.
func (w *Writer) resolveOwners(
	ctx context.Context, tx *gorm.DB, batch preparedBatch, effects []Effect,
) (map[ownerKey]*ownershipRow, error) {
	var addresses []string
	var assets []uuid.UUID
	seenAddresses, seenAssets := make(map[string]bool), make(map[uuid.UUID]bool)
	for _, effect := range effects {
		if !seenAddresses[effect.Address] {
			seenAddresses[effect.Address] = true
			addresses = append(addresses, effect.Address)
		}
		if !seenAssets[effect.ChainAssetID] {
			seenAssets[effect.ChainAssetID] = true
			assets = append(assets, effect.ChainAssetID)
		}
	}
	address, sameDeposit := "wallet.address", "deposit.address = wallet.address"
	if batch.mode == AddressCaseInsensitive {
		address, sameDeposit = "lower(btrim(wallet.address))", "lower(btrim(deposit.address)) = lower(btrim(wallet.address))"
	}
	found := make(map[ownerKey][]ownershipRow)
	for chunk := range slices.Chunk(addresses, insertChunk) {
		var rows []struct {
			Address         string
			ChainAssetID    uuid.UUID
			WalletID        uuid.UUID
			DepositWalletID uuid.UUID
		}
		// One array, each address found by index, and its deposit wallet by wallet_id alone: a cached statement's
		// generic plan otherwise reads every wallet of the network per chunk and matches it against each address.
		if err := tx.WithContext(ctx).Table("unnest(?::text[]) AS asked(address)", sqlfrag.TextArray(chunk)).
			Select(address+" AS address, requested.chain_asset_id, wallet.id AS wallet_id, deposit.id AS deposit_wallet_id").
			Joins("JOIN wallets AS wallet ON "+address+" = asked.address").
			Joins("JOIN wallet_meta AS metadata ON metadata.id = wallet.meta_id").
			Joins(`CROSS JOIN LATERAL (SELECT deposit.id, deposit.blockchain_id, deposit.status, deposit.address
				FROM deposit_wallets AS deposit WHERE deposit.wallet_id = wallet.id OFFSET 0) AS deposit`).
			// What the address accepts, every active asset of its network, decides what is credited there.
			Joins(`CROSS JOIN LATERAL (SELECT accepted.chain_asset_id FROM deposit_wallet_accepted_assets AS accepted
				WHERE accepted.deposit_wallet_id = deposit.id AND accepted.blockchain_id = deposit.blockchain_id
				  AND accepted.chain_asset_id IN ? OFFSET 0) AS requested`, assets).
			Where("metadata.blockchain_id = ? AND deposit.blockchain_id = metadata.blockchain_id", batch.BlockchainID).
			Where("deposit.blockchain_id = ? AND deposit.status = ?", batch.BlockchainID, models.DepositWalletStatusActive).
			Where(sameDeposit).
			Order("wallet.id, deposit.id").Scan(&rows).Error; err != nil {
			return nil, fmt.Errorf("resolve controlled wallets: %w", err)
		}
		for _, row := range rows {
			key := ownerKey{address: row.Address, asset: row.ChainAssetID}
			found[key] = append(found[key], ownershipRow{WalletID: row.WalletID, DepositWalletID: row.DepositWalletID})
		}
	}
	// Only the pairs an effect names: the query also returns other assets requested at these addresses.
	owners := make(map[ownerKey]*ownershipRow)
	for _, effect := range effects {
		key := ownerKey{address: effect.Address, asset: effect.ChainAssetID}
		rows := found[key]
		if _, done := owners[key]; done || len(rows) == 0 {
			continue
		}
		first := rows[0]
		for _, row := range rows[1:] {
			if row != first {
				return nil, fmt.Errorf("%w: network=%s asset=%s address=%q", ErrAmbiguousOwnership, batch.BlockchainID, key.asset, key.address)
			}
		}
		owners[key] = &first
	}
	return owners, nil
}

// Checks each stored effect against its owner now and adds the unnamed ones an owner claims to attach, by wallet.
func reconcileOwners(
	stored []models.ChainEffect, incoming *Event, owner func(Effect) (*ownershipRow, error),
	attach map[uuid.UUID][]uuid.UUID,
) (int, bool, error) {
	if len(stored) != len(incoming.Effects) {
		return 0, false, errors.New("canonical effect count changed after content comparison")
	}
	walletCount := 0
	owned := false
	for index, effect := range incoming.Effects {
		ownership, err := owner(effect)
		if err != nil {
			return 0, false, err
		}
		if ownership == nil {
			if stored[index].WalletID != nil {
				return 0, false, fmt.Errorf("controlled wallet attribution disappeared for event %q effect %q", incoming.EventKey, effect.EffectKey)
			}
			continue
		}
		owned = true
		walletCount++
		if stored[index].WalletID == nil {
			attach[ownership.WalletID] = append(attach[ownership.WalletID], stored[index].ID)
			continue
		}
		if *stored[index].WalletID != ownership.WalletID {
			return 0, false, fmt.Errorf("controlled wallet attribution changed for event %q effect %q", incoming.EventKey, effect.EffectKey)
		}
	}
	return walletCount, owned, nil
}

func attachWallets(tx *gorm.DB, attach map[uuid.UUID][]uuid.UUID) error {
	for walletID, ids := range attach {
		for chunk := range slices.Chunk(ids, insertChunk) {
			if err := tx.Model(&models.ChainEffect{}).Where("id IN ? AND wallet_id IS NULL", chunk).
				Update("wallet_id", walletID).Error; err != nil {
				return fmt.Errorf("attach controlled wallet %s to stored effects: %w", walletID, err)
			}
		}
	}
	return nil
}
