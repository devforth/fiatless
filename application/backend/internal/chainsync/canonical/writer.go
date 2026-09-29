package canonical

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strings"
	"time"

	"fiatless/internal/dbclock"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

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

// Only created_at/updated_at; observation and detection times come from the database clock.
func WithClock(now func() time.Time) Option {
	return func(writer *Writer) error {
		if now == nil {
			return errors.New("canonical writer clock cannot be nil")
		}
		writer.now = func() time.Time { return now().UTC() }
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
	now              func() time.Time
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
		now:              func() time.Time { return time.Now().UTC() },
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
	if batch.ObservedAt.IsZero() {
		// Read the database clock once so the batch carries one instant; never stamp it in Go.
		now, err := dbclock.Wall(tx)
		if err != nil {
			return Result{}, err
		}
		batch.ObservedAt = now.UTC().Truncate(time.Microsecond)
	}

	var result Result
	for transactionIndex := range batch.Transactions {
		incoming := &batch.Transactions[transactionIndex]
		chainTransaction, created, conflict, ensureErr := w.ensureTransaction(tx, batch, policy, incoming)
		if ensureErr != nil {
			return Result{}, ensureErr
		}
		if conflict != nil {
			return Result{}, conflict
		}
		if created {
			result.TransactionsCreated++
		}
		for eventIndex := range incoming.Events {
			eventResult, eventConflict, eventErr := w.ensureEvent(ctx, tx, batch, &chainTransaction, incoming, &incoming.Events[eventIndex])
			if eventErr != nil {
				return Result{}, eventErr
			}
			if eventConflict != nil {
				return Result{}, eventConflict
			}
			result.EventsCreated += eventResult.EventsCreated
			result.EffectsCreated += eventResult.EffectsCreated
			result.ObservationsCreated += eventResult.ObservationsCreated
			result.WalletEffects += eventResult.WalletEffects
			result.ProjectLinksCreated += eventResult.ProjectLinksCreated
		}
	}
	return result, nil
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

func (w *Writer) ensureTransaction(
	tx *gorm.DB,
	batch preparedBatch,
	policy policySnapshot,
	incoming *Transaction,
) (models.ChainTransaction, bool, *ContentConflictError, error) {
	now := w.now()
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
			return models.ChainTransaction{}, false, nil, fmt.Errorf("%w: invalid count confirmation snapshot", ErrInvalidBatch)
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
		if err := reconcileTransactionOutcome(tx, &incumbent, incoming); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		if err := reconcileTransactionFee(tx, &incumbent, incoming); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		if err := w.reconcileTransactionInclusion(tx, batch, &incumbent, incoming, reincluded, false); err != nil {
			return models.ChainTransaction{}, false, nil, err
		}
		return incumbent, false, nil, nil
	}
	// A fee and an outcome belong to an inclusion: a reverted transaction's new block charges its own.
	if reincluded && incumbent.State == models.ChainTransactionStateReverted &&
		optionalStringEqual(incumbent.SenderAddress, incoming.SenderAddress) &&
		optionalStringEqual(incumbent.RecipientAddress, incoming.RecipientAddress) {
		if err := w.reconcileTransactionInclusion(tx, batch, &incumbent, incoming, true, true); err != nil {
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

func reconcileTransactionFee(tx *gorm.DB, incumbent *models.ChainTransaction, incoming *Transaction) error {
	if incumbent.Fee != nil || incoming.Fee == nil || incoming.RawFee == nil {
		return nil
	}
	update := tx.Model(&models.ChainTransaction{}).Where("id = ? AND fee IS NULL", incumbent.ID).
		Updates(map[string]any{"fee": *incoming.Fee, "raw_fee": *incoming.RawFee})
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

func reconcileTransactionOutcome(tx *gorm.DB, incumbent *models.ChainTransaction, incoming *Transaction) error {
	if incumbent.Succeeded != nil || incoming.Succeeded == nil {
		return nil
	}
	update := tx.Model(&models.ChainTransaction{}).Where("id = ? AND succeeded IS NULL", incumbent.ID).
		Update("succeeded", *incoming.Succeeded)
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
) error {
	if batch.Source != models.ChainEventSourceNode {
		return nil
	}
	if !reincluded {
		// Coordinates are provenance: the incumbent keeps its inclusion until the reorg handler orphans it.
		if sameInclusion(incumbent, incoming) && incumbent.InclusionBlockID == nil && incoming.Block.ID != nil {
			if err := tx.Model(&models.ChainTransaction{}).Where("id = ?", incumbent.ID).
				Update("inclusion_block_id", *incoming.Block.ID).Error; err != nil {
				return fmt.Errorf("anchor chain transaction %q: %w", incoming.TxHash, err)
			}
			incumbent.InclusionBlockID = incoming.Block.ID
		}
		return nil
	}

	now := w.now()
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

func (w *Writer) ensureEvent(
	ctx context.Context,
	tx *gorm.DB,
	batch preparedBatch,
	chainTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	incoming *Event,
) (eventWriteResult, *ContentConflictError, error) {
	contentHash, err := eventContentHash(batch, incomingTransaction, incoming)
	if err != nil {
		return eventWriteResult{}, nil, err
	}
	position := incomingTransaction.Block.Position
	blockHash := incomingTransaction.Block.Hash
	now := w.now()
	record := models.ChainEvent{
		ID:                 uuid.New(),
		BlockchainID:       batch.BlockchainID,
		ChainTransactionID: &chainTransaction.ID,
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
			effectRecord := models.ChainEffect{
				ID: uuid.New(), BlockchainID: batch.BlockchainID, EventID: record.ID,
				EffectKey: effect.EffectKey, EffectIndex: effect.EffectIndex,
				ChainAssetID: effect.ChainAssetID, WalletID: walletID,
				Address: effect.Address, Amount: effect.Amount, RawAmount: effect.RawAmount,
				Kind: effect.Kind, Metadata: datatypes.JSON(append([]byte(nil), effect.Metadata...)),
				CreatedAt: now,
			}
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
			superseded, err := supersedeOrphanedEvent(tx, batch, &record, chainTransaction, incomingTransaction, now)
			if err != nil {
				return eventWriteResult{}, nil, err
			}
			if superseded {
				return w.ensureEvent(ctx, tx, batch, chainTransaction, incomingTransaction, incoming)
			}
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
	if batch.Source != models.ChainEventSourceNode {
		return nil
	}
	sameCoordinates := incumbent.BlockPosition != nil && incumbent.BlockHash != nil &&
		*incumbent.BlockPosition == incomingTransaction.Block.Position &&
		*incumbent.BlockHash == incomingTransaction.Block.Hash
	if !sameCoordinates && incumbent.Status != models.ChainEventStatusOrphaned {
		return nil
	}
	updates := map[string]any{
		"block_id":       incomingTransaction.Block.ID,
		"block_position": incomingTransaction.Block.Position,
		"block_hash":     incomingTransaction.Block.Hash,
		"status":         batch.Status,
		"finality":       batch.Finality,
		"event_time":     incomingEvent.EventTime,
		"updated_at":     now,
	}
	if err := tx.Model(&models.ChainEvent{}).Where("id = ?", incumbent.ID).Updates(updates).Error; err != nil {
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

// A re-inclusion re-derives what its block decided (a fee, a transfer); the orphaned event keeps its postings, retired.
func supersedeOrphanedEvent(
	tx *gorm.DB,
	batch preparedBatch,
	stored *models.ChainEvent,
	transaction *models.ChainTransaction,
	incoming *Transaction,
	now time.Time,
) (bool, error) {
	if batch.Source != models.ChainEventSourceNode || stored.Status != models.ChainEventStatusOrphaned ||
		stored.ChainTransactionID == nil || *stored.ChainTransactionID != transaction.ID {
		return false, nil
	}
	// Once observed at this block, the event is this inclusion's own: it must agree, never be replaced.
	var observedHere bool
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM chain_event_observations WHERE chain_event_id = ? AND block_hash = ?)`,
		stored.ID, incoming.Block.Hash).Scan(&observedHere).Error; err != nil {
		return false, fmt.Errorf("check observations of event %q: %w", stored.EventKey, err)
	}
	if observedHere {
		return false, nil
	}
	retire := tx.Model(&models.ChainEvent{}).Where("id = ? AND status = ?", stored.ID, models.ChainEventStatusOrphaned).
		Updates(map[string]any{"event_key": stored.EventKey + "#superseded:" + stored.ID.String(), "updated_at": now})
	if retire.Error != nil {
		return false, fmt.Errorf("retire superseded event %q: %w", stored.EventKey, retire.Error)
	}
	if retire.RowsAffected != 1 {
		return false, fmt.Errorf("retire superseded event %q: event changed concurrently", stored.EventKey)
	}
	return true, nil
}

type ownershipRow struct {
	WalletID        uuid.UUID
	DepositWalletID uuid.UUID
}

func (w *Writer) resolveWallet(ctx context.Context, tx *gorm.DB, batch preparedBatch, effect Effect) (*ownershipRow, error) {
	query := tx.WithContext(ctx).Table("wallets AS wallet").
		Select("wallet.id AS wallet_id, deposit.id AS deposit_wallet_id").
		Joins("JOIN wallet_meta AS metadata ON metadata.id = wallet.meta_id").
		Joins("JOIN deposit_wallets AS deposit ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = metadata.blockchain_id").
		Joins("JOIN deposit_wallet_requested_assets AS requested ON requested.deposit_wallet_id = deposit.id AND requested.blockchain_id = deposit.blockchain_id").
		Where("metadata.blockchain_id = ?", batch.BlockchainID).
		Where("deposit.blockchain_id = ? AND deposit.status = ?", batch.BlockchainID, models.DepositWalletStatusActive).
		Where("requested.chain_asset_id = ?", effect.ChainAssetID)
	if batch.mode == AddressCaseInsensitive {
		query = query.Where("lower(btrim(wallet.address)) = ? AND lower(btrim(deposit.address)) = ?", effect.Address, effect.Address)
	} else {
		query = query.Where("wallet.address = ? AND deposit.address = ?", effect.Address, effect.Address)
	}
	var rows []ownershipRow
	if err := query.Order("wallet.id, deposit.id").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("resolve controlled wallet for %q: %w", effect.Address, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	first := rows[0]
	for _, row := range rows[1:] {
		if row.WalletID != first.WalletID || row.DepositWalletID != first.DepositWalletID {
			return nil, fmt.Errorf("%w: network=%s asset=%s address=%q", ErrAmbiguousOwnership, batch.BlockchainID, effect.ChainAssetID, effect.Address)
		}
	}
	return &first, nil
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
	if len(stored) != len(incoming.Effects) {
		return 0, false, errors.New("canonical effect count changed after content comparison")
	}
	walletCount := 0
	owned := false
	for index, effect := range incoming.Effects {
		ownership, err := w.resolveWallet(ctx, tx, batch, effect)
		if err != nil {
			return 0, false, err
		}
		if ownership == nil {
			if stored[index].WalletID != nil {
				return 0, false, fmt.Errorf("controlled wallet attribution disappeared for event %q effect %q", incoming.EventKey, effect.EffectKey)
			}
			continue
		}
		walletID := &ownership.WalletID
		owned = true
		walletCount++
		if stored[index].WalletID == nil {
			if err := tx.Model(&models.ChainEffect{}).Where("id = ? AND wallet_id IS NULL", stored[index].ID).
				Update("wallet_id", *walletID).Error; err != nil {
				return 0, false, fmt.Errorf("attach controlled wallet to event %q effect %q: %w", incoming.EventKey, effect.EffectKey, err)
			}
			continue
		}
		if *stored[index].WalletID != *walletID {
			return 0, false, fmt.Errorf("controlled wallet attribution changed for event %q effect %q", incoming.EventKey, effect.EffectKey)
		}
	}
	return walletCount, owned, nil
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

func insertObservation(
	tx *gorm.DB,
	batch preparedBatch,
	event *models.ChainEvent,
	storedTransaction *models.ChainTransaction,
	incomingTransaction *Transaction,
	incoming *Event,
	contentHash [sha256.Size]byte,
) (bool, error) {
	record := models.ChainEventObservation{
		ID: uuid.New(), BlockchainID: batch.BlockchainID, ChainEventID: event.ID,
		Source: batch.Source, Provider: batch.Provider, ObservationKey: incoming.ObservationKey,
		BlockPosition: incomingTransaction.Block.Position, BlockHash: incomingTransaction.Block.Hash,
		ContentHash:     append([]byte(nil), contentHash[:]...),
		Metadata:        datatypes.JSON(append([]byte(nil), batch.ObservationMeta...)),
		FirstObservedAt: batch.ObservedAt, LastObservedAt: batch.ObservedAt,
	}
	create := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{
			{Name: "blockchain_id"}, {Name: "chain_event_id"}, {Name: "source"},
			{Name: "provider"}, {Name: "observation_key"},
		},
		DoNothing: true,
	}).Omit(clause.Associations).Create(&record)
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
