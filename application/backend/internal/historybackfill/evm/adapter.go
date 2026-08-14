// Package evm implements bounded, historical EVM imports through Etherscan
// V2. It never chooses a boundary and never participates in live scanning.
package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
)

const (
	ProviderEtherscanV2  = "etherscan_v2"
	StreamTxList         = "evm_txlist"
	StreamTxListInternal = "evm_txlistinternal"
	StreamTokenTx        = "evm_tokentx"

	defaultPageSize = 100
	maximumPageSize = 1000
	cursorVersion   = 1
)

var emptyMetadata = json.RawMessage(`{}`)

// Client is the historical Etherscan capability used by the adapter. It
// enumerates candidate transactions and nothing else: the proxy endpoints are
// deliberately absent, because a provider confirming its own account rows
// through its own proxy module proves nothing about the chain.
type Client interface {
	ListNormalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error)
	ListInternalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error)
	ListERC20TransferLogs(context.Context, int64, string, string, bool, int64, int64, int, int) ([]etherscan.TransferLog, error)
}

// CanonicalSource is the node capability every written value comes from.
// *chainevm.RPCSource satisfies it, which is the point: the live scanner reads
// the same transactions through the same type.
type CanonicalSource interface {
	TransactionByHash(context.Context, string) (chainevm.CanonicalTransactionEvidence, error)
}

// NativeTrace is one non-root native value transfer as a trace-capable node
// reports it. Path is the canonical underscore-separated call path.
type NativeTrace struct {
	Path        string
	From        string
	To          string
	ValueAtomic string
	Succeeded   bool
}

// TraceSource is the trace-capable canonical node capability. It has no default
// implementation on purpose: without one the internal-transfer stream is not
// registered, which is the honest state for a node that cannot answer
// debug_traceTransaction. The alternative — decoding the indexer's own trace
// rows — writes a native credit that nothing on chain can confirm.
type TraceSource interface {
	NativeTraces(context.Context, string) ([]NativeTrace, error)
}

// AssetSnapshot is loaded from history_backfill_job_assets for every
// delivery. Implementations must return only the immutable rows owned by the
// job and the exact revision captured at activation.
type AssetSnapshot struct {
	Revision int64
	Native   *chainevm.Asset
	Tokens   map[string]chainevm.Asset
}

type AssetLoader interface {
	LoadHistoryAssets(context.Context, historybackfill.Job) (AssetSnapshot, error)
}

type Config struct {
	PageSize         int
	StartBlock       int64
	TerminalVerifier TerminalVerifier
	// TraceSource enables the internal-transfer stream. A nil source leaves it
	// unregistered rather than importing indexer-claimed traces.
	TraceSource TraceSource
}

func (c Config) withDefaults() (Config, error) {
	if c.PageSize == 0 {
		c.PageSize = defaultPageSize
	}
	if c.PageSize < 1 || c.PageSize > maximumPageSize {
		return Config{}, fmt.Errorf("EVM history page size must be between 1 and %d", maximumPageSize)
	}
	if c.StartBlock < 0 {
		return Config{}, errors.New("EVM history start block cannot be negative")
	}
	if !interfaceNil(c.TerminalVerifier) {
		name := c.TerminalVerifier.Name()
		if !validTerminalVerifierName(name) {
			return Config{}, errors.New("EVM history terminal verifier name must be canonical lowercase text")
		}
	}
	return c, nil
}

type Adapter struct {
	key      historybackfill.AdapterKey
	chainID  int64
	client   Client
	node     CanonicalSource
	traces   TraceSource
	assets   AssetLoader
	config   Config
	verifier TerminalVerifier
	now      func() time.Time
}

