package confirmationworker_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	solanaruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/solana/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	chainxrpl "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl"
	xrplruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/xrpl/runtime"
	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/tasks"
	"github.com/devforth/fiatless/application/backend/pkg/chainhash"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	tronaddress "github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/address"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"gorm.io/gorm"
)

// Composes each family runtime through New + Provision; only the node RPC is a fixture.

// Must match what the lane provisions: a runtime disagreeing with the persisted policy is refused.
const tronRequiredConfirmations = 20

func tronReorgConfig(owner string) tronruntime.Config {
	return tronruntime.Config{
		Owner:                 owner,
		RequiredConfirmations: tronRequiredConfirmations, MaxReorgDepth: 16,
	}
}

var reorgAttempts = []struct {
	name       string
	resign     bool
	generation int64
}{
	{"first attempt", false, 1},
	{"second attempt", true, 2},
}

func TestTheTronRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
	t.Parallel()
	for _, attempt := range reorgAttempts {
		t.Run(attempt.name, func(t *testing.T) {
			orphan := confirmationworker.SeedSettledTronLane(t, attempt.resign)
			db := orphan.DB()
			inclusion := readInclusion(t, db, orphan.TransactionID())

			orphaned := readOrphanedTransaction(t, db, orphan.TransactionID())
			node := newTronForkNode(t, inclusion)
			bundle, err := tronruntime.New(db, node, tronruntime.Network{
				BlockchainID: inclusion.BlockchainID,
				Reference:    tronruntime.NileReference,
			}, tronReorgConfig("tron-runtime-reorg"))
			if err != nil {
				t.Fatalf("compose the Tron runtime: %v", err)
			}
			armTheStreamAtTheFork(t, db, inclusion, "live:tron:canonical:v1")
			if err := bundle.Provision(t.Context()); err != nil {
				t.Fatalf("provision the Tron runtime: %v", err)
			}
			node.fork()

			runLiveTask(t, bundle.Tasks(), "canonical-tron-live")

			confirmationworker.AssertCanonicalOrphan(t, db, orphan.WithdrawalID(),
				attempt.generation, "network_fee,principal", "network_fee,principal")

			assertReverted(t, db, orphan.TransactionID())
			node.reappear(t, orphaned, tronRequiredConfirmations)
			drainLiveAndConfirm(t, bundle.Tasks(), "tron", 4)
			assertReconfirmed(t, db, orphan.TransactionID())

			confirmationworker.AssertCanonicalReappearance(t, db, orphan.WithdrawalID(), 2)
		})
	}
}

type inclusionCoordinates struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	BlockID      uuid.UUID `gorm:"column:inclusion_block_id"`
	Position     uint64    `gorm:"column:inclusion_position"`
	BlockHash    string    `gorm:"column:inclusion_block_hash"`
	ParentHash   string    `gorm:"column:parent_hash"`
}

func readInclusion(t *testing.T, db *gorm.DB, transactionID uuid.UUID) inclusionCoordinates {
	t.Helper()
	var inclusion inclusionCoordinates
	if err := db.Raw(`
		SELECT transaction.blockchain_id, transaction.inclusion_block_id,
		       transaction.inclusion_position, transaction.inclusion_block_hash,
		       block.parent_hash
		  FROM chain_transactions transaction
		  JOIN chain_blocks block ON block.id = transaction.inclusion_block_id
		 WHERE transaction.id = ?
	`, transactionID).Scan(&inclusion).Error; err != nil {
		t.Fatalf("read the settled transaction's inclusion: %v", err)
	}
	if inclusion.BlockchainID == uuid.Nil || inclusion.BlockHash == "" ||
		inclusion.Position == 0 {
		t.Fatalf("the settled transaction has no inclusion to orphan: %+v", inclusion)
	}
	return inclusion
}

// Without the ancestor row the scanner halts instead of rewinding.
func armTheStreamAtTheFork(
	t *testing.T, db *gorm.DB, inclusion inclusionCoordinates, stream string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())
		ON CONFLICT DO NOTHING
	`, uuid.New(), inclusion.BlockchainID, inclusion.Position-1, inclusion.ParentHash,
		"0x"+strings.Repeat("a0", 32)).Error; err != nil {
		t.Fatalf("seed the ancestor block: %v", err)
	}

	result := db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?,
		       observed_position = ?, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       scanner_stale = false, scanner_lag = 0, version = version + 1,
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?
	`, inclusion.Position+1, inclusion.BlockID, inclusion.BlockHash,
		inclusion.Position, inclusion.BlockHash, inclusion.BlockchainID, stream)
	if result.Error != nil {
		t.Fatalf("arm the %s cursor: %v", stream, result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("armed %d %s cursors, want exactly 1; the runtime provisioned a "+
			"different stream than the one this test forks", result.RowsAffected, stream)
	}
}

