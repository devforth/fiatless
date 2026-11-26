package repositories_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	// BSC testnet's count policy on the re-acceptance stack.
	drainRequired    = 12
	drainRevision    = 2
	drainChainLength = 20
	drainDepositAt   = 2
)

type drainFixture struct {
	db            *gorm.DB
	asset         outboundAssetFixture
	world         *drainWorld
	checkpointID  uuid.UUID
	policyID      uuid.UUID
	nativeWallet  models.DepositWallet
	tokenWallet   models.DepositWallet
	scanner       *drainingScanner
	sweeps        *evmsweep.SweepWorker
	confirmations *confirmationworker.Processor
}

// A network shaped like BSC: twelve confirmations, a deposit of native coin on one wallet and of a token on another.
// lock is the row lock the scanner's step holds on the checkpoint.
func newDrainFixture(t *testing.T, period time.Duration, lock string) *drainFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	asset := seedOutboundAssetFixture(t, db)
	ensureSweepFixtureEnabled(t, db, asset)
	f := &drainFixture{
		db: db, asset: asset, world: newDrainWorld(common.HexToHash("0x" + strings.Repeat("1", 64))),
		policyID: seedDrainPolicy(t, db, asset.BlockchainID),
	}
	// Requested under revision 1, before the token revision is adopted, as a live wallet would have been.
	f.nativeWallet = newSweepDepositWallet(t, db, asset)
	f.tokenWallet = newSweepDepositWallet(t, db, asset)
	adoptDrainAllowlist(t, db, asset)
	f.world.advanceHead(drainChainLength)
	f.checkpointID = extendDrainChain(t, db, f.world, asset.BlockchainID)
	f.seedDeposit(t, f.nativeWallet, asset.NativeAssetID, 18, "1")
	f.seedDeposit(t, f.tokenWallet, asset.TokenAssetID, 6, "3")
	f.world.credit(1, sweepTreasuryAddress, false, new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)))
	creditOutboundAccount(t, db, createOutboundAccount(t, db, asset, asset.NativeAssetID),
		testutil.MustParseExactAmount("5"))
	createOutboundAccount(t, db, asset, asset.TokenAssetID)

	decoder, err := chainevm.NewDecoder(
		chainevm.Asset{ChainAssetID: asset.NativeAssetID, Decimals: 18},
		map[string]chainevm.Asset{drainTokenContract: {ChainAssetID: asset.TokenAssetID, Decimals: 6}},
	)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(asset.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	f.scanner = &drainingScanner{
		db: db, world: f.world, blockchainID: asset.BlockchainID, checkpointID: f.checkpointID,
		revision: drainRevision, decoder: decoder, writer: writer,
		lock: lock, period: period, hold: period * 9 / 10,
	}
	t.Cleanup(f.scanner.halt)
	// The production lane's lease and the budgets it derives from it; a quick retry keeps the test short.
	config := evmsweep.SweepTaskConfig{
		Owner: "drain-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100,
		PollInterval: 20 * time.Millisecond,
	}.WorkerConfig()
	f.sweeps = newSweepWorkerWithConfig(t, db, asset, f.world, &drainResolver{t: t, db: db}, config)
	if f.confirmations, err = confirmationworker.NewProcessor(db, "drain-confirmations"); err != nil {
		t.Fatal(err)
	}
	f.confirmations.AnnounceEveryPayout()
	return f
}

func adoptDrainAllowlist(t *testing.T, db *gorm.DB, asset outboundAssetFixture) {
	t.Helper()
	manifest := fmt.Sprintf(`[
		{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}},
		{"asset_id":"%s","asset_key":"evm:erc20:%s","standard":"evm_erc20","amount_model":"atomic_integer","decimals":6,"identity":{"contract_address":"%s"}}
	]`, asset.NativeAssetID, asset.TokenAssetID, drainTokenContract, drainTokenContract)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
			BlockchainID: asset.BlockchainID, Revision: drainRevision,
			Manifest: datatypes.JSON([]byte(manifest)), AssetCount: 2,
			ContentHash: "sha256:" + uuid.NewString(), CreatedBy: "drain-test", ActivatedAt: now, CreatedAt: now,
		}).Error; err != nil {
			return err
		}
		for _, statement := range []string{
			`UPDATE chain_asset_states SET allowlist_revision = ?, updated_at = clock_timestamp() WHERE blockchain_id = ?`,
			`UPDATE chain_sync_checkpoints SET allowlist_revision = ?, updated_at = clock_timestamp() WHERE blockchain_id = ?`,
		} {
			if err := tx.Exec(statement, drainRevision, asset.BlockchainID).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("adopt the two-asset allowlist: %v", err)
	}
}

func seedDrainPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required := int64(drainRequired)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "drain-test", ChangeReason: "BSC count policy", ActivatedAt: now, CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("create the drain policy: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policy.ID, PolicyVersion: 1,
		ActivatedBy: "drain-test", ActivationReason: "test policy",
		ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("create the drain policy head: %v", err)
	}
	return policy.ID
}

// Blocks 1..drainChainLength from the world's headers; the checkpoint caught up on the last.
func extendDrainChain(t *testing.T, db *gorm.DB, world *drainWorld, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	var last models.ChainBlock
	for position := int64(1); position <= drainChainLength; position++ {
		block, err := insertDrainBlock(db, world, blockchainID, position)
		if err != nil {
			t.Fatal(err)
		}
		last = block
	}
	var checkpoint struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`
		UPDATE chain_sync_checkpoints
		   SET next_position = ?, last_block_id = ?, last_block_hash = ?, version = version + 1,
		       observed_position = ?, observed_hash = ?, scanner_lag = 0, updated_at = clock_timestamp()
		 WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'
		RETURNING id`,
		last.Position+1, last.ID, *last.BlockHash, last.Position, *last.BlockHash, blockchainID,
	).Scan(&checkpoint).Error; err != nil || checkpoint.ID == uuid.Nil {
		t.Fatalf("catch the checkpoint up: %v", err)
	}
	return checkpoint.ID
}

// A deposit the scanner confirmed long ago, at drainDepositAt, on the chain and in the world.
func (f *drainFixture) seedDeposit(
	t *testing.T, wallet models.DepositWallet, assetID uuid.UUID, decimals uint32, amount string,
) {
	t.Helper()
	f.world.credit(drainDepositAt, strings.ToLower(*wallet.Address), assetID == f.asset.TokenAssetID,
		f.confirmDeposit(t, wallet, assetID, decimals, amount))
}

