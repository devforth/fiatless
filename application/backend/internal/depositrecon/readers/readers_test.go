package readers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasuryreaders"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

var (
	nativeAsset = depositrecon.Asset{ID: uuid.New(), Native: true, Decimals: new(uint32(18))}
	evmToken    = depositrecon.Asset{ID: uuid.New(), Decimals: new(uint32(6)),
		Identity: map[string]string{"contract_address": "0xaA8E23Fb1079EA71e0a56F48a2aA51851D8433D0"}}
	first  = depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "0x2D23690a2960674D90E421DC123ed6FF022d5102"}
	second = depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "0x1111111111111111111111111111111111111111"}
)

func blockHash(position int64) string { return fmt.Sprintf("0x%064x", position+0xb10c) }

// An EVM network whose scanner holds blocks 1 to 10, lag blocks behind its head, with block 8 finalized when set.
func seedEVM(t *testing.T, lag int64, stale bool, finalized *int64) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network, coinID, chainID := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'CN')`,
		coinID, "cn-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Chain', 'CN', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Readers test', 'CN', 'testnet')`,
		network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "readers test", VerificationSource: "test",
	}}, "readers-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	for position := int64(1); position <= 10; position++ {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
			uuid.New(), network, position, blockHash(position), blockHash(position-1))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, finalized_position, finalized_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag
		) SELECT ?, ?, 'live:eip155:canonical:v1', 11, id, block_hash, 1, 1, 10, block_hash, ?::bigint,
		         CASE WHEN ?::bigint IS NOT NULL THEN ? END, now(), now(), ?, ?
		    FROM chain_blocks WHERE blockchain_id = ? AND position = 10`,
		uuid.New(), network, finalized, finalized, blockHash(8), stale, lag, network)
	return db, network
}

type evmNode struct {
	native map[common.Address]int64
	token  map[common.Address]int64
	refuse map[common.Address]bool
	asked  []common.Hash
}

func (n *evmNode) BalanceAtCanonicalHash(_ context.Context, holder common.Address, at common.Hash) (*big.Int, error) {
	n.asked = append(n.asked, at)
	return big.NewInt(n.native[holder]), nil
}

func (n *evmNode) ERC20BalanceAtCanonicalHash(
	_ context.Context, holder, contract common.Address, at common.Hash,
) (*big.Int, error) {
	n.asked = append(n.asked, at)
	if n.refuse[holder] || contract != common.HexToAddress(evmToken.Identity["contract_address"]) {
		return nil, errors.New("execution reverted")
	}
	return big.NewInt(n.token[holder]), nil
}

func read(t *testing.T, reader depositrecon.Reader, wallets ...depositrecon.Wallet) ([]depositrecon.Reading, error) {
	t.Helper()
	return reader(context.Background(), wallets)
}

// key -> "balance@[from,to]": what each wallet's asset read as, and where.
func summary(readings []depositrecon.Reading) map[string]string {
	out := map[string]string{}
	for _, reading := range readings {
		out[reading.DepositWalletID.String()+"/"+reading.ChainAssetID.String()] =
			fmt.Sprintf("%s@[%d,%d]%s", reading.Balance, reading.From, reading.To, reading.BlockHash)
	}
	return out
}

func key(wallet depositrecon.Wallet, asset depositrecon.Asset) string {
	return wallet.DepositWalletID.String() + "/" + asset.ID.String()
}

func withAssets(wallet depositrecon.Wallet, assets ...depositrecon.Asset) depositrecon.Wallet {
	wallet.Assets = assets
	return wallet
}

// At the scanner's finalized block, by its hash; an asset the node refuses is named and the rest are read.
func TestEVMReadsEveryAssetAtTheScannersFinalizedBlock(t *testing.T) {
	finalized := int64(8)
	db, network := seedEVM(t, 0, false, &finalized)
	node := &evmNode{
		native: map[common.Address]int64{common.HexToAddress(first.Address): 2_500_000_000_000_000_000},
		token:  map[common.Address]int64{common.HexToAddress(second.Address): 7_250_000},
		refuse: map[common.Address]bool{common.HexToAddress(first.Address): true},
	}
	readings, err := read(t, EVM(db, network, node),
		withAssets(first, nativeAsset, evmToken), withAssets(second, nativeAsset, evmToken))
	if err == nil || !strings.Contains(err.Error(), first.DepositWalletID.String()) ||
		errors.Is(err, depositrecon.ErrNotRead) {
		t.Fatalf("error = %v, want the refused token of the first wallet named", err)
	}
	at := "@[8,8]" + blockHash(8)
	want := map[string]string{
		key(first, nativeAsset):  "2.5" + at,
		key(second, nativeAsset): "0" + at,
		key(second, evmToken):    "7.25" + at,
	}
	if got := summary(readings); !maps.Equal(got, want) {
		t.Fatalf("readings = %v, want %v", got, want)
	}
	for _, hash := range node.asked {
		if hash != common.HexToHash(blockHash(8)) {
			t.Fatalf("a balance was asked at %s, want only the finalized block %s", hash, blockHash(8))
		}
	}
}

// The scanner shares the node's limiter: while it catches up, or before anything is finalized, nothing is read
// and no wallet is charged with a failure.
func TestEVMReadsNothingWhileTheScannerCatchesUpOrNothingIsFinalized(t *testing.T) {
	finalized := int64(8)
	for _, tc := range []struct {
		name      string
		lag       int64
		stale     bool
		finalized *int64
		named     bool
	}{
		{"behind", evmCatchUpBlocks + 1, false, &finalized, false},
		{"stale", 0, true, &finalized, false},
		{"nothing finalized", 0, false, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, network := seedEVM(t, tc.lag, tc.stale, tc.finalized)
			node := &evmNode{}
			readings, err := read(t, EVM(db, network, node), withAssets(first, nativeAsset))
			if !errors.Is(err, depositrecon.ErrNotRead) || (err != depositrecon.ErrNotRead) != tc.named {
				t.Fatalf("error = %v, want no wallet read (named: %v)", err, tc.named)
			}
			if len(readings) != 0 || len(node.asked) != 0 {
				t.Fatalf("read %v asking %d times, want nothing", readings, len(node.asked))
			}
		})
	}
	db, network := seedEVM(t, evmCatchUpBlocks, false, &finalized)
	if readings, err := read(t, EVM(db, network, &evmNode{}), withAssets(first, nativeAsset)); err != nil ||
		len(readings) != 1 {
		t.Fatalf("at the catch-up bound read %v, %v; want the wallet read", readings, err)
	}
}

type tronNode struct {
	heads  []int64
	trx    map[string]int64
	token  map[[2]string]int64
	headAt int
}

func (n *tronNode) SolidifiedHead(context.Context) (scan.Head, error) {
	if n.headAt >= len(n.heads) {
		return scan.Head{}, errors.New("no head")
	}
	n.headAt++
	return scan.Head{Position: uint64(n.heads[n.headAt-1])}, nil
}

func (n *tronNode) SolidifiedBalance(_ context.Context, address string) (*big.Int, error) {
	return big.NewInt(n.trx[address]), nil
}

func (n *tronNode) TRC20Balance(_ context.Context, contract, holder string) (*big.Int, error) {
	return big.NewInt(n.token[[2]string{contract, holder}]), nil
}

var (
	tronWallet = depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH"}
	trx        = depositrecon.Asset{ID: uuid.New(), Native: true, Decimals: new(uint32(6))}
	usdt       = depositrecon.Asset{ID: uuid.New(), Decimals: new(uint32(6)),
		Identity: map[string]string{"contract_address": "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"}}
)

// The solidified state names no block: each balance answers for the heads read around the cycle, widened by how far
// a backend may lag or lead them.
func TestTronReadsEachBalanceAcrossTheHeadsAroundIt(t *testing.T) {
	node := &tronNode{heads: []int64{1000, 1003},
		trx:   map[string]int64{tronWallet.Address: 12_000_000},
		token: map[[2]string]int64{{usdt.Identity["contract_address"], tronWallet.Address}: 5_500_000}}
	readings, err := read(t, Tron(node), withAssets(tronWallet, trx, usdt))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{key(tronWallet, trx): "12@[900,1103]", key(tronWallet, usdt): "5.5@[900,1103]"}
	if got := summary(readings); !maps.Equal(got, want) {
		t.Fatalf("readings = %v, want %v", got, want)
	}
	for name, heads := range map[string][]int64{"moved back": {1003, 1000}, "unreadable": {1000}} {
		node := &tronNode{heads: heads}
		if readings, err := read(t, Tron(node), withAssets(tronWallet, trx)); !errors.Is(err, depositrecon.ErrNotRead) ||
			err == depositrecon.ErrNotRead || len(readings) != 0 {
			t.Fatalf("%s heads: read %v, %v; want nothing read, and why", name, readings, err)
		}
	}
}

// Every balance answers after pause, as a node a plan paces does, or when the read's context ends.
type pacedTron struct {
	pause time.Duration
	heads atomic.Int64
}

func (n *pacedTron) SolidifiedHead(ctx context.Context) (scan.Head, error) {
	return scan.Head{Position: uint64(1000 + n.heads.Add(1))}, ctx.Err()
}

func (n *pacedTron) SolidifiedBalance(ctx context.Context, _ string) (*big.Int, error) {
	select {
	case <-time.After(n.pause):
		return big.NewInt(1_000_000), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (n *pacedTron) TRC20Balance(ctx context.Context, _, holder string) (*big.Int, error) {
	return n.SolidifiedBalance(ctx, holder)
}

// A batch the node serves too slowly for the run: the reads stop with a quarter of it left, the head after them is
// read, and what was read is kept; the wallets the stop came before, or in the middle of, stay due and uncharged.
func TestTronKeepsWhatItReadWhenTheRunEndsBeforeTheBatch(t *testing.T) {
	wallets := make([]depositrecon.Wallet, 40)
	for index := range wallets {
		wallets[index] = withAssets(depositrecon.Wallet{DepositWalletID: uuid.New(), Address: tronWallet.Address},
			trx, usdt)
	}
	node := &pacedTron{pause: 100 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	readings, err := Tron(node)(ctx, wallets)
	if ctx.Err() != nil {
		t.Fatal("the reader returned after its run ended")
	}
	var cut *depositrecon.NotReached
	if !errors.As(err, &cut) || cut.Err != nil || len(readings) == 0 || node.heads.Load() != 2 {
		t.Fatalf("read %d readings, %d heads, %v; want the first wallets kept, the head after them read and the rest "+
			"named not reached", len(readings), node.heads.Load(), err)
	}
	read := map[uuid.UUID]int{}
	for _, reading := range readings {
		read[reading.DepositWalletID]++
		if reading.From != 1001-treasuryreaders.TronBackendLagBlocks || reading.To != 1002+treasuryreaders.TronBackendLagBlocks {
			t.Fatalf("a reading answers for [%d, %d], want the heads around the reads", reading.From, reading.To)
		}
	}
	// A prefix read in full, then the wallet the stop came in the middle of, if any, and the rest, not reached.
	first := len(wallets) - len(cut.Wallets)
	for index, wallet := range wallets {
		got := read[wallet.DepositWalletID]
		if index < first && got != 2 || index >= first && cut.Wallets[index-first] != wallet.DepositWalletID ||
			index == first && got > 1 || index > first && got != 0 {
			t.Fatalf("wallet %d has %d readings, not reached %v; want a prefix read in full and the rest not reached",
				index, got, cut.Wallets)
		}
	}

	// Nothing read before the stop: no wallet was read, and why, with no head spent closing an empty window.
	node = &pacedTron{pause: time.Hour}
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if readings, err := Tron(node)(ctx, wallets[:1]); !errors.Is(err, depositrecon.ErrNotRead) ||
		err == depositrecon.ErrNotRead || len(readings) != 0 || node.heads.Load() != 1 {
		t.Fatalf("read %v with %d heads, %v; want nothing read, and why", readings, node.heads.Load(), err)
	}
}

type esplora struct {
	tips []int64
	sats map[string]int64
	at   int
}

func (e *esplora) TipHeight(context.Context) (int64, error) {
	e.at++
	return e.tips[e.at-1], nil
}

func (e *esplora) ConfirmedBalance(_ context.Context, address string) (int64, error) {
	return e.sats[address], nil
}

// Esplora answers at its own tip, which the answer does not name: a block either side of the tips read.
func TestBitcoinReadsTheConfirmedBalanceAcrossTheTipsAroundIt(t *testing.T) {
	wallet := depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"}
	btc := depositrecon.Asset{ID: uuid.New(), Native: true, Decimals: new(uint32(8))}
	readings, err := read(t, Bitcoin(&esplora{tips: []int64{800, 801}, sats: map[string]int64{wallet.Address: 150_000}}),
		withAssets(wallet, btc))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := summary(readings), map[string]string{key(wallet, btc): "0.0015@[799,802]"}; !maps.Equal(got, want) {
		t.Fatalf("readings = %v, want %v", got, want)
	}
}

type solanaNode struct {
	slot     uint64
	lamports uint64
}

func (n *solanaNode) GetBalance(
	_ context.Context, _ solana.PublicKey, commitment rpc.CommitmentType,
) (*rpc.GetBalanceResult, error) {
	if commitment != rpc.CommitmentFinalized {
		return nil, errors.New("read below finalized")
	}
	return &rpc.GetBalanceResult{Context: rpc.Context{Slot: n.slot}, Value: n.lamports}, nil
}

func (n *solanaNode) GetTokenAccountsByOwner(
	_ context.Context, _ solana.PublicKey, _ *rpc.GetTokenAccountsConfig, opts *rpc.GetTokenAccountsOpts,
) (*rpc.GetTokenAccountsResult, error) {
	if opts == nil || opts.Commitment != rpc.CommitmentFinalized {
		return nil, errors.New("read below finalized")
	}
	return &rpc.GetTokenAccountsResult{Context: rpc.Context{Slot: n.slot + 1}}, nil
}

// Each answer at its own rooted slot; a token the owner holds no account for is zero.
func TestSolanaReadsEachBalanceAtItsRootedSlot(t *testing.T) {
	wallet := depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T"}
	sol := depositrecon.Asset{ID: uuid.New(), Native: true, Decimals: new(uint32(9))}
	spl := depositrecon.Asset{ID: uuid.New(), Decimals: new(uint32(6)),
		Identity: map[string]string{"mint": "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"}}
	broken := depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "not-an-address"}
	readings, err := read(t, Solana(&solanaNode{slot: 5000, lamports: 2_500_000_000}),
		withAssets(wallet, sol, spl), withAssets(broken, sol))
	if err == nil || !strings.Contains(err.Error(), broken.DepositWalletID.String()) {
		t.Fatalf("error = %v, want the wallet whose address is not one named", err)
	}
	want := map[string]string{key(wallet, sol): "2.5@[5000,5000]", key(wallet, spl): "0@[5001,5001]"}
	if got := summary(readings); !maps.Equal(got, want) {
		t.Fatalf("readings = %v, want %v", got, want)
	}
}

type xrplNode struct {
	ledgers  []uint32
	at       int
	drops    map[string]int64
	unfunded map[string]bool
}

func (n *xrplNode) ValidatedLedger(context.Context) (uint32, error) {
	if n.at >= len(n.ledgers) {
		return 0, errors.New("no validated ledger")
	}
	n.at++
	return n.ledgers[n.at-1], nil
}

func (n *xrplNode) AccountState(_ context.Context, address string) (xrploutbound.AccountState, error) {
	if n.unfunded[address] {
		return xrploutbound.AccountState{}, fmt.Errorf("%w: actNotFound", xrploutbound.ErrAccountNotFound)
	}
	return xrploutbound.AccountState{Sequence: 7, ValidatedLedger: 4200, BalanceDrops: n.drops[address]}, nil
}

// At the validated ledger each answer names; an account the ledger never funded holds nothing between the validated
// ledgers read around the cycle.
func TestXRPLReadsAtTheValidatedLedgerAndAnUnfundedAccountAsEmpty(t *testing.T) {
	xrp := depositrecon.Asset{ID: uuid.New(), Native: true, Decimals: new(uint32(6))}
	funded := depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"}
	unfunded := depositrecon.Wallet{DepositWalletID: uuid.New(), Address: "rDsbeomae4FXwgQTJp9Rs64Qg9vDiTCdBv"}
	node := &xrplNode{
		ledgers:  []uint32{4199, 4203},
		drops:    map[string]int64{funded.Address: 25_000_000},
		unfunded: map[string]bool{unfunded.Address: true},
	}
	readings, err := read(t, XRPL(node), withAssets(funded, xrp), withAssets(unfunded, xrp))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		key(funded, xrp): "25@[4200,4200]", key(unfunded, xrp): "0@[4199,4203]",
	}
	if got := summary(readings); !maps.Equal(got, want) {
		t.Fatalf("readings = %v, want %v", got, want)
	}
	for _, reading := range readings {
		if reading.MaxLead != xrploutbound.MaxLedgerLead {
			t.Fatalf("the reading at %d allows %d ledgers past the scanner, want %d", reading.To, reading.MaxLead,
				xrploutbound.MaxLedgerLead)
		}
	}
	if readings, err := read(t, XRPL(&xrplNode{}), withAssets(funded, xrp)); !errors.Is(err, depositrecon.ErrNotRead) ||
		err == depositrecon.ErrNotRead || len(readings) != 0 {
		t.Fatalf("with no validated ledger read %v, %v; want nothing read, and why", readings, err)
	}
	// Without the ledger after, the unfunded account's window has no end: it is left unread and named.
	node = &xrplNode{ledgers: []uint32{4199}, unfunded: map[string]bool{unfunded.Address: true}}
	if readings, err := read(t, XRPL(node), withAssets(unfunded, xrp)); err == nil || len(readings) != 0 ||
		errors.Is(err, depositrecon.ErrNotRead) {
		t.Fatalf("read %v, %v; want the unfunded account left unread and the failure named", readings, err)
	}
}

type solanaAt struct{ slot uint64 }

func (n *solanaAt) GetBalance(
	context.Context, solana.PublicKey, rpc.CommitmentType,
) (*rpc.GetBalanceResult, error) {
	return &rpc.GetBalanceResult{Context: rpc.Context{Slot: n.slot}}, nil
}

func (n *solanaAt) GetTokenAccountsByOwner(
	context.Context, solana.PublicKey, *rpc.GetTokenAccountsConfig, *rpc.GetTokenAccountsOpts,
) (*rpc.GetTokenAccountsResult, error) {
	return nil, errors.New("no token is asked")
}

// One address that accepts its network's coin, never read, history walked, and a scanner through 10.
func seedDueWallet(t *testing.T) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	network, coinID, chainID, metaID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Coin', 'CN')`, coinID,
		"cn-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Chain', 'CN', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Due wallet test', 'CN', 'testnet')`,
		network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "due wallet test", VerificationSource: "test",
	}}, "due-wallet-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	testutil.SeedCustodyRoot(t, db, metaID, network, "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA")
	wallet := uuid.New()
	address := fmt.Sprintf("0x%040x", 1)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 1, 'm/44h/60h/0h/0/1', now(), now())`, wallet, address, metaID)
	testutil.MustExec(t, db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by,
			history_sync_status, history_sync_completed_at
		) VALUES (?, ?, ?, 'due', 'default', ?, 'active', 'due wallet test', 'completed', now())`,
		wallet, network, wallet, address)
	for position := int64(1); position <= 10; position++ {
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
			uuid.New(), network, position, blockHash(position), blockHash(position-1))
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, finalized_position, finalized_hash, node_heads_observed_at,
			last_successful_scan_at, scanner_stale, scanner_lag
		) SELECT ?, ?, 'live:eip155:canonical:v1', 11, id, block_hash, 1, 1, 10, block_hash, 10, block_hash,
		         now(), now(), false, 0
		    FROM chain_blocks WHERE blockchain_id = ? AND position = 10`, uuid.New(), network, network)
	return db, network
}

// One head or slot more than a day of blocks past the scanner is refused by name and stores nothing, so the wallet's
// honest readings, a day ahead included, still apply.
func TestAHeadADayPastTheScannerIsRefusedByName(t *testing.T) {
	const scanned = 10
	for name, family := range map[string]struct {
		day    int64
		reader func(head int64) depositrecon.Reader
		stored int64
	}{
		"tron": {28_800, func(head int64) depositrecon.Reader { return Tron(&tronNode{heads: []int64{9, head}}) },
			scanned + 28_800 + treasuryreaders.TronBackendLagBlocks},
		"bitcoin": {144, func(head int64) depositrecon.Reader { return Bitcoin(&esplora{tips: []int64{9, head}}) },
			scanned + 144 + bitcoinIndexLagBlocks},
		"solana": {216_000, func(head int64) depositrecon.Reader {
			inner := Solana(&solanaAt{slot: uint64(head)})
			return func(ctx context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
				for i := range wallets {
					wallets[i].Address = "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T"
				}
				return inner(ctx, wallets)
			}
		}, scanned + 216_000},
	} {
		t.Run(name, func(t *testing.T) {
			db, network := seedDueWallet(t)
			run := func(head int64) (err error) {
				testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					err = depositrecon.Run(context.Background(), runtime, network, family.reader(head))
				})
				return err
			}
			position := func() (at int64) {
				if err := db.Raw(`SELECT COALESCE(max(to_position), -1) FROM deposit_balance_readings`).Row().Scan(&at); err != nil {
					t.Fatal(err)
				}
				return at
			}
			if err := run(scanned + family.day + 1); !errors.Is(err, depositrecon.ErrReadingAheadOfScanner) || position() != -1 {
				t.Fatalf("a head a day and a block ahead: %v, stored at %d; want it refused by name", err, position())
			}
			testutil.MustExec(t, db, `UPDATE deposit_balance_read_failures SET failed_at = now() - interval '1 hour'`)
			if err := run(scanned + family.day); err != nil || position() != family.stored {
				t.Fatalf("a head a day ahead: %v, stored at %d; want %d", err, position(), family.stored)
			}
		})
	}
}