func runLiveTask(t *testing.T, scheduled []tasks.Task, prefix string) {
	t.Helper()
	for _, task := range scheduled {
		if !strings.HasPrefix(task.Name, prefix) {
			continue
		}
		if err := task.Do(context.Background()); err != nil {
			t.Fatalf("run %s: %v", task.Name, err)
		}
		return
	}
	t.Fatalf("the provisioned runtime contributed no %s task", prefix)
}

type tronForkNode struct {
	genesis      *api.BlockExtention
	ancestor     *api.BlockExtention
	reappearAt   uint64
	reappearance *api.TransactionExtention
	reappearInfo *core.TransactionInfo
	original     *api.BlockExtention
	forkFrom     uint64
	forked       bool
	head         int64
	blockTime    int64
}

func (n *tronForkNode) fork() {
	n.forked = true
	n.head = int64(n.forkFrom) + 2
}

// Rebuilt from the lane's rows so the decoder yields the same event and effect keys.
func (n *tronForkNode) reappear(t *testing.T, orphaned orphanedTransaction, depth int64) {
	t.Helper()
	owner, err := tronaddress.NewTronAddressFromBase58(orphaned.Sender)
	if err != nil {
		t.Fatalf("decode the Tron sender %q: %v", orphaned.Sender, err)
	}
	destination, err := tronaddress.NewTronAddressFromBase58(orphaned.Destination)
	if err != nil {
		t.Fatalf("decode the Tron destination %q: %v", orphaned.Destination, err)
	}
	// The payout itself, so the decoder records its transfer root beside the fee, like the original.
	body, err := proto.Marshal(&core.TransferContract{
		OwnerAddress: owner.Bytes(), ToAddress: destination.Bytes(), Amount: orphaned.Amount,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Above the head: the scanner never re-reads a block it already committed.
	n.reappearAt = uint64(n.head) + 1
	n.reappearance = &api.TransactionExtention{
		Txid: decodeHash(t, orphaned.TxHash),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_TransferContract,
				Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
	n.reappearInfo = &core.TransactionInfo{
		Id: decodeHash(t, orphaned.TxHash), Fee: orphaned.RawFee,
		Result: core.TransactionInfo_SUCESS,
	}
	n.head = int64(n.reappearAt) + depth
}

func newTronForkNode(t *testing.T, inclusion inclusionCoordinates) *tronForkNode {
	t.Helper()
	genesisID := make([]byte, 32)
	suffix, err := hex.DecodeString(strings.TrimPrefix(tronruntime.NileReference, "0x"))
	if err != nil || len(suffix) != 4 {
		t.Fatalf("Nile reference %q is not four hex bytes: %v", tronruntime.NileReference, err)
	}
	copy(genesisID[28:], suffix)

	blockTime := time.Now().UTC().Add(-time.Minute).UnixMilli()
	genesis := &api.BlockExtention{
		Blockid: genesisID,
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: 0, ParentHash: bytes.Repeat([]byte{0xff}, 32), Timestamp: blockTime,
		}},
	}
	ancestor := &api.BlockExtention{
		Blockid: decodeHash(t, inclusion.ParentHash),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number:     int64(inclusion.Position) - 1,
			ParentHash: bytes.Repeat([]byte{0xa0}, 32), Timestamp: blockTime,
		}},
	}
	original := &api.BlockExtention{
		Blockid: decodeHash(t, inclusion.BlockHash),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number:     int64(inclusion.Position),
			ParentHash: ancestor.Blockid, Timestamp: blockTime,
		}},
	}
	return &tronForkNode{
		genesis: genesis, ancestor: ancestor, original: original,
		forkFrom: inclusion.Position,
		head:     int64(inclusion.Position), blockTime: blockTime,
	}
}

func (n *tronForkNode) forkedBlock(number int64) *api.BlockExtention {
	id := n.forkedID(number)
	parent := n.ancestor.Blockid
	if uint64(number) > n.forkFrom {
		parent = n.forkedID(number - 1)
	}
	block := &api.BlockExtention{
		Blockid: id,
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: number, ParentHash: parent, Timestamp: n.blockTime,
		}},
	}
	if n.reappearance != nil && uint64(number) == n.reappearAt {
		block.Transactions = []*api.TransactionExtention{n.reappearance}
		// Rooted, as java-tron roots a listed block: the scanner refuses transactions under the zero root.
		block.BlockHeader.RawData.TxTrieRoot = bytes.Repeat([]byte{0x7e}, 32)
	}
	return block
}

