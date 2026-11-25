package repositories_test

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Two keys, to prove which the lane chose: treasury for the top-up, deposit for the token leg.
type roleAwareResolver struct {
	deposit  *ethwallet.EthereumWallet
	treasury *ethwallet.EthereumWallet

	calls      int
	sawRoles   []evmsweep.SignerRole
	identities []evmsweep.SourceSignerIdentity
}

func (r *roleAwareResolver) ResolveSourceSigner(
	_ context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	r.calls++
	r.sawRoles = append(r.sawRoles, identity.Role)
	r.identities = append(r.identities, identity)
	signer := r.deposit
	if identity.Role == evmsweep.SignerRoleTreasury {
		signer = r.treasury
	}
	return evmsweep.NewResolvedSourceSigner(
		signer, "local://fiatless-test/evm/sweep", "version-1",
	)
}

// Source from the lease: a top-up's nonce is the treasury's, not the observed deposit address's.
func signingNonceObservation(
	t *testing.T,
	db *gorm.DB,
	lease evmsweep.PreparationLease,
	pending uint64,
) evmsweep.PendingNonceObservation {
	t.Helper()
	observation := nativeNonceObservation(t, db, lease, pending)
	observation.SourceAddress = lease.SourceAddress
	return observation
}

type twoLegSigningFixture struct {
	erc20ObservationFixture
	store    *evmsweep.ExecutionStore
	resolver *roleAwareResolver
	planID   uuid.UUID
	topUp    models2Leg
}

type models2Leg struct {
	ID          uuid.UUID
	ValueAtomic ledger.ExactAmount
}

func newTwoLegSigningFixture(t *testing.T) twoLegSigningFixture {
	t.Helper()
	fixture := newERC20ObservationFixture(t, "2", "1")
	account := createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.NativeAssetID)
	creditOutboundAccount(t, fixture.db, account, testutil.MustParseExactAmount("1"))

	// Zero native gas forces the top-up leg; with any gas this is a one-leg plan and proves nothing.
	observation := observeERC20PlanningBalances(
		t, fixture, big.NewInt(2_000_000), big.NewInt(0),
	)
	node := &fakeERC20PlanningNode{
		chainID: big.NewInt(8453), headerPosition: observation.BlockPosition,
		// Two estimates: the token transfer, then the top-up.
		gasEstimates: []uint64{65_000, 21_000}, gasPrice: big.NewInt(2),
	}
	network := erc20PlanningNetwork(
		t, fixture, "two-leg-preparation-rpc", node, erc20PlanningPolicy(),
	)
	reserved, replayed, err := fixture.store.ReserveLatestERC20Plan(
		t.Context(), reserveRequest(fixture.item.ID, observation.ID), network,
	)
	if err != nil || replayed || reserved.ERC20PlanID == nil {
		t.Fatalf("reserve two-leg plan = %+v replayed:%t err:%v", reserved, replayed, err)
	}

	var legs []struct {
		ID          uuid.UUID          `gorm:"column:id"`
		Kind        string             `gorm:"column:kind"`
		Ordinal     int16              `gorm:"column:ordinal"`
		FromAddress string             `gorm:"column:from_address"`
		ToAddress   string             `gorm:"column:to_address"`
		ValueAtomic ledger.ExactAmount `gorm:"column:value_atomic"`
	}
	if err := fixture.db.Raw(`
		SELECT id, kind, ordinal, from_address, to_address, value_atomic
		  FROM evm_sweep_erc20_plan_legs
		 WHERE erc20_plan_id = ?
		 ORDER BY ordinal
	`, *reserved.ERC20PlanID).Scan(&legs).Error; err != nil {
		t.Fatal(err)
	}
	if len(legs) != 2 {
		t.Fatalf("planner produced %d legs, want 2 -- the fixture is not exercising a top-up", len(legs))
	}
	if legs[0].Kind != "gas_top_up" || legs[0].FromAddress != sweepTreasuryAddress ||
		legs[0].ToAddress != strings.ToLower(*fixture.wallet.Address) ||
		legs[0].ValueAtomic.Coefficient().Sign() <= 0 {
		t.Fatalf("unexpected top-up leg: %+v", legs[0])
	}

	resolver := &roleAwareResolver{
		deposit:  sweepFixtureSignerForWallet(t, fixture.db, *fixture.wallet.WalletID),
		treasury: sweepFixtureTreasurySigner(t),
	}
	store, err := evmsweep.NewExecutionStore(
		fixture.db, sweepPolicySet(t, fixture.asset), resolver,
	)
	if err != nil {
		t.Fatal(err)
	}
	return twoLegSigningFixture{
		erc20ObservationFixture: fixture,
		store:                   store,
		resolver:                resolver,
		planID:                  *reserved.ERC20PlanID,
		topUp:                   models2Leg{ID: legs[0].ID, ValueAtomic: legs[0].ValueAtomic},
	}
}

