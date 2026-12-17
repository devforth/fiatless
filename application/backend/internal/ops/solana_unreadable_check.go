package ops

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

var (
	ErrSolanaPassMovesTracked = errors.New("the transaction names an address this deployment tracks")
	ErrSolanaPassUnproven     = errors.New("the node did not give every answer the proof needs")
)

// The network's configured node (SOLANA_NODE_URL), the scanner's own, as the CLI opens it.
type SolanaNodeCaller interface {
	RPCCallForInto(ctx context.Context, out any, method string, params []any) error
}

type SolanaUnreadableCheckRequest struct {
	BlockchainID         uuid.UUID
	Signature, BlockHash string
	Node                 func(ctx context.Context, blockchainID uuid.UUID) (SolanaNodeCaller, func(), error)
}

type SolanaUnreadableCheckResult struct {
	Signature, BlockHash string
	Slot                 uint64
	Tracked              int
	Seen                 []AddressSeen
}

// Whether a transaction the Solana scanner cannot read names an address this deployment tracks, read from the
// validator's own jsonParsed rendering and never through this release's decoder. Read-only: it writes nothing.
func CheckSolanaUnreadable(
	ctx context.Context, db *gorm.DB, request SolanaUnreadableCheckRequest,
) (SolanaUnreadableCheckResult, error) {
	var result SolanaUnreadableCheckResult
	signature, err := chainhash.Transaction(chainhash.Solana, request.Signature)
	if err != nil {
		return result, fmt.Errorf("-tx must be the signature the scanner names: %w", err)
	}
	blockHash, err := chainhash.Block(chainhash.Solana, request.BlockHash)
	if err != nil {
		return result, fmt.Errorf("-block must be the block hash the scanner names: %w", err)
	}
	if db == nil {
		return result, errors.New("the check requires a database")
	}
	result.Signature, result.BlockHash = signature, blockHash
	var namespace string
	if err := db.WithContext(ctx).Raw(`SELECT namespace FROM chain_runtime_identities WHERE blockchain_id = ?`,
		request.BlockchainID).Scan(&namespace).Error; err != nil {
		return result, fmt.Errorf("load network %s: %w", request.BlockchainID, err)
	}
	if namespace != "solana" {
		return result, fmt.Errorf("-network %s is not a Solana network of this database: name the checkpoint's "+
			"network id", request.BlockchainID)
	}
	stored, err := scan.TrackedAddresses(db.WithContext(ctx), request.BlockchainID)
	if err != nil {
		return result, err
	}
	tracked := make(map[string]bool, len(stored))
	for _, address := range stored {
		if !solanaAddress(address) {
			return result, fmt.Errorf("tracked address %q is not a Solana address, so nothing can be compared with "+
				"it: report the wallets, wallet_meta or chain_signer_bindings row that holds it", address)
		}
		tracked[address] = true
	}
	result.Tracked = len(tracked)

	if request.Node == nil {
		return result, fmt.Errorf("%w: the network's configured node (SOLANA_NODE_URL) was not opened: run the "+
			"check in the api's environment", ErrSolanaPassUnproven)
	}
	node, release, err := request.Node(ctx, request.BlockchainID)
	if err != nil {
		return result, fmt.Errorf("%w: the network's configured node (SOLANA_NODE_URL) could not be opened: %s",
			ErrSolanaPassUnproven, nodeAnswer(err))
	}
	defer release()
	var raw json.RawMessage
	if err := node.RPCCallForInto(ctx, &raw, "getTransaction", []any{signature, map[string]any{
		"encoding": "jsonParsed", "commitment": "finalized", "maxSupportedTransactionVersion": 1,
	}}); err != nil {
		return result, fmt.Errorf("%w: getTransaction: %s", ErrSolanaPassUnproven, nodeAnswer(err))
	}
	var parsed struct {
		Slot        uint64 `json:"slot"`
		Transaction struct {
			Signatures []string `json:"signatures"`
			Message    struct {
				AccountKeys []struct {
					Pubkey string `json:"pubkey"`
				} `json:"accountKeys"`
			} `json:"message"`
		} `json:"transaction"`
		Meta *struct {
			PreTokenBalances  []struct{ Owner string } `json:"preTokenBalances"`
			PostTokenBalances []struct{ Owner string } `json:"postTokenBalances"`
		} `json:"meta"`
	}
	var transaction map[string]any
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	if json.Unmarshal(raw, &parsed) != nil || decoder.Decode(&transaction) != nil || parsed.Meta == nil ||
		len(parsed.Transaction.Signatures) == 0 || parsed.Transaction.Signatures[0] != signature ||
		len(parsed.Transaction.Message.AccountKeys) == 0 {
		return result, fmt.Errorf("%w: getTransaction gave no finalized transaction %s with its accounts and "+
			"balances: check -tx, that the block is finalized, and that SOLANA_NODE_URL keeps its slot",
			ErrSolanaPassUnproven, signature)
	}
	result.Slot = parsed.Slot
	// Whose lamports and tokens it moves: each key, and each token account's owner, which a deposit credits.
	parties := make([]string, 0, len(parsed.Transaction.Message.AccountKeys))
	for _, key := range parsed.Transaction.Message.AccountKeys {
		parties = append(parties, key.Pubkey)
	}
	for _, balance := range slices.Concat(parsed.Meta.PreTokenBalances, parsed.Meta.PostTokenBalances) {
		parties = append(parties, balance.Owner)
	}
	for _, party := range parties {
		if !solanaAddress(party) {
			return result, fmt.Errorf("%w: getTransaction names %q as an account or a token balance's owner, which "+
				"is no address the proof can compare: report the transaction", ErrSolanaPassUnproven, party)
		}
	}

	var block struct {
		Blockhash  string   `json:"blockhash"`
		Signatures []string `json:"signatures"`
	}
	if err := node.RPCCallForInto(ctx, &block, "getBlock", []any{parsed.Slot, map[string]any{
		"commitment": "finalized", "transactionDetails": "signatures", "maxSupportedTransactionVersion": 1,
		"rewards": false,
	}}); err != nil {
		return result, fmt.Errorf("%w: getBlock %d: %s", ErrSolanaPassUnproven, parsed.Slot, nodeAnswer(err))
	}
	if block.Blockhash != blockHash || !slices.Contains(block.Signatures, signature) {
		return result, fmt.Errorf("%w: getBlock %d answered block %q, not %s with transaction %s: the node does "+
			"not hold the transaction in the block the scanner names", ErrSolanaPassUnproven, parsed.Slot,
			block.Blockhash, blockHash, signature)
	}

	walk := addressWalk{tracked: tracked, first: map[string]string{}, hits: map[string]string{},
		spell: func(key string) string { return key }}
	walk.walk("getTransaction", transaction, walk.solanaText)
	result.Seen = walk.list()
	if len(walk.hits) > 0 {
		var named []string
		for _, seen := range result.Seen {
			if seen.Tracked {
				named = append(named, fmt.Sprintf("%s in %s", seen.Address, seen.Where))
			}
		}
		return result, fmt.Errorf("%w: %s; it moves this deployment's money, so it must be read, not skipped: do not "+
			"pass it; report it and wait for a release that reads it", ErrSolanaPassMovesTracked, strings.Join(named, "; "))
	}
	return result, nil
}