// Distinct per height: one repeated id fails the scanner's parent-linkage check.
func (n *tronForkNode) forkedID(number int64) []byte {
	id := bytes.Clone(n.original.Blockid)
	id[0] ^= 0xff
	id[31] = byte(number)
	return id
}

func (n *tronForkNode) blockAt(number int64) *api.BlockExtention {
	switch {
	case number == 0:
		return n.genesis
	case uint64(number) == n.forkFrom-1:
		return n.ancestor
	case uint64(number) == n.forkFrom && !n.forked:
		return n.original
	case n.forked && uint64(number) >= n.forkFrom && number <= n.head:
		return n.forkedBlock(number)
	default:
		return nil
	}
}

func (n *tronForkNode) GetNowBlock(context.Context) (*api.BlockExtention, error) {
	return n.blockAt(n.head), nil
}

func (n *tronForkNode) GetBlockByNum(
	_ context.Context, number int64,
) (*api.BlockExtention, error) {
	block := n.blockAt(number)
	if block == nil {
		return nil, fmt.Errorf("no Tron block %d on this branch", number)
	}
	return block, nil
}

func (n *tronForkNode) GetTransactionInfoByBlockNum(
	_ context.Context, number int64,
) ([]*core.TransactionInfo, error) {
	if n.reappearInfo != nil && uint64(number) == n.reappearAt {
		return []*core.TransactionInfo{n.reappearInfo}, nil
	}
	return nil, nil
}

func decodeHash(t *testing.T, hash string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(strings.TrimPrefix(hash, "0x"))
	if err != nil || len(raw) != 32 {
		t.Fatalf("block hash %q is not 32 hex bytes: %v", hash, err)
	}
	return raw
}

const solanaRequiredConfirmations = 1

func solanaReorgConfig(owner string) solanaruntime.Config {
	return solanaruntime.Config{
		Owner:                 owner,
		RequiredConfirmations: solanaRequiredConfirmations, MaxReorgDepth: 16,
	}
}

func TestTheSolanaRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
	t.Parallel()
	for _, lane := range []struct {
		name            string
		spl             bool
		rent            int64
		fencePurposes   string
		settlementRoles string
		// Settlement roots of the landing generation: the reversal/re-debit pairs owed.
		compensations int
	}{
		{"native", false, 0, "network_fee,principal", "network_fee,principal", 2},
		{"spl without rent", true, 0, "network_fee,principal", "network_fee,principal", 2},
		{"spl with account rent", true, confirmationworker.DestinationRentLamports,
			"account_rent,network_fee,principal", "network_fee,principal,rent", 3},
	} {
		for _, attempt := range reorgAttempts {
			t.Run(lane.name+"/"+attempt.name, func(t *testing.T) {
				orphan := confirmationworker.SeedSettledSolanaLane(t, lane.spl,
					confirmationworker.SolanaRents(attempt.resign, lane.rent)...)
				db := orphan.DB()
				inclusion := readInclusion(t, db, orphan.TransactionID())

				orphaned := readOrphanedTransaction(t, db, orphan.TransactionID())
				node := newSolanaForkNode(t, inclusion)
				bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
					BlockchainID: inclusion.BlockchainID,
					Reference:    solanaruntime.DevnetReference,
				}, solanaReorgConfig("solana-runtime-reorg"))
				if err != nil {
					t.Fatalf("compose the Solana runtime: %v", err)
				}
				armTheStreamAtTheFork(t, db, inclusion, "live:solana:canonical:v1")
				if err := bundle.Provision(t.Context()); err != nil {
					t.Fatalf("provision the Solana runtime: %v", err)
				}
				node.fork()

				runLiveTask(t, bundle.Tasks(), "canonical-solana-live")

				confirmationworker.AssertCanonicalOrphan(t, db, orphan.WithdrawalID(),
					attempt.generation, lane.fencePurposes, lane.settlementRoles)

				assertReverted(t, db, orphan.TransactionID())
				node.reappear(t, orphaned, solanaRequiredConfirmations)
				drainLiveAndConfirm(t, bundle.Tasks(), "solana", 4)
				assertReconfirmed(t, db, orphan.TransactionID())

				confirmationworker.AssertCanonicalReappearance(
					t, db, orphan.WithdrawalID(), lane.compensations)
			})
		}
	}
}

