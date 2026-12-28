package sweeps

import (
	"context"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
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

// One network of a family as the planner meets it: its native coin and, where the family has one, a token.
type plannerSeed struct {
	name, namespace, reference, chainCode, network, stream string
	protocol                                               chainhash.Protocol
	nativeDecimals, coinType                               int
	treasury, token, tokenKey                              string
	tokenStandard                                          models.AssetStandard
	tokenDecimals                                          int
	address                                                func(int) string
	// What the ledger's native account holds; "1000" when empty.
	fund string
}

func evmPlannerSeed() plannerSeed {
	return plannerSeed{name: "ethereum", namespace: EIP155Profile.Namespace, reference: "11155111",
		chainCode: "evm-11155111", network: string(models.EthereumTestnetSepolia), stream: EIP155Profile.CheckpointStream,
		protocol: chainhash.EVM, nativeDecimals: 18, coinType: 60, treasury: "0x" + strings.Repeat("7a", 20),
		token: "0x" + strings.Repeat("33", 20), tokenKey: "evm:erc20:0x" + strings.Repeat("33", 20),
		tokenStandard: models.AssetStandardEVMERC20, tokenDecimals: 6,
		address: func(i int) string { return fmt.Sprintf("0x%040x", i+1) }}
}

func tronPlannerSeed() plannerSeed {
	return plannerSeed{name: "tron", namespace: TronProfile.Namespace, reference: "0xcd8690dc", chainCode: "tron",
		network: string(models.TronTestnetNile), stream: TronProfile.CheckpointStream, protocol: chainhash.Tron,
		nativeDecimals: 6, coinType: 195, treasury: tronTreasury, token: tronToken, tokenKey: "tron:trc20:" + tronToken,
		tokenStandard: models.AssetStandardTronTRC20, tokenDecimals: 6,
		address: func(i int) string { return fmt.Sprintf("TDeposit%026d", i+1) }}
}

func solanaPlannerSeed() plannerSeed {
	return plannerSeed{name: "solana", namespace: SolanaProfile.Namespace, reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		chainCode: "solana", network: string(models.SolanaDevnet), stream: SolanaProfile.CheckpointStream,
		protocol: chainhash.Solana, nativeDecimals: 9, coinType: 501, treasury: "Treasury" + strings.Repeat("1", 36),
		token:         "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU",
		tokenKey:      "solana:TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA:4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU",
		tokenStandard: models.AssetStandardSolanaSPL, tokenDecimals: 6, address: func(i int) string { return fmt.Sprintf("Deposit%037d", i+1) }}
}

func xrplPlannerSeed() plannerSeed {
	return plannerSeed{name: "xrpl", namespace: XRPLProfile.Namespace, reference: "1", chainCode: "xrpl",
		network: string(models.XRPLTestnet), stream: XRPLProfile.CheckpointStream, protocol: chainhash.XRPL,
		nativeDecimals: 6, coinType: 144, treasury: "rTreasury" + strings.Repeat("1", 20),
		address: func(i int) string { return fmt.Sprintf("rDeposit%020d", i+1) }}
}

type plannerFixture struct {
	seed           plannerSeed
	db, runtime    *gorm.DB
	network        uuid.UUID
	native, token  uuid.UUID
	meta, policyID uuid.UUID
	blockID        uuid.UUID
	blockHash      string
	wallets        int
}

// A network ready for its sweeps: provisioned, its treasury bound, a healthy scanner one block past the confirmed one,
// a native policy (and a token one), and native funds the ledger can hold fees from.
func newPlannerFixture(t *testing.T, seed plannerSeed) *plannerFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	code := seed.chainCode
	if seed.namespace != EIP155Profile.Namespace {
		code += "-" + suffix
	}
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, ?, 'NAT')`,
		coinID, seed.name+"-"+suffix, seed.name)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, ?, 'NAT', ?, true)`, chainID, code, seed.name, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, ?, 'NAT', ?)`,
		network, chainID, seed.name+" planner test", seed.network)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: seed.namespace, Reference: seed.reference,
		NativeDecimals: seed.nativeDecimals, RequiredConfirmations: 1, ProvisioningReason: "planner test",
		VerificationSource: "test",
	}}, "planner-test"); err != nil {
		t.Fatalf("provision %s: %v", seed.name, err)
	}
	f := &plannerFixture{seed: seed, db: db, network: network,
		native: provisioning.DeriveCanonicalAssetID(network, "native"), meta: uuid.New()}
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
		       main_derivation_path, activated_at, created_by, change_reason)
		VALUES (?, 'planner-test', 'bip44', ?, ?, 'm/0', now(), 'planner-test', 'test')`,
		network, seed.coinType, seed.treasury)
	testutil.SeedCustodyRoot(t, db, f.meta, network, seed.treasury)
	var head struct {
		PolicyID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := db.Raw(`SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?`, network).
		Scan(&head).Error; err != nil || head.PolicyID == uuid.Nil {
		t.Fatalf("read the confirmation policy: %v", err)
	}
	f.policyID = head.PolicyID
	f.blockID, f.blockHash = uuid.New(), f.hash(t, chainhash.Block, "ab")
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status,
		       created_at, updated_at)
		VALUES (?, ?, 1, ?, ?, now(), 'canonical', now(), now())`,
		f.blockID, network, f.blockHash, f.hash(t, chainhash.Block, "cd"))
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, allowlist_revision, version, next_position,
		       last_block_id, last_block_hash, observed_position, observed_hash, node_heads_observed_at,
		       last_successful_scan_at, scanner_stale, scanner_lag, created_at, updated_at)
		VALUES (?, ?, ?, 1, 1, 2, ?, ?, 1, ?, now(), now(), false, 0, now(), now())`,
		uuid.New(), network, seed.stream, f.blockID, f.blockHash, f.blockHash)
	f.policy(t, f.native, "0.000001", "0")
	if seed.token != "" {
		f.token = provisioning.DeriveCanonicalAssetID(network, seed.tokenKey)
		identity := "contract_address"
		if seed.tokenStandard == models.AssetStandardSolanaSPL {
			identity = "mint"
		}
		tokenCoin := uuid.New()
		testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tether', 'USDT')`,
			tokenCoin, "usdt-"+suffix)
		testutil.MustExec(t, db, `
			INSERT INTO chain_assets (id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity,
			       registered_revision, state, deposit_enabled, withdraw_enabled, verified_position)
			VALUES (?, ?, ?, ?, ?, 'atomic_integer', ?, jsonb_build_object(?::text, ?::text), 1, 'active', true, true, 0)`,
			f.token, network, tokenCoin, seed.tokenKey, seed.tokenStandard,
			seed.tokenDecimals, identity, seed.token)
		f.policy(t, f.token, "1", "0")
	}
	if seed.fund == "" {
		seed.fund = "1000"
	}
	f.fund(t, seed.fund)
	f.runtime = runtimeConnection(t, db)
	return f
}

