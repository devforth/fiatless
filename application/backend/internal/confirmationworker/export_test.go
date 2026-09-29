package confirmationworker

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Exports for confirmationworker_test, which must be external: the runtimes it composes import this package.

type LaneOrphan = laneOrphan

func (o laneOrphan) DB() *gorm.DB             { return o.db }
func (o laneOrphan) WithdrawalID() uuid.UUID  { return o.withdrawalID }
func (o laneOrphan) TransactionID() uuid.UUID { return o.transactionID }

func SeedSettledTronLane(t *testing.T, resign bool) LaneOrphan {
	t.Helper()
	return seedSettledTronLane(t, resign)
}

func SeedSettledSolanaLane(t *testing.T, spl bool, rents ...int64) LaneOrphan {
	t.Helper()
	return seedSettledSolanaLane(t, spl, rents...)
}

func SeedSettledXRPLLane(t *testing.T, resign bool) LaneOrphan {
	t.Helper()
	return seedSettledXRPLLane(t, resign)
}

func SolanaRents(resign bool, rent int64) []int64 { return solanaRents(resign, rent) }

const DestinationRentLamports = destinationRentLamports

func AssertCanonicalOrphan(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID,
	signingGeneration int64, fencePurposes, settlementRoles string,
) {
	t.Helper()
	assertCanonicalOrphan(t, db, withdrawalID, orphanShape{
		signingGeneration: signingGeneration,
		fencePurposes:     fencePurposes,
		settlementRoles:   settlementRoles,
	})
}

func AssertCanonicalReappearance(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, compensations int,
) {
	t.Helper()
	assertCanonicalReappearance(t, db, withdrawalID, compensations)
}

func MustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	mustExec(t, db, query, args...)
}

func SeedProjectAssetAccount(
	t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID, actor string,
) {
	t.Helper()
	seedProjectAssetAccount(t, db, blockchainID, assetID, actor)
}

func ConfirmationPolicyHead(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
) (uuid.UUID, int, int) {
	t.Helper()
	return confirmationPolicyHead(t, db, blockchainID)
}

func AssertWithdrawalConfirmed(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	assertWithdrawalConfirmed(t, db, withdrawalID)
}

func PayoutCharged(t *testing.T, db *gorm.DB, withdrawalID, transactionID uuid.UUID) string {
	t.Helper()
	return payoutCharged(t, db, withdrawalID, transactionID)
}

func AssertPayoutReorgsResolved(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, cases int64) {
	t.Helper()
	assertPayoutReorgsResolved(t, db, withdrawalID, cases)
}

func FlippedPayout(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) string {
	t.Helper()
	return flippedPayout(t, db, withdrawalID)
}
