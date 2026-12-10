package ops

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/google/uuid"
	"gorm.io/gorm"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
)

var (
	ErrUntraceableTraces       = errors.New("the block's transactions do not trace as a pass needs")
	ErrUntraceableMovesTracked = errors.New("a transaction passed untraced paid this deployment")
)

type UntraceablePassRequest struct {
	BlockchainID uuid.UUID
	// The blocks passed from the scanner's next, a run where each follows the one before it; zero is one.
	Blocks int
	// The transactions whose own trace fails; none when each traces alone and only the block's whole trace fails.
	Untraced   []string
	ArchiveURL string
	// The wei the untraced transactions paid tracked addresses, as a refusal named it: left to the deposit-gap door.
	Uncredited string
	Operator   string
	Reason     string
	Progress   io.Writer
}

type UncreditedReceipt struct {
	Transaction, Address, Amount string
}

type UntraceablePassResult struct {
	CheckpointID, BlockchainID uuid.UUID
	WaitedOn                   string
	Position                   int64
	BlockHash                  string
	Hashes                     []string
	TraceMethod                string
	Traced                     int
	Untraced                   []chainevm.PassedTransaction
	ArchiveHost                string
	Tracked                    int
	Uncredited                 []UncreditedReceipt
	UncreditedTotal            *big.Int
	PassBlockID                uuid.UUID
	AuditEventID               uuid.UUID
}

// What the archive's replay of one transaction changed, as go-ethereum's prestateTracer reports it in diff mode.
type prestateDiff struct {
	Pre  map[common.Address]struct{ Balance *hexutil.Big } `json:"pre"`
	Post map[common.Address]struct{ Balance *hexutil.Big } `json:"post"`
}