func mustProfile(t *testing.T, namespace string) ProtocolProfile {
	t.Helper()
	profile, err := ProfileFor(namespace)
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

// The connection the binary opens: no grant the planner lacks is hidden behind the schema owner's.
func runtimeConnection(t *testing.T, db *gorm.DB) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return runtime
}

func (f *plannerFixture) hash(t *testing.T, spell func(chainhash.Protocol, string) (string, error), fill string) string {
	t.Helper()
	raw := strings.Repeat(fill, 64/len(fill))
	spelled, err := spell(f.seed.protocol, raw)
	if err != nil {
		// Solana's transaction is named by its 64-byte signature.
		spelled, err = spell(f.seed.protocol, raw+raw)
	}
	if err != nil {
		t.Fatal(err)
	}
	return spelled
}

func (f *plannerFixture) policy(t *testing.T, asset uuid.UUID, minimum, retain string) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount, changed_by,
		       change_reason)
		VALUES (?, ?, ?::numeric, ?::numeric, 'planner-test', 'test')
		ON CONFLICT (chain_asset_id) DO UPDATE
		   SET minimum_sweep_amount = EXCLUDED.minimum_sweep_amount, retain_amount = EXCLUDED.retain_amount`,
		asset, f.network, minimum, retain)
}

// Every other asset's policy off: a pass plans asset alone at addresses that accept every asset.
func (f *plannerFixture) sweepOnly(t *testing.T, asset uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false
		WHERE blockchain_id = ? AND chain_asset_id <> ?`, f.network, asset)
}

