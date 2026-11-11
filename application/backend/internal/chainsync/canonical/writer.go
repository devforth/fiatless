package canonical

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/sqlfrag"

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

const defaultConflictWriteTimeout = 5 * time.Second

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

// Every batch, even an empty one, verifies the head still selects this policy version.
func WithExpectedConfirmationPolicy(blockchainID, policyID uuid.UUID, version int64) Option {
	return func(writer *Writer) error {
		if blockchainID == uuid.Nil || policyID == uuid.Nil || version <= 0 {
			return fmt.Errorf("%w: expected confirmation policy identity is invalid", ErrInvalidBatch)
		}
		if _, exists := writer.expectedPolicies[blockchainID]; exists {
			return fmt.Errorf("%w: expected confirmation policy for blockchain %s is configured more than once", ErrInvalidBatch, blockchainID)
		}
		writer.expectedPolicies[blockchainID] = confirmationPolicyRef{ID: policyID, Version: version}
		return nil
	}
}

// When Write returns it, the monetary batch has already rolled back.
type ContentConflictError struct {
	BlockchainID         uuid.UUID
	EventKey             string
	IncumbentSource      models.ChainEventSource
	ObservedSource       models.ChainEventSource
	IncumbentContentHash [sha256.Size]byte
	ObservedContentHash  [sha256.Size]byte
	Reason               string
	Provider             string
	ObservationKey       string
	Persisted            bool
}

func (e *ContentConflictError) Error() string {
	if e == nil {
		return ErrContentConflict.Error()
	}
	return fmt.Sprintf("%s: network=%s event=%q reason=%s", ErrContentConflict, e.BlockchainID, e.EventKey, e.Reason)
}

func (e *ContentConflictError) Unwrap() error { return ErrContentConflict }

type Writer struct {
	db               *gorm.DB
	addressModes     map[uuid.UUID]AddressMode
	expectedPolicies map[uuid.UUID]confirmationPolicyRef
	conflictTimeout  time.Duration
}

// Exact address matching is the default; EVM networks must opt into AddressCaseInsensitive.
func NewWriter(db *gorm.DB, options ...Option) (*Writer, error) {
	if db == nil {
		return nil, errors.New("canonical writer database is required")
	}
	writer := &Writer{
		db:               db,
		addressModes:     make(map[uuid.UUID]AddressMode),
		expectedPolicies: make(map[uuid.UUID]confirmationPolicyRef),
		conflictTimeout:  defaultConflictWriteTimeout,
	}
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

// On a content conflict the batch rolls back and the conflict is persisted in its own transaction.
func (w *Writer) Write(ctx context.Context, batch Batch) (Result, error) {
	if w == nil || w.db == nil {
		return Result{}, errors.New("canonical writer is not initialized")
	}
	prepared, err := w.prepare(batch)
	if err != nil {
		return Result{}, err
	}

	var result Result
	var conflict *ContentConflictError
	err = w.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var writeErr error
		result, writeErr = w.writePrepared(ctx, tx, prepared)
		if errors.As(writeErr, &conflict) {
			return conflict
		}
		return writeErr
	})
	if conflict == nil {
		return result, err
	}

	result = Result{}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.conflictTimeout)
	defer cancel()
	if persistErr := w.PersistConflict(persistCtx, conflict); persistErr != nil {
		return result, errors.Join(conflict, fmt.Errorf("persist canonical conflict: %w", persistErr))
	}
	conflict.Persisted = true
	return result, conflict
}

// On conflict the caller must roll back its outer transaction first, then call PersistConflict.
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