// GetBlocks lists only produced slots, which is how a node tells a block from a skipped slot.
type solanaForkNode struct {
	genesis      solanago.Hash
	reappearAt   uint64
	reappearance *solanarpc.TransactionWithMeta
	ancestor     uint64
	forkFrom     uint64
	original     *solanarpc.GetBlockResult
	parent       solanago.Hash
	forked       bool
	head         uint64
}

func newSolanaForkNode(t *testing.T, inclusion inclusionCoordinates) *solanaForkNode {
	t.Helper()
	genesis, err := solanago.HashFromBase58("EtWTRABZaYq6iMfeYKouRu166VU2xqa1wcaWoxPkrZBG")
	if err != nil {
		t.Fatalf("Solana devnet genesis is not base58: %v", err)
	}
	if !strings.HasPrefix(genesis.String(), solanaruntime.DevnetReference) {
		t.Fatalf("Solana genesis %s does not begin with reference %s",
			genesis, solanaruntime.DevnetReference)
	}
	parent := solanaHash(t, inclusion.ParentHash)
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	return &solanaForkNode{
		genesis: genesis, ancestor: inclusion.Position - 1,
		forkFrom: inclusion.Position, parent: parent,
		original: &solanarpc.GetBlockResult{
			Blockhash:         solanaHash(t, inclusion.BlockHash),
			PreviousBlockhash: parent,
			BlockTime:         &blockTime,
		},
		head: inclusion.Position,
	}
}

func (n *solanaForkNode) fork() {
	n.forked = true
	n.head = n.forkFrom + 2
}

func (n *solanaForkNode) forkedHash(slot uint64) solanago.Hash {
	hash := n.original.Blockhash
	hash[0] ^= 0xff
	hash[31] = byte(slot)
	return hash
}

func (n *solanaForkNode) blockAt(slot uint64) *solanarpc.GetBlockResult {
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	switch {
	case slot == n.ancestor:
		return &solanarpc.GetBlockResult{
			Blockhash:         n.parent,
			PreviousBlockhash: solanaHash(nil, "0x"+strings.Repeat("a0", 32)),
			BlockTime:         &blockTime,
		}
	case slot == n.forkFrom && !n.forked:
		return n.original
	case n.forked && slot >= n.forkFrom && slot <= n.head:
		previous := n.parent
		if slot > n.forkFrom {
			previous = n.forkedHash(slot - 1)
		}
		block := &solanarpc.GetBlockResult{
			Blockhash: n.forkedHash(slot), PreviousBlockhash: previous,
			BlockTime: &blockTime,
		}
		if n.reappearance != nil && slot == n.reappearAt {
			block.Transactions = []solanarpc.TransactionWithMeta{*n.reappearance}
		}
		return block
	default:
		return nil
	}
}

func (n *solanaForkNode) GetLatestBlockhash(
	ctx context.Context, _ solanarpc.CommitmentType,
) (*solanarpc.GetLatestBlockhashResult, error) {
	return solanatest.LatestBlockhash(ctx, n.head, n.GetBlockWithOpts)
}

func (n *solanaForkNode) GetGenesisHash(context.Context) (solanago.Hash, error) {
	return n.genesis, nil
}

func (n *solanaForkNode) GetBlocks(
	_ context.Context, start uint64, end *uint64, _ solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	last := n.head
	if end != nil && *end < last {
		last = *end
	}
	slots := solanarpc.BlocksResult{}
	for slot := start; slot <= last; slot++ {
		if n.blockAt(slot) != nil {
			slots = append(slots, slot)
		}
	}
	return slots, nil
}

func (n *solanaForkNode) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Serve(ctx, method, params, callback, n.GetBlockWithOpts)
}

func (n *solanaForkNode) GetBlockWithOpts(
	_ context.Context, slot uint64, _ *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	block := n.blockAt(slot)
	if block == nil {
		return nil, solanarpc.ErrNotConfirmed
	}
	return block, nil
}

// A stored hash (base58, as the scanner writes it) or a hex literal: one block either way.
func solanaHash(t *testing.T, hash string) solanago.Hash {
	if t != nil {
		t.Helper()
	}
	canonical, err := chainhash.Block(chainhash.Solana, hash)
	if err != nil {
		if t == nil {
			panic("solana hash " + hash + " is not a block hash: " + err.Error())
		}
		t.Fatalf("block hash %q: %v", hash, err)
	}
	return solanago.MustHashFromBase58(canonical)
}

