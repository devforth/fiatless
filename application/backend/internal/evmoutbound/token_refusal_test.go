package evmoutbound

import (
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// How mainnet answers eth_estimateGas for a transfer from a holder its issuer blacklisted: Ethereum USDT reverts
// bare, USDC with its reason. A pause reverts the same way.
const (
	usdtBlacklisted = "ethereum-mainnet-usdt-estimategas-from-blacklisted.json"
	usdcBlacklisted = "ethereum-mainnet-usdc-estimategas-from-blacklisted.json"
)

// A treasury holding 5 ETH and 100 of the token, by balanceOf, which a blacklisted holder still answers.
func seedTokenRefusal(t *testing.T) preparationFixture {
	t.Helper()
	fixture := seedPreparationFixture(t)
	// Room on the ledger for two payouts' fee holds.
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "1")
	fundPreparationAccount(t, fixture, fixture.tokenAssetID, "100")
	metaID := uuid.New()
	treasury := testWallet(t, strings.Repeat("1", 64)).GetAddress().Hex()
	if err := fixture.db.Exec(`INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, treasury, fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Exec(`
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/60h/0h/0/0', now(), now())`, uuid.New(), treasury, metaID).Error; err != nil {
		t.Fatal(err)
	}
	for asset, balance := range map[uuid.UUID]string{fixture.nativeAssetID: "5", fixture.tokenAssetID: "100"} {
		if err := treasurycustody.Record(t.Context(), fixture.db, treasurycustody.Reading{
			BlockchainID: fixture.blockchainID, ChainAssetID: asset, Position: 0, BlockHash: checkpointBlock,
			Source: treasurycustody.SourceNode, TreasuryBalance: balance,
		}); err != nil {
			t.Fatalf("record custody: %v", err)
		}
	}
	return fixture
}

// Home's "Ready to pay out" for the token, read as the runtime role.
func tokenPayable(t *testing.T, fixture preparationFixture) string {
	t.Helper()
	value := "not listed"
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		networks, err := treasurycustody.Overview(t.Context(), runtime,
			nativeWorker(t, fixture, &fakeOutboundNode{}).PayoutCeilings())
		if err != nil {
			t.Fatalf("overview: %v", err)
		}
		for _, network := range networks {
			for _, row := range network.Assets {
				if row.AssetID == fixture.tokenAssetID {
					value = row.Payable
				}
			}
		}
	})
	return value
}

// The recipient of an ERC-20 transfer's calldata.
func transferRecipient(call ethereum.CallMsg) common.Address {
	if len(call.Data) != 4+32+32 {
		return common.Address{}
	}
	return common.BytesToAddress(call.Data[4+12 : 4+32])
}

