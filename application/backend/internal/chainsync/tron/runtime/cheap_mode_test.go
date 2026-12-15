package runtime_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/jsonrpc"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Six consecutive Nile blocks as the node answered them on 2026-12-08: GetBlockByNum2 and GetTransactionInfoByBlockNum
// per block, and eth_getLogs for every Transfer over the range (GetTransactionInfoById answered each info alike).
const (
	recordedFirst = 73378118
	recordedLast  = 73378123
	nileUSDT      = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
	// A token moved only inside another contract's call in 73378123: a log is all that shows it.
	nileRoutedToken = "TKAu4PyD2fiH5m1ux8C19Dgy33N9fjvUDT"
)

// Addresses party to the recorded blocks: TRX and USDT in by a transfer and a direct call, a token in by a routed
// call, a sender of USDT, and an address paid by free bandwidth.
var recordedWatched = []string{
	"TP8eRSnMmaEC4UrF48wsthZjBL2RtAMni3",
	"TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw",
	"TLfcPdr8B1MckjNQFztGCpVQfx3RZ1PCze",
	"TJkGtT1v3HygUxnvVGbdJQy6QBN7XXXXXX",
}

type recordedNode struct {
	mu     sync.Mutex
	head   int64
	blocks map[int64]*api.BlockExtention
	infos  map[int64][]*core.TransactionInfo
	byID   map[string]*core.TransactionInfo
	logs   []jsonrpc.Log
	calls  map[string]int
	// Logs past this block are left out of eth_getLogs, as a JSON-RPC node behind the gRPC one answers.
	logsUpTo int64
	// What eth_blockNumber answers: logsUpTo for one node, another number for a pool that mixes nodes.
	logsHead int64
	// From this block up, the JSON-RPC node holds another fork's blocks; zero holds the gRPC node's.
	logsFork int64
}