// The ledger's native account, posted by an operator: what every plan's fees and top-up come out of.
func (f *plannerFixture) fund(t *testing.T, amount string) {
	t.Helper()
	account, audit := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, metadata)
		VALUES (?, ?, ?, '{"planner_test":true}'::jsonb)
		ON CONFLICT DO NOTHING`, account, f.network, f.native)
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
		       created_at)
		VALUES (?, 'system', 'planner-test', 'planner.balance.seed', 'ledger_account', ?, '{}'::jsonb, now(), now())`,
		audit, account.String())
	testutil.MustExec(t, f.db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction,
		       amount, role, source_type, audit_event_id, created_by, effective_at, created_at)
		SELECT ?, account.id, ?, ?, 'credit', ?::numeric, 'adjustment', 'operator_adjustment', ?, 'planner-test',
		       now(), now()
		  FROM ledger_accounts AS account WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		uuid.New(), f.network, f.native, amount, audit, f.network, f.native)
}

// A fresh deposit wallet, its history certified.
func (f *plannerFixture) wallet(t *testing.T) (uuid.UUID, string) {
	t.Helper()
	f.wallets++
	address, row, deposit := f.seed.address(f.wallets), uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`, row, address, f.meta, f.wallets, fmt.Sprintf("m/%d", f.wallets))
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		       actual_address_type, address, status, history_sync_status, history_sync_completed_at, requested_by, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'seeded', ?, 'active', 'completed', now(), 'planner-test',
		        now() - interval '1 minute', now())`, deposit, f.network, row, "planner-"+address, address)
	return deposit, address
}

