package chains

import (
	"bytes"
	"context"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"gorm.io/gorm/clause"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	"github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"
	"gorm.io/gorm"
)

// A restart whose seed derives another treasury than the bound one halts the network, and the network keeps
// crediting the deposit addresses it handed out: a transfer to one is ingested, confirmed and paid to its customer,
// while the halted process offers no new address and composes no lane that signs.
func TestAHaltedNetworkKeepsCreditingTheAddressesItKnows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	network := chainids.GetTronBlockchainID(models.TronTestnetNile)
	testutil.SeedConfirmationPolicy(t, db, network, 2)
	start := func(passphrase, node string) *tronChain {
		t.Helper()
		chain, err := provisionTronChain(t, db, node, map[string]string{
			"TRON_WALLET_PASSPHRASE": passphrase, "TRON_OUTBOUND_ENABLED": "true",
		})
		t.Cleanup(func() { _ = chain.Close() })
		if err != nil {
			t.Fatalf("start with the %s passphrase: %v", passphrase, err)
		}
		return chain
	}
	first := start("reviewed", serveTronNode(t, tronNodeAt(t, tronruntime.NileReference)))
	if first.withdrawalWorker == nil || first.TreasuryHalts() != nil {
		t.Fatal("the first start composed no payout lane or halted; the halt below would prove nothing")
	}

	// A deposit address handed out before the restart, under the bound custody root.
	customerBytes := append([]byte{0x41}, bytes.Repeat([]byte{0x44}, 20)...)
	parsed, err := tronaddress.NewTronAddressFromBytes(customerBytes)
	if err != nil {
		t.Fatal(err)
	}
	customer := parsed.String()
	var metaID uuid.UUID
	if err := db.Raw(`SELECT id FROM wallet_meta WHERE blockchain_id = ?`, network).Row().Scan(&metaID); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	depositID, addressType := uuid.New(), "tron_base58"
	native := provisioning.DeriveCanonicalAssetID(network, "native")
	for _, row := range []any{
		&models.Wallet{ID: depositID, Address: customer, MetaID: metaID, DerivationIndex: 1, DerivationPath: "m/44'/195'/0'/0/1"},
		&models.DepositWallet{
			ID: depositID, BlockchainID: network, ExternalID: "customer-before-the-restart",
			ActualAddressType: &addressType, Address: &customer,
			WalletID: &depositID, Status: models.DepositWalletStatusActive,
			HistorySyncStatus: models.DepositHistorySyncStatusPending,
			RequestedBy:       "treasury-halt-test", CreatedAt: now, UpdatedAt: now,
		},
		&models.DepositWalletRequestedAsset{DepositWalletID: depositID, BlockchainID: network, ChainAssetID: native,
			CreatedAt: now},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}

	// The restart's node: the same chain, grown by 4 TRX to the customer and the two blocks that confirm it.
	node := tronNodeAt(t, tronruntime.NileReference)
	txID := bytes.Repeat([]byte{0x21}, 32)
	body, err := proto.Marshal(&core.TransferContract{
		OwnerAddress: append([]byte{0x41}, bytes.Repeat([]byte{0x11}, 20)...), ToAddress: customerBytes,
		Amount: 4_000_000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for height := int64(2); height <= 4; height++ {
		id := make([]byte, 32)
		id[31] = byte(height)
		block := &api.BlockExtention{Blockid: id, BlockHeader: tronHeader(height, node.blocks[height-1].Blockid)}
		if height == 2 {
			block.BlockHeader.RawData.TxTrieRoot = bytes.Repeat([]byte{0x7e}, 32)
			block.Transactions = []*api.TransactionExtention{{Txid: txID, Transaction: &core.Transaction{
				RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
					Type: core.Transaction_Contract_TransferContract, Parameter: &anypb.Any{Value: body},
				}}},
				Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
			}}}
		}
		node.blocks[height] = block
	}
	node.infos = map[int64][]*core.TransactionInfo{2: {{Id: txID, Fee: 1100, Result: core.TransactionInfo_SUCESS}}}
	node.head = 4

	halted := start("another", serveTronNode(t, node))
	if halts := halted.TreasuryHalts(); len(halts) != 1 || halted.withdrawalWorker != nil || halted.sweepWorker != nil {
		t.Fatalf("the restart on another seed: halts %+v, payout lane %t; want it halted with no lane that signs", halts,
			halted.withdrawalWorker != nil)
	}
	for _, name := range []string{"canonical-tron-live-", "canonical-tron-confirmation-"} {
		task, ok := taskNamed(halted.Tasks(), name+network.String())
		if !ok {
			t.Fatalf("the halted network schedules no %s", name)
		}
		if err := task.Do(ctx); err != nil {
			t.Fatalf("run %s on the halted network: %v", name, err)
		}
	}
	scalar := func(query string, args ...any) string {
		t.Helper()
		var value string
		if err := db.Raw(query, args...).Scan(&value).Error; err != nil {
			t.Fatal(err)
		}
		return value
	}
	confirmed := scalar(`SELECT count(*)::text FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?
		AND state = 'confirmed'`, network, hex.EncodeToString(txID))
	paid := scalar(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM customer_payments
		WHERE deposit_wallet_id = ?`, depositID)
	balance := scalar(`SELECT COALESCE((SELECT trim_scale(confirmed_amount) FROM wallet_asset_balances
		WHERE address = ? AND chain_asset_id = ?), 0)::text`, customer, native)
	if confirmed != "1" || paid != "4" || balance != "4" {
		t.Fatalf("4 TRX to a known address on the halted network: confirmed %s, paid %s, balance %s; want 1, 4, 4",
			confirmed, paid, balance)
	}

	sources, err := halted.DepositAddressSources()
	if err != nil || len(sources) != 1 {
		t.Fatalf("address sources %v, %v", sources, err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		_, err := sources[network].Create(ctx, tx, uuid.New())
		return err
	}); err == nil || !strings.Contains(err.Error(), "not initialized") {
		t.Fatalf("the halted network issued an address: %v", err)
	}
}

// A halted XRPL network pays nothing, so its read-only observer reads the treasury the funds are in: the bound one,
// not the account the new seed derives, which balances and the funding gate would otherwise read as the treasury.
func TestAHaltedXRPLNetworkObservesTheBoundTreasury(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	var reads atomic.Int64
	node := xrplReserveTestNode(t, &reads)
	bound := &xrplChain{}
	loadXRPLChain(t, bound, db, node, map[string]string{"XRPL_WALLET_PASSPHRASE": "reviewed"}, config.ModeTestnet)
	if err := bound.Provision(ctx); err != nil {
		t.Fatalf("the first start: %v", err)
	}
	networkID := chainids.GetXRPLBlockchainID(models.XRPLTestnet)
	treasury := bound.reserveTreasury(t, db, networkID)

	halted := &xrplChain{}
	loadXRPLChain(t, halted, db, node, map[string]string{"XRPL_WALLET_PASSPHRASE": "another"}, config.ModeTestnet)
	if err := halted.Provision(ctx); err != nil {
		t.Fatalf("the restart on another passphrase was left out: %v", err)
	}
	if halts := halted.TreasuryHalts(); len(halts) != 1 || halts[0].Bound != treasury || halted.withdrawalWorker != nil {
		t.Fatalf("halts %+v, payout lane %t; want it halted on %s with no payout lane", halts,
			halted.withdrawalWorker != nil, treasury)
	}
	observer, ok := taskNamed(halted.Tasks(), xrploutbound.ReserveObserverTaskName)
	if !ok {
		t.Fatalf("the halted network schedules no %s", xrploutbound.ReserveObserverTaskName)
	}
	if err := observer.Do(ctx); err != nil {
		t.Fatalf("observe the reserve: %v", err)
	}
	var accounts []string
	if err := db.Raw(`SELECT account_address FROM xrpl_account_reserves WHERE blockchain_id = ?`, networkID).
		Scan(&accounts).Error; err != nil || len(accounts) != 1 || accounts[0] != treasury {
		t.Fatalf("the observer read %v (%v), want the bound treasury %s alone", accounts, err, treasury)
	}
}
