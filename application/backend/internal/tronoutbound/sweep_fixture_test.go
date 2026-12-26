package tronoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"strconv"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	tronwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/wallet"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
)

const (
	// The planner's native sweep cap at 1,000 sun a byte: the bandwidth alone.
	nativeSweepCapSun = NativeTransferBandwidthBytes * 1_000
	// A token sweep's cap: its fee limit's room and the bandwidth beside it.
	tokenSweepCapSun = 2_000_000
)

// The adoption fixture's network, its native asset swept by policy, with deposit wallets whose keys
// depositKeysTestMnemonic derives. Its payout waits out of the way.
type sweepFixture struct {
	adoptionFixture
	generator *keywallet.BIPKeyGenerator
}

func newSweepFixture(t *testing.T) sweepFixture {
	t.Helper()
	f := newAdoptionFixture(t)
	f.park(t, f.withdrawalID)
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	f.keys = keys
	sweeps := sweepFixture{adoptionFixture: f, generator: generator}
	sweeps.sweepable(t, f.assetID)
	return sweeps
}

func (f sweepFixture) sweepable(t *testing.T, asset uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
		       changed_by, change_reason)
		VALUES (?, ?, 0.000001, 0, 'tron-sweep-test', 'test')`, asset, f.blockchainID)
}

// A token the treasury neither pays out nor holds a payout of, swept by policy.
func (f sweepFixture) sweepableToken(t *testing.T) trc20Payout {
	t.Helper()
	token := f.seedTRC20Payout(t)
	f.park(t, token.withdrawalID)
	f.sweepable(t, token.assetID)
	return token
}

// The deposit wallet at index, recorded as the wallet manager derives it.
func (f sweepFixture) depositWallet(t *testing.T, index uint32) (uuid.UUID, string) {
	t.Helper()
	return f.recordWallet(t, index, f.generator.GetDerivationPath(195, 0, 0, index), f.addressAt(t, index))
}

func (f sweepFixture) addressAt(t *testing.T, index uint32) string {
	t.Helper()
	private, err := f.generator.CreatePrivateKey(195, 0, 0, index)
	if err != nil {
		t.Fatal(err)
	}
	return tronwallet.NewTronWallet(private).GetAddress().String()
}

// Adds amount to the asset's posted ledger balance, as an operator adjustment would.
func (f sweepFixture) credit(t *testing.T, asset uuid.UUID, amount string) {
	t.Helper()
	audit := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
		       created_at)
		SELECT ?, 'system', 'tron-sweep-test', 'tron.balance.adjust', 'ledger_account', id::text, '{}'::jsonb,
		       now(), now()
		  FROM ledger_accounts WHERE chain_asset_id = ?`, audit, asset)
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) SELECT gen_random_uuid(), id, blockchain_id, chain_asset_id, 'credit', ?::numeric, 'adjustment',
		         'operator_adjustment', ?, 'tron-sweep-test', now(), now()
		    FROM ledger_accounts WHERE chain_asset_id = ?`, amount, audit, asset)
}

func (f sweepFixture) recordWallet(t *testing.T, index uint32, path, address string) (uuid.UUID, string) {
	t.Helper()
	wallet := uuid.New()
	testutil.SeedCustodyRoot(t, f.db, uuid.New(), f.blockchainID, f.signer.Address())
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, derivation_index, derivation_path, meta_id, created_at, updated_at)
		SELECT ?, ?, ?, ?, meta.id, now(), now() FROM wallet_meta AS meta WHERE meta.blockchain_id = ?`,
		wallet, address, index, path, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		       actual_address_type, address, status, history_sync_status, requested_by)
		VALUES (?, ?, ?, ?, 'default', ?, 'active', 'pending',
		        'tron-sweep-test')`, wallet, f.blockchainID, wallet, "sweep-"+wallet.String()[:8], address)
	return wallet, address
}

type sweepRow struct {
	asset, wallet   uuid.UUID
	address, amount string
	maxFee          int64
	after           *uuid.UUID
}

// A queued sweep to the bound treasury, as the planner writes it.
func (f sweepFixture) sweep(t *testing.T, db *gorm.DB, row sweepRow) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, max_attempts, requested_by, created_at, updated_at
		) SELECT ?, asset.blockchain_id, asset.id, 'sweep', ?, ?, ?, ?,
		         ?::numeric, 'address', ?, 'normal', 'queued', clock_timestamp(), 20, 'tron-sweep-test',
		         clock_timestamp(), clock_timestamp()
		    FROM chain_assets AS asset WHERE asset.id = ?`,
		id, row.wallet, row.address, row.maxFee, row.after, row.amount, f.signer.Address(), row.asset)
	return id
}