func loadRecordedNode(t *testing.T) *recordedNode {
	t.Helper()
	dir := filepath.Join("testdata", "nile-73378118")
	node := &recordedNode{head: recordedLast, blocks: map[int64]*api.BlockExtention{},
		infos: map[int64][]*core.TransactionInfo{}, byID: map[string]*core.TransactionInfo{}, calls: map[string]int{},
		logsUpTo: recordedLast, logsHead: recordedLast}
	for number := int64(recordedFirst); number <= recordedLast; number++ {
		var block api.BlockExtention
		var infos api.TransactionInfoList
		for name, message := range map[string]proto.Message{
			fmt.Sprintf("block-%d.pb", number): &block, fmt.Sprintf("infos-%d.pb", number): &infos,
		} {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if err := proto.Unmarshal(raw, message); err != nil {
				t.Fatal(err)
			}
		}
		node.blocks[number] = &block
		node.infos[number] = infos.TransactionInfo
		for _, info := range infos.TransactionInfo {
			node.byID[hex.EncodeToString(info.Id)] = info
		}
	}
	// The anchor below the range: only its id, which block 73378118 names as its parent, is ever read.
	node.blocks[recordedFirst-1] = &api.BlockExtention{
		Blockid: node.blocks[recordedFirst].BlockHeader.RawData.ParentHash,
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{
			Number: recordedFirst - 1, ParentHash: hash(0x7f), Timestamp: time.Now().UTC().Add(-time.Hour).UnixMilli(),
		}},
	}
	raw, err := os.ReadFile(filepath.Join(dir, "getlogs-transfers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var answer struct{ Result []jsonrpc.Log }
	if err := json.Unmarshal(raw, &answer); err != nil || len(answer.Result) != 7 {
		t.Fatalf("recorded logs = %d, %v", len(answer.Result), err)
	}
	node.logs = answer.Result
	return node
}

func (n *recordedNode) count(method string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls[method]++
}

func (n *recordedNode) GetNowBlock(context.Context) (*api.BlockExtention, error) {
	n.count("GetNowBlock2")
	return n.blocks[n.head], nil
}

func (n *recordedNode) GetBlockByNum(_ context.Context, number int64) (*api.BlockExtention, error) {
	n.count("GetBlockByNum2")
	if block, ok := n.blocks[number]; ok {
		return block, nil
	}
	return nil, fmt.Errorf("no block %d", number)
}

func (n *recordedNode) GetTransactionInfoByBlockNum(_ context.Context, number int64) ([]*core.TransactionInfo, error) {
	n.count("GetTransactionInfoByBlockNum")
	return n.infos[number], nil
}

func (n *recordedNode) GetBlockRange(_ context.Context, from, to int64) ([]*api.BlockExtention, error) {
	n.count("GetBlockByLimitNext2")
	var blocks []*api.BlockExtention
	for number := from; number < to && number <= n.head; number++ {
		blocks = append(blocks, n.blocks[number])
	}
	return blocks, nil
}

func (n *recordedNode) GetTransactionInfoByID(_ context.Context, id []byte) (*core.TransactionInfo, error) {
	n.count("GetTransactionInfoById")
	if info, ok := n.byID[hex.EncodeToString(id)]; ok {
		return info, nil
	}
	return &core.TransactionInfo{}, nil
}

// Under the lock: a prefetch may still be reading when a test moves the logs node.
func (n *recordedNode) setLogs(upTo, head int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.logsUpTo, n.logsHead = upTo, head
}

func (n *recordedNode) Head(context.Context) (uint64, error) {
	n.count("eth_blockNumber")
	n.mu.Lock()
	defer n.mu.Unlock()
	return uint64(n.logsHead), nil
}

func (n *recordedNode) BlockHash(_ context.Context, number uint64) (string, error) {
	n.count("eth_getBlockByNumber")
	n.mu.Lock()
	defer n.mu.Unlock()
	block, ok := n.blocks[int64(number)]
	if !ok || int64(number) > n.logsHead {
		return "", fmt.Errorf("no block %d", number)
	}
	if n.logsFork > 0 && int64(number) >= n.logsFork {
		return "0x" + strings.Repeat("e", 64), nil
	}
	return "0x" + hex.EncodeToString(block.Blockid), nil
}

// As java-tron filters: by emitter and first topic, cut at its head.
func (n *recordedNode) Logs(_ context.Context, from, to uint64, contracts []string, topic string) ([]jsonrpc.Log, error) {
	n.count("eth_getLogs")
	n.mu.Lock()
	upTo := n.logsUpTo
	n.mu.Unlock()
	var answer []jsonrpc.Log
	for _, log := range n.logs {
		number, err := log.Number()
		if err != nil {
			return nil, err
		}
		if number >= from && number <= to && int64(number) <= upTo && slices.Contains(contracts, log.Address) &&
			len(log.Topics) > 0 && log.Topics[0] == topic {
			answer = append(answer, log)
		}
	}
	return answer, nil
}

type recordedNetwork struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	scanner      *scan.Scanner[tron.Observation]
}

var (
	recordedBlockchain = uuid.MustParse("6a6f3a42-6b4a-4c1e-9a1b-0c8e5a1d2f31")
	recordedNative     = uuid.MustParse("6a6f3a42-6b4a-4c1e-9a1b-0c8e5a1d2f32")
	recordedUSDT       = uuid.MustParse("6a6f3a42-6b4a-4c1e-9a1b-0c8e5a1d2f33")
	recordedRouted     = uuid.MustParse("6a6f3a42-6b4a-4c1e-9a1b-0c8e5a1d2f34")
)

