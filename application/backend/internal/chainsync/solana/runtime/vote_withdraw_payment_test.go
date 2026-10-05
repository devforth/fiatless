package runtime_test

import (
	"context"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	chainsolana "fiatless/internal/chainsync/solana"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/programs/vote"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
)

// One Withdraw instruction, as web3.js VoteProgram.withdraw builds it; the authority pays the fee.
func voteWithdraw(
	t *testing.T, signatureSeed byte, authority, voteAccount, recipient solanago.PublicKey,
	lamports, fee, recipientBefore uint64,
) solanarpc.TransactionWithMeta {
	t.Helper()
	transaction, err := solanago.NewTransaction(
		[]solanago.Instruction{vote.NewWithdrawInstruction(lamports, voteAccount, recipient, authority).Build()},
		testHash(0x01),
		solanago.TransactionPayer(authority),
	)
	if err != nil {
		t.Fatalf("build the vote withdrawal: %v", err)
	}
	var signature solanago.Signature
	signature[0], signature[63] = signatureSeed, signatureSeed
	transaction.Signatures = []solanago.Signature{signature}
	raw, err := transaction.MarshalBinary()
	if err != nil {
		t.Fatalf("encode the vote withdrawal: %v", err)
	}
	pre := make([]uint64, len(transaction.Message.AccountKeys))
	post := make([]uint64, len(transaction.Message.AccountKeys))
	for index, key := range transaction.Message.AccountKeys {
		switch {
		case key.Equals(authority):
			pre[index], post[index] = 1_000_000_000, 1_000_000_000-fee
		case key.Equals(voteAccount):
			pre[index], post[index] = 10_000_000_000, 10_000_000_000-lamports
		case key.Equals(recipient):
			pre[index], post[index] = recipientBefore, recipientBefore+lamports
		default:
			pre[index], post[index] = 1, 1
		}
	}
	return solanarpc.TransactionWithMeta{
		Transaction: solanarpc.DataBytesOrJSONFromBytes(raw),
		Meta:        &solanarpc.TransactionMeta{Fee: fee, PreBalances: pre, PostBalances: post},
	}
}

func TestASOLPaymentFromAVoteAccountIsCredited(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedNetwork(t, db)

	treasury := solanago.NewWallet().PublicKey()
	customer := solanago.NewWallet().PublicKey()
	payer := solanago.NewWallet().PublicKey()
	validator, voteAccount := solanago.NewWallet().PublicKey(), solanago.NewWallet().PublicKey()

	metaID := uuid.New()
	if err := db.Exec(`INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, treasury.String(), blockchainID).Error; err != nil {
		t.Fatalf("seed the treasury: %v", err)
	}
	walletIDs := map[string]uuid.UUID{}
	for index, address := range []string{treasury.String(), customer.String()} {
		walletIDs[address] = uuid.New()
		if err := db.Exec(`
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`,
			walletIDs[address], address, metaID, index, "m/44'/501'/0'/0'").Error; err != nil {
			t.Fatalf("seed wallet %d: %v", index, err)
		}
	}

	node := &fakeRPC{
		slot:    100,
		genesis: clusterGenesis(t, solanaruntime.DevnetReference),
		blocks:  map[uint64]*solanarpc.GetBlockResult{100: slotBlock(0x10, 0x0f)},
	}
	bundle, err := solanaruntime.New(db, node, solanaruntime.Network{
		BlockchainID: blockchainID, Reference: solanaruntime.DevnetReference,
	}, testConfig("solana-vote-withdraw"))
	if err != nil {
		t.Fatalf("compose Solana runtime: %v", err)
	}
	if err := bundle.Provision(context.Background()); err != nil {
		t.Fatalf("provision Solana runtime: %v", err)
	}

	native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	depositID := uuid.New()
	if err := db.Exec(`
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by
		) VALUES (?, ?, ?, 'customer-validator', 'solana_base58', 'solana_base58', ?, 'active', NULL, now(), 'vote-withdraw-test')`,
		depositID, blockchainID, walletIDs[customer.String()], customer.String()).Error; err != nil {
		t.Fatalf("seed the deposit wallet: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		VALUES (?, ?, ?, 1)`, depositID, blockchainID, native).Error; err != nil {
		t.Fatalf("seed the requested SOL asset: %v", err)
	}

	// Slot 101: an ordinary 2 SOL transfer (the control). Slot 102: 3 SOL withdrawn from a vote account.
	node.blocks[101] = slotBlock(0x11, 0x10, transfer(t, 0x71, payer, customer, 2_000_000_000, 5_000))
	node.blocks[102] = slotBlock(0x12, 0x11,
		voteWithdraw(t, 0x72, validator, voteAccount, customer, 3_000_000_000, 5_000, 2_000_000_000))
	node.blocks[103] = slotBlock(0x13, 0x12)
	node.slot = 103

	tasks := tasksByName(t, bundle, blockchainID)
	if err := tasks["canonical-solana-live"](context.Background()); err != nil {
		t.Fatalf("run the live task: %v", err)
	}
	if err := tasks["canonical-solana-confirmation"](context.Background()); err != nil {
		t.Fatalf("run the confirmation task: %v", err)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint, "blockchain_id = ? AND stream = ?", blockchainID, chainsolana.Stream).Error; err != nil {
		t.Fatal(err)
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
	if checkpoint.NextPosition != 104 || scalar(confirmedRows, blockchainID, signatureHash(0x71)) != "1" {
		t.Fatalf("premise: the scanner is at %d (want 104) with the control transfer confirmed", checkpoint.NextPosition)
	}

	withdrawal := scalar(confirmedRows, blockchainID, signatureHash(0x72))
	ledger := scalar(`
		SELECT COALESCE(trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)), 0)::text
		  FROM project_asset_postings WHERE chain_asset_id = ?`, native)
	balance := scalar(`
		SELECT COALESCE((SELECT trim_scale(confirmed_amount) FROM wallet_asset_balances
		                  WHERE address = ? AND chain_asset_id = ?), 0)::text`, customer.String(), native)
	payments := scalar(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM customer_payments WHERE deposit_wallet_id = ?`, depositID)
	announced := scalar(`SELECT count(*)::text FROM outbox_events WHERE event_type = 'transaction.confirmed'`)
	if withdrawal != "1" || ledger != "5" || balance != "5" || payments != "5" || announced != "2" {
		t.Fatalf("the chain paid the customer 2 + 3 SOL; stored: withdrawal rows %s, ledger %s, balance %s, "+
			"customer_payments %s, transaction.confirmed %s", withdrawal, ledger, balance, payments, announced)
	}
}