// A confirmed transfer of amount (display units) to the wallet, in the confirmed block, past the worker's late pass.
func (f *plannerFixture) credit(t *testing.T, deposit uuid.UUID, asset uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	var wallet struct {
		ID      uuid.UUID `gorm:"column:wallet_id"`
		Address string    `gorm:"column:address"`
	}
	if err := f.db.Raw(`SELECT wallet_id, address FROM deposit_wallets WHERE id = ?`, deposit).Scan(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	key := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	transaction, event := uuid.New(), uuid.New()
	hash := f.hash(t, chainhash.Transaction, key)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
		       inclusion_block_hash, state, effective_policy_id, effective_policy_version,
		       required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		       confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at)
		VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, 1, 1, 1, 0, 100, now(), now(), false, now(), now())`,
		transaction, f.network, hash, f.blockID, f.blockHash, f.policyID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, event_kind,
		       source, status, finality, allowlist_revision, event_time, created_at, updated_at, chain_transaction_id)
		VALUES (?, ?, ?, 1, ?, ?, ?, 'transfer', 'node', 'canonical', 'finalized', 1, now(), now(), now(), ?)`,
		event, f.network, f.blockID, f.blockHash, "planner-"+key, hash, transaction)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id,
		       address, amount, raw_amount, kind, created_at)
		VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?::numeric, ?, 'balance_delta', now())`,
		uuid.New(), f.network, event, "planner-effect-"+key, asset, wallet.ID, wallet.Address, amount, amount)
	testutil.MustExec(t, f.db, `DELETE FROM late_work_transactions WHERE chain_transaction_id = ?`, transaction)
	return transaction
}

func (f *plannerFixture) planner(t *testing.T, family Family, options ...PlannerOption) *Planner {
	t.Helper()
	refresh := func(context.Context) error { return nil }
	planner, err := NewPlanner(f.runtime, refresh, "planner-test", map[uuid.UUID]Family{f.network: family}, options...)
	if err != nil {
		t.Fatal(err)
	}
	return planner
}

// The seed's family over a node that shows these atomic balances, by address.
func (f *plannerFixture) family(native, tokens map[string]*big.Int) Family {
	switch f.seed.name {
	case "ethereum":
		node := newPlannerEVMNode(f.seed.treasury)
		for address, balance := range native {
			node.native[common.HexToAddress(address)] = balance
		}
		for address, balance := range tokens {
			node.tokens[common.HexToAddress(address)] = balance
		}
		return f.evmFamily(node)
	case "tron":
		node := newPlannerTronNode()
		node.trx, node.tokens = native, tokens
		return f.tronFamily(node)
	case "solana":
		return f.solanaFamily(&plannerSolanaNode{reference: f.seed.reference, lamports: native, tokens: tokens})
	}
	accounts := map[string]XRPLAccount{f.seed.treasury: {BalanceDrops: 50_000_000}}
	for address, balance := range native {
		accounts[address] = XRPLAccount{BalanceDrops: balance.Int64(), ReserveBaseDrops: 1_000_000,
			ReserveIncrementDrops: 200_000}
	}
	return f.xrplFamily(&plannerXRPLNode{reference: f.seed.reference, accounts: accounts})
}

// One withdrawals row as the planner writes it.
type plannedRow struct {
	ID          uuid.UUID  `gorm:"column:id"`
	Kind        string     `gorm:"column:kind"`
	Asset       uuid.UUID  `gorm:"column:chain_asset_id"`
	Wallet      *uuid.UUID `gorm:"column:source_wallet_id"`
	Source      *string    `gorm:"column:source_address"`
	Destination string     `gorm:"column:destination_address"`
	Atomic      string     `gorm:"column:atomic"`
	MaxFee      *string    `gorm:"column:max_fee"`
	After       *uuid.UUID `gorm:"column:after_withdrawal_id"`
	Status      string     `gorm:"column:status"`
	Attempts    int        `gorm:"column:max_attempts"`
}

func (f *plannerFixture) rows(t *testing.T) []plannedRow {
	t.Helper()
	var rows []plannedRow
	if err := f.db.Raw(`
		SELECT withdrawal.id, withdrawal.kind, withdrawal.chain_asset_id, withdrawal.source_wallet_id,
		       withdrawal.source_address, withdrawal.destination_address,
		       (withdrawal.amount * power(10::numeric, asset.decimals))::numeric(78, 0)::text AS atomic,
		       withdrawal.max_fee_atomic::text AS max_fee, withdrawal.after_withdrawal_id, withdrawal.status,
		       withdrawal.max_attempts
		  FROM withdrawals AS withdrawal JOIN chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
		 WHERE withdrawal.blockchain_id = ? ORDER BY withdrawal.created_at, withdrawal.kind`, f.network).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f *plannerFixture) verdict(t *testing.T, deposit, asset uuid.UUID) string {
	t.Helper()
	var verdict string
	if err := f.db.Raw(`SELECT verdict FROM sweep_verdicts WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
		deposit, asset).Scan(&verdict).Error; err != nil {
		t.Fatal(err)
	}
	return verdict
}

// A revert as a node reports it: evmoutbound.IsTokenRefusal reads the code.
type revert struct{}

func (revert) Error() string  { return "execution reverted" }
func (revert) ErrorCode() int { return 3 }

// An EVM node with balances by address; the treasury's own transfer or a source's can be refused.
type plannerEVMNode struct {
	fakeEVMNode
	native, tokens            map[common.Address]*big.Int
	refuseSource, refuseOwner bool
	treasury                  common.Address
	reads, prices             int
	// Addresses that hold code: an EIP-7702 delegated deposit, say.
	code map[common.Address]bool
}

func newPlannerEVMNode(treasury string) *plannerEVMNode {
	return &plannerEVMNode{chainID: 11155111, gasPrice: 20, nativeGas: 21_000,
		tokenGas: 50_000, newHolderGas: 65_000, native: map[common.Address]*big.Int{},
		tokens: map[common.Address]*big.Int{}, treasury: common.HexToAddress(treasury), code: map[common.Address]bool{}}
}

