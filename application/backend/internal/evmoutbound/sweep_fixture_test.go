package evmoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/testutil"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	keywallet "fiatless/pkg/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A network's deposit addresses as its wallet manager holds them, by EIP-55 address.
type sweepWallets struct {
	blockchainID uuid.UUID
	wallets      map[string]*ethwallet.EthereumWallet
}

func (m *sweepWallets) GetWallet(address string) (*ethwallet.EthereumWallet, error) {
	if wallet, ok := m.wallets[address]; ok {
		return wallet, nil
	}
	return nil, errors.New("no such deposit wallet")
}

func (*sweepWallets) GetMainWallet() (*ethwallet.EthereumWallet, error) {
	return nil, errors.New("the sweep instance holds no treasury key")
}

func (m *sweepWallets) GetBlockchainID() uuid.UUID { return m.blockchainID }

// The preparation network with a confirmed chain, a sweep policy on both assets, a funded native account and deposit
// keys derived from the test mnemonic.
type sweepFixture struct {
	preparationFixture
	keys      *DepositKeys
	wallets   *sweepWallets
	generator *keywallet.BIPKeyGenerator
	// The bound treasury, EIP-55 as bound.
	treasury string
	metaID   uuid.UUID
	hashes   map[int64]common.Hash
}

// A deposit wallet: its address, EIP-55 as recorded, and its key's path.
type sweepSource struct {
	walletID uuid.UUID
	address  string
	path     string
}

func (source sweepSource) lower() string { return strings.ToLower(source.address) }

func seedSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	f := &sweepFixture{preparationFixture: seedPreparationFixture(t)}
	f.hashes = confirmPayoutChain(t, f.db, f.blockchainID, 1, proofTip)
	f.treasury = common.HexToAddress(f.signerAddress).Hex()
	for _, asset := range []uuid.UUID{f.nativeAssetID, f.tokenAssetID} {
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_sweep_policies (
				chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, created_by, change_reason
			) VALUES (?, ?, 1, 0, 'evm-sweep-test', 'fixture')`, asset, f.blockchainID)
	}
	fundPreparationAccount(t, f.preparationFixture, f.nativeAssetID, "5")
	f.generator = keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	f.wallets = &sweepWallets{blockchainID: f.blockchainID, wallets: map[string]*ethwallet.EthereumWallet{}}
	keys, err := NewDepositKeys(f.wallets, f.generator, 60)
	if err != nil {
		t.Fatalf("build the deposit keys: %v", err)
	}
	f.keys, f.metaID = keys, uuid.New()
	testutil.MustExec(t, f.db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		f.metaID, f.treasury, f.blockchainID)
	return f
}

// An active deposit wallet at index, its address derived as the custody root derives it.
func (f *sweepFixture) source(t *testing.T, index uint32) sweepSource {
	t.Helper()
	wallet := depositKeysDerivedWallet(t, f.generator, index)
	source := sweepSource{walletID: uuid.New(), address: wallet.GetAddress().Hex(),
		path: fmt.Sprintf("m/44'/60'/0'/0/%d", index)}
	f.wallets.wallets[source.address] = wallet
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, "index", derivation_path, meta_id, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`, source.walletID, source.address, index, source.path, f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, attempt_count, max_attempts, next_attempt_at, completed_at, requested_by)
		VALUES (?, ?, ?, ?, 'default', 'default', ?, 'active', 'pending', 1, 1, NULL, now(), 'evm-sweep-test')`,
		source.walletID, f.blockchainID, source.walletID, "sweep-"+source.walletID.String(), source.address)
	return source
}

// A queued sweep of amount from source to the treasury under maxFee atomic, waiting on after when it names a top-up.
func (f *sweepFixture) sweep(
	t *testing.T, db *gorm.DB, source sweepSource, asset uuid.UUID, amount, maxFee string, after *uuid.UUID,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, amount, raw_amount, destination_type, destination_address, fee_policy,
			status, next_attempt_at, max_attempts, requested_by)
		VALUES (?, ?, ?, 1, 'sweep', ?, ?, ?::numeric, ?, ?::numeric, ?, 'address', ?, 'normal', 'queued',
			clock_timestamp() - INTERVAL '1 minute', 20, 'evm-sweep-test')`,
		id, f.blockchainID, asset, source.walletID, source.address, maxFee, after, amount, amount, f.treasury)
	return id
}

// A gas top-up of gas native to source and the token sweep waiting on it, committed together as the planner does.
func (f *sweepFixture) toppedUpSweep(
	t *testing.T, source sweepSource, gas, tokens, maxFee string,
) (topUp, sweep uuid.UUID) {
	t.Helper()
	topUp = uuid.New()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, kind, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, max_attempts, requested_by)
			VALUES (?, ?, ?, 1, 'gas_top_up', ?::numeric, ?, 'address', ?, 'normal', 'queued',
				clock_timestamp() - INTERVAL '2 minutes', 10, 'evm-sweep-test')`,
			topUp, f.blockchainID, f.nativeAssetID, gas, gas, source.address)
		sweep = f.sweep(t, tx, source, f.tokenAssetID, tokens, maxFee, &topUp)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return topUp, sweep
}

// The sweep instance, as the runtime role: the network's deposit keys and no treasury key.
func (f *sweepFixture) asSweeper(t *testing.T, node NodeRPC, run func(*Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorkerWithConfig(store, WorkerConfig{
			Owner: "evm-sweep-worker", LeaseDuration: 2 * time.Minute, ObservationTimeout: time.Minute,
			BroadcastTimeout: defaultOutboundBroadcastTimeout, RetryDelay: time.Second, ReorgDepth: testReorgDepth,
			Sweeps: true,
		}, map[uuid.UUID]Network{f.blockchainID: {
			Provider: preparationProviderID, Node: node, DepositKeys: f.keys, Policy: testOutboundPolicy(),
		}})
		if err != nil {
			t.Fatal(err)
		}
		run(worker)
	})
}

// What a sweep row shows: status/attempts/last error/intents/active holds/failure.
func sweepState(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	var state string
	if err := db.Raw(`
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
		       COALESCE(failure_code, '-')
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// A node funding a sweep source: native and tokens are what the source holds at every block.
func sweepNode(native, tokens *big.Int) *fakeOutboundNode {
	return &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), native: native, tokens: tokens}
}

func decodeSent(t *testing.T, wire []byte) (*types.Transaction, common.Address) {
	t.Helper()
	var signed types.Transaction
	if err := signed.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if err != nil {
		t.Fatal(err)
	}
	return &signed, sender
}

// The key reference a sweep of source is signed under.
func (source sweepSource) reference() string {
	return outbound.DepositKey{WalletID: source.walletID}.Reference()
}

func ether(units string) *big.Int {
	value, ok := new(big.Int).SetString(units, 10)
	if !ok {
		panic(units)
	}
	return new(big.Int).Mul(value, new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))
}