// 32 bytes in canonical base58, as the node and this deployment spell every Solana address.
func solanaAddress(value string) bool {
	decoded := base58.Decode(value)
	return len(decoded) == 32 && base58.Encode(decoded) == value
}

// An address whole, and a tracked one anywhere inside the text, as a mangled rendering could carry it.
func (w *addressWalk) solanaText(path, value string) {
	if solanaAddress(value) {
		w.note(path, value)
	}
	for size := 32; size <= 44; size++ {
		for start := 0; start+size <= len(value); start++ {
			if w.tracked[value[start:start+size]] {
				w.hit(path, value[start:start+size])
			}
		}
	}
}

func runSolanaUnreadableCheck(
	ctx context.Context, db *gorm.DB, readers TokenReaders, output io.Writer, args []string,
) error {
	set := flag.NewFlagSet("solana-unreadable-check", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("network", "", "network id")
	signature := set.String("tx", "", "the signature the scanner names")
	block := set.String("block", "", "the block hash the scanner names")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(strings.TrimSpace(*chain))
	if err != nil {
		return fmt.Errorf("-network must be the checkpoint's network id: %w", err)
	}
	checked, err := CheckSolanaUnreadable(ctx, db, SolanaUnreadableCheckRequest{
		BlockchainID: blockchainID, Signature: *signature, BlockHash: *block, Node: configuredSolanaNode(readers),
	})
	printSeen(output, checked.Seen)
	if err != nil {
		return err
	}
	fmt.Fprintf(output, `transaction %s in slot %d block %s names no address this deployment tracks
  network:    %s, %d tracked address(es)
  answers:    getTransaction (jsonParsed) and getBlock from the network's configured node (SOLANA_NODE_URL)

Record this output and the node's two answers in the incident. Then add
  %s@%s
to SOLANA_CANONICAL_PASS_UNREADABLE (comma-separate several) and recreate the api:
  docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
A restart keeps the old environment file, so the scanner would not see the entry.
`, checked.Signature, checked.Slot, checked.BlockHash, blockchainID, checked.Tracked, checked.Signature,
		checked.BlockHash)
	return nil
}

// The configured node, through the reader the CLI opens for a network's tokens.
func configuredSolanaNode(readers TokenReaders) func(context.Context, uuid.UUID) (SolanaNodeCaller, func(), error) {
	if readers == nil {
		return nil
	}
	return func(ctx context.Context, blockchainID uuid.UUID) (SolanaNodeCaller, func(), error) {
		reader, release, err := readers(ctx, blockchainID)
		if err != nil {
			return nil, nil, err
		}
		node, ok := reader.(SolanaNodeCaller)
		if !ok {
			release()
			return nil, nil, errors.New("the reader of this network's node makes no JSON-RPC call")
		}
		return node, release, nil
	}
}