func (n *plannerEVMNode) CodeAtCanonicalHash(_ context.Context, address common.Address, _ common.Hash) ([]byte, error) {
	n.prices++
	if n.code[address] {
		return []byte{0xef, 0x01, 0x00}, nil
	}
	return []byte{}, nil
}

func balanceOf(balances map[common.Address]*big.Int, address common.Address) *big.Int {
	if balance, ok := balances[address]; ok {
		return balance
	}
	return new(big.Int)
}

func (n *plannerEVMNode) BalanceAtCanonicalHash(_ context.Context, address common.Address, _ common.Hash) (*big.Int, error) {
	n.reads++
	return balanceOf(n.native, address), nil
}

func (n *plannerEVMNode) ERC20BalanceAtCanonicalHash(
	_ context.Context, holder, _ common.Address, _ common.Hash,
) (*big.Int, error) {
	n.reads++
	return balanceOf(n.tokens, holder), nil
}

func (n *plannerEVMNode) CallAtCanonicalHash(ctx context.Context, call ethereum.CallMsg, block common.Hash) (
	[]byte, error,
) {
	if call.From == n.treasury && n.refuseOwner || call.From != n.treasury && n.refuseSource {
		return nil, revert{}
	}
	return n.fakeEVMNode.CallAtCanonicalHash(ctx, call, block)
}

func (n *plannerEVMNode) EstimateGasAtCanonicalHash(ctx context.Context, call ethereum.CallMsg, block common.Hash) (
	uint64, error,
) {
	if len(call.Data) > 0 && call.From != n.treasury && n.refuseSource {
		return 0, revert{}
	}
	return n.fakeEVMNode.EstimateGasAtCanonicalHash(ctx, call, block)
}

func (f *plannerFixture) evmFamily(node *plannerEVMNode) EVMFamily {
	network := evmNetwork()
	network.BlockchainID = f.network
	return EVMFamily{Node: node, Network: network}
}

// A Tron node with balances by address; a source's or the treasury's own token transfer can be refused.
type plannerTronNode struct {
	*fakeTronNode
	trx, tokens               map[string]*big.Int
	refuseSource, refuseOwner bool
	treasury                  string
}

func newPlannerTronNode() *plannerTronNode {
	return &plannerTronNode{fakeTronNode: newFakeTronNode(), trx: map[string]*big.Int{}, tokens: map[string]*big.Int{},
		treasury: tronTreasury}
}

func (n *plannerTronNode) AccountBalanceAtHead(_ context.Context, address string) (*big.Int, error) {
	return balanceOfText(n.trx, address), nil
}

func (n *plannerTronNode) TRC20BalanceAtHead(_ context.Context, _, holder string) (*big.Int, error) {
	return balanceOfText(n.tokens, holder), nil
}

func (n *plannerTronNode) EstimateEnergyAtHead(ctx context.Context, owner, contract string, data []byte) (
	tronoutbound.Energy, error,
) {
	if owner == n.treasury && n.refuseOwner || owner != n.treasury && n.refuseSource {
		return tronoutbound.Energy{}, tronoutbound.ErrTransferRefused
	}
	return n.fakeTronNode.EstimateEnergyAtHead(ctx, owner, contract, data)
}

func balanceOfText(balances map[string]*big.Int, address string) *big.Int {
	if balance, ok := balances[address]; ok {
		return balance
	}
	return new(big.Int)
}

func (f *plannerFixture) tronFamily(node *plannerTronNode) TronFamily {
	return TronFamily{Node: node, Network: ReferenceNetwork{BlockchainID: f.network, Reference: f.seed.reference}}
}

type plannerSolanaNode struct {
	fakeSolanaNode
	lamports, tokens map[string]*big.Int
	// The fee payer; nil holds a thousand SOL.
	treasury *solanaoutbound.TreasuryBalance
	// Owners whose associated token account the issuer froze, the treasury among them.
	frozen     map[string]bool
	tokenReads int
}

// As the read node answers a frozen account: unusable, never the node's read error.
func (n *plannerSolanaNode) frozenAccount(owner string) error {
	if n.frozen[owner] {
		return fmt.Errorf("%w: it is frozen", solanaoutbound.ErrDestinationAccountUnusable)
	}
	return nil
}

