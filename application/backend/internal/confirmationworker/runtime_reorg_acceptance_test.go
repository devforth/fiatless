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

	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	chainxrpl "fiatless/internal/chainsync/xrpl"
	xrplruntime "fiatless/internal/chainsync/xrpl/runtime"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/tasks"
	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	tronaddress "fiatless/pkg/blockchains/tron/address"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/system"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/anypb"
	"gorm.io/gorm"
)

// ── what this file is ──────────────────────────────────────────────────────
//
// The reorg tests next door compose a scan.Scanner by hand: a test stream, a
// test decoder, allowlist revision 1, a provider called "rewind-test". They
// prove the projection survives a real rewind transaction, which is what
// mattered when the projection was broken.
//
// They do not prove the runtime a deployment actually starts is wired to do it.
// Between a hand-composed scanner and the one Provision builds sit four things
// that can each silently break a rewind and nothing else:
//
//	the stream       — the rewind reads and writes a cursor keyed by stream
//	                   name. A runtime scanning live:tron:canonical:v1 while a
//	                   test proves live:rewind:test:v1 proves a different cursor.
//	the source       — the family's own node adapter decides how a block hash is
//	                   SPELLED. Fork detection is a string comparison against the
//	                   hash the writer stored; an adapter that spells it
//	                   differently either never detects a fork or detects one on
//	                   every block.
//	the decoder      — pinned to the activated allowlist revision, not to 1.
//	the ReorgProjector — the runtime passes its own confirmation processor. A
//	                   runtime that passed nil would rewind blocks and silently
//	                   leave every settled withdrawal in them paid and unreversed.
//
// So each test below seeds a settled withdrawal through that family's real
// outbound lane, composes the family runtime through New + Provision, forks the
// node under it, and runs the runtime's OWN live task. Only the node RPC is a
// fixture; everything from Provision down is the deployment's.

// tronReorgConfig matches the confirmation count the lane already provisioned.
// Seeding is idempotent but not permissive: a runtime that disagreed with the
// persisted policy would be refused, and that refusal is the wrong failure for
// this test to be exercising.
// tronRequiredConfirmations is the count the lane provisions, and therefore how
// far above the reappearance the fork must be built before the transaction can
// confirm again.
const tronRequiredConfirmations = 20

func tronReorgConfig(owner string) tronruntime.Config {
	return tronruntime.Config{
		Enabled: true, Owner: owner,
		RequiredConfirmations: tronRequiredConfirmations, MaxReorgDepth: 16,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 5 * time.Minute,
		LiveDrainMaxSteps:        10,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// reorgAttempts distinguishes a withdrawal that landed on its first signature
// from one that landed on a re-signature: different shapes in the database, not
// the same shape twice.
var reorgAttempts = []struct {
	name       string
	resign     bool
	generation int64
}{
	{"first attempt", false, 1},
	{"second attempt", true, 2},
}

// TestTheTronRuntimeItselfProjectsAnOutboundReorg is G2 item 2 for Tron.
func TestTheTronRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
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
			// The state a healthy deployment is in the instant before the chain
			// forks under it: the runtime's own stream, one past the block the
			// withdrawal landed in, recording that block's hash. The lane seeds a
			// cursor far behind it, because the lane's business is the withdrawal
			// and not the scan.
			//
			// Before Provision, not after: Provision re-reads the existing
			// checkpoint's anchor header from the node, so a cursor the node cannot
			// serve fails there instead of rewinding here.
			//
			// This is the FIXTURE, not the subject. Everything the assertions read
			// — the case, the fences, the reversals, the outbox — is written by the
			// runtime's scanner from here on.
			armTheStreamAtTheFork(t, db, inclusion, "live:tron:canonical:v1")

			// Provisioned against the chain as it stood: Provision re-reads the
			// checkpoint's anchor from the node and REFUSES when the two disagree.
			// So a runtime never boots into a fork — it boots, and the fork
			// arrives underneath it, which is the sequence below.
			if err := bundle.Provision(t.Context()); err != nil {
				t.Fatalf("provision the Tron runtime: %v", err)
			}
			node.fork()

			runLiveTask(t, bundle.Tasks(), "canonical-tron-live")

			confirmationworker.AssertCanonicalOrphan(t, db, orphan.WithdrawalID(),
				attempt.generation, "network_fee,principal", "network_fee,principal")

			// And the other half: the same transaction is mined again on the
			// winning branch. Nothing here writes a block, a posting or a
			// checkpoint — the node serves the transaction and the runtime's own
			// two tasks re-import it, confirm it, and resolve the case.
			assertReverted(t, db, orphan.TransactionID())
			node.reappear(t, orphaned, tronRequiredConfirmations)
			drainLiveAndConfirm(t, bundle.Tasks(), "tron", 4)
			assertReconfirmed(t, db, orphan.TransactionID())

			confirmationworker.AssertCanonicalReappearance(t, db, orphan.WithdrawalID(), 2)
		})
	}
}