// Lets the live scanner commit a block no node traces whole, or a run of them: each transaction is traced alone on the
// configured node, and those whose own trace fails are passed with no internal transfers, once the archive's replay
// of each shows what it paid tracked addresses. One transaction leaves the passes on the scanner's last block and the
// audit row; a refusal writes nothing.
func PassUntraceable(
	ctx context.Context, db *gorm.DB, open ReanchorNodeOpener, request UntraceablePassRequest,
) (UntraceablePassResult, error) {
	result := UntraceablePassResult{BlockchainID: request.BlockchainID, UncreditedTotal: new(big.Int)}
	if db == nil || request.BlockchainID == uuid.Nil {
		return result, errors.New("the pass requires a database and a network")
	}
	if strings.TrimSpace(request.Operator) == "" || strings.TrimSpace(request.Reason) == "" {
		return result, errors.New("the pass requires an operator and a reason")
	}
	blocks := max(request.Blocks, 1)
	if request.Blocks < 0 || blocks > chainevm.MaximumUntraceableRun {
		return result, fmt.Errorf("-blocks %d: a pass covers from 1 to %d blocks; pass a longer run in parts, each "+
			"once the scanner waits on its first block", request.Blocks, chainevm.MaximumUntraceableRun)
	}
	if open == nil {
		return result, errors.New("this process opens no node to trace the block on: run the fiatless binary")
	}
	untraced := make([]common.Hash, 0, len(request.Untraced))
	for _, text := range request.Untraced {
		raw, err := hexutil.Decode(strings.TrimSpace(text))
		if err != nil || len(raw) != common.HashLength {
			return result, fmt.Errorf("-tx %q is not a 0x-prefixed transaction hash", text)
		}
		untraced = append(untraced, common.BytesToHash(raw))
	}
	accepted := new(big.Int)
	if request.Uncredited != "" {
		if _, ok := accepted.SetString(request.Uncredited, 10); !ok || accepted.Sign() < 0 {
			return result, fmt.Errorf("-uncredited %q is not an amount of wei", request.Uncredited)
		}
	}
	progress := request.Progress
	if progress == nil {
		progress = io.Discard
	}
	archiveHost, err := endpointHost(request.ArchiveURL)
	if err != nil {
		return result, err
	}
	result.ArchiveHost = archiveHost

	checkpoint, err := wedgedCheckpoint(ctx, db, request.BlockchainID, []string{chainevm.NodeTraceFailed})
	if err != nil {
		return result, err
	}
	result.CheckpointID, result.WaitedOn, result.Position = checkpoint.ID, *checkpoint.LastError, checkpoint.NextPosition
	configured, archive, err := open(ctx, request.BlockchainID, request.ArchiveURL)
	if err != nil {
		return result, fmt.Errorf("open the nodes: %w; nothing was written", err)
	}
	defer configured.Close()
	defer archive.Close()

	chainID, err := retried(ctx, configured.ChainID)
	if err != nil {
		return result, fmt.Errorf("read the configured node's chain ID: %s; nothing was written", nodeAnswer(err))
	}
	opStack, err := chainevm.DetectOPStack(ctx, configured)
	if err != nil {
		return result, fmt.Errorf("ask the configured node whether it is OP-stack: %s; nothing was written", nodeAnswer(err))
	}
	source, err := chainevm.NewRPCSource(configured, chainevm.RPCSourceConfig{
		ChainID: chainID, OPStack: opStack, TraceMethod: checkpoint.TraceMethod,
	})
	if err != nil {
		return result, err
	}
	fmt.Fprintf(progress, "%s: tracing each transaction alone on the configured node, %d named untraced last\n",
		passedRun(checkpoint.NextPosition, blocks), len(untraced))
	envelopes, passes, err := source.TraceEachTransaction(ctx, uint64(checkpoint.NextPosition), blocks, untraced, //nolint:gosec // G115: wedgedCheckpoint held it above 0
		func(ctx context.Context, untraced bool, trace func(context.Context) error) error {
			// An untraced transaction must fail inside the live scanner's run; the others may take a door's time.
			bound := reanchorCallTimeout
			if untraced {
				bound = runtimeconfig.DefaultScannerDrainTimeout
			}
			ctx, cancel := context.WithTimeout(ctx, bound)
			defer cancel()
			return trace(ctx)
		})
	if err != nil {
		return result, fmt.Errorf("%w: %s; name in -tx exactly the transactions whose own trace fails, after "+
			"checking that the node is up; nothing was written", ErrUntraceableTraces, err)
	}
	result.BlockHash, result.TraceMethod = envelopes[0].Hash, passes[0].TraceMethod
	if !strings.EqualFold(envelopes[0].ParentHash, derefString(checkpoint.LastBlockHash)) {
		return result, fmt.Errorf("%w: the configured node's block %d follows %s, the scanner holds %s: let the "+
			"scanner follow the reorg first; nothing was written", ErrArchiveDisagrees, checkpoint.NextPosition,
			envelopes[0].ParentHash, derefString(checkpoint.LastBlockHash))
	}
	for _, envelope := range envelopes {
		result.Hashes = append(result.Hashes, envelope.Hash)
		onArchive, err := header(ctx, archive, envelope.Position)
		if err != nil {
			return result, fmt.Errorf("read block %d on the archive endpoint: %s; nothing was written",
				envelope.Position, nodeAnswer(err))
		}
		if !strings.EqualFold(onArchive.Hash().Hex(), envelope.Hash) {
			return result, fmt.Errorf("%w: it has block %d as %s, the configured node %s; check that -archive "+
				"serves this network's chain; nothing was written", ErrArchiveDisagrees, envelope.Position,
				onArchive.Hash().Hex(), envelope.Hash)
		}
	}

	addresses, _, err := reanchorSubjects(db.WithContext(ctx), request.BlockchainID)
	if err != nil {
		return result, err
	}
	result.Tracked = len(addresses)
	for offset, pass := range passes {
		for index, passed := range pass.Transactions {
			if passed.Failure == "" {
				result.Traced++
				continue
			}
			result.Untraced = append(result.Untraced, passed)
			receipts, err := untracedReceipts(ctx, archive, addresses, envelopes[offset].Observations[index])
			if err != nil {
				return result, err
			}
			for _, receipt := range receipts {
				amount, _ := new(big.Int).SetString(receipt.Amount, 10)
				result.UncreditedTotal.Add(result.UncreditedTotal, amount)
			}
			result.Uncredited = append(result.Uncredited, receipts...)
		}
	}
	if result.UncreditedTotal.Cmp(accepted) != 0 {
		named := make([]string, 0, len(result.Uncredited))
		for _, receipt := range result.Uncredited {
			named = append(named, fmt.Sprintf("%s paid %s %s wei", receipt.Transaction, receipt.Address, receipt.Amount))
		}
		return result, fmt.Errorf("%w: %s wei in all, -uncredited says %s (%s); a call no node traces is not "+
			"credited: to pass it so, give -uncredited %s and credit each deposit wallet's share with the console's "+
			"deposit-gap door once the deposit reconciliation names it; nothing was written",
			ErrUntraceableMovesTracked, result.UncreditedTotal, accepted, strings.Join(named, "; "),
			result.UncreditedTotal)
	}

	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return writeUntraceablePass(tx, request, checkpoint, addresses, passes, &result)
	})
	return result, err
}

