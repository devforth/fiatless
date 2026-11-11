// Package evm imports EVM history: Etherscan V2 names the transactions, the node supplies their contents.
package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/historybackfill"
	"fiatless/pkg/httpclient"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
)

var sentinels = []historybackfill.Sentinel{
	{Err: etherscan.ErrRateLimited, Code: "history_evm_rate_limited", Retryable: true},
	{Err: etherscan.ErrInvalidAPIKey, Code: "history_evm_credentials_invalid"},
	{Err: etherscan.ErrUnsupportedChain, Code: "history_evm_chain_unsupported"},
	{Err: etherscan.ErrProxyResultNotFound, Code: "history_evm_identity_unproven"},
	{Err: chainevm.ErrInvalidObservation, Code: "history_evm_malformed_observation"},
	{Err: chainevm.ErrInvalidConfiguration, Code: "history_evm_malformed_observation"},
	// Rows carry their call data, so the same page is refused again on every attempt.
	{Err: httpclient.ErrResponseTooLarge, Code: "history_evm_response_too_large"},
	{Err: httpclient.ErrTooManyRows, Code: "history_evm_response_too_large"},
}

const (
	ProviderEtherscanV2 = "etherscan_v2"
	StreamTxList        = "evm_txlist"
	StreamTokenTx       = "evm_tokentx"

	defaultPageSize = 100
	maximumPageSize = 1000
	cursorVersion   = 1
)

var emptyMetadata = json.RawMessage(`{}`)

type Client interface {
	ListNormalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error)
	ListERC20TransferLogs(context.Context, int64, string, string, bool, int64, int64, int, int) ([]etherscan.TransferLog, error)
}

type CanonicalSource interface {
	TransactionByHash(context.Context, string) (chainevm.CanonicalTransactionEvidence, error)
}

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
	assets   AssetLoader
	config   Config
	verifier TerminalVerifier
	now      func() time.Time
}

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
	// No internal-transfer stream: an indexer-claimed trace has no receipt or log to prove it.
	streams := []string{StreamTxList, StreamTokenTx}
	adapters := make([]historybackfill.Adapter, 0, len(streams))
	for _, stream := range streams {
		adapters = append(adapters, &Adapter{
			key: historybackfill.AdapterKey{
				BlockchainID: blockchainID, Provider: ProviderEtherscanV2, Stream: stream,
			},
			chainID: chainID, client: client, node: node,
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
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_capability_mismatch", errors.New("claimed job does not match EVM adapter"))
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), chainevm.Stream)
	if err == nil {
		_, err = fixedHex("boundary block hash", boundary.BlockHash, 32)
	}
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_invalid_boundary", err)
	}
	state, err := parseCursor(job.OpaqueCursor, job.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_invalid_cursor", err)
	}
	snapshot, err := a.assets.LoadHistoryAssets(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_evm", err, sentinels...)
	}
	if err := validateSnapshot(snapshot, job); err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_asset_snapshot_invalid", err)
	}
	// The wallet's own state on the node is the whole proof, so no index is ever asked.
	if verifier, ok := a.verifier.(*nodeStateVerifier); ok {
		return a.nodeStatePage(ctx, verifier, job, boundary, state, snapshot)
	}
	if state.Complete {
		if err := a.verifyTerminal(ctx, job, boundary, snapshot); err != nil {
			return historybackfill.Page{}, err
		}
		batch, batchErr := historybackfill.NewBatch(job, boundary, nil, a.observedAt())
		if batchErr != nil {
			return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_batch_invalid", batchErr)
		}
		return historybackfill.Page{OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...), Payload: batch, Done: true}, nil
	}

	var transactions []canonical.Transaction
	var read []canonical.BlockReference
	var rowCount int
	switch job.Stream {
	case StreamTxList:
		transactions, read, rowCount, err = a.fetchNormal(ctx, job, boundary, state, snapshot)
	case StreamTokenTx:
		transactions, read, rowCount, err = a.fetchTokenLogs(ctx, job, boundary, state, snapshot)
	default:
		err = historybackfill.PermanentFailure(
			"history_evm_capability_mismatch", errors.New("unsupported EVM history stream"))
	}
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_evm", err, sentinels...)
	}
	transactions, err = normalizeTransactions(transactions)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_conflicting_observation", err)
	}
	// A short page is only the provider's assertion of exhaustion.
	if rowCount < a.config.PageSize {
		if err := a.verifyTerminal(ctx, job, boundary, snapshot); err != nil {
			return historybackfill.Page{}, err
		}
	}
	next, done := advanceCursor(state, job.Stream, rowCount, a.config.PageSize, len(snapshot.Tokens))
	encodedCursor, err := marshalCursor(next, job.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_cursor_encoding_failed", err)
	}
	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.observedAt())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_batch_invalid", err)
	}
	return historybackfill.Page{OpaqueCursor: encodedCursor, Payload: batch, Done: done, Read: read}, nil
}

type cursor struct {
	Version    int    `json:"version"`
	Page       int    `json:"page"`
	AssetIndex int    `json:"asset_index,omitempty"`
	Direction  string `json:"direction,omitempty"`
	Complete   bool   `json:"complete,omitempty"`
	// node_state only: the unlinked records at the wallet were re-delivered.
	Relinked bool `json:"relinked,omitempty"`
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
	case StreamTxList:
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