func xrplReorgConfig(owner string) xrplruntime.Config {
	return xrplruntime.Config{
		Owner: owner,
	}
}

// XRPL allows a one-ledger rewind; its repair is safe only if it reverses postings completely.
func TestTheXRPLRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
	t.Parallel()
	for _, attempt := range reorgAttempts {
		t.Run(attempt.name, func(t *testing.T) {
			orphan := confirmationworker.SeedSettledXRPLLane(t, attempt.resign)
			db := orphan.DB()
			inclusion := readInclusion(t, db, orphan.TransactionID())

			orphaned := readOrphanedTransaction(t, db, orphan.TransactionID())
			node := newXRPLForkNode(inclusion)
			server := httptest.NewServer(node)
			t.Cleanup(server.Close)

			bundle, err := xrplruntime.New(db, chainxrpl.SourceConfig{
				URL: server.URL, Client: server.Client(),
			}, xrplruntime.Network{
				BlockchainID: inclusion.BlockchainID,
				Reference:    xrplruntime.TestnetReference,
			}, xrplReorgConfig("xrpl-runtime-reorg"))
			if err != nil {
				t.Fatalf("compose the XRPL runtime: %v", err)
			}
			armTheStreamAtTheFork(t, db, inclusion, "live:xrpl:canonical:v1")
			if err := bundle.Provision(t.Context()); err != nil {
				t.Fatalf("provision the XRPL runtime: %v", err)
			}
			node.fork()

			runLiveTask(t, bundle.Tasks(), "canonical-xrpl-live")

			confirmationworker.AssertCanonicalOrphan(t, db, orphan.WithdrawalID(),
				attempt.generation, "network_fee,principal", "network_fee,principal")

			assertReverted(t, db, orphan.TransactionID())
			node.reappear(t, orphaned)
			drainLiveAndConfirm(t, bundle.Tasks(), "xrpl", 4)
			assertReconfirmed(t, db, orphan.TransactionID())

			confirmationworker.AssertCanonicalReappearance(t, db, orphan.WithdrawalID(), 2)
		})
	}
}

// Real HTTP: the XRPL Source owns its JSON-RPC client, so there is no interface to stub.
type xrplForkNode struct {
	mutex        sync.Mutex
	reappearAt   uint64
	reappearance string
	forkFrom     uint64
	ancestor     string
	original     string
	forked       bool
	head         uint64
	networkID    uint32
	grandparent  string
}

func newXRPLForkNode(inclusion inclusionCoordinates) *xrplForkNode {
	id, err := strconv.ParseUint(xrplruntime.TestnetReference, 10, 32)
	if err != nil {
		panic(err)
	}
	return &xrplForkNode{
		forkFrom: inclusion.Position,
		ancestor: rippledHash(inclusion.ParentHash),
		original: rippledHash(inclusion.BlockHash),
		head:     inclusion.Position, networkID: uint32(id),
		grandparent: rippledHash("0x" + strings.Repeat("a0", 32)),
	}
}

func (n *xrplForkNode) fork() {
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.forked = true
	n.head = n.forkFrom
}

func (n *xrplForkNode) forkedHash(position uint64) string {
	raw := []byte(n.original)
	raw[0] = 'F'
	raw[len(raw)-1] = "0123456789ABCDEF"[position%16]
	return string(raw)
}

func (n *xrplForkNode) ledgerAt(position uint64) (hash, parent string, found bool) {
	switch {
	case position == n.forkFrom-1:
		return n.ancestor, n.grandparent, true
	case position == n.forkFrom && !n.forked:
		return n.original, n.ancestor, true
	case n.forked && position == n.forkFrom:
		return n.forkedHash(position), n.ancestor, true
	case n.forked && position > n.forkFrom && position <= n.head:
		return n.forkedHash(position), n.forkedHash(position - 1), true
	default:
		return "", "", false
	}
}

