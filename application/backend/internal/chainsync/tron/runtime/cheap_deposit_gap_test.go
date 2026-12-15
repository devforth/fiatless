package runtime_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/jsonrpc"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/pkg/proto/tron/core"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"gorm.io/gorm"
)

// A stranger calls a contract that pays 5 TRX on to a customer address: the TRX is only in the call's info.
const contractPaid = 5_000_000

type contractPaysNode struct {
	blocks map[int64]*api.BlockExtention
	infos  map[int64][]*core.TransactionInfo
	head   int64
}

func (n *contractPaysNode) GetNowBlock(context.Context) (*api.BlockExtention, error) {
	return n.blocks[n.head], nil
}

func (n *contractPaysNode) GetBlockByNum(_ context.Context, number int64) (*api.BlockExtention, error) {
	if block, ok := n.blocks[number]; ok {
		return block, nil
	}
	return nil, fmt.Errorf("no block %d", number)
}

func (n *contractPaysNode) GetTransactionInfoByBlockNum(_ context.Context, number int64) ([]*core.TransactionInfo, error) {
	return n.infos[number], nil
}

func (n *contractPaysNode) GetBlockRange(_ context.Context, from, to int64) ([]*api.BlockExtention, error) {
	var blocks []*api.BlockExtention
	for number := from; number < to && number <= n.head; number++ {
		blocks = append(blocks, n.blocks[number])
	}
	return blocks, nil
}

func (n *contractPaysNode) GetTransactionInfoByID(_ context.Context, id []byte) (*core.TransactionInfo, error) {
	for _, infos := range n.infos {
		for _, info := range infos {
			if string(info.Id) == string(id) {
				return info, nil
			}
		}
	}
	return &core.TransactionInfo{}, nil
}

func (n *contractPaysNode) Head(context.Context) (uint64, error) { return uint64(n.head), nil }

func (n *contractPaysNode) Logs(context.Context, uint64, uint64, []string, string) ([]jsonrpc.Log, error) {
	return nil, nil
}

func (n *contractPaysNode) BlockHash(_ context.Context, number uint64) (string, error) {
	if block, ok := n.blocks[int64(number)]; ok {
		return "0x" + hex.EncodeToString(block.Blockid), nil
	}
	return "", fmt.Errorf("no block %d", number)
}

func contractPaysChain(t *testing.T, customer string) *contractPaysNode {
	t.Helper()
	node := &contractPaysNode{head: 106, blocks: map[int64]*api.BlockExtention{},
		infos: map[int64][]*core.TransactionInfo{}}
	for number := int64(100); number <= node.head; number++ {
		node.blocks[number] = block(number, byte(number), byte(number-1))
		node.infos[number] = []*core.TransactionInfo{}
	}
	body, err := proto.Marshal(&core.TriggerSmartContract{
		OwnerAddress: addressBytes(0x51), ContractAddress: addressBytes(0x52), Data: []byte{0xa9, 0x05, 0x9c, 0xbb},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := &api.TransactionExtention{Txid: hash(0x61), Transaction: &core.Transaction{
		RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
			Type: core.Transaction_Contract_TriggerSmartContract, Parameter: &anypb.Any{Value: body},
		}}},
		Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
	}}
	node.blocks[101] = block(101, 101, 100, call)
	recipient, err := hex.DecodeString(tronHexOf(t, customer))
	if err != nil {
		t.Fatal(err)
	}
	node.infos[101] = []*core.TransactionInfo{{
		Id: hash(0x61), Fee: 345_000, BlockNumber: 101, Result: core.TransactionInfo_SUCESS,
		Receipt: &core.ResourceReceipt{Result: core.Transaction_Result_SUCCESS},
		InternalTransactions: []*core.InternalTransaction{{
			CallerAddress: addressBytes(0x52), TransferToAddress: recipient, Note: []byte("call"),
			CallValueInfo: []*core.InternalTransaction_CallValueInfo{{CallValue: contractPaid}},
		}},
	}}
	return node
}

func tronHexOf(t *testing.T, base58 string) string {
	t.Helper()
	for seed := 0; seed < 256; seed++ {
		raw := addressBytes(byte(seed))
		if candidate, err := tron.NormalizeAddress(hex.EncodeToString(raw)); err == nil && candidate == base58 {
			return hex.EncodeToString(raw)
		}
	}
	t.Fatalf("no seed makes %s", base58)
	return ""
}

type gapNetwork struct {
	db      *gorm.DB
	network uuid.UUID
	native  uuid.UUID
	deposit uuid.UUID
	scanner *scan.Scanner[tron.Observation]
}