// One network seeded alike in its own database, read through the source cheap names (nil: in full).
func newRecordedNetwork(t *testing.T, node *recordedNode, cheap *tron.CheapReads) recordedNetwork {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	coinID, chainID, policyID := uuid.New(), uuid.New(), uuid.New()
	six, required := 6, int64(1)
	asset := func(id uuid.UUID, key string, standard models.AssetStandard, identity string) []any {
		return []any{&models.CanonicalAsset{
			ID: id, CoinID: coinID, BlockchainID: recordedBlockchain, AssetKey: key, Standard: standard,
			AmountModel: ledger.AmountModelAtomicInteger, Decimals: &six, Identity: datatypes.JSON(identity),
			RegisteredRevision: 1, State: models.ChainAssetStateActive, VerifiedPosition: new(int64),
			Verification: datatypes.JSON("{}"),
		}}
	}
	entry := func(id uuid.UUID, key string, standard models.AssetStandard, identity string) string {
		return `{"asset_id":"` + id.String() + `","asset_key":"` + key + `","standard":"` + string(standard) +
			`","amount_model":"atomic_integer","decimals":6,"identity":` + identity + `}`
	}
	usdtIdentity, routedIdentity := `{"contract_address":"`+nileUSDT+`"}`, `{"contract_address":"`+nileRoutedToken+`"}`
	rows := []any{
		&models.Coin{ID: coinID, Code: "trx-" + coinID.String(), Name: "Tronix", Symbol: "TRX"},
		&models.Chain{ID: chainID, Code: "tron-" + chainID.String(), Name: "Tron", Symbol: "TRX", NativeCoinID: &coinID,
			IsActive: true},
		&models.Blockchain{ID: recordedBlockchain, ChainID: chainID, Name: "Tron cheap mode test", Symbol: "TRX",
			Network: models.BlockchainNetwork(models.TronTestnetNile)},
		&models.AssetAllowlistRevision{
			BlockchainID: recordedBlockchain, Revision: 1, Manifest: datatypes.JSON("[" + strings.Join([]string{
				entry(recordedNative, "native", models.AssetStandardNative, `{"kind":"native"}`),
				entry(recordedUSDT, "tron:trc20:"+nileUSDT, models.AssetStandardTronTRC20, usdtIdentity),
				entry(recordedRouted, "tron:trc20:"+nileRoutedToken, models.AssetStandardTronTRC20, routedIdentity),
			}, ",") + "]"),
			ContentHash: "sha256:" + recordedBlockchain.String(), CreatedBy: "tron-cheap-mode-test",
			ActivatedAt: now, CreatedAt: now.Add(-time.Second),
		},
		&models.ConfirmationPolicy{ID: policyID, BlockchainID: recordedBlockchain, Version: 1,
			RequiredConfirmationCount: &required, CreatedBy: "tron-cheap-mode-test", ChangeReason: "test policy",
			CreatedAt: now.Add(-time.Second), ActivatedAt: now},
		&models.ConfirmationPolicyHead{BlockchainID: recordedBlockchain, PolicyID: policyID, PolicyVersion: 1,
			CreatedAt: now.Add(-time.Second)},
	}
	rows = append(rows, asset(recordedNative, "native", models.AssetStandardNative, `{"kind":"native"}`)...)
	rows = append(rows, asset(recordedUSDT, "tron:trc20:"+nileUSDT, models.AssetStandardTronTRC20, usdtIdentity)...)
	rows = append(rows, asset(recordedRouted, "tron:trc20:"+nileRoutedToken, models.AssetStandardTronTRC20,
		routedIdentity)...)
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, metaID, recordedBlockchain)
	for index, address := range recordedWatched {
		testutil.MustExec(t, db, `INSERT INTO wallets (id, address, derivation_index, derivation_path, meta_id, created_at,
			updated_at) VALUES (?, ?, ?, ?, ?, now(), now())`, uuid.New(), address, index+1,
			fmt.Sprintf("m/test/%d", index+1), metaID)
	}

	if cheap != nil {
		cheap.Watched = tronruntime.Watched(db, recordedBlockchain)
	}
	source, err := tron.NewRPCSource(node, tron.RPCSourceConfig{Cheap: cheap})
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := tron.NewDecoder(tron.Asset{ChainAssetID: recordedNative, Decimals: 6}, map[string]tron.Asset{
		nileUSDT: {ChainAssetID: recordedUSDT, Decimals: 6}, nileRoutedToken: {ChainAssetID: recordedRouted, Decimals: 6},
	})
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(recordedBlockchain, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[tron.Observation](db, scan.Envelopes[tron.Observation](source), decoder, writer,
		scan.Config{Stream: tron.Stream, BlockchainID: recordedBlockchain, AllowlistRevision: 1,
			Owner: "tron-cheap-mode-test", Provider: "tron-grpc", LeaseDuration: time.Minute,
			MaxReorgDepth: recordedLast - recordedFirst + 1, PrefetchDepth: 4})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision: %v", err)
	}
	return recordedNetwork{db: db, blockchainID: recordedBlockchain, scanner: scanner}
}