// ── shared fixture ─────────────────────────────────────────────────────────

// inclusionCoordinates is where a settled withdrawal's transaction landed.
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

// armTheStreamAtTheFork moves the runtime's own cursor to one past the orphaned
// block and records the ancestor the rewind has to land on.
//
// Without the ancestor row the scanner cannot rewind at all: walking back from a
// block whose parent it has never seen is indistinguishable from being pointed
// at a chain this deployment has no history of, and it halts instead.
func armTheStreamAtTheFork(
	t *testing.T, db *gorm.DB, inclusion inclusionCoordinates, stream string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())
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

// runLiveTask runs the runtime's own ingestion task, by the name it schedules it
// under. A runtime that stopped contributing that task would fail here rather
// than quietly assert nothing.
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

// ── Tron node ──────────────────────────────────────────────────────────────

// tronForkNode is a Tron node that has forked at the height the withdrawal
// landed in: same ancestor, a different block, and empty blocks above it.
type tronForkNode struct {
	genesis  *api.BlockExtention
	ancestor *api.BlockExtention
	// reappearAt is the height on the fork where the orphaned transaction is
	// mined again, and reappearance is what the node serves there.
	reappearAt   uint64
	reappearance *api.TransactionExtention
	reappearInfo *core.TransactionInfo
	// original is the block the withdrawal landed in, by the hash this
	// deployment recorded. The node serves it until fork() is called.
	original  *api.BlockExtention
	forkFrom  uint64
	forked    bool
	head      int64
	blockTime int64
}

// fork replaces the branch from the orphaned height upward. Everything below is
// untouched, so the rewind walks back exactly to the common ancestor.
func (n *tronForkNode) fork() {
	n.forked = true
	n.head = int64(n.forkFrom) + 2
}

// reappear mines the orphaned transaction again, one block up the fork, and
// grows the branch far enough above it for the confirmation policy to be
// satisfied. The transaction is rebuilt from the rows the lane wrote, so the
// decoder produces the SAME event key and the SAME effect key rather than a
// second event that merely looks alike.
func (n *tronForkNode) reappear(t *testing.T, orphaned orphanedTransaction, depth int64) {
	t.Helper()
	owner, err := tronaddress.NewTronAddressFromBase58(orphaned.Sender)
	if err != nil {
		t.Fatalf("decode the Tron sender %q: %v", orphaned.Sender, err)
	}
	// A contract type this runtime does not model, carrying only owner_address.
	// The decoder's default arm attributes its fee and emits nothing else, which
	// is exactly the one fee event the lane recorded — a TransferContract would
	// additionally emit a native transfer root the original never had.
	body := protowire.AppendBytes(
		protowire.AppendTag(nil, 1, protowire.BytesType), owner.Bytes())
	// ABOVE the current head, never at a height the first drain has already
	// committed. The rewind's own drain walks the fork forward as far as the node
	// serves, so re-mining at fork+1 would put the transaction in a block this
	// deployment has already ingested — and the scanner never reads a block twice.
	n.reappearAt = uint64(n.head) + 1
	n.reappearance = &api.TransactionExtention{
		Txid: decodeHash(t, orphaned.TxHash),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type:      core.Transaction_Contract_FreezeBalanceV2Contract,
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

// forkedBlock is a block on the branch this deployment has never seen. Each
// height gets its own id, because one id repeated would fail the scanner's
// parent-linkage check for reasons unrelated to the fork.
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
	}
	return block
}