// A provisioned Nile network with one customer address whose history is complete, scanned by a source cheap or full.
func newGapNetwork(t *testing.T, node *contractPaysNode, customer string, cheap bool) gapNetwork {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network := seedNetwork(t, db)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: tronruntime.Namespace, Reference: tronruntime.NileReference,
		NativeDecimals: tronruntime.NativeDecimals, RequiredConfirmations: 1, ProvisioningReason: "cheap gap test",
		VerificationSource: "test",
	}}, "cheap-gap-test"); err != nil {
		t.Fatal(err)
	}
	native := provisioning.DeriveCanonicalAssetID(network, "native")
	metaID, deposit := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?)`, metaID, network)
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 1, 'm/44h/195h/0h/0/1', now(), now())`, deposit, customer, metaID)
	testutil.MustExec(t, db, `INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id, actual_address_type,
		address, status, requested_by, history_sync_status, history_sync_completed_at)
		VALUES (?, ?, ?, 'customer-1', 'default', ?, 'active', 'cheap gap test', 'completed', now())`,
		deposit, network, deposit, customer)

	var reads *tron.CheapReads
	if cheap {
		reads = &tron.CheapReads{Cheap: func() bool { return true }, Ranges: node, Logs: node,
			LogsSetting: "TRON_NODE_HTTP_URL", Watched: tronruntime.Watched(db, network)}
	}
	source, err := tron.NewRPCSource(node, tron.RPCSourceConfig{Cheap: reads})
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := tron.NewDecoder(tron.Asset{ChainAssetID: native, Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(network, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}
	scanner, err := scan.NewScanner[tron.Observation](db, scan.Envelopes[tron.Observation](source), decoder, writer,
		scan.Config{Stream: tron.Stream, BlockchainID: network, AllowlistRevision: 1, Owner: "cheap-gap-test",
			Provider: "tron-grpc", LeaseDuration: time.Minute, MaxReorgDepth: 6})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatal(err)
	}
	return gapNetwork{db: db, network: network, native: native, deposit: deposit, scanner: scanner}
}

func (n gapNetwork) scanTo(t *testing.T, last int64) {
	t.Helper()
	for range 20 {
		result, err := n.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("scan: %v", err)
		}
		if result.NextPosition > last {
			return
		}
	}
	t.Fatalf("the scanner did not reach %d", last)
}

func (n gapNetwork) credited(t *testing.T, address string) string {
	t.Helper()
	var sum string
	if err := n.db.Raw(`SELECT COALESCE(sum(raw_amount::numeric), 0)::text FROM chain_effects
		WHERE blockchain_id = ? AND address = ? AND kind = 'balance_delta'`, n.network, address).
		Row().Scan(&sum); err != nil {
		t.Fatal(err)
	}
	return sum
}

// The chain's balance of the customer address, as the deposit reconciliation's reader would read it at position.
func chainHolds(network gapNetwork, position int64) depositrecon.Reader {
	return func(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				readings = append(readings, depositrecon.Reading{
					DepositWalletID: wallet.DepositWalletID, ChainAssetID: asset.ID, From: position, To: position,
					Balance: testutil.MustParseExactAmount("5"),
				})
			}
		}
		return readings, nil
	}
}

func (n gapNetwork) openGaps(t *testing.T) []string {
	t.Helper()
	var gaps []string
	if err := n.db.Raw(`SELECT kind || ' ' || status FROM deposit_gap_incidents WHERE deposit_wallet_id = ?
		ORDER BY detected_at`, n.deposit).Scan(&gaps).Error; err != nil {
		t.Fatal(err)
	}
	return gaps
}

// Cheap mode cannot see TRX a contract sends: the balance check opens a gap for it, which stays until an operator
// credits it.
func TestContractSentTRXInCheapModeOpensADepositGapThatStays(t *testing.T) {
	customer := tronTestAddress(0x71)
	full := newGapNetwork(t, contractPaysChain(t, customer), customer, false)
	full.scanTo(t, 103)
	if got := full.credited(t, customer); got != fmt.Sprint(contractPaid) {
		t.Fatalf("full reads credited %s, want the %d the contract paid", got, contractPaid)
	}

	cheap := newGapNetwork(t, contractPaysChain(t, customer), customer, true)
	cheap.scanTo(t, 103)
	if got := cheap.credited(t, customer); got != "0" {
		t.Fatalf("cheap reads credited %s from a call no watched address is party to", got)
	}
	ctx := context.Background()
	if err := depositrecon.Run(ctx, cheap.db, cheap.network, chainHolds(cheap, 102)); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, cheap.db, `UPDATE deposit_balance_readings SET read_at = read_at - interval '2 minutes'`)
	if err := depositrecon.Run(ctx, cheap.db, cheap.network, chainHolds(cheap, 103)); err != nil {
		t.Fatal(err)
	}
	if gaps := cheap.openGaps(t); len(gaps) != 1 || gaps[0] != depositrecon.KindDepositGap+" open" {
		t.Fatalf("incidents = %v, want one open deposit gap", gaps)
	}
	// More blocks and another day of readings: nothing in cheap mode posts the TRX, so the gap stays for the operator.
	cheap.scanTo(t, 106)
	for _, position := range []int64{105, 106} {
		testutil.MustExec(t, cheap.db, `UPDATE deposit_balance_readings SET read_at = read_at - interval '25 hours'`)
		if err := depositrecon.Run(ctx, cheap.db, cheap.network, chainHolds(cheap, position)); err != nil {
			t.Fatal(err)
		}
	}
	if gaps := cheap.openGaps(t); len(gaps) != 1 || gaps[0] != depositrecon.KindDepositGap+" open" {
		t.Fatalf("incidents = %v, want the deposit gap still open", gaps)
	}
}