func cheapReads(node *recordedNode) *tron.CheapReads {
	return &tron.CheapReads{Cheap: func() bool { return true }, Ranges: node, Logs: node,
		LogsSetting: "TRON_NODE_HTTP_URL"}
}

// Runs the scanner until it has committed through block last.
func (n recordedNetwork) scanThrough(t *testing.T, last int64) {
	t.Helper()
	for range 4 * (recordedLast - recordedFirst + 2) {
		result, err := n.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		if result.NextPosition > last {
			return
		}
	}
	t.Fatalf("the scanner did not reach block %d", last)
}

// Every row the scanner wrote, without ids or times: what a credit, fee and event are made of.
func (n recordedNetwork) rows(t *testing.T) []string {
	t.Helper()
	var rows []struct {
		Line string `gorm:"column:line"`
	}
	if err := n.db.Raw(`
		SELECT concat_ws(' | ', t.tx_hash, t.inclusion_position, t.inclusion_block_hash, t.sender_address,
		       t.recipient_address, t.raw_fee, t.fee::text, t.succeeded, e.event_key, e.event_kind, e.metadata::text,
		       f.effect_key, f.effect_index, f.address, f.raw_amount, f.amount::text, f.kind, f.chain_asset_id) AS line
		  FROM chain_transactions AS t
		  LEFT JOIN chain_events AS e ON e.chain_transaction_id = t.id
		  LEFT JOIN chain_effects AS f ON f.event_id = e.id
		 WHERE t.blockchain_id = ?
		 ORDER BY 1`, n.blockchainID).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		lines = append(lines, row.Line)
	}
	return lines
}