// The payout itself, so the decoder records its transfer beside the fee, like the original.
func (n *xrplForkNode) reappear(t *testing.T, orphaned orphanedTransaction) {
	t.Helper()
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.reappearAt = n.head + 1
	const treasuryStart, destinationStart = 100_000_000, 50_000_000
	n.reappearance = fmt.Sprintf(`{
		"Account": %[1]q,
		"Destination": %[2]q,
		"Amount": %[3]q,
		"Fee": %[4]q,
		"TransactionType": "Payment",
		"hash": %[5]q,
		"metaData": {
			"TransactionIndex": 0,
			"TransactionResult": "tesSUCCESS",
			"delivered_amount": %[3]q,
			"AffectedNodes": [
				{"ModifiedNode": {
					"LedgerEntryType": "AccountRoot",
					"FinalFields": {"Account": %[1]q, "Balance": %[6]q},
					"PreviousFields": {"Balance": %[7]q}
				}},
				{"ModifiedNode": {
					"LedgerEntryType": "AccountRoot",
					"FinalFields": {"Account": %[2]q, "Balance": %[8]q},
					"PreviousFields": {"Balance": %[9]q}
				}}
			]
		}
	}`, orphaned.Sender, orphaned.Destination, strconv.FormatInt(orphaned.Amount, 10),
		strconv.FormatInt(orphaned.RawFee, 10), rippledHash(orphaned.TxHash),
		strconv.FormatInt(treasuryStart-orphaned.RawFee-orphaned.Amount, 10), strconv.Itoa(treasuryStart),
		strconv.FormatInt(destinationStart+orphaned.Amount, 10), strconv.Itoa(destinationStart))
	n.head = n.reappearAt
}

func (n *xrplForkNode) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var envelope struct {
		Method string           `json:"method"`
		Params []map[string]any `json:"params"`
	}
	if err := json.NewDecoder(request.Body).Decode(&envelope); err != nil ||
		len(envelope.Params) != 1 {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}
	writer.Header().Set("Content-Type", "application/json")

	n.mutex.Lock()
	defer n.mutex.Unlock()

	if envelope.Method == "server_info" {
		_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{
			"info": map[string]any{
				"build_version": "2.2.0", "network_id": n.networkID,
			},
			"status": "success",
		}})
		return
	}
	if envelope.Method != "ledger" {
		http.Error(writer, "bad request", http.StatusBadRequest)
		return
	}

	position := n.head
	if value, ok := envelope.Params[0]["ledger_index"].(float64); ok {
		position = uint64(value)
	}
	hash, parent, found := n.ledgerAt(position)
	if !found {
		// rippled reports command failures inside a 200 response.
		_, _ = writer.Write([]byte(`{"result":{"status":"error","error":"lgrNotFound"}}`))
		return
	}
	transactions := n.transactionsAt(position)
	// The transaction tree's root, all zeros only for a ledger of none, as the scanner requires.
	tree := strings.Repeat("0", 64)
	if len(transactions) > 0 {
		tree = strings.Repeat("AB", 32)
	}
	_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{
		"validated": true, "ledger_hash": hash, "ledger_index": position,
		"ledger": map[string]any{
			"ledger_hash":      hash,
			"ledger_index":     strconv.FormatUint(position, 10),
			"parent_hash":      parent,
			"close_time":       time.Now().Add(-time.Minute).Unix() - rippleEpochOffset,
			"closed":           true,
			"transaction_hash": tree,
			"transactions":     transactions,
		},
	}})
}

func (n *xrplForkNode) transactionsAt(position uint64) []json.RawMessage {
	if n.reappearance == "" || position != n.reappearAt {
		return []json.RawMessage{}
	}
	return []json.RawMessage{json.RawMessage(n.reappearance)}
}

// rippleEpochOffset converts the Ripple epoch to Unix seconds.
const rippleEpochOffset = 946684800

// rippled's UPPERCASE bare hex, not pre-normalised, so the decoder's own normalisation is exercised.
func rippledHash(hash string) string {
	return strings.ToUpper(strings.TrimPrefix(hash, "0x"))
}

type orphanedTransaction struct {
	TxHash string `gorm:"column:tx_hash"`
	Sender string `gorm:"column:sender_address"`
	RawFee int64  `gorm:"column:raw_fee"`
	// The payout it carried, in atomic units.
	Destination string `gorm:"column:destination_address"`
	Amount      int64  `gorm:"column:amount"`
	// An SPL payout's mint and the rent its intent funded, empty and zero otherwise.
	Mint     string `gorm:"column:mint"`
	Decimals uint8  `gorm:"column:decimals"`
	Rent     int64  `gorm:"column:rent"`
}