func failure(t *testing.T, fixture preparationFixture, withdrawalID uuid.UUID) string {
	t.Helper()
	var got string
	if err := fixture.db.Raw(`
		SELECT status || '/' || COALESCE(failure_code, '-') || '/' || attempt_count || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	return got
}

// The issuer blacklists the treasury: a payout of the token fails by name on its first attempt rather than
// spending ten, payable reads 0, and once the treasury may send again the next payout pays and payable returns.
func TestAnEVMPayoutOfATokenThatRefusesTheTreasuryFailsAtOnceAndPayableReadsZero(t *testing.T) {
	for _, recorded := range []string{usdtBlacklisted, usdcBlacklisted} {
		t.Run(recorded, func(t *testing.T) {
			fixture := seedTokenRefusal(t)
			if got := tokenPayable(t, fixture); got != "100" {
				t.Fatalf("premise: payable before any payout = %s, want the custody's 100", got)
			}
			withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
			node := &fakeOutboundNode{
				gasPrice: big.NewInt(1_000_000_000), estimateErr: testutil.RecordedEthCallError(t, recorded),
			}
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 2) })

			if got := failure(t, fixture, withdrawalID); got != "failed/"+treasurycustody.TokenRefusesTreasury+"/1/0" {
				t.Fatalf("status/failure/attempts/intents = %s, want failed by the token's refusal on its first attempt", got)
			}
			if len(node.calls) != 2 || len(node.sent) != 0 {
				t.Fatalf("estimated %d and sent %d, want the transfer and the treasury's own estimated, nothing sent",
					len(node.calls), len(node.sent))
			}
			if got := tokenPayable(t, fixture); got != "0" {
				t.Fatalf("payable = %s while the token refuses the treasury, want 0", got)
			}

			node.estimateErr = nil
			next := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
			asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) { cycle(t, worker, 1) })
			if got := payoutState(t, fixture, next); !strings.HasPrefix(got, "broadcast/1/") {
				t.Fatalf("the next payout once the treasury may send is %s, want broadcast/1", got)
			}
			if got := tokenPayable(t, fixture); got != "98.75" {
				t.Fatalf("payable = %s once the treasury may send, want the 100 less the 1.25 in flight", got)
			}
		})
	}
}

// Another worker records the treasury's refusal it saw at a newer head while this payout's estimate is in flight: the
// passing estimate lifts only a refusal recorded before its claim, so payable stays 0 beside the newer one.
func TestAPassingEVMPayoutEstimateKeepsARefusalRecordedAfterItsClaim(t *testing.T) {
	fixture := seedTokenRefusal(t)
	refuse := func() {
		if _, _, err := treasurycustody.TokenRefusal(t.Context(), fixture.db, fixture.blockchainID,
			fixture.tokenAssetID, true); err != nil {
			t.Error(err)
		}
	}
	refuse()
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "1.25")
	recorded := false
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if !recorded && transferRecipient(call) == common.HexToAddress(storeDestination) {
			recorded = true
			refuse()
		}
		return nil
	}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 1) })
	if !recorded {
		t.Fatal("the payout was never estimated, so this proves nothing")
	}
	if got := payoutState(t, fixture, withdrawalID); !strings.HasPrefix(got, "broadcast/1/") {
		t.Fatalf("the payout whose estimate passed is %s, want broadcast/1", got)
	}
	if got := tokenPayable(t, fixture); got != "0" {
		t.Fatalf("payable = %s after a refusal recorded during the estimate, want 0 while it stands", got)
	}
}

// The token refuses only this destination: the payout fails by name at once and the treasury keeps its payable.
func TestAnEVMPayoutToADestinationTheTokenRefusesFailsAtOnceAndKeepsPayable(t *testing.T) {
	fixture := seedTokenRefusal(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if transferRecipient(call) == common.HexToAddress(storeDestination) {
			return testutil.RecordedEthCallError(t, usdcBlacklisted)
		}
		return nil
	}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 1) })

	if got := failure(t, fixture, withdrawalID); got != "failed/"+treasurycustody.TokenRefusesTransfer+"/1/0" {
		t.Fatalf("status/failure/attempts/intents = %s, want failed by the transfer's refusal on its first attempt", got)
	}
	if got := tokenPayable(t, fixture); got != "100" {
		t.Fatalf("payable = %s, want the treasury's 100: the token refused the destination, not the treasury", got)
	}
}

// The treasury's own estimate goes unanswered: back-pressure, so the payout waits with its attempt refunded.
func TestAnUnansweredTreasuryEstimateSpendsNoAttempt(t *testing.T) {
	fixture := seedTokenRefusal(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.tokenAssetID, "40")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), refuse: func(call ethereum.CallMsg) error {
		if transferRecipient(call) == common.HexToAddress(storeDestination) {
			return testutil.RecordedEthCallError(t, usdcBlacklisted)
		}
		return gethrpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}
	}}
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		for range 3 {
			cycle(t, worker, 1)
			if err := fixture.db.Exec(`UPDATE withdrawals SET next_attempt_at = clock_timestamp()
				WHERE id = ? AND status = 'queued'`, withdrawalID).Error; err != nil {
				t.Fatal(err)
			}
		}
	})
	if got := payoutState(t, fixture, withdrawalID); got != "queued/0/rpc_estimate_failed/0/0" {
		t.Fatalf("after three unanswered estimates the payout is %s, want queued/0/rpc_estimate_failed/0/0", got)
	}
}
