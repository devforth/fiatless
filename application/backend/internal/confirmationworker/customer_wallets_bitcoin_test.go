package confirmationworker

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// A batch paying an outside payee, a customer address and change, through the real decoder. Bitcoin names no sender,
// so only who funds the batch decides whether the customer is paid.
func TestABitcoinPayoutBatchIntoACustomerAddressNamesNobody(t *testing.T) {
	t.Parallel()
	const (
		treasury = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
		customer = "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0g"
		payee    = "tb1qm90ugl4d48jv8n6e5t9ln6t9zlpm5th68x4f8g"
		outsider = "mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn"
	)
	for _, tc := range []struct {
		name   string
		funder string
		paid   bool
	}{
		{name: "an outsider's batch pays the customer", funder: outsider, paid: true},
		{name: "our treasury's payout batch pays nobody", funder: treasury},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			blockchainID, chainID, coinID := uuid.New(), uuid.New(), uuid.New()
			suffix := blockchainID.String()[:8]
			native := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
			mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Bitcoin', 'BTC', true)`,
				coinID, "btc-"+suffix)
			mustExec(t, db, `
				INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
				VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "btc-"+suffix, coinID)
			mustExec(t, db, `
				INSERT INTO blockchains (id, chain_id, name, symbol, network)
				VALUES (?, ?, 'Own spend test', 'BTC', 'testnet')`, blockchainID, chainID)
			if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
				BlockchainID: blockchainID, Namespace: "bip122", Reference: "00000008819873e925422c1ff0f99f7c",
				NativeDecimals: 8, RequiredConfirmations: 1, ProvisioningReason: "own spend test", VerificationSource: "test",
			}}, "own-spend-test"); err != nil {
				t.Fatalf("provision the network: %v", err)
			}
			metaID, customerWalletID, depositID := uuid.New(), uuid.New(), uuid.New()
			mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
				metaID, treasury, blockchainID)
			mustExec(t, db, `
				INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
				VALUES (?, ?, ?, 0, 'm/84h/1h/0h/0/0', now(), now()), (?, ?, ?, 1, 'm/84h/1h/0h/0/1', now(), now())`,
				uuid.New(), treasury, metaID, customerWalletID, customer, metaID)
			mustExec(t, db, `
				INSERT INTO deposit_wallets (
					id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
					address, status, next_attempt_at, completed_at, requested_by
				) VALUES (?, ?, ?, 'customer-btc', 'p2wpkh', 'p2wpkh', ?, 'active', NULL, now(), 'own-spend-test')`,
				depositID, blockchainID, customerWalletID, customer)
			mustExec(t, db, `
				INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
				VALUES (?, ?, ?, 1)`, depositID, blockchainID, native)

			const position = 100
			blockHash := "0x" + strings.Repeat("4b", 32)
			blockID := uuid.New()
			mustExec(t, db, `
				INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
				VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
				blockID, blockchainID, position, blockHash, "0x"+strings.Repeat("4c", 32))
			decoder, err := chainbitcoin.NewDecoder(chainbitcoin.Asset{ChainAssetID: native})
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := decoder.Decode(chainbitcoin.Observation{
				TxID: "4a5e1e4baab89f3a32518a88c31bc87f618f76673e2cc77ab2127b7afdeda33b", BlockHash: blockHash,
				BlockNumber: position, BlockTime: time.Now().UTC(),
				Inputs: []chainbitcoin.Input{{PrevTxID: "0e3e2357e806b6cdb1f70b54c3a3a17b6714ee1f0e68bebb44a74b1efd512098",
					PrevVout: 1, Address: tc.funder, ValueSat: 50_000_000}},
				Outputs: []chainbitcoin.Output{
					{Index: 0, Address: payee, ValueSat: 10_000_000},
					{Index: 1, Address: customer, ValueSat: 7_000_000},
					{Index: 2, Address: tc.funder, ValueSat: 32_990_000},
				},
			})
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			eventTime := time.Now().UTC().Truncate(time.Microsecond)
			transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
			if err != nil {
				t.Fatal(err)
			}

			transactionID, reads := confirmAndName(t, db, blockchainID, chainbitcoin.Stream, transaction)

			// The premise: stored with no sender, confirmed, and the customer credited 0.07 whoever funded it.
			var premise struct {
				Senders int    `gorm:"column:senders"`
				State   string `gorm:"column:state"`
			}
			if err := db.Raw(`SELECT count(sender_address) AS senders, state FROM chain_transactions WHERE id = ? GROUP BY state`,
				transactionID).Scan(&premise).Error; err != nil {
				t.Fatal(err)
			}
			nets := []string{customer + " " + native.String() + " 0.07"}
			if tc.funder == treasury {
				nets = append(nets, treasury+" "+native.String()+" -0.1701")
			}
			slices.Sort(nets)
			if got := walletNets(t, db, transactionID); premise.Senders != 0 || premise.State != "confirmed" ||
				!reflect.DeepEqual(got, nets) {
				t.Fatalf("the fixture is not a confirmed batch with no sender netting %v at our wallets: %+v, %v",
					nets, premise, got)
			}

			var want []statusOutboxWallet
			if tc.paid {
				want = []statusOutboxWallet{{WalletID: depositID.String(), ExternalID: "customer-btc",
					Amounts: []map[string]string{{"asset_id": native.String(), "amount": "0.07"}}}}
			}
			for read, got := range reads {
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s names %+v, want %+v", read, got, want)
				}
			}
		})
	}
}
