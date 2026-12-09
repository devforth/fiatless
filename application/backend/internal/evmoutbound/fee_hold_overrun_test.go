package evmoutbound

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury's index-0 wallets row, EIP-55 as stored; the scanner records the sender lowercase.
func seedTreasuryWallet(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) uuid.UUID {
	t.Helper()
	address := common.HexToAddress(testSignerAddress).Hex()
	metaID := uuid.New()
	testutil.SeedCustodyRoot(t, db, metaID, blockchainID, address)
	wallet := models.Wallet{
		ID: uuid.New(), Address: address, MetaID: metaID, DerivationIndex: 0,
		DerivationPath: "m/44'/60'/0'/0/0",
	}
	createModel(t, db, &wallet)
	return wallet.ID
}

type feeHoldOverrun struct {
	WalletID uuid.UUID `gorm:"column:wallet_id"`
	Amount   string    `gorm:"column:amount"`
}

func feeHoldOverruns(t *testing.T, db *gorm.DB, transactionID uuid.UUID) []feeHoldOverrun {
	t.Helper()
	var incidents []feeHoldOverrun
	if err := db.Raw(`
		SELECT wallet_id, amount::text AS amount FROM treasury_incidents
		 WHERE chain_transaction_id = ? AND kind = 'fee_hold_overrun'`, transactionID).Scan(&incidents).Error; err != nil {
		t.Fatal(err)
	}
	return incidents
}

// Past its hold a payout settles at the chain's fee and names the excess at the treasury; run as the lane's role.
func TestAPayoutChargedPastItsFeeHoldSettlesAndNamesTheOverrun(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, fee, feeAtomic string
		overrun              string
	}{
		{name: "within the hold", fee: "0.0001", feeAtomic: "100000000000000"},
		// The broadcast fixture holds 0.0001.
		{name: "past the hold", fee: "0.000125", feeAtomic: "125000000000000", overrun: "-0.000025"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedCanonicalSettlementFixtureCharging(t, models.ChainTransactionStateConfirmed,
				true, true, true, testSignerAddress, test.fee, test.feeAtomic)
			treasury := seedTreasuryWallet(t, fixture.broadcast.db, fixture.transaction.BlockchainID)
			testutil.WithPostgresRole(t, fixture.broadcast.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, err := NewStore(runtime)
				if err != nil {
					t.Fatal(err)
				}
				result, err := store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
				if err != nil || !result.Settled || result.Status != models.WithdrawalStatusConfirmed {
					t.Fatalf("settle = %+v, %v; want the payout confirmed at the chain's fee", result, err)
				}
			})
			assertCanonicalSettlementState(t, fixture, models.WithdrawalStatusConfirmed, 2, 0, 2, 1)
			var posted string
			if err := fixture.broadcast.db.Raw(`
				SELECT amount::text FROM ledger_postings WHERE withdrawal_id = ? AND role = 'network_fee'`,
				fixture.broadcast.prepared.WithdrawalID).Scan(&posted).Error; err != nil {
				t.Fatal(err)
			}
			if posted != test.fee {
				t.Fatalf("network_fee posting = %s, want the chain's fee %s", posted, test.fee)
			}
			incidents := feeHoldOverruns(t, fixture.broadcast.db, fixture.transaction.ID)
			if test.overrun == "" {
				if len(incidents) != 0 {
					t.Fatalf("a fee within its hold raised %+v", incidents)
				}
				return
			}
			if len(incidents) != 1 || incidents[0].WalletID != treasury || incidents[0].Amount != test.overrun {
				t.Fatalf("overrun incidents = %+v, want one of %s at the treasury %s", incidents, test.overrun, treasury)
			}
		})
	}
}

// A fee past its hold that no wallet of ours paid names no payer, so settlement stops there, loudly.
func TestAFeeOverrunWithNoPayerOfOursIsRefused(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixtureCharging(t, models.ChainTransactionStateConfirmed,
		true, true, true, testSignerAddress, "0.000125", "125000000000000")
	_, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker")
	if !errors.Is(err, outbound.ErrFeeOverrunUnnamed) {
		t.Fatalf("settle = %v, want ErrFeeOverrunUnnamed", err)
	}
	if incidents := feeHoldOverruns(t, fixture.broadcast.db, fixture.transaction.ID); len(incidents) != 0 {
		t.Fatalf("a refused settlement left incidents %+v", incidents)
	}
}