// Nothing downstream can check the role: a wrong key still yields a valid signature.
func TestTwoLegSweepSignsItsGasTopUpFromTheTreasuryKey(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)

	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "two-leg-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("ClaimPreparation() error = %v", err)
	}
	if lease.Kind != "gas_top_up" || lease.LegOrdinal != 0 {
		t.Fatalf("claimed %s at ordinal %d, want gas_top_up at 0", lease.Kind, lease.LegOrdinal)
	}
	if lease.SourceAddress != sweepTreasuryAddress {
		t.Fatalf("top-up lease source = %s, want the treasury %s",
			lease.SourceAddress, sweepTreasuryAddress)
	}

	attempt, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, signingNonceObservation(t, fixture.db, *lease, 0),
	)
	if err != nil {
		t.Fatalf("PrepareSignedAttempt() on the gas top-up: %v", err)
	}

	var signed types.Transaction
	if err := signed.UnmarshalBinary(attempt.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	if signed.To() == nil ||
		strings.ToLower(signed.To().Hex()) != strings.ToLower(*fixture.wallet.Address) {
		t.Fatalf("top-up destination = %v, want the deposit address %s",
			signed.To(), *fixture.wallet.Address)
	}
	if len(signed.Data()) != 0 {
		t.Fatalf("a native top-up carries %d bytes of calldata", len(signed.Data()))
	}
	if signed.Value().Cmp(fixture.topUp.ValueAtomic.Coefficient()) != 0 {
		t.Fatalf("top-up value = %s, want the planned shortfall %s",
			signed.Value(), fixture.topUp.ValueAtomic)
	}

	sender, err := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ToLower(sender.Hex()) != sweepTreasuryAddress {
		t.Fatalf("the gas top-up was signed by %s, want the treasury %s",
			strings.ToLower(sender.Hex()), sweepTreasuryAddress)
	}
	if strings.ToLower(sender.Hex()) == strings.ToLower(*fixture.wallet.Address) {
		t.Fatal("the gas top-up was signed by the customer's deposit wallet")
	}

	// The recovered address alone would pass if the lane asked for the wrong role and got the treasury key.
	if fixture.resolver.calls != 1 ||
		fixture.resolver.sawRoles[0] != evmsweep.SignerRoleTreasury {
		t.Fatalf("resolver saw roles %v over %d calls, want one treasury role",
			fixture.resolver.sawRoles, fixture.resolver.calls)
	}
	identity := fixture.resolver.identities[0]
	if identity.SourceAddress != sweepTreasuryAddress ||
		identity.WalletIndex != 0 ||
		identity.DerivationPath != "m/44'/60'/0'/0/0" {
		t.Fatalf("treasury identity = %+v, want index 0 of the treasury path", identity)
	}
	// One wallet row for both would sign correctly and prove nothing.
	if identity.WalletID == uuid.Nil || identity.WalletID == *fixture.wallet.WalletID {
		t.Fatalf("treasury wallet id = %s, deposit wallet id = %s",
			identity.WalletID, *fixture.wallet.WalletID)
	}
}

// Before the top-up lands the token leg cannot pay for gas: it would revert and waste the fee.
func TestTwoLegSweepRefusesTheTokenLegUntilItsTopUpSettles(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)

	first, err := fixture.store.ClaimPreparation(
		t.Context(), "two-leg-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim the top-up: %v", err)
	}
	if first.Kind != "gas_top_up" {
		t.Fatalf("first claim = %s, want gas_top_up", first.Kind)
	}

	second, err := fixture.store.ClaimPreparation(
		t.Context(), "two-leg-worker-2", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err == nil && second != nil && second.Kind == "token_transfer" {
		t.Fatal("the token leg was claimable before its gas top-up settled")
	}

	var kinds []string
	if err := fixture.db.Raw(`
		SELECT kind FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? ORDER BY kind
	`, fixture.item.ID).Scan(&kinds).Error; err != nil {
		t.Fatal(err)
	}
	if len(kinds) != 1 || kinds[0] != "gas_top_up" {
		t.Fatalf("executions = %v, want exactly [gas_top_up]", kinds)
	}
}

// Address and index-0 wallet row are derived separately; elsewhere drift shows only as ErrCustodyIdentity.
func TestTheFixtureTreasuryKeyMatchesItsPersistedAddress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	metadata := sweepWalletMeta(t, db, fixture.BlockchainID)

	derived := strings.ToLower(sweepFixtureTreasurySigner(t).GetAddress().Hex())
	if derived != sweepTreasuryAddress {
		t.Fatalf("the treasury signer derives %s but the constant is %s",
			derived, sweepTreasuryAddress)
	}

	var row struct {
		Address        string `gorm:"column:address"`
		Index          int64  `gorm:"column:index"`
		DerivationPath string `gorm:"column:derivation_path"`
	}
	if err := db.Raw(`
		SELECT address, "index", derivation_path
		  FROM wallets WHERE meta_id = ? AND "index" = 0
	`, metadata.ID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Address != sweepTreasuryAddress {
		t.Fatalf("the persisted index-0 wallet is %s, want the treasury %s",
			row.Address, sweepTreasuryAddress)
	}
	if row.DerivationPath != "m/44'/60'/0'/0/0" {
		t.Fatalf("treasury derivation path = %q", row.DerivationPath)
	}
	if metadata.MainWallet != sweepTreasuryAddress {
		t.Fatalf("wallet_meta.main_wallet = %s, want the treasury", metadata.MainWallet)
	}
}