func readOrphanedTransaction(
	t *testing.T, db *gorm.DB, transactionID uuid.UUID,
) orphanedTransaction {
	t.Helper()
	var orphaned orphanedTransaction
	if err := db.Raw(`
		SELECT transaction.tx_hash, transaction.sender_address, transaction.raw_fee::bigint AS raw_fee,
		       withdrawal.destination_address,
		       (withdrawal.amount * power(10::numeric, asset.decimals))::bigint AS amount,
		       COALESCE(asset.identity ->> 'mint', '') AS mint, COALESCE(asset.decimals, 0) AS decimals,
		       COALESCE((SELECT funded.solana_rent_lamports FROM signed_transaction_intents AS funded
		                  WHERE funded.tx_hash = transaction.tx_hash), 0) AS rent
		  FROM chain_transactions AS transaction
		  JOIN withdrawals AS withdrawal ON withdrawal.chain_transaction_id = transaction.id
		  JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		 WHERE transaction.id = ?
	`, transactionID).Scan(&orphaned).Error; err != nil {
		t.Fatalf("read the orphaned transaction's identity: %v", err)
	}
	if orphaned.TxHash == "" || orphaned.Sender == "" || orphaned.RawFee == 0 {
		t.Fatalf("the orphaned transaction has no identity to re-mine: %+v", orphaned)
	}
	return orphaned
}

func assertReverted(t *testing.T, db *gorm.DB, transactionID uuid.UUID) {
	t.Helper()
	var state string
	if err := db.Raw(`SELECT state FROM chain_transactions WHERE id = ?`,
		transactionID).Row().Scan(&state); err != nil {
		t.Fatalf("read the transaction state: %v", err)
	}
	if state != "reverted" {
		t.Fatalf("transaction state before the reappearance = %q, want reverted", state)
	}
}

func assertReconfirmed(t *testing.T, db *gorm.DB, transactionID uuid.UUID) {
	t.Helper()
	var row struct {
		State     string `gorm:"column:state"`
		Current   int64  `gorm:"column:current_confirmation_count"`
		Required  int64  `gorm:"column:required_confirmation_count"`
		Position  int64  `gorm:"column:inclusion_position"`
		Cursor    int64  `gorm:"column:cursor"`
		Rows      int64  `gorm:"column:rows"`
		EventPos  int64  `gorm:"column:event_pos"`
		Canonical int64  `gorm:"column:canonical_events"`
	}
	if err := db.Raw(`
		SELECT transaction.state,
		       coalesce(transaction.current_confirmation_count, -1)
		           AS current_confirmation_count,
		       coalesce(transaction.required_confirmation_count, -1)
		           AS required_confirmation_count,
		       coalesce(transaction.inclusion_position, -1) AS inclusion_position,
		       coalesce((SELECT next_position FROM chain_sync_checkpoints
		                  WHERE blockchain_id = transaction.blockchain_id
		                  ORDER BY updated_at DESC LIMIT 1), 0) AS cursor,
		       (SELECT count(*) FROM chain_transactions other
		         WHERE other.blockchain_id = transaction.blockchain_id
		           AND other.tx_hash = transaction.tx_hash) AS rows,
		       coalesce((SELECT max(event.block_position) FROM chain_events event
		         WHERE event.chain_transaction_id = transaction.id), -1) AS event_pos,
		       (SELECT count(*) FROM chain_events event
		         WHERE event.chain_transaction_id = transaction.id
		           AND event.block_position = transaction.inclusion_position
		           AND event.status = 'canonical') AS canonical_events
		  FROM chain_transactions transaction WHERE transaction.id = ?
	`, transactionID).Scan(&row).Error; err != nil {
		t.Fatalf("read the reappeared transaction: %v", err)
	}
	if row.State != "confirmed" {
		t.Fatalf("the re-mined transaction is %q, not confirmed: %+v; the "+
			"resolution only runs on the transition INTO confirmed", row.State, row)
	}
	if row.Rows != 1 {
		t.Fatalf("the reappearance produced %d transaction rows for one hash: %+v",
			row.Rows, row)
	}
	// At the new inclusion: the old orphaned event can survive beside the new one.
	if row.Canonical < 1 {
		t.Fatalf("the reappeared transaction has no canonical event at its own "+
			"inclusion: %+v", row)
	}
}

func drainLiveAndConfirm(t *testing.T, scheduled []tasks.Task, family string, rounds int) {
	t.Helper()
	for round := 0; round < rounds; round++ {
		runLiveTask(t, scheduled, "canonical-"+family+"-live")
		runLiveTask(t, scheduled, "canonical-"+family+"-confirmation")
	}
}

