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

// TestBitcoinCreateWalletWithIDRecoversTheSameReservedIdentity and
// TestBitcoinConcurrentCreateWalletWithIDRecoversToOneWallet are task 1b13,
// closing a gap task 1b4 left open: a fresh production-composed Bitcoin
// runtime "recovers" a deposit-wallet reservation, proved across all four
// address forms rather than argued for three of them from the fourth.
//
// RULING THIS IMPLEMENTS. Recovers means: an allocation interrupted after the
// wallet was reserved but before it completed resumes on the same reserved
// identity — same index, same address, same derivation path — rather than
// issuing a second wallet or burning a second index. That is what
// Manager.recoverReservedWallet (internal/wallets/core/manager.go:142)
// already does: it fetches the row CreateWalletWithID's caller reserved,
// refuses if it belongs to another manager, re-derives at the STORED index,
// and verifies the derived address and path equal the stored ones. The one
// existing test of that path,
// TestCreateWalletWithIDRecoversCrashWithoutSecondIndex
// (internal/walletallocation/worker_integration_test.go), uses a stub
// deriver on a synthetic blockchain — grep -i bitcoin across that package
// finds nothing, so recoverReservedWallet is never reached with the Bitcoin
// manager. These two tests reach it through the real thing: envconfig ->
// Init -> bitcoin.WalletManager, the same composition
// newBitcoinContainmentChain gives every other test in this file.
//
// ALL FOUR FORMS, NOT ONE ARGUED FOR THREE. Task 1b4 hardcoded p2wpkh and
// argued the rest by reading the code — CreateWalletWithID, GetWalletByID and
// recoverReservedWallet take an index and a Driver, never a
// BitcoinAddressType, so nothing on the path COULD branch on form — and, in
// the same paragraph, cited bitcoin_consolidation_forms_test.go's mutation A
// as precedent for that kind of generalisation. That citation cuts the other
// way: mutation A broke a DIFFERENT guard — the cross-form custody-root
// refusal in internal/wallets/walletmgr/dbstate.go, which compares an opaque
// address string across forms — while every per-form race stayed green,
// which is exactly a demonstration that per-form coverage does NOT stand in
// for a cross-form check. recoverReservedWallet has no cross-form comparison
// to fail in the first place, so the precedent supported nothing either way;
// it was reasoning that happened to be sitting nearby, not evidence for this
// function. So both tests below now run bitcoinAddressForms — p2tr (BIP-86),
// p2wpkh (BIP-84), p2sh (BIP-49's P2SH-P2WPKH) and p2pkh (BIP-44), the same
// table bitcoin_consolidation_forms_test.go uses — one subtest per form, each
// on its own database, instead of reasoning about the other three from
// p2wpkh's result.
//
// This is a different invariant one table down from that file's CONTENDED
// START (wallet_meta, one custody root per chain): here it is wallets, one
// row per reserved id. The code-reading argument turns out to be right for
// THIS function — see task 1b13's report for the mutation
// (internal/wallets/core/manager.go:147, re-deriving at the treasury's own
// index instead of the reserved wallet's stored one), which breaks recovery
// identically across all four forms rather than isolating one, because
// nothing on this path branches on form. That is what "no branch on form"
// actually predicts; it just was not the thing mutation A had shown.
//
// bitcoinAddressForms restates bitcoin_consolidation_forms_test.go's own
// four-form table (address type, and the prefix a real address of that form
// must start with — "" for legacy, checked positively by
// assertBitcoinAddressForm) rather than importing it across test files.
var bitcoinAddressForms = []struct {
	addressType string
	prefix      string
}{
	{"p2tr", "tb1p"},
	{"p2wpkh", "tb1q"},
	{"p2sh", "2"},
	{"p2pkh", ""},
}

// TestBitcoinCreateWalletWithIDRecoversTheSameReservedIdentity drives the
// sequential case: the same caller (or its retry) reserves the same id twice.
// One subtest per bitcoinAddressForms entry, each its own database.
func TestBitcoinCreateWalletWithIDRecoversTheSameReservedIdentity(t *testing.T) {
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
			// A real Bitcoin address of the configured form, not a placeholder —
			// this is what makes the test about Bitcoin rather than the generic
			// manager, and what makes each subtest actually exercise its own form
			// rather than four runs of the same one.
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

// TestBitcoinConcurrentCreateWalletWithIDRecoversToOneWallet drives the
// concurrent case task 1b3's report named as a real gap it left open ("no
// test drives it contended"): two callers racing CreateWalletWithID on the
// same reserved id.
//
// N REAL GOROUTINES DO NOT PRODUCE A LOSER. CreateWalletWithID's INSERT is a
// single auto-committed statement, so two genuine calls essentially never
// overlap long enough to block — they interleave into two clean successes
// or a non-blocking duplicate-key error, and awaitBlockedInsert would time
// out. This constructs the loser the same way raceTheBitcoinCustodyRoot does
// for wallet_meta: hold a winner's row open and uncommitted in a manual
// transaction, start the real contender, and confirm it actually blocks
// before releasing. Only the LOSER needs to be the real call to prove
// recovery, and it is.
//
// The winner's row is not a hand-picked value — it is derived through the
// deployment's own key scheme (bitcoinKeyScheme, the same call
// bitcoin.NewWalletManager's Driver makes), so it is a row a real allocation
// could have produced: self-consistent index, address and path. A row the
// recovery check would reject for a reason that has nothing to do with the
// race would prove nothing.
//
// One subtest per bitcoinAddressForms entry, each its own database, so
// contention is constructed — and awaitBlockedInsert confirmed — separately
// for every form rather than assumed to carry over from one.
func TestBitcoinConcurrentCreateWalletWithIDRecoversToOneWallet(t *testing.T) {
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
				winnerKey, nil, chain.network(), addressType).GetAddress().String()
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

			// Scoped to the "wallets" table specifically (quoted, so it cannot
			// also match a blocked "deposit_wallets" insert): the contended
			// object here is wallets_pkey, not uq_wallet_meta_blockchain. Fails
			// outright if this form's replica never actually blocks — see the
			// report for the per-form wait_event evidence.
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

// bitcoinWalletRow is the reserved wallet as the database holds it, read back
// rather than trusted from the manager's return value: the return value is
// what the code CLAIMS it recovered, the row is what a restart or a payout
// would actually see.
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
