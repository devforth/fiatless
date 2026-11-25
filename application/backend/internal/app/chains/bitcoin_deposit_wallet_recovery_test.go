package chains

import (
	"context"
	"testing"

	"fiatless/internal/config"
	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/wallets/walletmgr"
	btcwallet "fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// All four forms, one database each: recovery is proved per form, not argued from one.
var bitcoinAddressForms = []struct {
	addressType string
	prefix      string
}{
	{"p2tr", "tb1p"},
	{"p2wpkh", "tb1q"},
	{"p2sh", "2"},
}

func TestBitcoinCreateWalletWithIDRecoversTheSameReservedIdentity(t *testing.T) {
	t.Parallel()
	for _, form := range bitcoinAddressForms {
		t.Run(form.addressType, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, bitcoinUnreachableNode,
				map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": form.addressType})
			ctx := context.Background()

			reservedID := uuid.New()
			first, err := chain.manager.CreateWalletWithID(ctx, reservedID)
			if err != nil {
				t.Fatalf("first allocation of the reserved id: %v", err)
			}
			assertBitcoinAddressForm(t, first.GetAddress().String(), form.prefix, form.addressType)

			before := readBitcoinWalletRow(t, db, reservedID)
			lastIndexAfterFirst := bitcoinWalletMetaLastIndex(t, db, before.MetaID)

			second, err := chain.manager.CreateWalletWithID(ctx, reservedID)
			if err != nil {
				t.Fatalf("second call on the same reserved id was refused: %v; "+
					"recovery must resume the reservation rather than fail", err)
			}
			after := readBitcoinWalletRow(t, db, reservedID)

			if second.GetAddress().String() != first.GetAddress().String() {
				t.Fatalf("recovery returned address %s, the first call issued %s; a "+
					"customer would be handed a deposit address the reservation was "+
					"never bound to", second.GetAddress(), first.GetAddress())
			}
			if after != before {
				t.Fatalf("the reserved wallet row changed on recovery: had %+v, now %+v",
					before, after)
			}
			if lastIndexAfterSecond := bitcoinWalletMetaLastIndex(
				t, db, before.MetaID); lastIndexAfterSecond != lastIndexAfterFirst {
				t.Fatalf("the second call advanced the address index from %d to %d; "+
					"it burned a second index for one reserved wallet",
					lastIndexAfterFirst, lastIndexAfterSecond)
			}
			var walletRows int64
			if err := db.Raw(`SELECT count(*) FROM wallets WHERE id = ?`, reservedID).
				Row().Scan(&walletRows); err != nil {
				t.Fatalf("count wallet rows for the reserved id: %v", err)
			}
			if walletRows != 1 {
				t.Fatalf("%d wallet rows exist for one reserved id, want 1", walletRows)
			}
		})
	}
}

