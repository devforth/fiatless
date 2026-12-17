// Package evm proves EVM history from the network's own node: the records the scanner holds are relinked to the
// wallet, then the wallet's own state at the scanner's latest block proves nothing else ever touched it.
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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var sentinels = []historybackfill.Sentinel{
	{Err: chainevm.ErrInvalidObservation, Code: "history_evm_malformed_observation"},
	{Err: chainevm.ErrInvalidConfiguration, Code: "history_evm_malformed_observation"},
	{Err: httpclient.ErrResponseTooLarge, Code: "history_evm_response_too_large"},
}

// One stream for every asset: the native and token records of a wallet are relinked and proved together.
const (
	ProviderNode  = "evm_node"
	StreamHistory = "evm_history"
)

type CanonicalSource interface {
	TransactionByHash(context.Context, string) (chainevm.CanonicalTransactionEvidence, error)
}

// Native decodes every transaction's fee; its balance is proved only when the wallet requested it.
type AssetSnapshot struct {
	Revision        int64
	Native          *chainevm.Asset
	NativeRequested bool
	Tokens          map[string]chainevm.Asset
}

type AssetLoader interface {
	LoadHistoryAssets(context.Context, historybackfill.Job) (AssetSnapshot, error)
}

type Adapter struct {
	key    historybackfill.AdapterKey
	db     *gorm.DB
	state  NodeStateReader
	node   CanonicalSource
	assets AssetLoader
	now    func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID, db *gorm.DB, state NodeStateReader, node CanonicalSource, assets AssetLoader,
) (*Adapter, error) {
	if blockchainID == uuid.Nil || db == nil || interfaceNil(state) || interfaceNil(node) || interfaceNil(assets) {
		return nil, errors.New(
			"EVM history requires the network identity, the database, the node's state and transactions, and the asset loader")
	}
	return &Adapter{
		key: historybackfill.AdapterKey{BlockchainID: blockchainID, Provider: ProviderNode, Stream: StreamHistory},
		db:  db, state: state, node: node, assets: assets, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey {
	if a == nil {
		return historybackfill.AdapterKey{}
	}
	return a.key
}

// Two pages: the first links what the scanner recorded before activation, so the proof counts it as credited.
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
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_invalid_cursor", err)
	}
	snapshot, err := a.assets.LoadHistoryAssets(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_evm", err, sentinels...)
	}
	assets, err := validateSnapshot(snapshot, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_asset_snapshot_invalid", err)
	}
	var transactions []canonical.Transaction
	var read []canonical.BlockReference
	done := state.Relinked
	if !state.Relinked {
		hashes, err := a.unlinked(ctx, job, boundary.Position, assets)
		if err != nil {
			return historybackfill.Page{}, err
		}
		transactions, read, err = a.importCandidates(ctx, job, boundary, snapshot, hashes)
		if err != nil {
			return historybackfill.Page{}, historybackfill.Classify(ctx, "history_evm", err, sentinels...)
		}
		transactions, err = normalizeTransactions(transactions)
		if err != nil {
			return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_conflicting_observation", err)
		}
		state.Relinked = true
		done = len(hashes) == 0
	}
	if done {
		if err := a.verify(ctx, job, boundary, assets); err != nil {
			return historybackfill.Page{}, err
		}
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_cursor_encoding_failed", err)
	}
	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.observedAt())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_evm_batch_invalid", err)
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: done, Read: read}, nil
}

type cursor struct {
	// The unlinked records at the wallet were re-delivered.
	Relinked bool `json:"relinked,omitempty"`
}

func parseCursor(raw json.RawMessage) (cursor, error) {
	var state cursor
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return cursor{}, fmt.Errorf("decode cursor: %w", err)
	}
	return state, nil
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

// The assets the proof compares, native first; an empty set would certify "every asset" vacuously.
func validateSnapshot(snapshot AssetSnapshot, job historybackfill.Job) ([]stateAsset, error) {
	if snapshot.Revision != job.AllowlistRevision || snapshot.Revision <= 0 {
		return nil, errors.New("asset snapshot revision does not match job")
	}
	if snapshot.Native == nil || snapshot.Native.ChainAssetID == uuid.Nil {
		return nil, errors.New("history snapshot carries no native fee asset")
	}
	var assets []stateAsset
	if snapshot.NativeRequested {
		assets = append(assets, stateAsset{id: snapshot.Native.ChainAssetID, decimals: snapshot.Native.Decimals})
	}
	for _, contract := range sortedContracts(snapshot.Tokens) {
		token := snapshot.Tokens[contract]
		canonicalContract, err := fixedHex("token contract", contract, 20)
		if err != nil || canonicalContract != strings.ToLower(contract) || token.ChainAssetID == uuid.Nil {
			return nil, errors.New("history snapshot contains an invalid token contract or asset")
		}
		assets = append(assets, stateAsset{id: token.ChainAssetID, decimals: token.Decimals, contract: contract})
	}
	if len(assets) == 0 {
		return nil, errors.New("history snapshot requests no asset")
	}
	return assets, nil
}
