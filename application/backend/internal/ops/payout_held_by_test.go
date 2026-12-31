package ops

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The payout page's read of what holds a payout (admin-app src/api/withdrawals.ts HELD_BY_SQL), run
// as the console's own login, names the transfer and its incident exactly while the release door would release it:
// nothing for a payout queued for any other reason, and nothing once released. The door's refusal stays.
func TestTheConsoleNamesTheTransfersThatHoldAPayoutAsTheReleaseDoorReadsThem(t *testing.T) {
	f := newRecoveryFixture(t)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
	// Paid twice in one transaction, the payout is still held by its one incident.
	f.inTheSameTransaction(t, transfer, "tron_native_transfer", f.family.treasury, recoveryDestination, "2.5")
	incident := f.incident(t, transfer, "outside_outflow")
	other := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, external_id
		) VALUES (?, ?, ?, 1, 'address', ?, 'normal', 'queued', 'recovery-test', gen_random_uuid()::text)`,
		other, f.network, f.native, recoveryDestination)

	heldBy := f.consoleHolds(t)
	if got, want := heldBy(f.payout), heldByRow(uuid.NullUUID{UUID: incident, Valid: true}, uuid.NullUUID{UUID: transfer, Valid: true}, paidHash); got != want {
		t.Fatalf("the held payout reads %q, want %q", got, want)
	}
	if got := heldBy(other); got != "" {
		t.Fatalf("a payout of another amount reads held by %q", got)
	}
	_, err := f.releaseRepeat(t, other)
	requireDoorRefusal(t, err, RepeatedPayoutNotHeld)
	if _, err := f.releaseRepeat(t, f.payout); err != nil {
		t.Fatalf("release: %v", err)
	}
	if got := heldBy(f.payout); got != "" {
		t.Fatalf("the released payout still reads held by %q", got)
	}
}

func heldByRow(incident, transaction uuid.NullUUID, hash string) string {
	id := func(value uuid.NullUUID) string {
		if !value.Valid {
			return "none"
		}
		return value.UUID.String()
	}
	return id(incident) + "/" + id(transaction) + "/" + hash
}

// What the payout page reads of a payout, by the page's own statement and login.
func (f *recoveryFixture) consoleHolds(t *testing.T) func(uuid.UUID) string {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "api", "withdrawals.ts"))
	if err != nil {
		t.Fatal(err)
	}
	statement := regexp.MustCompile("(?s)\nexport const HELD_BY_SQL = `([^`]*)`;").FindSubmatch(source)
	if statement == nil {
		t.Fatal("withdrawals.ts no longer holds HELD_BY_SQL as a literal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	console, err := pgx.Connect(ctx, testutil.PostgresRoleDSN(t, f.db, testutil.PostgresAdminRole))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = console.Close(context.Background()) })
	return func(payout uuid.UUID) string {
		t.Helper()
		rows, err := console.Query(ctx, string(statement[1]), payout.String())
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var named []string
		for rows.Next() {
			var incident, transaction uuid.NullUUID
			var hash string
			if err := rows.Scan(&incident, &transaction, &hash); err != nil {
				t.Fatal(err)
			}
			named = append(named, heldByRow(incident, transaction, hash))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("the console's read of %s: %v", payout, err)
		}
		return strings.Join(named, ",")
	}
}