// Real goroutines never collide, so the winner is held uncommitted until the real contender blocks.
func TestBitcoinConcurrentCreateWalletWithIDRecoversToOneWallet(t *testing.T) {
	t.Parallel()
	for _, form := range bitcoinAddressForms {
		t.Run(form.addressType, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			chain := newBitcoinContainmentChain(t, db, config.ModeTestnet, bitcoinUnreachableNode,
				map[string]string{"BITCOIN_WALLET_ADDRESS_TYPE": form.addressType})
			ctx := context.Background()

			networkID := constants.GetBitcoinBlockchainID(chain.network())
			mainWallet, err := chain.manager.GetMainWallet()
			if err != nil {
				t.Fatalf("load the treasury wallet: %v", err)
			}
			metaID := assertOneBitcoinCustodyRoot(t, db, networkID, mainWallet.GetAddress().String())

			addressType, err := parseBitcoinAddressType(chain.cfg.AddressType)
			if err != nil {
				t.Fatal(err)
			}
			_, keyGen := bitcoinKeyScheme(addressType, chain.cfg.Mnemonic, chain.cfg.Passphrase)
			winnerIndex, err := walletmgr.IncrementLastAddressIndex(
				ctx, repositories.NewRepositories(db), networkID, mainWallet.GetAddress().String())
			if err != nil {
				t.Fatalf("reserve the winner's index: %v", err)
			}
			winnerKey, err := keyGen.CreatePrivateKey(utils.BitcoinCoinType, 0, 0, winnerIndex)
			if err != nil {
				t.Fatalf("derive the winner's key: %v", err)
			}
			winnerAddress := btcwallet.NewBitcoinWallet(
				winnerKey, chain.network(), addressType).GetAddress().String()
			winnerPath := keyGen.GetDerivationPath(utils.BitcoinCoinType, 0, 0, winnerIndex)
			assertBitcoinAddressForm(t, winnerAddress, form.prefix, form.addressType)

			reservedID := uuid.New()
			winner := db.Begin()
			if winner.Error != nil {
				t.Fatalf("open the winning replica's transaction: %v", winner.Error)
			}
			if err := winner.Exec(`
				INSERT INTO wallets (id, address, meta_id, "index", derivation_path)
				VALUES (?, ?, ?, ?, ?)`,
				reservedID, winnerAddress, metaID, winnerIndex, winnerPath).Error; err != nil {
				winner.Rollback()
				t.Fatalf("seed the winner's reserved wallet row: %v", err)
			}

			started := make(chan error, 1)
			var contender *btcwallet.BitcoinWallet
			go func() {
				w, callErr := chain.manager.CreateWalletWithID(ctx, reservedID)
				contender = w
				started <- callErr
			}()

			// Quoted so it cannot also match a blocked "deposit_wallets" insert.
			awaitBlockedInsert(t, db, `"wallets"`)
			if err := winner.Commit().Error; err != nil {
				t.Fatalf("commit the winning replica: %v", err)
			}
			if err := <-started; err != nil {
				t.Fatalf("the losing caller refused to recover the reserved wallet: %v; "+
					"it must adopt the winner's wallet rather than fail or mint a "+
					"second one", err)
			}

			if contender.GetAddress().String() != winnerAddress {
				t.Fatalf("the losing caller recovered address %s, the winner holds %s",
					contender.GetAddress(), winnerAddress)
			}
			row := readBitcoinWalletRow(t, db, reservedID)
			if row.Index != winnerIndex || row.Address != winnerAddress || row.DerivationPath != winnerPath {
				t.Fatalf("the reserved wallet row is %+v, want index %d, address %s, path %s",
					row, winnerIndex, winnerAddress, winnerPath)
			}
			var rows int64
			if err := db.Raw(`SELECT count(*) FROM wallets WHERE meta_id = ?`, metaID).
				Row().Scan(&rows); err != nil {
				t.Fatalf("count this chain's wallet rows: %v", err)
			}
			if rows != 2 {
				t.Fatalf("this chain holds %d wallet rows after the race, want 2 (the "+
					"treasury and the one reserved wallet); the contender's own "+
					"discarded index must not have left a row", rows)
			}
		})
	}
}

type bitcoinWalletRow struct {
	MetaID         uuid.UUID
	Index          uint32
	Address        string
	DerivationPath string
}

func readBitcoinWalletRow(t *testing.T, db *gorm.DB, id uuid.UUID) bitcoinWalletRow {
	t.Helper()
	var row bitcoinWalletRow
	if err := db.Raw(
		`SELECT meta_id, "index", address, derivation_path FROM wallets WHERE id = ?`, id,
	).Row().Scan(&row.MetaID, &row.Index, &row.Address, &row.DerivationPath); err != nil {
		t.Fatalf("read the reserved wallet row for %s: %v", id, err)
	}
	return row
}

func bitcoinWalletMetaLastIndex(t *testing.T, db *gorm.DB, metaID uuid.UUID) uint32 {
	t.Helper()
	var lastIndex uint32
	if err := db.Raw(`SELECT last_index FROM wallet_meta WHERE id = ?`, metaID).
		Row().Scan(&lastIndex); err != nil {
		t.Fatalf("read wallet_meta.last_index: %v", err)
	}
	return lastIndex
}
