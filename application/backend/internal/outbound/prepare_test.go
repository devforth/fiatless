package outbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// The guards' names are the contract: a reworded message still classifies, the message alone does not.
func TestTheReservationRefusalsAreReadByTheirNames(t *testing.T) {
	for _, test := range []struct {
		name                     string
		refusal                  *pgconn.PgError
		checkpoint, insufficient bool
	}{
		{"the checkpoint guard by name", &pgconn.PgError{
			Code: "55000", Message: "reworded", ConstraintName: healthyCheckpointConstraint}, true, false},
		{"the signing guard by name", &pgconn.PgError{
			Code: "55000", Message: "reworded", ConstraintName: earlierSendConstraint}, true, false},
		{"the balance guard by name", &pgconn.PgError{
			Code: "23514", Message: "reworded", ConstraintName: PostedBalanceConstraint}, false, true},
		{"the checkpoint message without the name", &pgconn.PgError{
			Code: "55000", Message: "canonical checkpoint is unavailable for withdrawal reservation"}, false, false},
		{"the balance message without the name", &pgconn.PgError{
			Code: "23514", Message: "insufficient confirmed ledger balance for reservation"}, false, false},
		{"a name under another code", &pgconn.PgError{
			Code: "23514", ConstraintName: healthyCheckpointConstraint}, false, false},
	} {
		if IsCheckpointUnavailable(test.refusal) != test.checkpoint ||
			IsInsufficientBalance(test.refusal) != test.insufficient {
			t.Errorf("%s: checkpoint unavailable %t, insufficient %t; want %t, %t", test.name,
				IsCheckpointUnavailable(test.refusal), IsInsufficientBalance(test.refusal), test.checkpoint,
				test.insufficient)
		}
	}
}

// No active account to hold the money is a precondition the lane fails by name, not a signing fault to retry.
func TestAPayoutWithNoActiveAccountIsAnInsufficientBalance(t *testing.T) {
	principalAsset, nativeAsset := uuid.New(), uuid.New()
	lease := Lease{WithdrawalID: uuid.New(), ChainAssetID: principalAsset}
	amount, err := ledger.ParseExactAmount("1")
	if err != nil {
		t.Fatal(err)
	}
	for name, accounts := range map[string]map[uuid.UUID]uuid.UUID{
		"no principal account":  {nativeAsset: uuid.New()},
		"no native fee account": {principalAsset: uuid.New()},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := HoldsFor(accounts, lease, amount, nativeAsset, amount)
			if err == nil || !IsInsufficientBalance(err) {
				t.Fatalf("HoldsFor = %v, want an insufficient balance", err)
			}
		})
	}
	principal, fee, err := HoldsFor(
		map[uuid.UUID]uuid.UUID{principalAsset: uuid.New(), nativeAsset: uuid.New()},
		lease, amount, nativeAsset, amount)
	if err != nil || principal.AssetID != principalAsset || fee.AssetID != nativeAsset {
		t.Fatalf("HoldsFor with both accounts = %+v, %+v, %v", principal, fee, err)
	}
}