func TestBothModesWriteTheSameRowsFromOneRecordedRange(t *testing.T) {
	fullNode, cheapNode := loadRecordedNode(t), loadRecordedNode(t)
	full := newRecordedNetwork(t, fullNode, nil)
	cheap := newRecordedNetwork(t, cheapNode, cheapReads(cheapNode))
	full.scanThrough(t, recordedLast)
	cheap.scanThrough(t, recordedLast)

	want, got := full.rows(t), cheap.rows(t)
	if len(want) == 0 || !slices.Equal(want, got) {
		t.Fatalf("cheap mode wrote\n%s\nfull mode wrote\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The routed token reached its holder only inside another contract's call: a log is all that showed it.
	routed := false
	for _, line := range got {
		routed = routed || strings.Contains(line, "TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw") &&
			strings.Contains(line, recordedRouted.String())
	}
	if !routed {
		t.Fatal("no row credits the token a routed call paid TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw")
	}
	if cheapNode.calls["GetTransactionInfoByBlockNum"] != 0 || cheapNode.calls["GetBlockByLimitNext2"] != 1 ||
		cheapNode.calls["eth_blockNumber"] != 1 || cheapNode.calls["eth_getLogs"] != 1 {
		t.Fatalf("cheap mode asked %v: want one range of blocks, one logs head, one of logs and no block's infos",
			cheapNode.calls)
	}
	// Only the transactions a watched address is party to, out of the range's 26: those the rows hold.
	kept := map[string]bool{}
	for _, line := range got {
		kept[strings.SplitN(line, " | ", 2)[0]] = true
	}
	if read := cheapNode.calls["GetTransactionInfoById"]; read != len(kept) || read != 21 {
		t.Fatalf("cheap mode read %d infos by id, want the %d transactions it kept", read, len(kept))
	}
}

// A switch in either direction mid-range posts each transaction once: the rows match a single full read's.
func TestASwitchInEitherDirectionPostsEachTransactionOnce(t *testing.T) {
	for _, first := range []bool{false, true} {
		t.Run("cheap first "+strconv.FormatBool(first), func(t *testing.T) {
			referenceNode, node := loadRecordedNode(t), loadRecordedNode(t)
			reference := newRecordedNetwork(t, referenceNode, nil)
			reference.scanThrough(t, recordedLast)

			mode := first
			reads := cheapReads(node)
			reads.Cheap = func() bool { return mode }
			switched := newRecordedNetwork(t, node, reads)
			switched.scanThrough(t, recordedFirst+2)
			mode = !mode
			switched.scanThrough(t, recordedLast)
			if want, got := reference.rows(t), switched.rows(t); !slices.Equal(want, got) {
				t.Fatalf("after the switch\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestALogOfAnotherForkIsNeverMatchedToTheBlockRead(t *testing.T) {
	// 73378123's USDT log, as a node on another fork names it: another hash for the block, or a transaction the block
	// read does not list.
	for name, fork := range map[string]func(*jsonrpc.Log){
		"another block hash":  func(log *jsonrpc.Log) { log.BlockHash = "0x00000000045fa94b" + strings.Repeat("e", 48) },
		"another transaction": func(log *jsonrpc.Log) { log.TransactionHash = "0x" + strings.Repeat("d", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			node := loadRecordedNode(t)
			for index, log := range node.logs {
				if strings.HasSuffix(log.BlockNumber, "94b") && log.Address == "0xeca9bc828a3005b9a3b909f2cc5c2a54794de05f" {
					fork(&node.logs[index])
				}
			}
			network := newRecordedNetwork(t, node, cheapReads(node))
			_, err := network.scanner.RunOnce(context.Background())
			var failure *scan.ReadFailure
			if !errors.As(err, &failure) || failure.Reason != tron.NodeLogsUnmatched {
				t.Fatalf("a log of another fork read as %v, want %s", err, tron.NodeLogsUnmatched)
			}
			if rows := network.rows(t); len(rows) != 0 {
				t.Fatalf("a refused range wrote %d rows", len(rows))
			}
		})
	}
}

// A pool behind one URL may answer the head from one node and the logs from another that lags: a direct USDT call
// past the answer's last block shows the cut.
func TestALogsAnswerThatStopsShortWaitsForTheRestOfTheRange(t *testing.T) {
	node := loadRecordedNode(t)
	node.logsUpTo = recordedLast - 1
	network := newRecordedNetwork(t, node, cheapReads(node))
	_, err := network.scanner.RunOnce(context.Background())
	var failure *scan.ReadFailure
	if !errors.As(err, &failure) || failure.Reason != tron.NodeLogsBehind {
		t.Fatalf("a logs answer cut before 73378123 read as %v, want %s", err, tron.NodeLogsBehind)
	}
	node.setLogs(recordedLast, recordedLast)
	network.scanThrough(t, recordedLast)
	if rows := network.rows(t); !slices.ContainsFunc(rows, func(line string) bool {
		return strings.HasPrefix(line, "ff778345e8bd") && strings.Contains(line, "TP8eRSnMmaEC4UrF48wsthZjBL2RtAMni3")
	}) {
		t.Fatal("the USDT the cut answer left out was not credited once the logs caught up")
	}
}

// A logs node a block behind the gRPC one: the token a routed call moved in 73378123 shows only in a log, so that block
// waits for the logs node to hold it, and is then credited.
func TestARoutedTransferPastTheLogsNodesHeadIsCreditedOnceItHoldsTheBlock(t *testing.T) {
	node := loadRecordedNode(t)
	node.setLogs(recordedLast-1, recordedLast-1)
	reads := cheapReads(node)
	network := newRecordedNetwork(t, node, reads)
	// USDT's direct call in 73378123 would show the cut by itself: only the routed token is listed.
	listed := reads.Watched
	reads.Watched = func(ctx context.Context) (tron.Watched, error) {
		watched, err := listed(ctx)
		watched.Contracts = []string{nileRoutedToken}
		return watched, err
	}
	credited := func() bool {
		return slices.ContainsFunc(network.rows(t), func(line string) bool {
			return strings.Contains(line, "TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw") && strings.Contains(line, recordedRouted.String())
		})
	}
	network.scanThrough(t, recordedLast-1)
	_, err := network.scanner.RunOnce(context.Background())
	var failure *scan.ReadFailure
	if !errors.As(err, &failure) || failure.Reason != tron.NodeLogsBehind || credited() {
		t.Fatalf("block %d past the logs node's head read as %v (credited %t), want %s", recordedLast, err, credited(),
			tron.NodeLogsBehind)
	}
	node.setLogs(recordedLast, recordedLast)
	network.scanThrough(t, recordedLast)
	if !credited() {
		t.Fatal("the token the routed call paid TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw was not credited")
	}
}

// A JSON-RPC node at the range's height that holds another fork's 73378123 answers no log of the routed transfer in
// ours: the range waits, named, until that node holds our block, and the transfer is then credited.
func TestARoutedTransferInABlockTheLogsNodeHoldsOnAnotherForkWaitsForOurs(t *testing.T) {
	node := loadRecordedNode(t)
	node.setLogs(recordedLast-1, recordedLast)
	node.logsFork = recordedLast
	reads := cheapReads(node)
	network := newRecordedNetwork(t, node, reads)
	listed := reads.Watched
	reads.Watched = func(ctx context.Context) (tron.Watched, error) {
		watched, err := listed(ctx)
		watched.Contracts = []string{nileRoutedToken}
		return watched, err
	}
	credited := func() bool {
		return slices.ContainsFunc(network.rows(t), func(line string) bool {
			return strings.Contains(line, "TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw") && strings.Contains(line, recordedRouted.String())
		})
	}
	_, err := network.scanner.RunOnce(context.Background())
	var failure *scan.ReadFailure
	if !errors.As(err, &failure) || failure.Reason != tron.NodeLogsUnmatched || len(network.rows(t)) != 0 {
		t.Fatalf("a range whose last block the logs node holds on another fork read as %v, want %s and no row", err,
			tron.NodeLogsUnmatched)
	}
	node.mu.Lock()
	node.logsFork, node.logsUpTo = 0, recordedLast
	node.mu.Unlock()
	network.scanThrough(t, recordedLast)
	if !credited() {
		t.Fatal("the token the routed call paid TUhjgGqTDCmdnKcWKRoVDRNPf7fMQym4Dw was not credited")
	}
}

func TestCheapReadsWithoutAJSONRPCAddressWaitNamingTheSetting(t *testing.T) {
	node := loadRecordedNode(t)
	reads := cheapReads(node)
	reads.Logs = nil
	network := newRecordedNetwork(t, node, reads)
	_, err := network.scanner.RunOnce(context.Background())
	var failure *scan.ReadFailure
	if !errors.As(err, &failure) || failure.Reason != tron.NodeLogsUnconfigured ||
		!strings.Contains(err.Error(), "TRON_NODE_HTTP_URL") {
		t.Fatalf("cheap reads with no JSON-RPC address = %v", err)
	}
}
