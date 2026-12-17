package runtime_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/models"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"gorm.io/gorm/clause"
)

// A payable call, or a payable deploy whose signed body names no address: the node derives it.
func tvmCall(t *testing.T, txSeed, owner, contract byte, callValue int64, deploy bool) *api.TransactionExtention {
	t.Helper()
	kind := core.Transaction_Contract_TriggerSmartContract
	var message proto.Message = &core.TriggerSmartContract{
		OwnerAddress: addressBytes(owner), ContractAddress: addressBytes(contract), CallValue: callValue,
	}
	if deploy {
		kind = core.Transaction_Contract_CreateSmartContract
		message = &core.CreateSmartContract{
			OwnerAddress: addressBytes(owner),
			NewContract: &core.SmartContract{
				OriginAddress: addressBytes(owner), Bytecode: []byte{0x60, 0x80}, CallValue: callValue, Name: "Forwarder",
			},
		}
	}
	body, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return &api.TransactionExtention{
		Txid: hash(txSeed),
		Transaction: &core.Transaction{
			RawData: &core.TransactionRaw{Contract: []*core.Transaction_Contract{{
				Type: kind, Parameter: &anypb.Any{Value: body},
			}}},
			Ret: []*core.Transaction_Result{{ContractRet: core.Transaction_Result_SUCCESS}},
		},
	}
}

// The contract passes everything it received to the recipient: one valued internal "call".
func forwardedInfo(txSeed, contract, recipient byte, sun, fee int64) *core.TransactionInfo {
	return &core.TransactionInfo{
		Id: hash(txSeed), Fee: fee, Result: core.TransactionInfo_SUCESS,
		ContractAddress: addressBytes(contract),
		Receipt:         &core.ResourceReceipt{Result: core.Transaction_Result_SUCCESS},
		InternalTransactions: []*core.InternalTransaction{{
			CallerAddress: addressBytes(contract), TransferToAddress: addressBytes(recipient),
			CallValueInfo: []*core.InternalTransaction_CallValueInfo{{CallValue: sun}},
			Note:          []byte("call"),
		}},
	}
}

func TestTRXAConstructorPaysToACustomerIsCredited(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)
	node := &fakeNode{head: 1, blocks: nileChain(t), infos: map[int64][]*core.TransactionInfo{0: {}, 1: {}}}
	bundle, err := tronruntime.New(db, node, tronruntime.Network{
		BlockchainID: blockchainID, Reference: tronruntime.NileReference,
	}, testConfig("tron-constructor-payment"))
	if err != nil {
		t.Fatalf("compose Tron runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision Tron runtime: %v", err)
	}

	now := time.Now().UTC()
	treasury, customer := tronTestAddress(0x22), tronTestAddress(0x44)
	metaID, treasuryID, depositID := uuid.New(), uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, treasury)
	for _, row := range []any{
		&models.Wallet{ID: treasuryID, Address: treasury, MetaID: metaID, DerivationIndex: 0, DerivationPath: "m/44'/195'/0'/0/0"},
		&models.Wallet{ID: depositID, Address: customer, MetaID: metaID, DerivationIndex: 1, DerivationPath: "m/44'/195'/0'/0/1"},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
	addressType, attached := "tron_base58", depositID
	if err := db.Omit(clause.Associations).Create(&models.DepositWallet{
		ID: depositID, BlockchainID: blockchainID, ExternalID: "constructor-customer",
		ActualAddressType: &addressType,
		Address:           &customer, WalletID: &attached, Status: models.DepositWalletStatusActive,
		HistorySyncStatus: models.DepositHistorySyncStatusPending,
		RequestedBy:       "constructor-test", CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed deposit wallet: %v", err)
	}
	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
		DepositWalletID: depositID, BlockchainID: blockchainID, ChainAssetID: native,
		CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed requested TRX: %v", err)
	}

	// Block 2, the control: a deployed forwarder called with 2 TRX pays the customer.
	node.blocks[2] = block(2, 2, 1, tvmCall(t, 0x61, 0x11, 0xcc, 2_000_000, false))
	node.infos[2] = []*core.TransactionInfo{forwardedInfo(0x61, 0xcc, 0x44, 2_000_000, 345_000)}
	// Block 3: the same forwarder deployed with 3 TRX, its constructor paying the customer.
	node.blocks[3] = block(3, 3, 2, tvmCall(t, 0x62, 0x12, 0xcd, 3_000_000, true))
	node.infos[3] = []*core.TransactionInfo{forwardedInfo(0x62, 0xcd, 0x44, 3_000_000, 1_234_000)}
	for position := int64(4); position <= 6; position++ {
		node.blocks[position] = block(position, byte(position), byte(position-1))
		node.infos[position] = []*core.TransactionInfo{}
	}
	node.head = 6

	tasks := map[string]func(context.Context) error{}
	for _, task := range bundle.Tasks() {
		tasks[strings.SplitN(task.Name, "-"+blockchainID.String(), 2)[0]] = task.Do
	}
	if err := tasks["canonical-tron-live"](context.Background()); err != nil {
		t.Fatalf("run the live task: %v", err)
	}
	if err := tasks["canonical-tron-confirmation"](context.Background()); err != nil {
		t.Fatalf("run the confirmation task: %v", err)
	}

	scalar := func(query string, args ...any) string {
		t.Helper()
		var value string
		if err := db.Raw(query, args...).Scan(&value).Error; err != nil {
			t.Fatal(err)
		}
		return value
	}
	confirmedRows := `SELECT count(*)::text FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ? AND state = 'confirmed'`
	next := scalar(`SELECT next_position::text FROM chain_sync_checkpoints WHERE blockchain_id = ?`, blockchainID)
	if next != "7" || scalar(confirmedRows, blockchainID, tronTestHash(0x61)) != "1" {
		t.Fatalf("premise: the scanner is at %s (want 7) with the control payment confirmed", next)
	}

	deploy := scalar(confirmedRows, blockchainID, tronTestHash(0x62))
	ledger := scalar(`
		SELECT COALESCE(trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)), 0)::text
		  FROM ledger_postings WHERE chain_asset_id = ?`, native)
	balance := scalar(`
		SELECT COALESCE((SELECT trim_scale(confirmed_amount) FROM wallet_asset_balances
		                  WHERE address = ? AND chain_asset_id = ?), 0)::text`, customer, native)
	payments := scalar(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM customer_payments WHERE deposit_wallet_id = ?`, depositID)
	announced := scalar(`SELECT count(*)::text FROM outbox_events WHERE event_type = 'transaction.confirmed'`)
	if deploy != "1" || ledger != "5" || balance != "5" || payments != "5" || announced != "2" {
		t.Fatalf("the chain paid the customer 2 + 3 TRX; stored: deploy rows %s, ledger %s, balance %s, "+
			"customer_payments %s, transaction.confirmed %s", deploy, ledger, balance, payments, announced)
	}
}