// The deposit's confirmed rows alone, for one the node already holds; returns its atomic amount.
func (f *drainFixture) confirmDeposit(
	t *testing.T, wallet models.DepositWallet, assetID uuid.UUID, decimals uint32, amount string,
) *big.Int {
	t.Helper()
	var block models.ChainBlock
	if err := f.db.Where("blockchain_id = ? AND position = ?", f.asset.BlockchainID, drainDepositAt).
		Take(&block).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	position, processed := block.Position, int64(drainChainLength)
	required, current, remaining := int64(drainRequired), processed-block.Position+1, int64(0)
	requiredPosition := position + required - 1
	progress, lag, succeeded := int16(100), int64(0), true
	txHash := "0x" + strings.ReplaceAll(uuid.NewString(), "-", "") + strings.Repeat("0", 32)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: f.asset.BlockchainID, TxHash: txHash,
		InclusionBlockID: &block.ID, InclusionPosition: &position, InclusionBlockHash: block.BlockHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded,
		EffectivePolicyID: f.policyID, EffectivePolicyVersion: 1,
		ConfirmationMode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CurrentConfirmationCount: &current, RemainingConfirmationCount: &remaining, ProgressPercent: &progress,
		RequiredPosition: &requiredPosition, ProcessedPosition: &processed,
		ConfirmationCalculatedAt: now, ScannerLag: &lag, ConfirmedAt: &now,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := f.db.Omit(clause.Associations).Create(&transaction).Error; err != nil {
		t.Fatalf("seed the deposit transaction: %v", err)
	}
	kind := "evm_native_transfer"
	if assetID == f.asset.TokenAssetID {
		kind = "evm_erc20_transfer"
	}
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: f.asset.BlockchainID, ChainTransactionID: &transaction.ID,
		BlockID: &block.ID, BlockPosition: &position, BlockHash: block.BlockHash,
		EventKey: "drain-deposit:" + uuid.NewString(), TxID: txHash, EventKind: kind,
		Source: models.ChainEventSourceNode, Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityConfirmed, AllowlistRevision: drainRevision,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := f.db.Omit(clause.Associations).Create(&event).Error; err != nil {
		t.Fatalf("seed the deposit event: %v", err)
	}
	exact := testutil.MustParseExactAmount(amount)
	atomic, err := exact.AtomicUnits(decimals)
	if err != nil {
		t.Fatal(err)
	}
	address := strings.ToLower(*wallet.Address)
	if err := f.db.Omit(clause.Associations).Create(&models.ChainEffect{
		ID: uuid.New(), BlockchainID: f.asset.BlockchainID, EventID: event.ID,
		EffectKey: "recipient:" + address, ChainAssetID: assetID, WalletID: wallet.WalletID,
		Address: address, Amount: exact, RawAmount: atomic.String(), Kind: models.ChainEffectKindBalanceDelta,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed the deposit effect: %v", err)
	}
	return atomic
}

// Two keys, chosen by role: the treasury signs top-ups, a deposit wallet its own legs.
type drainResolver struct {
	t  *testing.T
	db *gorm.DB
}

func (r *drainResolver) ResolveSourceSigner(
	_ context.Context, identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	signer := sweepFixtureTreasurySigner(r.t)
	if identity.Role != evmsweep.SignerRoleTreasury {
		signer = sweepFixtureSignerForWallet(r.t, r.db, identity.WalletID)
	}
	return evmsweep.NewResolvedSourceSigner(signer, "local://fiatless-test/evm/sweep", "version-1")
}

// What each lane task returned while it ran, by task and error.
type drainTally map[string]int

func (tally drainTally) String() string {
	lines := make([]string, 0, len(tally))
	for key, count := range tally {
		lines = append(lines, fmt.Sprintf("%5d  %s", count, key))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// Runs the lane's tasks, and the confirmation worker, as the runtime would, until done or the deadline.
func (f *drainFixture) run(deadline time.Duration, extra map[string]func(context.Context) error, done func() bool) drainTally {
	tally := drainTally{}
	// A pinned connection that died stays dead: every later tick would only repeat its error until the window ends.
	dead := false
	tick := func(task string, do func(context.Context) error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := do(ctx); err != nil {
			message := err.Error()
			dead = dead || strings.Contains(message, sql.ErrConnDone.Error()) || strings.Contains(message, driver.ErrBadConn.Error())
			if len(message) > 160 {
				message = message[:160]
			}
			tally[task+": "+message]++
		}
	}
	tasks := []struct {
		name string
		do   func(context.Context) error
	}{
		{"queue", f.sweeps.QueueSessions}, {"plan", f.sweeps.PlanNext}, {"reserve", f.sweeps.ReserveNext},
		{"broadcast", f.sweeps.ProcessNext}, {"settle", f.sweeps.SettleNext}, {"reconcile", f.sweeps.ReconcileNext},
		{"recover", f.sweeps.RecoverExpired}, {"unpreparable", f.sweeps.ReleaseUnpreparableSweeps},
	}
	names := make([]string, 0, len(extra))
	for name := range extra {
		names = append(names, name)
	}
	sort.Strings(names)
	stop := time.Now().Add(deadline)
	for time.Now().Before(stop) && !dead {
		for _, task := range tasks {
			tick(task.name, task.do)
		}
		for _, name := range names {
			tick(name, extra[name])
		}
		for range 32 {
			err := f.confirmations.ProcessNext(context.Background(), f.asset.BlockchainID, confirmationTestStream)
			if errors.Is(err, confirmationworker.ErrNoTransaction) {
				break
			}
			if err != nil {
				tally["confirm: "+err.Error()]++
				break
			}
		}
		if done() {
			return tally
		}
		time.Sleep(25 * time.Millisecond)
	}
	return tally
}

func (f *drainFixture) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	return sweepScalar(t, f.db, query, args...)
}

// A native payout from the treasury, queued under the adopted revision.
func (f *drainFixture) queuePayout(t *testing.T, amount string) models.Withdrawal {
	t.Helper()
	now := time.Now().UTC()
	exact := testutil.MustParseExactAmount(amount)
	withdrawal := models.Withdrawal{
		ID: uuid.New(), BlockchainID: f.asset.BlockchainID, ChainAssetID: f.asset.NativeAssetID,
		AllowlistRevision: drainRevision, Source: "treasury", Amount: exact, RawAmount: exact.String(),
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: common.HexToAddress("0x52908400098527886e0f7030069857d2e4169ee7").Hex(),
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "drain-test",
	}
	if err := f.db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("queue the payout: %v", err)
	}
	return withdrawal
}

// The EVM payout lane over the same node, signing with the treasury key the sweeps' top-ups use.
func (f *drainFixture) payoutWorker(t *testing.T) *evmoutbound.Worker {
	t.Helper()
	store, err := evmoutbound.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
		Owner: "drain-payouts", LeaseDuration: 2 * time.Minute, ObservationTimeout: 15 * time.Second,
		BroadcastTimeout: 15 * time.Second, RetryDelay: 20 * time.Millisecond, ReorgDepth: 64,
	}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
		Provider: "drain-rpc", Node: f.world, Signer: sweepFixtureTreasurySigner(t), Policy: testSweepFeePolicy(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}