// What the archive's replay of an untraced transaction moved to each tracked address beyond its own value and fee.
func untracedReceipts(
	ctx context.Context, archive chainevm.RawRPC, addresses []common.Address, observation chainevm.Observation,
) ([]UncreditedReceipt, error) {
	var diff prestateDiff
	_, err := retried(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, archive.CallContext(ctx, &diff, "debug_traceTransaction", observation.TxHash,
			map[string]any{"tracer": "prestateTracer",
				"tracerConfig": map[string]any{"diffMode": true, "disableCode": true, "disableStorage": true}})
	})
	if err != nil {
		return nil, fmt.Errorf("%w: the archive endpoint's prestateTracer replay of %s: %s; use an archive that "+
			"answers debug_traceTransaction with prestateTracer; nothing was written", ErrUntraceableTraces,
			observation.TxHash, nodeAnswer(err))
	}
	var receipts []UncreditedReceipt
	for _, address := range addresses {
		pre, inPre := diff.Pre[address]
		post, inPost := diff.Post[address]
		if !inPre && !inPost {
			continue
		}
		before, after := new(big.Int), new(big.Int)
		if pre.Balance != nil {
			before.Set(pre.Balance.ToInt())
		}
		// Diff mode names only what changed; an account left out of post was deleted.
		if inPost && post.Balance != nil {
			after.Set(post.Balance.ToInt())
		} else if inPost {
			after.Set(before)
		}
		moved := after.Sub(after, before)
		party := strings.ToLower(address.Hex())
		if observation.From == party {
			fee, _ := new(big.Int).SetString(observation.FeeAtomic, 10)
			moved.Add(moved, fee)
			if observation.Succeeded {
				value, _ := new(big.Int).SetString(observation.ValueAtomic, 10)
				moved.Add(moved, value)
			}
		}
		if observation.Succeeded && observation.To != nil && *observation.To == party {
			value, _ := new(big.Int).SetString(observation.ValueAtomic, 10)
			moved.Sub(moved, value)
		}
		switch moved.Sign() {
		case -1:
			return nil, fmt.Errorf("%w: the archive's replay of %s takes %s wei from %s beyond its value and fee, "+
				"which no call of another account can; nothing was written", ErrArchiveDisagrees, observation.TxHash,
				new(big.Int).Neg(moved), address.Hex())
		case 1:
			receipts = append(receipts, UncreditedReceipt{
				Transaction: observation.TxHash, Address: address.Hex(), Amount: moved.String()})
		}
	}
	return receipts, nil
}

