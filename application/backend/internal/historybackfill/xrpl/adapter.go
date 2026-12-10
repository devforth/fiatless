// Package xrpl imports XRPL history: account_tx names the ledgers (for every asset), the node supplies them.
package xrpl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
)

var sentinels = []historybackfill.Sentinel{
	{Err: chainxrpl.ErrInvalidObservation, Code: "history_xrpl_malformed_observation"},
	{Err: chainxrpl.ErrInvalidConfiguration, Code: "history_xrpl_malformed_observation"},
	{Err: ErrAccountRejected, Code: "history_xrpl_provider_rejected"},
	// No valid transaction or page holds that much, so the same read would be refused again.
	{Err: httpclient.ErrResponseTooLarge, Code: "history_xrpl_response_too_large"},
	{Err: httpclient.ErrTooManyRows, Code: "history_xrpl_response_too_large"},
}

const (
	// The cursor encodes account_tx marker semantics; never resume it against another index.
	ProviderRippled = "rippled"
	StreamHistory   = "xrpl_history"

	cursorVersion = 1
	// Well under rippled's clamp: every discovered ledger costs a full ledger read on the shared node.
	defaultPageSize = 100
	maximumPageSize = 400

	// Mainnet ledgers 1-32569 were lost in 2012, so a lower floor fails against a perfect archive.
	MainnetFloorLedger int64 = 32570
	DefaultFloorLedger int64 = 1
)

// SearchedMin/Max are the range the SERVER searched: without them "no more pages" and "this node
// pruned the rest" look the same. Marker is absent on the last page.
type DiscoveryPage struct {
	Ledgers     []int64
	Marker      json.RawMessage
	SearchedMin int64
	SearchedMax int64
}

// rippled defines a marker only within the [min,max] query that issued it: bounds and marker are one position.
type Discovery interface {
	LedgersForAccount(
		ctx context.Context,
		account string,
		minLedger, maxLedger int64,
		marker json.RawMessage,
		limit int,
	) (DiscoveryPage, error)
}

type LedgerSource interface {
	Block(ctx context.Context, position uint64, visit func(chainxrpl.Observation) error) (scan.BlockHeader, error)
}

type Config struct {
	PageSize int
	// FloorLedger: every response must report having searched [FloorLedger, H], because a pruning node
	// clamps the range instead of erroring. Zero is refused, not defaulted.
	FloorLedger int64
}

func (c Config) withDefaults() (Config, error) {
	if c.PageSize == 0 {
		c.PageSize = defaultPageSize
	}
	if c.PageSize < 1 || c.PageSize > maximumPageSize {
		return Config{}, fmt.Errorf(
			"XRPL history page size must be between 1 and %d", maximumPageSize)
	}
	if c.FloorLedger <= 0 {
		return Config{}, errors.New(
			"XRPL history requires a positive floor ledger: it is the range the node " +
				"must prove it searched, and without one a pruned node completes wallets " +
				"whose older history was never read")
	}
	return c, nil
}

type Adapter struct {
	key       historybackfill.AdapterKey
	discovery Discovery
	ledgers   LedgerSource
	decoder   *chainxrpl.Decoder
	config    Config
	now       func() time.Time
}

func NewAdapter(
	blockchainID uuid.UUID,
	discovery Discovery,
	ledgers LedgerSource,
	decoder *chainxrpl.Decoder,
	config Config,
) (*Adapter, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("XRPL history adapter requires a blockchain id")
	}
	if discovery == nil || ledgers == nil || decoder == nil {
		return nil, errors.New(
			"XRPL history adapter requires discovery, a ledger source and a decoder")
	}
	resolved, err := config.withDefaults()
	if err != nil {
		return nil, err
	}
	return &Adapter{
		key: historybackfill.AdapterKey{
			BlockchainID: blockchainID, Provider: ProviderRippled, Stream: StreamHistory,
		},
		discovery: discovery, ledgers: ledgers, decoder: decoder,
		config: resolved, now: time.Now,
	}, nil
}

func (a *Adapter) Key() historybackfill.AdapterKey { return a.key }

// The walk is FORWARD: a lost marker then costs a re-read, while a backward walk would skip its old
// end forever. Max pins the ceiling, since a marker is meaningless outside its issuing range.
type cursor struct {
	Version int             `json:"v"`
	Max     int64           `json:"max"`
	Marker  json.RawMessage `json:"marker,omitempty"`
}

func parseCursor(raw json.RawMessage) (cursor, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return cursor{}, errors.New("cursor must be a JSON object")
	}
	if len(object) == 0 {
		return cursor{Version: cursorVersion}, nil
	}
	var state cursor
	if err := json.Unmarshal(raw, &state); err != nil {
		return cursor{}, err
	}
	if state.Version != cursorVersion {
		return cursor{}, fmt.Errorf("unsupported XRPL history cursor version %d", state.Version)
	}
	if state.Max < 0 {
		return cursor{}, errors.New("XRPL history cursor ceiling cannot be negative")
	}
	return state, nil
}

func (a *Adapter) FetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	page, err := a.fetchPage(ctx, job)
	if err != nil {
		return historybackfill.Page{}, historybackfill.Classify(ctx, "history_xrpl", err, sentinels...)
	}
	return page, nil
}

