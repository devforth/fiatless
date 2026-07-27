package solana

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/scan"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// ErrSlotSkipped reports that a slot contains no block.
//
// This is NOT a node failure and must never be retried as one: Solana advances
// a slot every ~400ms whether or not its leader produced a block, so empty
// slots are ordinary and permanent. A caller that treated this as a transport
// error would spin forever on a slot that will never have contents; one that
// treated a transport error as this would step over a block full of deposits.
// Distinguishing the two is why blockAt below pays for a second RPC.
// It WRAPS scan.ErrNoBlockAtPosition, which is the integration point that makes
// the whole thing work: the shared scanner only advances past an empty position
// when it recognises that sentinel. A package-local error alone would have left
// the scanner treating every skipped slot as a read failure — halting Solana
// ingestion within minutes, since the skip rate is a fraction of a percent of
// slots and slots arrive every ~400ms.
var ErrSlotSkipped = fmt.Errorf(
	"%w: solana slot contains no block", scan.ErrNoBlockAtPosition)

// maxSupportedTransactionVersion admits versioned (v0) transactions. Omitting
// it makes the node refuse any block containing one, and address-lookup-table
// transactions are now the majority of Solana traffic.
var maxSupportedTransactionVersion uint64 = 0

// defaultHeadLookback bounds the search for the newest slot that actually
// contains a block. Solana's skip rate is a fraction of a percent, so a few
// hundred slots is several orders of magnitude of headroom; the bound exists so
// a stalled cluster produces an error instead of an unbounded getBlocks range.
const defaultHeadLookback uint64 = 256

// RPC is the node-only subset the canonical Solana scanner uses. *rpc.Client
// from github.com/gagliardetto/solana-go satisfies it directly, which is what
// the existing client's RPC() escape hatch returns.
//
// The existing pkg/blockchains/solana/client wrapper is deliberately NOT used:
// its GetBlocks logs and continues past a failed fetch and returns a nil error,
// so a dropped block is indistinguishable from an empty range. That is
// tolerable for the legacy best-effort scanner and unusable here.
type RPC interface {
	GetSlot(ctx context.Context, commitment solanarpc.CommitmentType) (uint64, error)
	GetBlocks(
		ctx context.Context,
		startSlot uint64,
		endSlot *uint64,
		commitment solanarpc.CommitmentType,
	) (solanarpc.BlocksResult, error)
	GetBlockWithOpts(
		ctx context.Context,
		slot uint64,
		opts *solanarpc.GetBlockOpts,
	) (*solanarpc.GetBlockResult, error)
}

// The upstream client is the intended production implementation; asserting it
// here means a signature drift in solana-go breaks the build rather than the
// wiring.
var (
	_ RPC                       = (*solanarpc.Client)(nil)
	_ scan.Source[Observation]  = (*RPCSource)(nil)
	_ scan.Decoder[Observation] = (*Decoder)(nil)
)

// RPCSource converts authoritative node blocks into the pure decoder's
// source-neutral observations. It never calls an explorer or indexer.
type RPCSource struct {
	rpc          RPC
	clock        func() time.Time
	commitment   solanarpc.CommitmentType
	headLookback uint64
}

type RPCSourceConfig struct {
	Clock func() time.Time
	// Commitment defaults to finalized. `processed` is not a legal commitment
	// for getBlock, so only confirmed and finalized are meaningful here.
	Commitment solanarpc.CommitmentType
	// HeadLookback defaults to defaultHeadLookback.
	HeadLookback uint64
}

func NewRPCSource(rpc RPC, config RPCSourceConfig) (*RPCSource, error) {
	if rpc == nil {
		return nil, errors.New("Solana RPC is required")
	}
	source := &RPCSource{
		rpc:          rpc,
		clock:        config.Clock,
		commitment:   config.Commitment,
		headLookback: config.HeadLookback,
	}
	if source.clock == nil {
		source.clock = time.Now
	}
	if source.commitment == "" {
		source.commitment = solanarpc.CommitmentFinalized
	}
	if source.commitment == solanarpc.CommitmentProcessed {
		return nil, errors.New("Solana getBlock does not support the processed commitment")
	}
	if source.headLookback == 0 {
		source.headLookback = defaultHeadLookback
	}
	return source, nil
}