// The payout itself, so the decoder records its transfer beside the fee, like the original.
func (n *solanaForkNode) reappear(t *testing.T, orphaned orphanedTransaction, depth uint64) {
	t.Helper()
	payer, err := solanago.PublicKeyFromBase58(orphaned.Sender)
	if err != nil {
		t.Fatalf("decode the Solana fee payer %q: %v", orphaned.Sender, err)
	}
	destination, err := solanago.PublicKeyFromBase58(orphaned.Destination)
	if err != nil {
		t.Fatalf("decode the Solana destination %q: %v", orphaned.Destination, err)
	}
	amount := uint64(orphaned.Amount)
	instruction := solanago.Instruction(system.NewTransferInstruction(amount, payer, destination).Build())
	var mint, source, target solanago.PublicKey
	if orphaned.Mint != "" {
		mint = solanago.MustPublicKeyFromBase58(orphaned.Mint)
		source, _, _ = solanago.FindAssociatedTokenAddress(payer, mint)
		target, _, _ = solanago.FindAssociatedTokenAddress(destination, mint)
		// TransferChecked: the decoder reads balances, so only the accounts it names matter.
		instruction = solanago.NewInstruction(solanago.TokenProgramID, solanago.AccountMetaSlice{
			solanago.Meta(source).WRITE(), solanago.Meta(mint), solanago.Meta(target).WRITE(),
			solanago.Meta(payer).SIGNER(),
		}, []byte{12})
	}
	transaction, err := solanago.NewTransaction([]solanago.Instruction{instruction},
		solanaHash(t, "0x"+strings.Repeat("11", 32)), solanago.TransactionPayer(payer))
	if err != nil {
		t.Fatalf("build the re-mined Solana transaction: %v", err)
	}
	transaction.Signatures = []solanago.Signature{solanaSignature(t, orphaned.TxHash)}
	keys := transaction.Message.AccountKeys
	index := func(key solanago.PublicKey) uint16 {
		for position, candidate := range keys {
			if candidate.Equals(key) {
				return uint16(position)
			}
		}
		t.Fatalf("account %s is not in the re-mined transaction", key)
		return 0
	}

	const payerStart, holderStart, accountRent = 10_000_000_000, 1_000_000_000, 2_039_280
	fee := uint64(orphaned.RawFee)
	balances := make([]uint64, len(keys))
	post := make([]uint64, len(balances))
	for position := range balances {
		balances[position], post[position] = 1, 1
	}
	balances[0], post[0] = payerStart, payerStart-fee
	meta := &solanarpc.TransactionMeta{Fee: fee}
	if orphaned.Mint == "" {
		post[0] -= amount
		balances[index(destination)], post[index(destination)] = holderStart, holderStart+amount
	} else {
		rent := uint64(orphaned.Rent)
		post[0] -= rent
		balances[index(target)], post[index(target)] = accountRent-rent, accountRent
		tokens := func(account solanago.PublicKey, owner solanago.PublicKey, held uint64) solanarpc.TokenBalance {
			return solanarpc.TokenBalance{AccountIndex: index(account), Owner: &owner, Mint: mint,
				UiTokenAmount: &solanarpc.UiTokenAmount{
					Amount: strconv.FormatUint(held, 10), Decimals: orphaned.Decimals,
				}}
		}
		meta.PreTokenBalances = []solanarpc.TokenBalance{tokens(source, payer, holderStart)}
		if rent == 0 {
			meta.PreTokenBalances = append(meta.PreTokenBalances, tokens(target, destination, 0))
		}
		meta.PostTokenBalances = []solanarpc.TokenBalance{
			tokens(source, payer, holderStart-amount), tokens(target, destination, amount),
		}
	}
	meta.PreBalances, meta.PostBalances = balances, post

	// The node's json accounts rendering: the signatures and every key in balance order.
	rendered := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		rendered = append(rendered, map[string]any{"pubkey": key.String(), "source": "transaction"})
	}
	encoded, err := json.Marshal(map[string]any{"signatures": transaction.Signatures, "accountKeys": rendered})
	if err != nil {
		t.Fatalf("render the re-mined Solana transaction: %v", err)
	}
	var raw solanarpc.DataBytesOrJSON
	if err := raw.UnmarshalJSON(encoded); err != nil {
		t.Fatalf("wrap the re-mined Solana transaction: %v", err)
	}
	n.reappearAt = n.head + 1
	n.reappearance = &solanarpc.TransactionWithMeta{Transaction: &raw, Meta: meta}
	n.head = n.reappearAt + depth
}

func solanaSignature(t *testing.T, hash string) solanago.Signature {
	t.Helper()
	signature, err := solanago.SignatureFromBase58(hash)
	if err != nil {
		t.Fatalf("Solana tx hash %q is not a base58 signature: %v", hash, err)
	}
	return signature
}