func (n *plannerSolanaNode) TokenAccountRentLamports(ctx context.Context, owner, mint string) (int64, error) {
	if err := n.frozenAccount(owner); err != nil {
		return 0, err
	}
	return n.fakeSolanaNode.TokenAccountRentLamports(ctx, owner, mint)
}

func (n *plannerSolanaNode) Treasury(context.Context, string) (solanaoutbound.TreasuryBalance, error) {
	if n.treasury == nil {
		return solanaoutbound.TreasuryBalance{Lamports: 1_000_000_000_000, RentExemptLamports: 890_880}, nil
	}
	return *n.treasury, nil
}

func (n *plannerSolanaNode) LamportBalanceAtHead(_ context.Context, address string) (*big.Int, error) {
	return balanceOfText(n.lamports, address), nil
}

func (n *plannerSolanaNode) SPLBalanceAtHead(_ context.Context, owner, _ string) (*big.Int, error) {
	n.tokenReads++
	if err := n.frozenAccount(owner); err != nil {
		return nil, err
	}
	return balanceOfText(n.tokens, owner), nil
}

func (n *plannerSolanaNode) SPLBalanceHeld(_ context.Context, owner, _ string) (*big.Int, error) {
	return balanceOfText(n.tokens, owner), nil
}

func (f *plannerFixture) solanaFamily(node *plannerSolanaNode) SolanaFamily {
	return SolanaFamily{Node: node, Network: ReferenceNetwork{BlockchainID: f.network, Reference: f.seed.reference},
		LamportsPerSignature: 5_000}
}

type plannerXRPLNode struct {
	reference string
	accounts  map[string]XRPLAccount
}

func (n *plannerXRPLNode) NetworkReference(context.Context) (string, error) { return n.reference, nil }

func (n *plannerXRPLNode) XRPLAccountAtValidatedLedger(_ context.Context, address string) (XRPLAccount, error) {
	account, ok := n.accounts[address]
	if !ok {
		return XRPLAccount{}, xrploutbound.ErrAccountNotFound
	}
	return account, nil
}

func (f *plannerFixture) xrplFamily(node *plannerXRPLNode) XRPLFamily {
	return XRPLFamily{Node: node, Network: ReferenceNetwork{BlockchainID: f.network, Reference: f.seed.reference},
		FeeDrops: 12}
}

// One queued row as the planner writes it, on tx; a sweep leaves wallet's address for the treasury.
func (f *plannerFixture) move(t *testing.T, tx *gorm.DB, kind string, asset, wallet uuid.UUID, after *uuid.UUID) uuid.UUID {
	t.Helper()
	var address string
	if err := f.db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, wallet).Scan(&address).Error; err != nil {
		t.Fatal(err)
	}
	id, source, destination, maxFee := uuid.New(), &wallet, f.seed.treasury, "1000"
	sourceAddress, fee := &address, &maxFee
	if kind == "gas_top_up" {
		source, sourceAddress, fee, destination = nil, nil, nil, address
	}
	testutil.MustExec(t, tx, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, source_wallet_id,
		       source_address, max_fee_atomic, after_withdrawal_id, amount, destination_type,
		       destination_address, fee_policy, status, next_attempt_at, max_attempts, requested_by)
		VALUES (?, ?, ?, ?, ?, ?, ?::numeric, ?, 1, 'address', ?, 'normal', 'queued', now(), 20, 'planner-test')`,
		id, f.network, asset, kind, source, sourceAddress, fee, after, destination)
	return id
}

// Ends a queued row as a lane would: failed, its reason named.
func (f *plannerFixture) fail(t *testing.T, id uuid.UUID, code string) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', failure_code = ?, failure_message = 'planner test',
		       next_attempt_at = NULL, completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?`, code, id)
}

func (f *plannerFixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// Polls until a session of the runtime role waits on a lock: the loser of a race is then really racing.
func waitForLockWait(t *testing.T, runtime *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := runtime.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND pid <> pg_backend_pid()`).
			Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the losing planner never waited on the winner's row")
}