// forkedID gives each forked height its own id. One id repeated would make the
// branch's blocks indistinguishable and fail the parent-linkage check for
// reasons that have nothing to do with the fork.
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

// ── Solana ─────────────────────────────────────────────────────────────────

// solanaRequiredConfirmations is the count the lane provisions.
const solanaRequiredConfirmations = 1

func solanaReorgConfig(owner string) solanaruntime.Config {
	return solanaruntime.Config{
		Enabled: true, Owner: owner,
		RequiredConfirmations: solanaRequiredConfirmations, MaxReorgDepth: 16,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 5 * time.Minute,
		LiveDrainMaxSteps:        10,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// TestTheSolanaRuntimeItselfProjectsAnOutboundReorg is G2 item 2 for Solana, on
// all three settled shapes: native, an SPL payment to a destination that already
// held the mint, and one that had to open the destination's token account and so
// carries a third settlement root for its rent.
func TestTheSolanaRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
	for _, lane := range []struct {
		name            string
		spl             bool
		rent            int64
		fencePurposes   string
		settlementRoles string
		// compensations is how many settlement roots the landing generation had,
		// and therefore how many reversal/re-debit pairs the resolution owes. The
		// rent-bearing shape has three, which is the count a literal 2 got wrong.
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

// solanaForkNode is a Solana cluster that has forked at the slot the withdrawal
// landed in. Only produced slots are listed by GetBlocks, which is how a node
// distinguishes a real block from a slot whose leader missed its turn.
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

func (n *solanaForkNode) GetSlot(context.Context, solanarpc.CommitmentType) (uint64, error) {
	return n.head, nil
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

func (n *solanaForkNode) GetBlockWithOpts(
	_ context.Context, slot uint64, _ *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	block := n.blockAt(slot)
	if block == nil {
		return nil, solanarpc.ErrNotConfirmed
	}
	return block, nil
}

// solanaHash reads the 32 bytes back out of the 0x-hex spelling the canonical
// source writes. Solana's own JSON is base58, but the scanner compares the
// stored spelling, so a fixture that fed base58 back in would compare two
// different renderings of the same block and see a fork that is not there.
func solanaHash(t *testing.T, hash string) solanago.Hash {
	if t != nil {
		t.Helper()
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(hash, "0x"))
	if err != nil || len(raw) != 32 {
		if t == nil {
			panic("solana hash " + hash + " is not 32 hex bytes")
		}
		t.Fatalf("block hash %q is not 32 hex bytes: %v", hash, err)
	}
	var value solanago.Hash
	copy(value[:], raw)
	return value
}

// ── XRPL ───────────────────────────────────────────────────────────────────

func xrplReorgConfig(owner string) xrplruntime.Config {
	return xrplruntime.Config{
		Enabled: true, Owner: owner,
		ScannerPollInterval: 4 * time.Second, ScannerDrainTimeout: 10 * time.Second,
		ScannerLeaseDuration: time.Minute, ScannerStaleAfter: 2 * time.Minute,
		LiveDrainMaxSteps:        10,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: 10 * time.Second,
		ConfirmationDrainMaxTransactions: 50,
		WatchdogPollInterval:             30 * time.Second, WatchdogTimeout: 30 * time.Second,
	}
}

// TestTheXRPLRuntimeItselfProjectsAnOutboundReorg is G2 item 2 for XRPL, and it
// exercises the one divergence this runtime repairs rather than reports.
//
// XRPL pins MaxReorgDepth to 1 on purpose: a validated ledger cannot be
// replaced, so reaching the reorg path at all means the assumption the runtime
// rests on is false. Anything deeper than one ledger halts the lane and closes
// the withdrawal spend gate. Exactly one is the documented residual — repaired
// by a rewind — and a repair that reverses postings is only safe if it reverses
// them completely. That is what is asserted here.
func TestTheXRPLRuntimeItselfProjectsAnOutboundReorg(t *testing.T) {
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

// xrplForkNode is a rippled endpoint whose validated ledger at the withdrawal's
// sequence is replaced by another. It serves `ledger` and `server_info` over
// real HTTP because the XRPL Source owns its own JSON-RPC client: there is no
// node interface to stub.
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

// forkedHash gives the replacing ledger a hash this deployment has never seen.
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

// reappear re-validates the orphaned transaction in a ledger above the current
// head. XRPL settles on validation, so one ledger above is already final.
func (n *xrplForkNode) reappear(t *testing.T, orphaned orphanedTransaction) {
	t.Helper()
	n.mutex.Lock()
	defer n.mutex.Unlock()
	n.reappearAt = n.head + 1
	// An AccountSet, deliberately NOT a Payment. The canonical writer refuses a
	// re-import whose transaction ENVELOPE differs from the stored one — sender,
	// recipient, fee, raw fee and success are hashed together — and the lane
	// recorded no recipient. A Payment would carry a Destination, and the writer
	// would reject the whole ledger with transaction_envelope_mismatch rather
	// than resurrect the withdrawal.
	n.reappearance = fmt.Sprintf(`{
		"Account": %[1]q,
		"Fee": %[2]q,
		"TransactionType": "AccountSet",
		"hash": %[3]q,
		"metaData": {
			"TransactionIndex": 0,
			"TransactionResult": "tesSUCCESS",
			"AffectedNodes": [
				{"ModifiedNode": {
					"LedgerEntryType": "AccountRoot",
					"FinalFields": {"Account": %[1]q, "Balance": %[4]q},
					"PreviousFields": {"Balance": "100000000"}
				}}
			]
		}
	}`, orphaned.Sender, strconv.FormatInt(orphaned.RawFee, 10),
		rippledHash(orphaned.TxHash),
		strconv.FormatInt(100_000_000-orphaned.RawFee, 10))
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
	_ = json.NewEncoder(writer).Encode(map[string]any{"result": map[string]any{
		"validated": true, "ledger_hash": hash, "ledger_index": position,
		"ledger": map[string]any{
			"ledger_hash":  hash,
			"ledger_index": strconv.FormatUint(position, 10),
			"parent_hash":  parent,
			"close_time":   time.Now().Add(-time.Minute).Unix() - rippleEpochOffset,
			"closed":       true,
			"transactions": n.transactionsAt(position),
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

// rippledHash spells a stored hash the way a node does: UPPERCASE bare hex. The
// fixture must not pre-normalise it, or the decoder's own normalisation — the
// thing that decides whether a fork is even visible — would go unexercised.
func rippledHash(hash string) string {
	return strings.ToUpper(strings.TrimPrefix(hash, "0x"))
}

// orphanedTransaction is the identity a fork has to re-mine for a reappearance
// to be the SAME transaction rather than a lookalike beside it.
type orphanedTransaction struct {
	TxHash string `gorm:"column:tx_hash"`
	Sender string `gorm:"column:sender_address"`
	RawFee int64  `gorm:"column:raw_fee"`
}

func readOrphanedTransaction(
	t *testing.T, db *gorm.DB, transactionID uuid.UUID,
) orphanedTransaction {
	t.Helper()
	var orphaned orphanedTransaction
	if err := db.Raw(`
		SELECT tx_hash, sender_address, raw_fee::bigint AS raw_fee
		  FROM chain_transactions WHERE id = ?
	`, transactionID).Scan(&orphaned).Error; err != nil {
		t.Fatalf("read the orphaned transaction's identity: %v", err)
	}
	if orphaned.TxHash == "" || orphaned.Sender == "" || orphaned.RawFee == 0 {
		t.Fatalf("the orphaned transaction has no identity to re-mine: %+v", orphaned)
	}
	return orphaned
}

// assertReverted refuses to let a reappearance test run forward from a state
// that was never orphaned, which would make it a first-arrival test wearing a
// reappearance's name.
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

// assertReconfirmed names the reappearance's own precondition, so a resolution
// that never ran reports why instead of leaving its counters at zero for an
// unstated reason. The failure message carries the three things that separate
// the ways this can go wrong: the transaction never came back, it came back as
// a SECOND row beside the original, or it came back and has not accrued enough
// confirmations yet.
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
	// The fork's copy has to be recognised as the same transaction. A second row
	// would resolve nothing and leave the withdrawal's accounts frozen forever.
	if row.Rows != 1 {
		t.Fatalf("the reappearance produced %d transaction rows for one hash: %+v",
			row.Rows, row)
	}
	// At least one event at the NEW inclusion. Not "some event of this
	// transaction": on a family whose decoder keys its event differently from
	// the lane fixture the old orphaned event survives beside the new one, and
	// reading either at random would make this assertion a coin toss.
	if row.Canonical < 1 {
		t.Fatalf("the reappeared transaction has no canonical event at its own "+
			"inclusion: %+v", row)
	}
}

// drainLiveAndConfirm runs the runtime's ingestion and confirmation tasks
// alternately until they stop changing anything, which is what the scheduler
// does at its own cadence.
func drainLiveAndConfirm(t *testing.T, scheduled []tasks.Task, family string, rounds int) {
	t.Helper()
	for round := 0; round < rounds; round++ {
		runLiveTask(t, scheduled, "canonical-"+family+"-live")
		runLiveTask(t, scheduled, "canonical-"+family+"-confirmation")
	}
}

// ── re-mining a Solana transaction ─────────────────────────────────────────

// reappear mines the orphaned transaction again above the current head.
//
// It is a self-transfer of zero lamports, so every account's delta is zero once
// the fee is added back into account 0's — which means the decoder emits the fee
// event and nothing else, under the SAME event key and effect key the lane
// recorded. A transaction that actually moved lamports would emit a second
// event the original never had, and the old orphaned one would survive beside
// the new one instead of being carried forward.
func (n *solanaForkNode) reappear(t *testing.T, orphaned orphanedTransaction, depth uint64) {
	t.Helper()
	payer, err := solanago.PublicKeyFromBase58(orphaned.Sender)
	if err != nil {
		t.Fatalf("decode the Solana fee payer %q: %v", orphaned.Sender, err)
	}
	transaction, err := solanago.NewTransaction(
		[]solanago.Instruction{system.NewTransferInstruction(0, payer, payer).Build()},
		solanaHash(t, "0x"+strings.Repeat("11", 32)),
		solanago.TransactionPayer(payer),
	)
	if err != nil {
		t.Fatalf("build the re-mined Solana transaction: %v", err)
	}
	transaction.Signatures = []solanago.Signature{solanaSignature(t, orphaned.TxHash)}
	raw, err := transaction.MarshalBinary()
	if err != nil {
		t.Fatalf("encode the re-mined Solana transaction: %v", err)
	}

	const payerStart = 10_000_000_000
	fee := uint64(orphaned.RawFee)
	balances := make([]uint64, len(transaction.Message.AccountKeys))
	post := make([]uint64, len(balances))
	for index := range balances {
		balances[index], post[index] = 1, 1
	}
	balances[0], post[0] = payerStart, payerStart-fee

	n.reappearAt = n.head + 1
	n.reappearance = &solanarpc.TransactionWithMeta{
		Transaction: solanarpc.DataBytesOrJSONFromBytes(raw),
		Meta: &solanarpc.TransactionMeta{
			Fee: fee, PreBalances: balances, PostBalances: post,
		},
	}
	n.head = n.reappearAt + depth
}

// solanaSignature reads the 64 bytes back out of the 0x-hex spelling the lane
// stored, which is what makes the re-mined transaction the same transaction.
func solanaSignature(t *testing.T, hash string) solanago.Signature {
	t.Helper()
	raw, err := hex.DecodeString(strings.TrimPrefix(hash, "0x"))
	if err != nil || len(raw) != 64 {
		t.Fatalf("Solana tx hash %q is not 64 hex bytes: %v", hash, err)
	}
	var signature solanago.Signature
	copy(signature[:], raw)
	return signature
}