// NewAdapters returns the exact registry capabilities for one network. The
// canonical node is not optional: an adapter without one has no way to prove
// anything the indexer said, so there is no constructor that omits it.
func NewAdapters(
	blockchainID uuid.UUID,
	chainID int64,
	client Client,
	node CanonicalSource,
	assets AssetLoader,
	config Config,
) ([]historybackfill.Adapter, error) {
	if blockchainID == uuid.Nil || chainID <= 0 || interfaceNil(client) ||
		interfaceNil(node) || interfaceNil(assets) {
		return nil, errors.New(
			"EVM history adapters require network identity, indexer client, canonical node source, and asset loader")
	}
	validated, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	streams := []string{StreamTxList}
	if !interfaceNil(validated.TraceSource) {
		streams = append(streams, StreamTxListInternal)
	}
	streams = append(streams, StreamTokenTx)
	adapters := make([]historybackfill.Adapter, 0, len(streams))
	for _, stream := range streams {
		adapters = append(adapters, &Adapter{
			key: historybackfill.AdapterKey{
				BlockchainID: blockchainID, Provider: ProviderEtherscanV2, Stream: stream,
			},
			chainID: chainID, client: client, node: node, traces: validated.TraceSource,
			assets: assets, config: validated,
			verifier: validated.TerminalVerifier, now: time.Now,
		})
	}
	return adapters, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey {
	if a == nil {
		return historybackfill.AdapterKey{}
	}
	return a.key
}

func (a *Adapter) FetchPage(ctx context.Context, job historybackfill.Job) (historybackfill.Page, error) {
	if err := ctx.Err(); err != nil {
		return historybackfill.Page{}, err
	}
	if a == nil || job.Key() != a.key {
		return historybackfill.Page{}, permanentFailure("history_evm_capability_mismatch", errors.New("claimed job does not match EVM adapter"))
	}
	boundary, err := parseBoundary(json.RawMessage(job.FrozenUpperBoundary))
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_evm_invalid_boundary", err)
	}
	state, err := parseCursor(job.OpaqueCursor, job.Stream)
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_evm_invalid_cursor", err)
	}
	snapshot, err := a.assets.LoadHistoryAssets(ctx, job)
	if err != nil {
		return historybackfill.Page{}, classifyProviderError("history_evm_asset_snapshot_unavailable", err)
	}
	if err := validateSnapshot(snapshot, job); err != nil {
		return historybackfill.Page{}, permanentFailure("history_evm_asset_snapshot_invalid", err)
	}
	if state.Complete {
		if err := a.verifyTerminal(ctx, job, boundary); err != nil {
			return historybackfill.Page{}, err
		}
		batch, batchErr := newBatch(job, boundary, nil, a.observedAt())
		if batchErr != nil {
			return historybackfill.Page{}, permanentFailure("history_evm_batch_invalid", batchErr)
		}
		return historybackfill.Page{OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...), Payload: batch, Done: true}, nil
	}

	var transactions []canonical.Transaction
	var rowCount int
	switch job.Stream {
	case StreamTxList:
		transactions, rowCount, err = a.fetchNormal(ctx, job, boundary, state, snapshot)
	case StreamTxListInternal:
		transactions, rowCount, err = a.fetchInternal(ctx, job, boundary, state, snapshot)
	case StreamTokenTx:
		transactions, rowCount, err = a.fetchTokenLogs(ctx, job, boundary, state, snapshot)
	default:
		err = errors.New("unsupported EVM history stream")
	}
	if err != nil {
		return historybackfill.Page{}, classifyAdapterError(ctx, err)
	}
	transactions, err = normalizeTransactions(transactions)
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_evm_conflicting_observation", err)
	}
	// A short page is a provider assertion that this query has been exhausted.
	// Never advance past that assertion until an explicitly configured verifier
	// proves coverage through the immutable live-scanner boundary.
	if rowCount < a.config.PageSize {
		if err := a.verifyTerminal(ctx, job, boundary); err != nil {
			return historybackfill.Page{}, err
		}
	}
	next, done := advanceCursor(state, job.Stream, rowCount, a.config.PageSize, len(snapshot.Tokens))
	encodedCursor, err := marshalCursor(next, job.Stream)
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_evm_cursor_encoding_failed", err)
	}
	batch, err := newBatch(job, boundary, transactions, a.observedAt())
	if err != nil {
		return historybackfill.Page{}, permanentFailure("history_evm_batch_invalid", err)
	}
	return historybackfill.Page{OpaqueCursor: encodedCursor, Payload: batch, Done: done}, nil
}

type frozenBoundary struct {
	Position          int64     `json:"position"`
	BlockHash         string    `json:"block_hash"`
	CheckpointID      uuid.UUID `json:"checkpoint_id"`
	CheckpointVersion int64     `json:"checkpoint_version"`
	CheckpointStream  string    `json:"checkpoint_stream"`
}

func parseBoundary(raw json.RawMessage) (frozenBoundary, error) {
	var boundary frozenBoundary
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&boundary); err != nil {
		return frozenBoundary{}, fmt.Errorf("decode frozen boundary: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return frozenBoundary{}, errors.New("frozen boundary contains trailing JSON")
	}
	if boundary.Position < 0 || boundary.CheckpointID == uuid.Nil || boundary.CheckpointVersion <= 0 ||
		boundary.CheckpointStream != "live:evm:canonical:v1" {
		return frozenBoundary{}, errors.New("frozen boundary identity is invalid")
	}
	if _, err := fixedHex("boundary block hash", boundary.BlockHash, 32); err != nil {
		return frozenBoundary{}, err
	}
	return boundary, nil
}