// Heads reports the newest slot that actually contains a block.
//
// getSlot alone is not usable as a head: it returns the cluster's current slot,
// which is frequently empty, and a head whose hash cannot be read is no head at
// all — scan requires the height and the hash together for reorg detection. So
// the tip is walked back through getBlocks, which returns exactly the slots
// that do contain blocks, to the newest one that has contents.
//
// Finalized is reported only when this source reads at the finalized
// commitment, in which case the observed head genuinely is finalized. Solana
// has no "safe" tag between confirmed and finalized, so Safe stays nil.
func (s *RPCSource) Heads(ctx context.Context) (scan.Heads, error) {
	tip, err := s.rpc.GetSlot(ctx, s.commitment)
	if err != nil {
		return scan.Heads{}, fmt.Errorf("read Solana slot: %w", err)
	}
	slot, err := s.newestSlotWithBlock(ctx, tip)
	if err != nil {
		return scan.Heads{}, err
	}
	header, err := s.Header(ctx, slot)
	if err != nil {
		return scan.Heads{}, err
	}

	head := scan.Head{Position: header.Position, Hash: header.Hash}
	heads := scan.Heads{Observed: head, ObservedAt: s.clock().UTC()}
	if s.commitment == solanarpc.CommitmentFinalized {
		finalized := head
		heads.Finalized = &finalized
	}
	return heads, nil
}

// Header returns a slot's identity without its transactions, and reports
// ErrSlotSkipped for a slot that has none.
func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsNone)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return blockHeaderOf(position, block)
}

// Block returns a complete observation set or fails. A transaction whose
// metadata is missing is refused rather than committed without its fee and
// balance deltas: a silently absent delta is money the ledger never sees move.
func (s *RPCSource) Block(
	ctx context.Context,
	position uint64,
) (scan.BlockEnvelope[Observation], error) {
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsFull)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}
	header, err := blockHeaderOf(position, block)
	if err != nil {
		return scan.BlockEnvelope[Observation]{}, err
	}

	envelope := scan.BlockEnvelope[Observation]{
		Position: header.Position, Hash: header.Hash,
		ParentHash: header.ParentHash, BlockTime: header.BlockTime,
		Observations: make([]Observation, 0, len(block.Transactions)),
	}
	votes := 0
	for index, transaction := range block.Transactions {
		if index > math.MaxInt32 {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d has an unreasonable transaction count", position)
		}
		vote, err := isSimpleVoteTransaction(transaction)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d transaction %d: %w", position, index, err)
		}
		if vote {
			votes++
			continue
		}
		observation, err := observationOf(header, uint64(index), transaction)
		if err != nil {
			return scan.BlockEnvelope[Observation]{}, fmt.Errorf(
				"Solana slot %d transaction %d: %w", position, index, err)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	if votes > 0 {
		// Logged, never silent. A filter that drops most of a block without
		// saying so is indistinguishable from a source that is failing to read
		// it, and this one drops roughly three quarters of Solana mainnet.
		applog.L().Debug("dropped Solana consensus votes",
			"slot", position, "votes", votes, "kept", len(envelope.Observations))
	}
	return envelope, nil
}

// isSimpleVoteTransaction reports whether a transaction is a validator casting
// a consensus vote.
//
// # Why these are dropped rather than recorded
//
// Roughly three quarters of Solana mainnet's ~6,000 transactions per second are
// votes, and every one of them pays a fee. The decoder emits a fee event for any
// transaction that paid one — every chain's decoder does — so a vote clears the
// scanner's "no events, skip it" filter and becomes a chain_transactions row
// with a chain_effects row attached. That is on the order of 400 million rows a
// day recording validators paying themselves.
//
// Nothing reads them. A vote's fee payer is a validator identity account, which
// can never be a deposit wallet or this deployment's treasury, so the
// confirmation worker's ownership query discards the effect and no posting is
// ever derived from it. They are written and never read, which is the only
// reason dropping them is safe: this is a volume decision, not an accounting one.
//
// The test is deliberately narrow — ONE instruction, and its program is the vote
// program. A transaction that merely touches the vote program alongside anything
// else is kept, because "alongside anything else" is where a transfer could
// hide. It matches Solana's own is_simple_vote_transaction.
func isSimpleVoteTransaction(transaction solanarpc.TransactionWithMeta) (bool, error) {
	decoded, err := transaction.GetTransaction()
	if err != nil {
		return false, fmt.Errorf("decode transaction: %w", err)
	}
	if decoded == nil || len(decoded.Message.Instructions) != 1 {
		return false, nil
	}
	program, err := decoded.Message.Program(decoded.Message.Instructions[0].ProgramIDIndex)
	if err != nil {
		// An instruction whose program cannot be resolved is not evidence of a
		// vote. Keeping it costs a row; discarding it on a failed lookup could
		// drop a real transfer.
		return false, nil
	}
	return program.Equals(solanago.VoteProgramID), nil
}

