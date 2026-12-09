package repositories_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A key whose body is the given one, as the handler hashes the canonical request.
func bodyClaim(key, body string) repositories.IdempotencyClaim {
	return repositories.IdempotencyClaim{
		Key: key, Operation: "POST /api/v1/withdrawals", RequestHash: sha256.Sum256([]byte(body)),
	}
}

// Codex F01: a key whose call a payout's external_id answered keeps that answer, so the same key with another body is
// refused (409 idempotency_key_conflict), never a second payout.
func TestAKeyAReferenceReplayAnsweredRefusesAnotherBody(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, testutil.RuntimeRoleDB(t, db), fixture.NetworkID)
	ctx := context.Background()

	first, err := store.CreateQueuedWithdrawal(ctx, bodyClaim("k-original", "body-1"),
		referencedPayout(fixture.AssetID, "order-f01"))
	if err != nil || first.Replayed {
		t.Fatalf("the first payout = %+v, %v", first, err)
	}
	replay, err := store.CreateQueuedWithdrawal(ctx, bodyClaim("k-retry", "body-1"),
		referencedPayout(fixture.AssetID, "order-f01"))
	if err != nil || !replay.Replayed || replay.ResourceID != first.ResourceID || !bytes.Equal(replay.Body, first.Body) {
		t.Fatalf("a retry under a new key = %+v, %v; want the first payout", replay, err)
	}
	if kept := countRows(t, db, `SELECT count(*) FROM idempotency_keys WHERE idempotency_key = 'k-retry'
	                              AND response_status IS NOT NULL AND resource_id = ?`, first.ResourceID); kept != 1 {
		t.Fatalf("%d completed claims of k-retry name the payout, want 1", kept)
	}
	again, err := store.CreateQueuedWithdrawal(ctx, bodyClaim("k-retry", "body-1"),
		referencedPayout(fixture.AssetID, "order-f01"))
	if err != nil || !again.Replayed || again.ResourceID != first.ResourceID {
		t.Fatalf("k-retry once more = %+v, %v; want the first payout", again, err)
	}
	for name, params := range map[string]repositories.CreateWithdrawalParams{
		"with another reference": referencedPayout(fixture.AssetID, "order-f01-b"),
	} {
		if second, err := store.CreateQueuedWithdrawal(ctx, bodyClaim("k-retry", "body-2"), params); !errors.Is(err,
			repositories.ErrIdempotencyConflict) {
			t.Errorf("k-retry with another body %s = %+v, %v; want ErrIdempotencyConflict", name, second, err)
		}
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want one", payouts)
	}
}

// Round 30's matrix on the per-call key: a retry, another caller with the same key and body, another body, a second
// key on one payout and that key's next use with another body. One payout in all.
func TestTheIdempotencyMatrixOnThePerCallKey(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, testutil.RuntimeRoleDB(t, db), fixture.NetworkID)
	ctx := context.Background()
	payout := func(key, externalID, by string) (repositories.StoredCommandResponse, error) {
		// external_id is part of the canonical body, the caller is not.
		params := referencedPayout(fixture.AssetID, externalID)
		params.RequestedBy = by
		return store.CreateQueuedWithdrawal(ctx, bodyClaim(key, "1.5|"+externalID), params)
	}
	first, err := payout("k1", "order-1", "service-a")
	if err != nil || first.Replayed {
		t.Fatalf("k1 = %+v, %v", first, err)
	}
	for _, call := range []struct{ key, reference, by string }{
		{"k1", "order-1", "service-a"}, {"k1", "order-1", "service-b"}, {"k2", "order-1", "service-a"},
		{"k2", "order-1", "service-b"},
	} {
		got, err := payout(call.key, call.reference, call.by)
		if err != nil || !got.Replayed || got.ResourceID != first.ResourceID {
			t.Fatalf("%s by %s = %+v, %v; want the first payout", call.key, call.by, got, err)
		}
	}
	for _, call := range []struct{ key, reference string }{{"k1", "order-9"}, {"k2", "order-2"}} {
		if got, err := payout(call.key, call.reference, "service-b"); !errors.Is(err, repositories.ErrIdempotencyConflict) {
			t.Errorf("%s with another body = %+v, %v; want ErrIdempotencyConflict", call.key, got, err)
		}
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want one", payouts)
	}
}

// The concurrent-create fallback keeps the losing key too: it answered with the winner's payout.
func TestTheKeyThatLostAReferenceRaceKeepsTheWinnersAnswer(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	ctx := context.Background()

	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	first, err := repositoriestest.NewExternalStore(t, holder, fixture.NetworkID).CreateQueuedWithdrawal(ctx,
		bodyClaim("k-winner", "body-1"), referencedPayout(fixture.AssetID, "order-race"))
	if err != nil {
		t.Fatalf("the held create: %v", err)
	}
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	lost := make(chan error, 1)
	var loser repositories.StoredCommandResponse
	go func() {
		var err error
		loser, err = store.CreateQueuedWithdrawal(ctx, bodyClaim("k-loser", "body-1"),
			referencedPayout(fixture.AssetID, "order-race"))
		lost <- err
	}()
	for waits := 0; countRows(t, db, `SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session
	                                    ON session.pid = lock.pid
	                                   WHERE NOT lock.granted AND session.datname = current_database()`) == 0; waits++ {
		if waits == 1000 {
			t.Fatal("the losing create never waited behind the held reference")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-lost; err != nil || !loser.Replayed || loser.ResourceID != first.ResourceID {
		t.Fatalf("the losing create = %+v, %v; want the winner's payout", loser, err)
	}
	if got, err := store.CreateQueuedWithdrawal(ctx, bodyClaim("k-loser", "body-2"),
		referencedPayout(fixture.AssetID, "order-race-b")); !errors.Is(err, repositories.ErrIdempotencyConflict) {
		t.Fatalf("the losing key with another body = %+v, %v; want ErrIdempotencyConflict", got, err)
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want one", payouts)
	}
}

// Codex F02: the console's Retry carries external_id console:<submission id>, so past its key's 24 hours it replays
// the first payout instead of queuing a second.
func TestAConsoleRetryAfterItsKeyExpiredReplaysThePayout(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	submission := uuid.NewString()
	console := referencedPayout(fixture.AssetID, "console:"+submission)

	first, err := store.CreateQueuedWithdrawal(ctx, bodyClaim(submission, "console-body"), console)
	if err != nil || first.Replayed {
		t.Fatalf("the console payout = %+v, %v", first, err)
	}
	expireKey(t, db, submission)
	retry, err := store.CreateQueuedWithdrawal(ctx, bodyClaim(submission, "console-body"), console)
	if err != nil || !retry.Replayed || retry.ResourceID != first.ResourceID || !bytes.Equal(retry.Body, first.Body) {
		t.Fatalf("the Retry past the key's window = %+v, %v; want the first payout", retry, err)
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want one", payouts)
	}
}