type cursor struct {
	Version    int    `json:"version"`
	Page       int    `json:"page"`
	AssetIndex int    `json:"asset_index,omitempty"`
	Direction  string `json:"direction,omitempty"`
	Complete   bool   `json:"complete,omitempty"`
}

func parseCursor(raw json.RawMessage, stream string) (cursor, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return cursor{}, errors.New("cursor must be a JSON object")
	}
	if len(object) == 0 {
		state := cursor{Version: cursorVersion, Page: 1}
		if stream == StreamTokenTx {
			state.Direction = "outgoing"
		}
		return state, nil
	}
	var state cursor
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return cursor{}, fmt.Errorf("decode cursor: %w", err)
	}
	if state.Version != cursorVersion || state.Page < 1 || state.AssetIndex < 0 {
		return cursor{}, errors.New("cursor position is invalid")
	}
	if stream == StreamTokenTx {
		if state.Direction != "outgoing" && state.Direction != "incoming" {
			return cursor{}, errors.New("token cursor direction is invalid")
		}
	} else if state.AssetIndex != 0 || state.Direction != "" {
		return cursor{}, errors.New("native cursor contains token position")
	}
	return state, nil
}

func marshalCursor(state cursor, stream string) (json.RawMessage, error) {
	if state.Version != cursorVersion || state.Page < 1 || state.AssetIndex < 0 {
		return nil, errors.New("invalid cursor state")
	}
	if stream == StreamTokenTx && state.Direction == "" {
		return nil, errors.New("missing token cursor direction")
	}
	return json.Marshal(state)
}

func advanceCursor(state cursor, stream string, rows, pageSize, tokenCount int) (cursor, bool) {
	if rows == pageSize {
		state.Page++
		return state, false
	}
	if stream != StreamTokenTx {
		state.Complete = true
		return state, true
	}
	state.Page = 1
	if state.Direction == "outgoing" {
		state.Direction = "incoming"
		return state, false
	}
	state.AssetIndex++
	state.Direction = "outgoing"
	if state.AssetIndex >= tokenCount {
		state.Complete = true
		return state, true
	}
	return state, false
}

func newBatch(
	job historybackfill.Job,
	boundary frozenBoundary,
	transactions []canonical.Transaction,
	observedAt time.Time,
) (canonical.Batch, error) {
	if observedAt.IsZero() {
		return canonical.Batch{}, errors.New("history observation time is missing")
	}
	metadata, err := json.Marshal(struct {
		Stream         string `json:"stream"`
		FrozenPosition int64  `json:"frozen_position"`
	}{Stream: job.Stream, FrozenPosition: boundary.Position})
	if err != nil {
		return canonical.Batch{}, err
	}
	return canonical.Batch{
		BlockchainID: job.BlockchainID, AllowlistRevision: job.AllowlistRevision,
		Source: models.ChainEventSourceIndexer, Provider: ProviderEtherscanV2,
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: observedAt.UTC(), ObservationMeta: metadata, Transactions: transactions,
	}, nil
}

func (a *Adapter) observedAt() time.Time {
	if a == nil || a.now == nil {
		return time.Time{}
	}
	return a.now().UTC()
}

func interfaceNil(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func validateSnapshot(snapshot AssetSnapshot, job historybackfill.Job) error {
	if snapshot.Revision != job.AllowlistRevision || snapshot.Revision <= 0 {
		return errors.New("asset snapshot revision does not match job")
	}
	switch job.Stream {
	case StreamTxList, StreamTxListInternal:
		if snapshot.Native == nil || snapshot.Native.ChainAssetID == uuid.Nil || len(snapshot.Tokens) != 0 {
			return errors.New("native history stream must contain exactly one native asset")
		}
	case StreamTokenTx:
		if snapshot.Native == nil || snapshot.Native.ChainAssetID == uuid.Nil || len(snapshot.Tokens) == 0 {
			return errors.New("token history stream must contain a native fee asset and at least one ERC-20 asset")
		}
		for contract, asset := range snapshot.Tokens {
			canonicalContract, err := fixedHex("token contract", contract, 20)
			if err != nil || canonicalContract != strings.ToLower(contract) || asset.ChainAssetID == uuid.Nil {
				return errors.New("token history snapshot contains invalid contract or asset")
			}
		}
	default:
		return errors.New("unsupported history stream")
	}
	return nil
}