// newestSlotWithBlock walks back from a possibly-empty tip to the newest slot
// that has contents.
func (s *RPCSource) newestSlotWithBlock(ctx context.Context, tip uint64) (uint64, error) {
	start := uint64(0)
	if tip > s.headLookback {
		start = tip - s.headLookback
	}
	slots, err := s.rpc.GetBlocks(ctx, start, &tip, s.commitment)
	if err != nil {
		return 0, fmt.Errorf("list Solana blocks in slots [%d,%d]: %w", start, tip, err)
	}
	newest := uint64(0)
	found := false
	for _, slot := range slots {
		// The RPC documents ascending order; taking the maximum rather than the
		// last element means a node that violates that cannot walk the head
		// backwards, which scan would read as a reorg.
		if slot > tip {
			return 0, fmt.Errorf(
				"Solana node listed slot %d beyond the requested tip %d", slot, tip)
		}
		if !found || slot > newest {
			newest, found = slot, true
		}
	}
	if !found {
		return 0, fmt.Errorf(
			"Solana produced no block in slots [%d,%d]; the cluster is not advancing", start, tip)
	}
	return newest, nil
}

// skipConfirmLookahead is how far past a slot blockAt looks for evidence that
// the node has actually REACHED that slot.
//
// getBlocks returning nothing for one slot has two causes that look identical:
// the leader produced nothing, or this backend has not processed that far yet.
// A block listed at a LATER slot settles it — a node cannot have finalized slot
// N+k without having passed N — so the window has to be wider than the longest
// run of consecutive skips the answer must survive. At the finalized commitment
// a 64-slot run is a cluster-wide halt, and treating one as transient (loud,
// retried) is the safe side of that trade.
const skipConfirmLookahead uint64 = 64

// blockAt fetches one slot and distinguishes "this slot is empty" from "the
// node could not answer".
//
// getBlock's own error is not sufficient evidence: it returns several codes for
// a slot it cannot serve, and providers rewrite them. getBlocks decides
// instead, because it lists exactly the slots that contain a block. It costs
// one extra round trip only on the path that already failed.
//
// The range is NOT the single slot. Every production Solana endpoint is a pool
// of backends at different heights, so Heads() can be answered by one that has
// finalized slot N while this call lands on one twenty slots behind. That
// backend answers getBlock with "block not available" and getBlocks with an
// empty list — byte for byte the answer a genuinely empty slot gives. Reading
// it as a skip makes the scanner step permanently past a real block and lose
// every deposit in it, silently, which is the one thing
// scan.ErrNoBlockAtPosition's contract forbids. So an empty list is never
// enough: a skip requires the node to name a block it produced LATER, which is
// proof it got past this slot and chose not to produce here.
func (s *RPCSource) blockAt(
	ctx context.Context,
	position uint64,
	details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	block, err := s.rpc.GetBlockWithOpts(ctx, position, &solanarpc.GetBlockOpts{
		Encoding:                       solanago.EncodingBase64,
		Commitment:                     s.commitment,
		TransactionDetails:             details,
		MaxSupportedTransactionVersion: &maxSupportedTransactionVersion,
	})
	if err == nil && block != nil {
		return block, nil
	}
	if err == nil {
		err = solanarpc.ErrNotConfirmed
	}
	fetchErr := fmt.Errorf("read Solana slot %d: %w", position, err)

	end := position + skipConfirmLookahead
	slots, listErr := s.rpc.GetBlocks(ctx, position, &end, s.commitment)
	if listErr != nil {
		return nil, errors.Join(fetchErr,
			fmt.Errorf("confirm whether Solana slot %d was skipped: %w", position, listErr))
	}
	for _, slot := range slots {
		if slot == position {
			// The node produced a block here and could not serve it. Transient.
			return nil, fetchErr
		}
	}
	if len(slots) == 0 {
		// No block anywhere in the window, so this node never demonstrated that
		// it reached the slot. Retryable, and loud.
		return nil, errors.Join(fetchErr, fmt.Errorf(
			"Solana node listed no block in slots [%d,%d], so it cannot confirm slot %d is empty",
			position, end, position))
	}
	return nil, fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
}