// A gas top-up of gas TRX to the deposit and the token sweep waiting on it, committed together as the planner does.
func (f sweepFixture) toppedUpSweep(
	t *testing.T, token, wallet uuid.UUID, deposit, gas, amount string,
) (topUp, sweep uuid.UUID) {
	t.Helper()
	topUp = uuid.New()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, max_attempts, requested_by, created_at,
				updated_at
			) SELECT ?, asset.blockchain_id, asset.id, 'gas_top_up', ?::numeric,
			         'address', ?, 'normal', 'queued', clock_timestamp(), 10, 'tron-sweep-test', clock_timestamp(),
			         clock_timestamp()
			    FROM chain_assets AS asset WHERE asset.id = ?`, topUp, gas, deposit, f.assetID)
		sweep = f.sweep(t, tx, sweepRow{asset: token, wallet: wallet, address: deposit, amount: amount,
			maxFee: tokenSweepCapSun, after: &topUp})
		return nil
	}); err != nil {
		t.Fatalf("queue the gas top-up and its sweep: %v", err)
	}
	return topUp, sweep
}

// Answers each address its own: TRX and the token at the head, and whether the token refuses its sender.
type sweepNode struct {
	trx, tokens map[string]int64
	refuses     map[string]bool
	prices      *FeePrices
	readErr     error
	// A simulation the node did not answer.
	simulateErr error
	// A send's error: unknown outcome.
	sendErr error
	sends   int
	senders []string
	// Runs at each simulation, before it answers.
	onSimulate func()
}

func (n *sweepNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return &api.BlockExtention{
		Blockid:     make([]byte, 32),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 7}},
	}, nil
}

func (n *sweepNode) BroadcastRaw(context.Context, []byte) (bool, string, error) {
	n.sends++
	if n.sendErr != nil {
		return false, "", n.sendErr
	}
	return true, "SUCCESS", nil
}

func (n *sweepNode) AccountBalanceAtHead(_ context.Context, address string) (*big.Int, error) {
	return big.NewInt(n.trx[address]), n.readErr
}

func (n *sweepNode) TRC20BalanceAtHead(_ context.Context, _, holder string) (*big.Int, error) {
	return big.NewInt(n.tokens[holder]), n.readErr
}

func (n *sweepNode) SimulateTRC20Transfer(_ context.Context, owner, _ string, _ []byte) (Energy, error) {
	n.senders = append(n.senders, owner)
	if n.onSimulate != nil {
		n.onSimulate()
	}
	if n.simulateErr != nil {
		return Energy{}, n.simulateErr
	}
	if n.refuses[owner] {
		return Energy{}, ErrTransferRefused
	}
	return stubEnergy, nil
}

func (n *sweepNode) FeePricesAtHead(context.Context) (FeePrices, error) {
	if n.prices == nil {
		return stubPrices, nil
	}
	return *n.prices, nil
}

func (n *sweepNode) EnergyFactor(context.Context, string) (int64, error) { return 0, nil }

func (f sweepFixture) sweepWorker(
	t *testing.T, store *Store, node Node, absence AbsenceWitness, window time.Duration,
) *SweepWorker {
	t.Helper()
	worker, err := NewSweepWorker(store, node, f.keys, WorkerConfig{
		Owner: "tron-sweep", NetworkIDs: f.networks(), LeaseDuration: window + time.Second, ExpirationWindow: window,
		FeeLimitSun: treasuryFeeLimitSun, ProviderID: "tron-node", Absence: absence,
	})
	if err != nil {
		t.Fatalf("build the sweep worker: %v", err)
	}
	return worker
}

// The sweep instance as it runs in production: as fiatless_runtime, under the payout's 60 s window.
func (f sweepFixture) sweepAsRuntime(t *testing.T, node Node, run func(worker *SweepWorker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		run(f.sweepWorker(t, store, node, agreeingTronscan{}, ExpirationWindow))
	})
}

func (f sweepFixture) sweepCycle(t *testing.T, node Node) {
	t.Helper()
	f.sweepAsRuntime(t, node, func(worker *SweepWorker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a sweep cycle: %v", err)
		}
	})
}

const sweepState = `
	SELECT status || ' ' || COALESCE(failure_code, '-') || ' ' || COALESCE(last_error, '-')
	    || ' attempts=' || attempt_count
	    || ' intents=' || (SELECT count(*) FROM signed_transaction_intents AS intent WHERE intent.withdrawal_id = w.id)
	    || ' holds=' || COALESCE((SELECT string_agg(hold.purpose || ':' || trim_scale(hold.amount), ','
	                                                ORDER BY hold.purpose)
	                                FROM withdrawal_reservations AS hold
	                               WHERE hold.withdrawal_id = w.id AND hold.status = 'active'), '-')
	  FROM withdrawals AS w WHERE w.id = ?`

// What the newest transaction the withdrawal signed pays, read back from its stored bytes: their hash is the row's, and
// from signed it.
func (f adoptionFixture) signed(t *testing.T, withdrawalID uuid.UUID, from string) SignedTransaction {
	t.Helper()
	var row struct {
		Wire []byte `gorm:"column:signed_transaction_bytes"`
		Hash string `gorm:"column:tx_hash"`
	}
	if err := f.db.Raw(`
		SELECT signed_transaction_bytes, tx_hash
		  FROM signed_transaction_intents WHERE withdrawal_id = ? ORDER BY signing_generation DESC LIMIT 1`,
		withdrawalID).Scan(&row).Error; err != nil {
		t.Fatalf("read the signed intent: %v", err)
	}
	var stored core.Transaction
	if err := proto.Unmarshal(row.Wire, &stored); err != nil {
		t.Fatalf("decode the stored bytes: %v", err)
	}
	body, err := proto.Marshal(stored.RawData)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(body)
	if len(stored.Signature) != 1 || len(stored.RawData.Contract) != 1 || tronHash(digest[:]) != row.Hash {
		t.Fatalf("the stored bytes are not the row's transaction %s", row.Hash)
	}
	if err := verifyRecoveredSender(digest[:], stored.Signature[0], from); err != nil {
		t.Fatalf("the stored bytes are not a transaction %s signed: %v", from, err)
	}

	address := func(raw []byte) string {
		parsed, err := tronaddress.NewTronAddressFromBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.String()
	}
	pays := Parameters{FeeLimitSun: stored.RawData.FeeLimit}
	contract := stored.RawData.Contract[0]
	switch contract.Type {
	case core.Transaction_Contract_TransferContract:
		var transfer core.TransferContract
		if err := contract.Parameter.UnmarshalTo(&transfer); err != nil {
			t.Fatal(err)
		}
		pays.DestinationAddress, pays.AmountSun = address(transfer.ToAddress), strconv.FormatInt(transfer.Amount, 10)
	case core.Transaction_Contract_TriggerSmartContract:
		var call core.TriggerSmartContract
		if err := contract.Parameter.UnmarshalTo(&call); err != nil {
			t.Fatal(err)
		}
		// transfer(address,uint256): the selector, the recipient's 20 bytes in a word, the amount.
		if len(call.Data) != 68 || hex.EncodeToString(call.Data[:4]) != trc20TransferSelector {
			t.Fatalf("the stored call is no transfer: %x", call.Data)
		}
		token := address(call.ContractAddress)
		pays.ContractAddress = &token
		pays.DestinationAddress = address(append([]byte{0x41}, call.Data[16:36]...))
		pays.AmountSun = new(big.Int).SetBytes(call.Data[36:]).String()
	default:
		t.Fatalf("the stored contract is a %s", contract.Type)
	}
	return SignedTransaction{parameters: pays}
}
