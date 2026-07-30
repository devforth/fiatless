package confirmationworker

import (
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This file exists so the family-runtime acceptance tests in
// package confirmationworker_test can drive the SAME settled-withdrawal lanes
// and assert the SAME durable consequences as the tests in this package.
//
// They cannot live in this package: a runtime-composed test has to import
// fiatless/internal/chainsync/tron/runtime and its siblings, and every one of
// those imports confirmationworker. An internal test file importing them would
// be an import cycle. The external test package in this same directory may
// import them freely, and export_test.go is what lets it see the lanes.
//
// Nothing here is compiled into a production binary: export_test.go is part of
// the test build only. It adds no re-implementation — every function below
// forwards to the one the in-package tests already use, so a repair to a lane
// or an assertion reaches both suites or neither.

// LaneOrphan is a settled withdrawal on some chain, ready to be orphaned.
type LaneOrphan = laneOrphan

// The lane's own coordinates. The struct's fields stay unexported so the two
// suites cannot drift into building orphans by hand instead of seeding them.
func (o laneOrphan) DB() *gorm.DB             { return o.db }
func (o laneOrphan) WithdrawalID() uuid.UUID  { return o.withdrawalID }
func (o laneOrphan) TransactionID() uuid.UUID { return o.transactionID }

// SeedSettledTronLane drives the real Tron outbound lane to a confirmed
// withdrawal. resign selects the second-attempt shape.
func SeedSettledTronLane(t *testing.T, resign bool) LaneOrphan {
	t.Helper()
	return seedSettledTronLane(t, resign)
}

// SeedSettledSolanaLane drives the real Solana outbound lane to a confirmed
// withdrawal. rents carries one lamport rent per attempt; SolanaRents builds it.
func SeedSettledSolanaLane(t *testing.T, spl bool, rents ...int64) LaneOrphan {
	t.Helper()
	return seedSettledSolanaLane(t, spl, rents...)
}

// SeedSettledXRPLLane drives the real XRPL outbound lane to a confirmed
// withdrawal.
func SeedSettledXRPLLane(t *testing.T, resign bool) LaneOrphan {
	t.Helper()
	return seedSettledXRPLLane(t, resign)
}

// SolanaRents repeats one rent across the attempts a lane will sign.
func SolanaRents(resign bool, rent int64) []int64 { return solanaRents(resign, rent) }

// DestinationRentLamports is the rent an SPL payment pays to open the
// destination's token account — the third settlement root that is neither a fee
// nor principal.
const DestinationRentLamports = destinationRentLamports

// AssertCanonicalOrphan checks everything an orphaned confirmed withdrawal owes:
// a case against the generation that actually landed, a fence on every consumed
// hold of that generation and nothing else, an exact reversal of every
// settlement debit, and one outbox event.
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

// AssertCanonicalReappearance requires the four things a resolution owes: every
// reversal paired with its own re-debit, no account left frozen, one reconfirmed
// event, and a closed case.
func AssertCanonicalReappearance(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, compensations int,
) {
	t.Helper()
	assertCanonicalReappearance(t, db, withdrawalID, compensations)
}

// DefaultProjectID is the project migration 8 seeds. Every lane's withdrawal
// belongs to it, so the fences and postings the assertions read are that
// project's.
var DefaultProjectID = defaultProjectID

// MustExec runs one fixture statement and fails with the statement that broke.
func MustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	mustExec(t, db, query, args...)
}

// SeedProjectAssetAccount opens one funded project account. The credit is an
// audited operator adjustment because that is the only source that can put a
// balance there without a chain effect behind it.
func SeedProjectAssetAccount(
	t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID, actor string,
) {
	t.Helper()
	seedProjectAssetAccount(t, db, blockchainID, assetID, actor)
}

// ConfirmationPolicyHead returns the active policy's id, required count and
// version for a network.
func ConfirmationPolicyHead(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID,
) (uuid.UUID, int, int) {
	t.Helper()
	return confirmationPolicyHead(t, db, blockchainID)
}

// AssertWithdrawalConfirmed refuses to let a reorg test run against a lane that
// never settled, which would orphan nothing and assert nothing.
func AssertWithdrawalConfirmed(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) {
	t.Helper()
	assertWithdrawalConfirmed(t, db, withdrawalID)
}

// NewLaneOrphan wraps a settled withdrawal a caller drove through some other
// family's outbound store into the shape the shared assertions read.
func NewLaneOrphan(db *gorm.DB, withdrawalID, transactionID uuid.UUID) LaneOrphan {
	return laneOrphan{db: db, withdrawalID: withdrawalID, transactionID: transactionID}
}