func blockHeaderOf(position uint64, block *solanarpc.GetBlockResult) (scan.BlockHeader, error) {
	if block.BlockTime == nil {
		return scan.BlockHeader{}, fmt.Errorf(
			"Solana slot %d reports no block time", position)
	}
	if allZero(block.Blockhash[:]) {
		return scan.BlockHeader{}, fmt.Errorf("Solana slot %d reports a zero blockhash", position)
	}
	if allZero(block.PreviousBlockhash[:]) {
		// The node substitutes the all-zero hash when the parent has been pruned.
		// Committing it would put an unverifiable ancestor into the block chain
		// scan walks during a reorg.
		return scan.BlockHeader{}, fmt.Errorf(
			"Solana slot %d has no parent hash; its parent was removed by ledger cleanup",
			position)
	}
	return scan.BlockHeader{
		Position:   position,
		Hash:       "0x" + hex.EncodeToString(block.Blockhash[:]),
		ParentHash: "0x" + hex.EncodeToString(block.PreviousBlockhash[:]),
		BlockTime:  time.Unix(int64(*block.BlockTime), 0).UTC(),
	}, nil
}

// observationOf assembles one transaction's source-neutral observation.
func observationOf(
	header scan.BlockHeader,
	index uint64,
	transaction solanarpc.TransactionWithMeta,
) (Observation, error) {
	if transaction.Meta == nil {
		return Observation{}, errors.New(
			"transaction has no metadata; its fee and balance changes are unknowable")
	}
	decoded, err := transaction.GetTransaction()
	if err != nil {
		return Observation{}, fmt.Errorf("decode transaction: %w", err)
	}
	if len(decoded.Signatures) == 0 {
		return Observation{}, errors.New("transaction carries no signature")
	}

	return Observation{
		// The first signature is the transaction's id on Solana.
		Signature:         decoded.Signatures[0].String(),
		BlockHash:         header.Hash,
		Slot:              header.Position,
		TransactionIndex:  index,
		AccountKeys:       accountKeySpace(decoded, transaction.Meta),
		PreBalances:       transaction.Meta.PreBalances,
		PostBalances:      transaction.Meta.PostBalances,
		FeeLamports:       transaction.Meta.Fee,
		Succeeded:         transaction.Meta.Err == nil,
		PreTokenBalances:  tokenBalancesOf(transaction.Meta.PreTokenBalances),
		PostTokenBalances: tokenBalancesOf(transaction.Meta.PostTokenBalances),
	}, nil
}

// accountKeySpace rebuilds the index space the balance arrays are addressed by.
//
// This is the correctness point of the whole Source. A v0 transaction resolves
// extra accounts from address lookup tables, and the runtime appends them to
// the static message keys — writable first, then readonly — before recording
// pre/postBalances. Indexing those arrays with message.accountKeys alone (as
// this repository's legacy Solana block scanner does) attributes every
// lookup-table account's delta to the wrong address, or drops it past the end
// of the shorter slice. The loaded addresses are already in the getBlock
// response, so no extra fetch and no lookup-table resolution is needed.
func accountKeySpace(
	transaction *solanago.Transaction,
	meta *solanarpc.TransactionMeta,
) []string {
	keys := make([]string, 0,
		len(transaction.Message.AccountKeys)+
			len(meta.LoadedAddresses.Writable)+len(meta.LoadedAddresses.ReadOnly))
	for _, key := range transaction.Message.AccountKeys {
		keys = append(keys, key.String())
	}
	for _, key := range meta.LoadedAddresses.Writable {
		keys = append(keys, key.String())
	}
	for _, key := range meta.LoadedAddresses.ReadOnly {
		keys = append(keys, key.String())
	}
	return keys
}

// tokenBalancesOf copies the node's token balances verbatim. A missing
// uiTokenAmount is passed through as an empty raw amount rather than a zero:
// the decoder refuses an empty amount for an allowlisted mint, and ignores it
// for every other mint, so one malformed entry for an asset nobody tracks
// cannot halt the chain.
func tokenBalancesOf(balances []solanarpc.TokenBalance) []TokenBalance {
	if len(balances) == 0 {
		return nil
	}
	converted := make([]TokenBalance, 0, len(balances))
	for _, balance := range balances {
		entry := TokenBalance{
			AccountIndex: balance.AccountIndex,
			Mint:         balance.Mint.String(),
		}
		if balance.Owner != nil {
			owner := balance.Owner.String()
			entry.Owner = &owner
		}
		if balance.UiTokenAmount != nil {
			entry.RawAmount = balance.UiTokenAmount.Amount
			entry.Decimals = balance.UiTokenAmount.Decimals
		}
		converted = append(converted, entry)
	}
	return converted
}