func (a *Adapter) fetchPage(
	ctx context.Context, job historybackfill.Job,
) (historybackfill.Page, error) {
	if job.Stream != StreamHistory || job.Provider != ProviderRippled {
		return historybackfill.Page{}, historybackfill.PermanentFailure(
			"history_xrpl_stream_mismatch",
			fmt.Errorf("job stream %s/%s is not this adapter's", job.Provider, job.Stream))
	}
	boundary, err := historybackfill.ParseBoundary(json.RawMessage(job.FrozenUpperBoundary), chainxrpl.Stream)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_boundary_invalid", err)
	}
	state, err := parseCursor(job.OpaqueCursor)
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_invalid", err)
	}
	if state.Max != 0 && state.Max != boundary.Position {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_range_drift",
			fmt.Errorf("cursor ceiling %d is not the frozen boundary %d",
				state.Max, boundary.Position))
	}

	if a.config.FloorLedger > boundary.Position {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_floor_above_boundary",
			fmt.Errorf("configured floor ledger %d is above the frozen boundary %d",
				a.config.FloorLedger, boundary.Position))
	}
	discovered, err := a.discovery.LedgersForAccount(
		ctx, job.Address, a.config.FloorLedger, boundary.Position, state.Marker, a.config.PageSize)
	if err != nil {
		return historybackfill.Page{}, err
	}
	if err := verifySearchedRange(discovered, a.config.FloorLedger, boundary.Position); err != nil {
		return historybackfill.Page{}, err
	}
	// Defence in depth against a node that ignores ledger_index_max.
	kept := discovered.Ledgers[:0]
	for _, ledger := range discovered.Ledgers {
		if ledger > 0 && ledger <= boundary.Position {
			kept = append(kept, ledger)
		}
	}

	transactions, err := a.importLedgers(ctx, job, kept)
	if err != nil {
		return historybackfill.Page{}, err
	}

	batch, err := historybackfill.NewBatch(job, boundary, transactions, a.now().UTC())
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_batch_invalid", err)
	}
	// A proxy may send marker: null, which decodes to a 4-byte RawMessage, not an empty one.
	if isAbsentMarker(discovered.Marker) {
		// A terminal page must not advance the cursor; the worker allows it to repeat.
		return historybackfill.Page{
			OpaqueCursor: append(json.RawMessage(nil), job.OpaqueCursor...),
			Payload:      batch, Done: true,
		}, nil
	}
	if bytes.Equal(discovered.Marker, state.Marker) {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_stalled",
			errors.New("XRPL account_tx returned the marker it was resumed from"))
	}
	encoded, err := json.Marshal(cursor{
		Version: cursorVersion, Max: boundary.Position, Marker: discovered.Marker,
	})
	if err != nil {
		return historybackfill.Page{}, historybackfill.PermanentFailure("history_xrpl_cursor_encoding_failed", err)
	}
	return historybackfill.Page{OpaqueCursor: encoded, Payload: batch, Done: false}, nil
}

func verifySearchedRange(page DiscoveryPage, floor, boundary int64) error {
	if page.SearchedMin <= 0 || page.SearchedMax <= 0 {
		return historybackfill.PermanentFailure("history_xrpl_range_unproven",
			fmt.Errorf("XRPL account_tx reported no searched range for [%d, %d]", floor, boundary))
	}
	if page.SearchedMin > floor || page.SearchedMax < boundary {
		return historybackfill.PermanentFailure("history_xrpl_range_incomplete",
			fmt.Errorf(
				"XRPL node searched ledgers [%d, %d] but this wallet's history needs [%d, %d]; "+
					"the node does not hold the whole range",
				page.SearchedMin, page.SearchedMax, floor, boundary))
	}
	return nil
}

func isAbsentMarker(marker json.RawMessage) bool {
	trimmed := bytes.TrimSpace(marker)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// Filter on decoded effects: a balance change can land on an account that is neither Account nor Destination.
func (a *Adapter) importLedgers(
	ctx context.Context, job historybackfill.Job, positions []int64,
) ([]canonical.Transaction, error) {
	if len(positions) == 0 {
		return nil, nil
	}
	sort.Slice(positions, func(i, j int) bool { return positions[i] < positions[j] })

	var transactions []canonical.Transaction
	seen := make(map[int64]struct{}, len(positions))
	for _, position := range positions {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A ledger appears once per transaction of this wallet it contains.
		if _, repeat := seen[position]; repeat {
			continue
		}
		seen[position] = struct{}{}

		// Only this wallet's transactions are kept while the ledger streams by.
		var kept []scan.DecodedTransaction
		header, err := a.ledgers.Block(ctx, uint64(position), func(observation chainxrpl.Observation) error { //nolint:gosec // G115: the page kept ledgers above 0
			decoded, decodeErr := a.decoder.Decode(observation)
			if decodeErr != nil {
				// A stranger's malformed transaction is skipped; one naming this wallet fails the job.
				if !observationNames(observation, job.Address) {
					return nil
				}
				return historybackfill.PermanentFailure("history_xrpl_malformed_observation", decodeErr)
			}
			if len(decoded.Events) > 0 && historybackfill.TouchesAddress(decoded, job.Address) {
				kept = append(kept, decoded)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		eventTime := header.BlockTime
		for _, decoded := range kept {
			transaction, canonicalErr := scan.CanonicalTransaction(
				decoded, nil, &eventTime, ProviderRippled+":ledger:"+header.Hash)
			if canonicalErr != nil {
				return nil, historybackfill.PermanentFailure("history_xrpl_batch_invalid", canonicalErr)
			}
			transactions = append(transactions, transaction)
		}
	}
	return transactions, nil
}

// Runs when decoding failed, so it must be a superset of what the decoder attributes.
func observationNames(observation chainxrpl.Observation, address string) bool {
	candidates := []string{observation.Account}
	if observation.Destination != nil {
		candidates = append(candidates, *observation.Destination)
	}
	for _, node := range observation.AffectedNodes {
		candidates = append(candidates, node.Account, node.LowAccount, node.HighAccount)
	}
	for _, raw := range candidates {
		if strings.TrimSpace(raw) == address {
			return true
		}
	}
	return false
}