// Idempotent: re-reporting an open conflict never mutates the original evidence.
func (w *Writer) PersistConflict(ctx context.Context, conflict *ContentConflictError) error {
	if w == nil || w.db == nil {
		return errors.New("canonical writer is not initialized")
	}
	if conflict == nil || conflict.BlockchainID == uuid.Nil || strings.TrimSpace(conflict.EventKey) == "" ||
		conflict.IncumbentContentHash == conflict.ObservedContentHash {
		return fmt.Errorf("%w: incomplete conflict evidence", ErrInvalidBatch)
	}
	details, err := json.Marshal(map[string]string{
		"reason":          conflict.Reason,
		"provider":        conflict.Provider,
		"observation_key": conflict.ObservationKey,
	})
	if err != nil {
		return err
	}
	record := models.ChainIngestConflict{
		ID:                   uuid.New(),
		BlockchainID:         conflict.BlockchainID,
		EventKey:             conflict.EventKey,
		IncumbentSource:      conflict.IncumbentSource,
		ObservedSource:       conflict.ObservedSource,
		IncumbentContentHash: append([]byte(nil), conflict.IncumbentContentHash[:]...),
		ObservedContentHash:  append([]byte(nil), conflict.ObservedContentHash[:]...),
		Status:               models.ChainIngestConflictStatusOpen,
		Details:              datatypes.JSON(details),
	}
	// detected_at uses the column default: a Go-stamped time vs clock_timestamp() is a two-clock bug.
	return w.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations, "detected_at").Create(&record).Error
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
	if !batch.ObservedAt.IsZero() {
		batch.ObservedAt = batch.ObservedAt.UTC().Truncate(time.Microsecond)
	}
	meta, err := canonicalObject(batch.ObservationMeta)
	if err != nil {
		return preparedBatch{}, fmt.Errorf("%w: observation metadata: %v", ErrInvalidBatch, err)
	}
	batch.ObservationMeta = meta

	mode := w.addressModes[batch.BlockchainID]
	seenTransactions := make(map[string]struct{}, len(batch.Transactions))
	seenEvents := make(map[string]struct{})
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
			event.ObservationKey = strings.TrimSpace(event.ObservationKey)
			if event.EventKey == "" || event.TxID != transaction.TxHash || event.EventKind == "" || event.ObservationKey == "" {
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

type policySnapshot struct {
	ID                        uuid.UUID
	Version                   int64
	Mode                      models.ConfirmationPolicyMode
	RequiredConfirmationCount *int64
	TargetPhase               *models.ConfirmationPhase
}

type confirmationPolicyRef struct {
	ID      uuid.UUID
	Version int64
}

func (w *Writer) writePrepared(ctx context.Context, tx *gorm.DB, batch preparedBatch) (Result, error) {
	assetSpecs, err := loadAssetSpecs(tx, batch.BlockchainID, batch.AllowlistRevision, batch.Transactions)
	if err != nil {
		return Result{}, err
	}
	if err := validateExactEffects(batch.Transactions, assetSpecs); err != nil {
		return Result{}, err
	}
	policy, err := loadPolicySnapshot(tx, batch.BlockchainID)
	if err != nil {
		return Result{}, err
	}
	if expected, pinned := w.expectedPolicies[batch.BlockchainID]; pinned &&
		(policy.ID != expected.ID || policy.Version != expected.Version) {
		return Result{}, fmt.Errorf(
			"%w: blockchain %s confirmation policy head drifted from %s/v%d to %s/v%d",
			ErrInvalidBatch, batch.BlockchainID,
			expected.ID, expected.Version, policy.ID, policy.Version,
		)
	}
	if len(batch.Transactions) == 0 {
		return Result{}, nil
	}
	// One database instant per batch: CHECKs compare the worker's and the rewind's database stamps with created_at.
	now, err := dbclock.Wall(tx)
	if err != nil {
		return Result{}, err
	}
	if batch.ObservedAt.IsZero() {
		batch.ObservedAt = now
	}

	var result Result
	stored, err := w.ensureTransactions(tx, batch, policy, now, &result)
	if err != nil {
		return Result{}, err
	}
	if err := w.ensureEvents(ctx, tx, batch, stored, now, &result); err != nil {
		return Result{}, err
	}
	return result, nil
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
	tx *gorm.DB, batch preparedBatch, policy policySnapshot, now time.Time, result *Result,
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
		stored, created, conflict, err := w.ensureTransaction(tx, batch, policy, &batch.Transactions[index], now)
		if err != nil {
			return nil, err
		}
		if conflict != nil {
			return nil, conflict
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
	contentHash [sha256.Size]byte
	record      models.ChainEvent
	written     bool
	// Stored, and agreeing with its stored copy: reconciled with the others, not on its own.
	matched bool
	effects []models.ChainEffect
	// The orphaned event under this key that the incoming one replaces.
	supersedes uuid.UUID
}

// New, agreeing and superseding events go in bulk; one that conflicts with its stored copy goes one at a time.
func (w *Writer) ensureEvents(
	ctx context.Context, tx *gorm.DB, batch preparedBatch, stored []models.ChainTransaction, now time.Time,
	result *Result,
) error {
	var writes []eventWrite
	for transactionIndex := range batch.Transactions {
		incoming := &batch.Transactions[transactionIndex]
		for eventIndex := range incoming.Events {
			event := &incoming.Events[eventIndex]
			contentHash, err := eventContentHash(batch, incoming, event)
			if err != nil {
				return err
			}
			writes = append(writes, eventWrite{transaction: transactionIndex, incoming: event, contentHash: contentHash,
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
	observed, err := matchStoredEvents(tx, batch, stored, writes)
	if err != nil {
		return err
	}
	if err := supersedeOrphanedEvents(tx, writes, now); err != nil {
		return err
	}
	for _, write := range writes {
		if write.written || write.matched {
			continue
		}
		transaction := &batch.Transactions[write.transaction]
		eventResult, conflict, err := w.ensureEvent(ctx, tx, batch, &stored[write.transaction], transaction,
			write.incoming, now)
		if err != nil {
			return err
		}
		if conflict != nil {
			return conflict
		}
		result.EventsCreated += eventResult.EventsCreated
		result.EffectsCreated += eventResult.EffectsCreated
		result.ObservationsCreated += eventResult.ObservationsCreated
		result.WalletEffects += eventResult.WalletEffects
		result.ProjectLinksCreated += eventResult.ProjectLinksCreated
	}

	var named []Effect
	for _, write := range writes {
		if write.written || write.matched {
			named = append(named, write.incoming.Effects...)
		}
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
	var observations []models.ChainEventObservation
	var observers []*eventWrite
	reanchored := make(map[anchor][]uuid.UUID)
	attach := make(map[uuid.UUID][]uuid.UUID)
	owned := make([]bool, len(stored))
	for index := range writes {
		write := &writes[index]
		if !write.written && !write.matched {
			continue
		}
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
			if reanchors(batch, &write.record, transaction) {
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
		observations = append(observations,
			newObservationRecord(batch, &write.record, transaction, write.incoming, write.contentHash))
		observers = append(observers, write)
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
				Updates(reanchorUpdates(batch, transaction, eventTime, now)).Error; err != nil {
				return fmt.Errorf("re-anchor canonical events of %q: %w", transaction.TxHash, err)
			}
		}
	}
	if err := attachWallets(tx, attach); err != nil {
		return err
	}
	// Without it a first-seen deposit gets no visibility row and its credit is never posted.
	var roles []models.ProjectChainTransactionRole
	for index, isOwned := range owned {
		if isOwned {
			roles = append(roles, models.ProjectChainTransactionRole{
				ChainTransactionID: stored[index].ID, BlockchainID: batch.BlockchainID,
				Role: models.ProjectTransactionSourceDeposit, CreatedAt: now,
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
		result.ProjectLinksCreated += int(create.RowsAffected)
	}
	inserted, err := insertFresh(tx, observations,
		func(record *models.ChainEventObservation) uuid.UUID { return record.ID },
		"blockchain_id", "chain_event_id", "source", "provider", "observation_key")
	if err != nil {
		return fmt.Errorf("insert event observations: %w", err)
	}
	// A stored event observed again under the same identity refreshes it, if its digest is compatible.
	var refreshed []uuid.UUID
	for index, write := range observers {
		if inserted[index] {
			result.ObservationsCreated++
			continue
		}
		if write.written {
			return fmt.Errorf("insert event observation %q: the new event was already observed", write.incoming.EventKey)
		}
		identity, err := refreshedObservation(batch, write, observed[write.record.ID],
			&stored[write.transaction], &batch.Transactions[write.transaction])
		if err != nil {
			return err
		}
		refreshed = append(refreshed, identity)
	}
	for chunk := range slices.Chunk(refreshed, insertChunk) {
		update := tx.Model(&models.ChainEventObservation{}).Where("id IN ?", chunk).
			UpdateColumn("last_observed_at", gorm.Expr("GREATEST(last_observed_at, ?)", batch.ObservedAt))
		if update.Error != nil {
			return fmt.Errorf("refresh event observations: %w", update.Error)
		}
		if update.RowsAffected != int64(len(chunk)) {
			return fmt.Errorf("refresh event observations: %d of %d changed after content fencing",
				int64(len(chunk))-update.RowsAffected, len(chunk))
		}
	}
	return nil
}

// Locks the stored events in key order, marks those that agree with their copy, and returns their observations.
func matchStoredEvents(
	tx *gorm.DB, batch preparedBatch, stored []models.ChainTransaction, writes []eventWrite,
) (map[uuid.UUID][]models.ChainEventObservation, error) {
	var keys []string
	for _, write := range writes {
		if !write.written {
			keys = append(keys, write.record.EventKey)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	slices.Sort(keys)
	incumbents := make(map[string]models.ChainEvent, len(keys))
	var ids []uuid.UUID
	for chunk := range slices.Chunk(keys, insertChunk) {
		var rows []models.ChainEvent
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("blockchain_id = ? AND event_key IN ?", batch.BlockchainID, chunk).
			Order("event_key").Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("reload chain events: %w", err)
		}
		for _, row := range rows {
			incumbents[row.EventKey] = row
			ids = append(ids, row.ID)
		}
	}
	effects := make(map[uuid.UUID][]models.ChainEffect, len(ids))
	observations := make(map[uuid.UUID][]models.ChainEventObservation, len(ids))
	for chunk := range slices.Chunk(ids, insertChunk) {
		var effectRows []models.ChainEffect
		if err := tx.Where("blockchain_id = ? AND event_id IN ?", batch.BlockchainID, chunk).
			Order("event_id, effect_index, effect_key").Find(&effectRows).Error; err != nil {
			return nil, fmt.Errorf("load effects of stored events: %w", err)
		}
		for _, row := range effectRows {
			effects[row.EventID] = append(effects[row.EventID], row)
		}
		var observationRows []models.ChainEventObservation
		if err := tx.Where("blockchain_id = ? AND chain_event_id IN ?", batch.BlockchainID, chunk).
			Order("chain_event_id, first_observed_at, id").Find(&observationRows).Error; err != nil {
			return nil, fmt.Errorf("load observations of stored events: %w", err)
		}
		for _, row := range observationRows {
			observations[row.ChainEventID] = append(observations[row.ChainEventID], row)
		}
	}
	for index := range writes {
		write := &writes[index]
		incumbent, found := incumbents[write.record.EventKey]
		if write.written || !found {
			continue
		}
		transaction := &batch.Transactions[write.transaction]
		if !eventHeaderMatches(&incumbent, &stored[write.transaction], write.incoming) ||
			!effectsMatch(effects[incumbent.ID], write.incoming) ||
			!observationsAgree(batch, write, observations[incumbent.ID], &stored[write.transaction], transaction) {
			if supersedes(batch, &incumbent, &stored[write.transaction], observations[incumbent.ID], transaction) {
				write.supersedes = incumbent.ID
			}
			continue
		}
		write.record, write.effects, write.matched = incumbent, effects[incumbent.ID], true
	}
	return observations, nil
}

// A node batch replaces an orphaned event of the same transaction that was never observed at the incoming block.
func supersedes(
	batch preparedBatch, incumbent *models.ChainEvent, storedTransaction *models.ChainTransaction,
	observations []models.ChainEventObservation, incomingTransaction *Transaction,
) bool {
	if batch.Source != models.ChainEventSourceNode || incumbent.Status != models.ChainEventStatusOrphaned ||
		incumbent.ChainTransactionID == nil || *incumbent.ChainTransactionID != storedTransaction.ID {
		return false
	}
	// Once observed at this block, the event is this inclusion's own: it must agree, never be replaced.
	for _, observation := range observations {
		if observation.BlockHash == incomingTransaction.Block.Hash {
			return false
		}
	}
	return true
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

// Every observation of the event at this block has a digest the incoming one converges with.
func observationsAgree(
	batch preparedBatch, write *eventWrite, observations []models.ChainEventObservation,
	storedTransaction *models.ChainTransaction, incomingTransaction *Transaction,
) bool {
	var compatible map[[sha256.Size]byte]struct{}
	for _, observation := range observations {
		if observation.BlockHash != incomingTransaction.Block.Hash ||
			bytes.Equal(observation.ContentHash, write.contentHash[:]) {
			continue
		}
		if compatible == nil {
			var err error
			compatible, err = compatibleEventContentHashes(batch.BlockchainID, storedTransaction, incomingTransaction,
				write.incoming)
			if err != nil {
				return false
			}
		}
		if len(observation.ContentHash) != sha256.Size {
			return false
		}
		if _, agrees := compatible[[sha256.Size]byte(observation.ContentHash)]; !agrees {
			return false
		}
	}
	return true
}

// The stored observation a re-observation refreshes: same identity, and a digest compatible with this one.
func refreshedObservation(
	batch preparedBatch, write *eventWrite, observations []models.ChainEventObservation,
	storedTransaction *models.ChainTransaction, incomingTransaction *Transaction,
) (uuid.UUID, error) {
	for _, observation := range observations {
		if observation.Source != batch.Source || observation.Provider != batch.Provider ||
			observation.ObservationKey != write.incoming.ObservationKey {
			continue
		}
		if bytes.Equal(observation.ContentHash, write.contentHash[:]) {
			return observation.ID, nil
		}
		compatible, err := compatibleEventContentHashes(batch.BlockchainID, storedTransaction, incomingTransaction,
			write.incoming)
		if err != nil {
			return uuid.Nil, err
		}
		if len(observation.ContentHash) == sha256.Size {
			if _, agrees := compatible[[sha256.Size]byte(observation.ContentHash)]; agrees {
				return observation.ID, nil
			}
		}
		break
	}
	return uuid.Nil, fmt.Errorf("event observation %q changed after content fencing", write.incoming.EventKey)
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
		 FOR SHARE OF asset, revision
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
					if spec.Decimals == nil || *spec.Decimals < 0 {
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
				case ledger.AmountModelXRPLDecimal:
					if spec.Decimals != nil {
						return fmt.Errorf("%w: XRPL decimal asset %s unexpectedly has decimals", ErrInvalidBatch, spec.ID)
					}
					amount, err := ledger.ParseExactAmount(effect.RawAmount)
					if err != nil || amount.String() != effect.RawAmount || amount.Cmp(effect.Amount) != 0 {
						return fmt.Errorf("%w: effect %q exact amount differs from raw XRPL decimal", ErrInvalidBatch, effect.EffectKey)
					}
				default:
					return fmt.Errorf("%w: asset %s has unsupported amount model %q", ErrInvalidBatch, spec.ID, spec.AmountModel)
				}
			}
		}
	}
	return nil
}

func loadPolicySnapshot(tx *gorm.DB, blockchainID uuid.UUID) (policySnapshot, error) {
	var snapshot policySnapshot
	result := tx.Raw(`
		SELECT policy.id,
		       policy.version,
		       policy.mode,
		       policy.required_confirmation_count,
		       policy.target_phase
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id
		   AND policy.version = head.policy_version
		   AND policy.blockchain_id = head.blockchain_id
		 WHERE head.blockchain_id = ?
		 FOR SHARE OF head, policy
	`, blockchainID).Scan(&snapshot)
	if result.Error != nil {
		return policySnapshot{}, fmt.Errorf("load active confirmation policy: %w", result.Error)
	}
	if result.RowsAffected != 1 || snapshot.ID == uuid.Nil || !snapshot.Mode.Valid() {
		return policySnapshot{}, fmt.Errorf("%w: blockchain %s has no active confirmation policy", ErrInvalidBatch, blockchainID)
	}
	return snapshot, nil
}

func newTransactionRecord(
	batch preparedBatch, policy policySnapshot, incoming *Transaction, now time.Time,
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
		ConfirmationMode:         policy.Mode,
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
	if policy.Mode == models.ConfirmationPolicyModeCount {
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
	} else {
		record.TargetPhase = policy.TargetPhase
		phase := models.ConfirmationPhasePending
		if policy.Mode == models.ConfirmationPolicyModeValidated {
			phase = models.ConfirmationPhasePendingValidation
		}
		record.CurrentPhase = &phase
	}
	return record, nil
}

func (w *Writer) ensureTransaction(
	tx *gorm.DB,
	batch preparedBatch,
	policy policySnapshot,
	incoming *Transaction,
	now time.Time,
) (models.ChainTransaction, bool, *ContentConflictError, error) {
	record, err := newTransactionRecord(batch, policy, incoming, now)
	if err != nil {
		return models.ChainTransaction{}, false, nil, err
	}
	create := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "blockchain_id"}, {Name: "tx_hash"}},
		DoNothing: true,
	}).Omit(clause.Associations).Create(&record)
	if create.Error != nil {
		return models.ChainTransaction{}, false, nil, fmt.Errorf("insert chain transaction %q: %w", incoming.TxHash, create.Error)
	}
	if create.RowsAffected == 1 {
		return record, true, nil, nil
	}

	var incumbent models.ChainTransaction
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("blockchain_id = ? AND tx_hash = ?", batch.BlockchainID, incoming.TxHash).
		First(&incumbent).Error; err != nil {
		return models.ChainTransaction{}, false, nil, fmt.Errorf("reload chain transaction %q: %w", incoming.TxHash, err)
	}
	reincluded, err := reinclusion(tx, batch, &incumbent, incoming)
	if err != nil {
		return models.ChainTransaction{}, false, nil, err
	}
	if transactionEnvelopeMatches(&incumbent, incoming) {
		if err := reconcileTransactionOutcome(tx, &incumbent, incoming, now); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		if err := reconcileTransactionFee(tx, &incumbent, incoming, now); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		if err := w.reconcileTransactionInclusion(tx, batch, &incumbent, incoming, reincluded, false, now); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		return incumbent, false, nil, nil
	}
	// A fee and an outcome belong to an inclusion: a reverted transaction's new block charges its own.
	if reincluded && incumbent.State == models.ChainTransactionStateReverted &&
		optionalStringEqual(incumbent.SenderAddress, incoming.SenderAddress) &&
		optionalStringEqual(incumbent.RecipientAddress, incoming.RecipientAddress) {
		if err := w.reconcileTransactionInclusion(tx, batch, &incumbent, incoming, true, true, now); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		return incumbent, false, nil, nil
	}

	incumbentHash := transactionEnvelopeHash(&incumbent)
	observedHash := incomingTransactionEnvelopeHash(batch.BlockchainID, incoming)
	incumbentSource := models.ChainEventSourceNode
	var sourceRow struct{ Source models.ChainEventSource }
	if err := tx.Table("chain_events").Select("source").
		Where("chain_transaction_id = ?", incumbent.ID).Order("created_at, id").Limit(1).
		Scan(&sourceRow).Error; err == nil && sourceRow.Source.Valid() {
		incumbentSource = sourceRow.Source
	}
	eventKey := incoming.TxHash
	observationKey := incoming.TxHash
	if len(incoming.Events) != 0 {
		eventKey = incoming.Events[0].EventKey
		observationKey = incoming.Events[0].ObservationKey
	}
	return models.ChainTransaction{}, false, &ContentConflictError{
		BlockchainID: batch.BlockchainID, EventKey: eventKey,
		IncumbentSource: incumbentSource, ObservedSource: batch.Source,
		IncumbentContentHash: incumbentHash, ObservedContentHash: observedHash,
		Reason: "transaction_envelope_mismatch", Provider: batch.Provider, ObservationKey: observationKey,
	}, nil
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

// A node batch re-includes the incumbent when the reorg handler reverted it, or orphaned its events elsewhere.
func reinclusion(tx *gorm.DB, batch preparedBatch, incumbent *models.ChainTransaction, incoming *Transaction) (bool, error) {
	if batch.Source != models.ChainEventSourceNode {
		return false, nil
	}
	if incumbent.State == models.ChainTransactionStateReverted {
		return true, nil
	}
	if sameInclusion(incumbent, incoming) {
		return false, nil
	}
	var orphanedEvents int64
	if err := tx.Model(&models.ChainEvent{}).
		Where("chain_transaction_id = ? AND status = ?", incumbent.ID, models.ChainEventStatusOrphaned).
		Count(&orphanedEvents).Error; err != nil {
		return false, fmt.Errorf("check reorg state for transaction %q: %w", incoming.TxHash, err)
	}
	return orphanedEvents > 0, nil
}

// replaceEnvelope takes the incoming fee and outcome: the re-inclusion's block charged them.
func (w *Writer) reconcileTransactionInclusion(
	tx *gorm.DB,
	batch preparedBatch,
	incumbent *models.ChainTransaction,
	incoming *Transaction,
	reincluded, replaceEnvelope bool,
	now time.Time,
) error {
	if batch.Source != models.ChainEventSourceNode {
		return nil
	}
	if !reincluded {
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
		"inclusion_block_id":         incoming.Block.ID,
		"inclusion_position":         incoming.Block.Position,
		"inclusion_block_hash":       incoming.Block.Hash,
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
	if incumbent.ConfirmationMode == models.ConfirmationPolicyModeCount {
		if incumbent.RequiredConfirmationCount == nil || *incumbent.RequiredConfirmationCount <= 0 ||
			incoming.Block.Position > math.MaxInt64-*incumbent.RequiredConfirmationCount+1 {
			return fmt.Errorf("%w: invalid incumbent count confirmation snapshot", ErrInvalidBatch)
		}
		zero := int64(0)
		progress := int16(0)
		remaining := *incumbent.RequiredConfirmationCount
		updates["current_confirmation_count"] = zero
		updates["remaining_confirmation_count"] = remaining
		updates["progress_percent"] = progress
		updates["required_position"] = incoming.Block.Position + remaining - 1
		updates["current_phase"] = nil
	} else {
		phase := models.ConfirmationPhasePending
		if incumbent.ConfirmationMode == models.ConfirmationPolicyModeValidated {
			phase = models.ConfirmationPhasePendingValidation
		}
		updates["current_confirmation_count"] = nil
		updates["remaining_confirmation_count"] = nil
		updates["progress_percent"] = nil
		updates["required_position"] = nil
		updates["current_phase"] = phase
	}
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

type eventWriteResult struct {
	EventsCreated       int
	EffectsCreated      int
	ObservationsCreated int
	WalletEffects       int
	ProjectLinksCreated int
}

func newEventRecord(
	batch preparedBatch, chainTransaction *models.ChainTransaction, incomingTransaction *Transaction, incoming *Event,
	now time.Time,
) models.ChainEvent {
	position := incomingTransaction.Block.Position
	blockHash := incomingTransaction.Block.Hash
	transactionID := chainTransaction.ID
	return models.ChainEvent{
		ID:                 uuid.New(),
		BlockchainID:       batch.BlockchainID,
		ChainTransactionID: &transactionID,
		BlockID:            incomingTransaction.Block.ID,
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

func (w *Writer) ensureEvent(
	ctx context.Context,
	tx *gorm.DB,
	batch preparedBatch,
	chainTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	incoming *Event,
	now time.Time,
) (eventWriteResult, *ContentConflictError, error) {
	contentHash, err := eventContentHash(batch, incomingTransaction, incoming)
	if err != nil {
		return eventWriteResult{}, nil, err
	}
	record := newEventRecord(batch, chainTransaction, incomingTransaction, incoming, now)
	create := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "blockchain_id"}, {Name: "event_key"}},
		DoNothing: true,
	}).Omit(clause.Associations).Create(&record)
	if create.Error != nil {
		return eventWriteResult{}, nil, fmt.Errorf("insert chain event %q: %w", incoming.EventKey, create.Error)
	}

	result := eventWriteResult{}
	owned := false
	if create.RowsAffected == 1 {
		result.EventsCreated = 1
		for _, effect := range incoming.Effects {
			ownership, ownershipErr := w.resolveWallet(ctx, tx, batch, effect)
			if ownershipErr != nil {
				return eventWriteResult{}, nil, ownershipErr
			}
			var walletID *uuid.UUID
			if ownership != nil {
				walletID = &ownership.WalletID
				// Without this a first-seen deposit gets no visibility row and its credit is never posted.
				owned = true
			}
			effectRecord := newEffectRecord(batch, record.ID, effect, walletID, now)
			if err := tx.Omit(clause.Associations).Create(&effectRecord).Error; err != nil {
				return eventWriteResult{}, nil, fmt.Errorf("insert chain effect %q/%q: %w", incoming.EventKey, effect.EffectKey, err)
			}
			result.EffectsCreated++
			if walletID != nil {
				result.WalletEffects++
			}
		}
	} else {
		record = models.ChainEvent{}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("blockchain_id = ? AND event_key = ?", batch.BlockchainID, incoming.EventKey).
			First(&record).Error; err != nil {
			return eventWriteResult{}, nil, fmt.Errorf("reload chain event %q: %w", incoming.EventKey, err)
		}
		incumbentHash, incumbentSource, matches, compareErr := loadAndCompareEvent(
			tx, &record, chainTransaction, incomingTransaction, incoming,
			contentHash,
		)
		if compareErr != nil {
			return eventWriteResult{}, nil, compareErr
		}
		if !matches {
			return eventWriteResult{}, &ContentConflictError{
				BlockchainID: batch.BlockchainID, EventKey: incoming.EventKey,
				IncumbentSource: incumbentSource, ObservedSource: batch.Source,
				IncumbentContentHash: incumbentHash, ObservedContentHash: contentHash,
				Reason: "event_content_mismatch", Provider: batch.Provider, ObservationKey: incoming.ObservationKey,
			}, nil
		}
		if err := w.reconcileEventInclusion(tx, batch, &record, incomingTransaction, incoming, now); err != nil {
			return eventWriteResult{}, nil, err
		}
		walletCount, replayOwned, ownershipErr := w.reconcileWalletOwnership(ctx, tx, batch, &record, incoming)
		if ownershipErr != nil {
			return eventWriteResult{}, nil, ownershipErr
		}
		result.WalletEffects = walletCount
		owned = replayOwned
	}
	linksCreated, err := ensureProjectVisibility(tx, batch.BlockchainID, chainTransaction.ID, owned, now)
	if err != nil {
		return eventWriteResult{}, nil, err
	}
	result.ProjectLinksCreated = linksCreated

	created, err := insertObservation(tx, batch, &record, chainTransaction, incomingTransaction, incoming, contentHash)
	if err != nil {
		return eventWriteResult{}, nil, err
	}
	if created {
		result.ObservationsCreated = 1
	}
	return result, nil, nil
}

func (w *Writer) reconcileEventInclusion(
	tx *gorm.DB,
	batch preparedBatch,
	incumbent *models.ChainEvent,
	incomingTransaction *Transaction,
	incomingEvent *Event,
	now time.Time,
) error {
	if !reanchors(batch, incumbent, incomingTransaction) {
		return nil
	}
	if err := tx.Model(&models.ChainEvent{}).Where("id = ?", incumbent.ID).
		Updates(reanchorUpdates(batch, incomingTransaction, incomingEvent.EventTime, now)).Error; err != nil {
		return fmt.Errorf("re-anchor canonical event %q: %w", incumbent.EventKey, err)
	}
	incumbent.BlockID = incomingTransaction.Block.ID
	position := incomingTransaction.Block.Position
	blockHash := incomingTransaction.Block.Hash
	incumbent.BlockPosition = &position
	incumbent.BlockHash = &blockHash
	incumbent.Status = batch.Status
	incumbent.Finality = batch.Finality
	incumbent.EventTime = incomingEvent.EventTime
	incumbent.UpdatedAt = now
	return nil
}

// A node batch re-anchors a stored event it sees at the same coordinates, or one a reorg orphaned.
func reanchors(batch preparedBatch, incumbent *models.ChainEvent, incomingTransaction *Transaction) bool {
	if batch.Source != models.ChainEventSourceNode {
		return false
	}
	sameCoordinates := incumbent.BlockPosition != nil && incumbent.BlockHash != nil &&
		*incumbent.BlockPosition == incomingTransaction.Block.Position &&
		*incumbent.BlockHash == incomingTransaction.Block.Hash
	return sameCoordinates || incumbent.Status == models.ChainEventStatusOrphaned
}

func reanchorUpdates(
	batch preparedBatch, incomingTransaction *Transaction, eventTime *time.Time, now time.Time,
) map[string]any {
	return map[string]any{
		"block_id":       incomingTransaction.Block.ID,
		"block_position": incomingTransaction.Block.Position,
		"block_hash":     incomingTransaction.Block.Hash,
		"status":         batch.Status,
		"finality":       batch.Finality,
		"event_time":     eventTime,
		"updated_at":     now,
	}
}

type ownershipRow struct {
	WalletID        uuid.UUID
	DepositWalletID uuid.UUID
}

type ownerKey struct {
	address string
	asset   uuid.UUID
}

func (w *Writer) resolveWallet(ctx context.Context, tx *gorm.DB, batch preparedBatch, effect Effect) (*ownershipRow, error) {
	owners, err := w.resolveOwners(ctx, tx, batch, []Effect{effect})
	return owners[ownerKey{address: effect.Address, asset: effect.ChainAssetID}], err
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
			Joins("JOIN deposit_wallet_requested_assets AS requested ON requested.deposit_wallet_id = deposit.id AND requested.blockchain_id = deposit.blockchain_id").
			Where("metadata.blockchain_id = ? AND deposit.blockchain_id = metadata.blockchain_id", batch.BlockchainID).
			Where("deposit.blockchain_id = ? AND deposit.status = ?", batch.BlockchainID, models.DepositWalletStatusActive).
			Where("requested.chain_asset_id IN ?", assets).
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

func (w *Writer) reconcileWalletOwnership(
	ctx context.Context,
	tx *gorm.DB,
	batch preparedBatch,
	event *models.ChainEvent,
	incoming *Event,
) (int, bool, error) {
	var stored []models.ChainEffect
	if err := tx.Where("event_id = ?", event.ID).Order("effect_index, effect_key").Find(&stored).Error; err != nil {
		return 0, false, fmt.Errorf("load event effects for ownership: %w", err)
	}
	attach := make(map[uuid.UUID][]uuid.UUID)
	walletCount, owned, err := reconcileOwners(stored, incoming, func(effect Effect) (*ownershipRow, error) {
		return w.resolveWallet(ctx, tx, batch, effect)
	}, attach)
	if err != nil {
		return 0, false, err
	}
	return walletCount, owned, attachWallets(tx, attach)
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

func ensureProjectVisibility(
	tx *gorm.DB,
	blockchainID, chainTransactionID uuid.UUID,
	owned bool,
	createdAt time.Time,
) (int, error) {
	if !owned {
		return 0, nil
	}
	record := models.ProjectChainTransactionRole{
		ChainTransactionID: chainTransactionID,
		BlockchainID:       blockchainID,
		Role:               models.ProjectTransactionSourceDeposit,
		CreatedAt:          createdAt,
	}
	result := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "chain_transaction_id"}, {Name: "role"}},
		DoNothing: true,
	}).Omit(clause.Associations).Create(&record)
	if result.Error != nil {
		return 0, fmt.Errorf("attach transaction visibility: %w", result.Error)
	}
	return int(result.RowsAffected), nil
}

var observationIdentity = clause.OnConflict{
	Columns: []clause.Column{
		{Name: "blockchain_id"}, {Name: "chain_event_id"}, {Name: "source"},
		{Name: "provider"}, {Name: "observation_key"},
	},
	DoNothing: true,
}

func newObservationRecord(
	batch preparedBatch, event *models.ChainEvent, incomingTransaction *Transaction, incoming *Event,
	contentHash [sha256.Size]byte,
) models.ChainEventObservation {
	return models.ChainEventObservation{
		ID: uuid.New(), BlockchainID: batch.BlockchainID, ChainEventID: event.ID,
		Source: batch.Source, Provider: batch.Provider, ObservationKey: incoming.ObservationKey,
		BlockPosition: incomingTransaction.Block.Position, BlockHash: incomingTransaction.Block.Hash,
		ContentHash:     append([]byte(nil), contentHash[:]...),
		Metadata:        datatypes.JSON(append([]byte(nil), batch.ObservationMeta...)),
		FirstObservedAt: batch.ObservedAt, LastObservedAt: batch.ObservedAt,
	}
}

func insertObservation(
	tx *gorm.DB,
	batch preparedBatch,
	event *models.ChainEvent,
	storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	incoming *Event,
	contentHash [sha256.Size]byte,
) (bool, error) {
	record := newObservationRecord(batch, event, incomingTransaction, incoming, contentHash)
	create := tx.Clauses(observationIdentity).Omit(clause.Associations).Create(&record)
	if create.Error != nil {
		return false, fmt.Errorf("insert event observation %q: %w", incoming.EventKey, create.Error)
	}
	if create.RowsAffected == 1 {
		return true, nil
	}
	// A re-observation keeps its original digest; refresh it when that digest is any encoding
	// compatible with what is known now (an outcome or fee learned since).
	compatible, err := compatibleEventContentHashes(batch.BlockchainID, storedTransaction, incomingTransaction, incoming)
	if err != nil {
		return false, err
	}
	hashes := make([][]byte, 0, len(compatible)+1)
	hashes = append(hashes, contentHash[:])
	for hash := range compatible {
		hashes = append(hashes, append([]byte(nil), hash[:]...))
	}
	update := tx.Model(&models.ChainEventObservation{}).
		Where("blockchain_id = ? AND chain_event_id = ? AND source = ? AND provider = ? AND observation_key = ? AND content_hash IN ?",
			batch.BlockchainID, event.ID, batch.Source, batch.Provider, incoming.ObservationKey, hashes).
		UpdateColumn("last_observed_at", gorm.Expr("GREATEST(last_observed_at, ?)", batch.ObservedAt))
	if update.Error != nil {
		return false, fmt.Errorf("refresh event observation %q: %w", incoming.EventKey, update.Error)
	}
	if update.RowsAffected != 1 {
		return false, fmt.Errorf("event observation %q changed after content fencing", incoming.EventKey)
	}
	return false, nil
}
