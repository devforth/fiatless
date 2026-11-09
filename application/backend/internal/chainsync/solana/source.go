package solana

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/chainsync/scan"
	solanaclient "fiatless/pkg/blockchains/solana/client"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/vote"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// Wraps the scanner's only skip sentinel; blockAt proves it with a second RPC.
var ErrSlotSkipped = fmt.Errorf(
	"%w: solana slot contains no block", scan.ErrNoBlockAtPosition)

// The scanner's named waits on a node that cannot serve the slot it must read; each retries that slot.
const (
	// The node, or one backend of a pool, lists past blocks it does not hold: pruned, or restarted from a snapshot.
	NodeHistoryUnavailable = "solana_node_history_unavailable"
	NodeResponseTooLarge   = "solana_node_response_too_large"
)

// getBlock refuses the whole block if any transaction exceeds this, freezing the chain there.
var maxSupportedTransactionVersion = solanarpc.MaxSupportedTransactionVersion1

// A stalled cluster errors instead of an unbounded getBlocks range.
const defaultHeadLookback uint64 = 256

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

var (
	_ RPC                       = (*solanarpc.Client)(nil)
	_ scan.Source[Observation]  = (*RPCSource)(nil)
	_ scan.Decoder[Observation] = (*Decoder)(nil)
)

type RPCSource struct {
	rpc          RPC
	clock        func() time.Time
	commitment   solanarpc.CommitmentType
	headLookback uint64
}

type RPCSourceConfig struct {
	Clock func() time.Time
	// Commitment defaults to finalized; `processed` is not legal for getBlock.
	Commitment   solanarpc.CommitmentType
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

// getSlot's slot is often empty and a head needs a hash, so walk back to the newest block.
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

func (s *RPCSource) Header(ctx context.Context, position uint64) (scan.BlockHeader, error) {
	block, err := s.blockAt(ctx, position, solanarpc.TransactionDetailsNone)
	if err != nil {
		return scan.BlockHeader{}, err
	}
	return blockHeaderOf(position, block)
}

// A transaction without metadata has unknowable deltas and is refused.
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
		ParentHash: header.ParentHash, BlockTime: header.BlockTime, Metadata: header.Metadata,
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
		applog.L().Debug("dropped Solana consensus votes",
			"slot", position, "votes", votes, "kept", len(envelope.Observations))
	}
	return envelope, nil
}

// Agave's is_simple_vote_transaction ignores the kind, so it would drop a Withdraw paying a deposit.
var consensusVoteKinds = map[uint32]bool{
	vote.Instruction_Vote: true, vote.Instruction_VoteSwitch: true,
	vote.Instruction_UpdateVoteState: true, vote.Instruction_UpdateVoteStateSwitch: true,
	vote.Instruction_CompactUpdateVoteState: true, vote.Instruction_CompactUpdateVoteStateSwitch: true,
	vote.Instruction_TowerSync: true, vote.Instruction_TowerSyncSwitch: true,
}

// Exactly one consensus-vote instruction; more could hide a transfer.
func isSimpleVoteTransaction(transaction solanarpc.TransactionWithMeta) (bool, error) {
	decoded, err := transaction.GetTransaction()
	if err != nil {
		return false, fmt.Errorf("decode transaction: %w", err)
	}
	if decoded == nil || len(decoded.Message.Instructions) != 1 {
		return false, nil
	}
	instruction := decoded.Message.Instructions[0]
	program, err := decoded.Message.Program(instruction.ProgramIDIndex)
	if err != nil {
		// An unresolvable program is not evidence of a vote.
		return false, nil
	}
	if !program.Equals(solanago.VoteProgramID) || len(instruction.Data) < 4 {
		return false, nil
	}
	return consensusVoteKinds[binary.LittleEndian.Uint32(instruction.Data)], nil
}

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
		// The maximum rather than the last element: a node that violates the
		// documented ascending order must not walk the head backwards.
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