func writeUntraceablePass(
	tx *gorm.DB, request UntraceablePassRequest, checkpoint reanchorCheckpoint, addresses []common.Address,
	passes []chainevm.UntraceablePass, result *UntraceablePassResult,
) error {
	if err := tx.Exec(`SET LOCAL lock_timeout = '10s'`).Error; err != nil {
		return fmt.Errorf("bound the checkpoint lock: %w", err)
	}
	// The row lock wallet activation also takes, so the tracked addresses below are those the scanner reads.
	var now reanchorCheckpoint
	if err := tx.Raw(`
		SELECT next_position, last_block_id, version, halted_at
		  FROM chain_sync_checkpoints WHERE id = ? FOR UPDATE`, checkpoint.ID).Scan(&now).Error; err != nil {
		return fmt.Errorf("lock checkpoint %s: %w; nothing was written, run it again", checkpoint.ID, err)
	}
	if now.Version != checkpoint.Version || now.NextPosition != checkpoint.NextPosition || now.HaltedAt != nil ||
		now.LastBlockID == nil || *now.LastBlockID != *checkpoint.LastBlockID {
		return fmt.Errorf("%w: it was at version %d waiting on block %d, now version %d at %d (halted: %t); "+
			"nothing was written: run it again if it is still waiting", ErrReanchorStateMoved, checkpoint.Version,
			checkpoint.NextPosition, now.Version, now.NextPosition, now.HaltedAt != nil)
	}
	nowAddresses, _, err := reanchorSubjects(tx, request.BlockchainID)
	if err != nil {
		return err
	}
	if !slices.Equal(nowAddresses, addresses) {
		return fmt.Errorf("%w: %d address(es) now, %d proven; nothing was written: run it again",
			ErrTrackedAddressesMoved, len(nowAddresses), len(addresses))
	}
	// The first block's pass where every release reads it; the run's others beside it, replacing an earlier run's.
	fields := map[string]any{chainevm.UntraceablePassKey: passes[0]}
	if len(passes) > 1 {
		fields[chainevm.UntraceableRunKey] = passes[1:]
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	stored := tx.Exec(`
		UPDATE chain_blocks SET metadata = (metadata - ?::text) || ?::jsonb, updated_at = CURRENT_TIMESTAMP
		 WHERE id = ? AND blockchain_id = ?`,
		chainevm.UntraceableRunKey, string(encoded), *checkpoint.LastBlockID, request.BlockchainID)
	if stored.Error != nil || stored.RowsAffected != 1 {
		return fmt.Errorf("store the pass on block %s: %v (%d rows); nothing was written", *checkpoint.LastBlockID,
			stored.Error, stored.RowsAffected)
	}
	untraced := make([]map[string]any, 0, len(result.Untraced))
	for _, passed := range result.Untraced {
		untraced = append(untraced, map[string]any{"transaction": passed.Hash, "failure": truncate(passed.Failure, 300)})
	}
	uncredited := make([]map[string]any, 0, len(result.Uncredited))
	for _, receipt := range result.Uncredited {
		uncredited = append(uncredited, map[string]any{
			"transaction": receipt.Transaction, "address": receipt.Address, "amount": receipt.Amount})
	}
	auditID, err := recordAuditTx(tx, auditEntry{
		Operator: request.Operator, Action: "chain_sync_checkpoint.pass_untraceable",
		TargetType: "chain_sync_checkpoint", TargetID: checkpoint.ID.String(),
		Before: map[string]any{
			"next_position": checkpoint.NextPosition, "last_error": checkpoint.LastError, "version": checkpoint.Version,
		},
		After: map[string]any{"pass_block_id": *checkpoint.LastBlockID, "passes_block_hash": result.BlockHash},
		Metadata: map[string]any{
			"reason": request.Reason, "blockchain_id": request.BlockchainID.String(),
			"block_position": checkpoint.NextPosition, "block_hash": result.BlockHash, "trace_method": result.TraceMethod,
			"blocks": len(passes), "block_hashes": result.Hashes,
			"traced": result.Traced, "untraced": untraced, "archive_host": result.ArchiveHost,
			"tracked_addresses": len(addresses), "tracked_addresses_sha256": addressDigest(addresses),
			"uncredited": uncredited, "uncredited_total": result.UncreditedTotal.String(),
		},
	})
	if err != nil {
		return err
	}
	result.PassBlockID, result.AuditEventID = *checkpoint.LastBlockID, auditID
	return nil
}

func runPassUntraceable(
	ctx context.Context, db *gorm.DB, nodes ReanchorNodeOpener, output io.Writer, args []string,
) error {
	set := flag.NewFlagSet("evm-untraceable-pass", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("network", "", "network id")
	blocks := set.Int("blocks", 1, "the blocks passed from the scanner's next, each following the one before it")
	untraced := set.String("tx", "", "the transactions whose own trace fails, comma-separated")
	archive := set.String("archive", "", "an archive node of the network, not its configured node")
	uncredited := set.String("uncredited", "", "the wei the untraced transactions paid tracked addresses")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why the block may be passed")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	*archive = flagOrSetting(*archive, ArchiveURLSetting)
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-network must be a network uuid: %w", err)
	}
	var hashes []string
	for _, hash := range strings.Split(*untraced, ",") {
		if hash = strings.TrimSpace(hash); hash != "" {
			hashes = append(hashes, hash)
		}
	}
	who, err := terminalOperator(*operator)
	if err != nil {
		return err
	}
	if err := terminalReason(*reason); err != nil {
		return err
	}
	if *blocks < 1 {
		return fmt.Errorf("-blocks %d: pass at least the block the scanner waits on", *blocks)
	}
	done, err := PassUntraceable(ctx, db, nodes, UntraceablePassRequest{
		BlockchainID: blockchainID, Blocks: *blocks, Untraced: hashes, ArchiveURL: *archive, Uncredited: *uncredited,
		Operator: who, Reason: *reason, Progress: output,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(output, "passed block %d %s of chain %s (checkpoint %s)\n", done.Position, done.BlockHash,
		done.BlockchainID, done.CheckpointID)
	for offset, hash := range done.Hashes[1:] {
		fmt.Fprintf(output, "  and block %d:  %s\n", done.Position+int64(offset)+1, hash)
	}
	fmt.Fprintf(output, `  waited on:     %s
  traced alone:  %d transaction(s) with %s on the configured node
`, done.WaitedOn, done.Traced, chainevm.TransactionTraceMethod(done.TraceMethod))
	for _, passed := range done.Untraced {
		fmt.Fprintf(output, "  untraced:      %s, whose own trace failed: %s\n", passed.Hash, truncate(passed.Failure, 200))
	}
	fmt.Fprintf(output, "  proof:         %s replayed each untraced transaction for %d tracked address(es)\n",
		done.ArchiveHost, done.Tracked)
	for _, receipt := range done.Uncredited {
		fmt.Fprintf(output, "  uncredited:    %s paid %s %s wei\n", receipt.Transaction, receipt.Address, receipt.Amount)
	}
	fmt.Fprintf(output, `  wrote:         the pass on block %s, the scanner's last
  audit event:   %s

The scanner reads %s from the pass at its next cycle, without tracing it.
`, done.PassBlockID, done.AuditEventID, passedRun(done.Position, len(done.Hashes)))
	return nil
}

func passedRun(first int64, blocks int) string {
	if blocks > 1 {
		return fmt.Sprintf("blocks %d to %d", first, first+int64(blocks)-1)
	}
	return fmt.Sprintf("block %d", first)
}