// Must exceed the longest run of consecutive skips (64 at finalized is a cluster halt); not a knob.
const skipConfirmLookahead uint64 = 64

// Providers rewrite getBlock's error codes, so getBlocks names the next block, and that block's parent
// proves the slot empty: a lagging, pruned or snapshot-restarted backend lists past slots it lacks.
func (s *RPCSource) blockAt(
	ctx context.Context,
	position uint64,
	details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	block, err := s.getBlock(ctx, position, details)
	if err == nil && block != nil {
		return block, nil
	}
	if errors.Is(err, solanaclient.ErrResponseTooLarge) {
		return nil, &scan.ReadFailure{Reason: NodeResponseTooLarge, Err: fmt.Errorf(
			"read Solana slot %d: the answer is far larger than any block the cluster has produced, so the node or "+
				"a proxy in front of it is likely broken; point SOLANA_NODE_URL at another node, and report it if a "+
				"healthy node answers the same: %w", position, err)}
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
	next := uint64(0)
	for _, slot := range slots {
		if slot == position {
			// The node produced a block here and could not serve it.
			return nil, fetchErr
		}
		if slot > position && (next == 0 || slot < next) {
			next = slot
		}
	}
	if next == 0 {
		return nil, errors.Join(fetchErr, fmt.Errorf(
			"Solana node listed no block in slots [%d,%d], so it cannot confirm slot %d is empty",
			position, end, position))
	}
	later, err := s.getBlock(ctx, next, solanarpc.TransactionDetailsNone)
	if err == nil && later == nil {
		err = solanarpc.ErrNotConfirmed
	}
	if err != nil {
		return nil, errors.Join(fetchErr, fmt.Errorf(
			"read Solana slot %d to confirm slot %d is empty: %w", next, position, err))
	}
	// A missing parentSlot decodes as 0 and proves nothing.
	if later.ParentSlot >= position || later.ParentSlot == 0 {
		return nil, &scan.ReadFailure{Reason: NodeHistoryUnavailable, Err: errors.Join(fetchErr, fmt.Errorf(
			"Solana node lists slot %d as the next block after slot %d, but block %d names slot %d as its "+
				"parent: the node does not hold every block from slot %d on (it was pruned, or restarted from a "+
				"snapshot), so the scanner waits on slot %d; if this lasts, point SOLANA_NODE_URL at a node that "+
				"keeps them (docs/runbooks/lane-backlog-alerts.md, ScannerBehindHead)",
			next, position, next, later.ParentSlot, position, position))}
	}
	return nil, fmt.Errorf("%w: slot %d", ErrSlotSkipped, position)
}

func (s *RPCSource) getBlock(
	ctx context.Context, slot uint64, details solanarpc.TransactionDetailsType,
) (*solanarpc.GetBlockResult, error) {
	return s.rpc.GetBlockWithOpts(ctx, slot, &solanarpc.GetBlockOpts{
		Encoding:                       solanago.EncodingBase64,
		Commitment:                     s.commitment,
		TransactionDetails:             details,
		MaxSupportedTransactionVersion: &maxSupportedTransactionVersion,
	})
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
		return scan.BlockHeader{}, fmt.Errorf(
			"Solana slot %d has no parent hash; its parent was removed by ledger cleanup",
			position)
	}
	header := scan.BlockHeader{
		Position:   position,
		Hash:       "0x" + hex.EncodeToString(block.Blockhash[:]),
		ParentHash: "0x" + hex.EncodeToString(block.PreviousBlockhash[:]),
		BlockTime:  time.Unix(int64(*block.BlockTime), 0).UTC(),
	}
	if block.BlockHeight != nil {
		// Heights, unlike slots, never skip; lastValidBlockHeight and the sweep no-send proof use them.
		header.Metadata = map[string]any{"block_height": *block.BlockHeight}
	}
	return header, nil
}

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

// A missing uiTokenAmount becomes "", not zero: refused for allowlisted mints, ignored otherwise.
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
