package repositories_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const otherSignetAddress = "tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sl5k7"

func referencedPayout(asset uuid.UUID, reference string) repositories.CreateWithdrawalParams {
	return repositories.CreateWithdrawalParams{
		AssetID: asset, Amount: testutil.MustParseExactAmount("1.5"),
		DestinationAddress: externalBitcoinSignetP2WPKH,
		FeePolicy:          "normal", RequestedBy: "reference-test", ExternalID: &reference,
	}
}

func expireKey(t *testing.T, db *gorm.DB, key string) {
	t.Helper()
	testutil.MustExec(t, db, `UPDATE idempotency_keys SET expires_at = clock_timestamp() WHERE idempotency_key = ?`, key)
}

func countRows(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// The legacy comparison's hole: a key kept for 24 hours alone pays a late retry twice; the reference never does.
func TestAPayoutReferenceAnswersARetryAfterItsKeyExpired(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()

	key := "payout-" + uuid.NewString()
	first, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim(key), referencedPayout(fixture.AssetID, "order-77"))
	if err != nil || first.Replayed {
		t.Fatalf("create the payout: %+v, %v", first, err)
	}
	expireKey(t, db, key)

	for name, claim := range map[string]repositories.IdempotencyClaim{
		"its expired key": repositoriestest.ExternalClaim(key), "a new key": repositoriestest.ExternalClaim("payout-" + uuid.NewString()),
	} {
		retry, err := store.CreateQueuedWithdrawal(ctx, claim, referencedPayout(fixture.AssetID, "order-77"))
		if err != nil {
			t.Fatalf("a retry with %s: %v", name, err)
		}
		if !retry.Replayed || retry.ResourceID != first.ResourceID || !bytes.Equal(retry.Body, first.Body) ||
			retry.StatusCode != first.StatusCode || retry.Headers["Location"] != first.Headers["Location"] {
			t.Fatalf("a retry with %s answered %s (replayed %v), want the first response %s", name, retry.Body,
				retry.Replayed, first.Body)
		}
	}
	if !strings.Contains(string(first.Body), `"external_id":"order-77"`) {
		t.Fatalf("the first response %s does not show the reference", first.Body)
	}

	// The asset's checks come after: a payout stays answerable once its asset's payouts are off.
	testutil.MustExec(t, db, `UPDATE chain_assets SET withdraw_enabled = false WHERE id = ?`,
		fixture.AssetID)
	if retry, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()),
		referencedPayout(fixture.AssetID, "order-77")); err != nil || retry.ResourceID != first.ResourceID {
		t.Fatalf("a retry once payouts are off = %+v, %v; want the first payout", retry, err)
	}
	testutil.MustExec(t, db, `UPDATE chain_assets SET withdraw_enabled = true WHERE id = ?`,
		fixture.AssetID)

	tag, wrongAsset := int64(5), uuid.New()
	for name, change := range map[string]func(*repositories.CreateWithdrawalParams){
		"asset":       func(p *repositories.CreateWithdrawalParams) { p.AssetID = wrongAsset },
		"amount":      func(p *repositories.CreateWithdrawalParams) { p.Amount = testutil.MustParseExactAmount("1.6") },
		"destination": func(p *repositories.CreateWithdrawalParams) { p.DestinationAddress = otherSignetAddress },
		"tag":         func(p *repositories.CreateWithdrawalParams) { p.DestinationTag = &tag },
		"fee policy":  func(p *repositories.CreateWithdrawalParams) { p.FeePolicy = "fast" },
	} {
		params := referencedPayout(fixture.AssetID, "order-77")
		change(&params)
		_, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()), params)
		if !errors.Is(err, repositories.ErrWithdrawalExternalIDConflict) {
			t.Errorf("the reference with another %s = %v, want ErrWithdrawalExternalIDConflict", name, err)
		}
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want the first alone", payouts)
	}

	// A payout without a reference is refused before anything is written: the schema requires one.
	bare := referencedPayout(fixture.AssetID, "")
	bare.ExternalID = nil
	if got, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()), bare); !errors.Is(err,
		repositories.ErrExternalAPIInvalid) {
		t.Fatalf("a payout without a reference = %+v, %v; want ErrExternalAPIInvalid", got, err)
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts after the bare one, want the first alone", payouts)
	}

	// The merchant reads it back, and every event of the payout names it.
	record, err := store.GetWithdrawal(ctx, first.ResourceID)
	if err != nil || record.ExternalID == nil || *record.ExternalID != "order-77" {
		t.Fatalf("getPayout = %+v, %v", record, err)
	}
	if events := countRows(t, db, `SELECT count(*) FROM outbox_events WHERE aggregate_id = ?
	                                AND event_type = 'payout.queued' AND payload ->> 'external_id' = 'order-77'`,
		first.ResourceID.String()); events != 1 {
		t.Fatalf("payout.queued events naming the reference = %d, want 1", events)
	}
	if named := countRows(t, db, `SELECT count(*) FROM outbox_events
	                               WHERE aggregate_type = 'withdrawal' AND jsonb_exists(payload, 'external_id')`); named != 1 {
		t.Fatalf("%d payout events name a reference, want only the referenced payout's", named)
	}
}

// round 22b REF-1: the payout is stored with its canonical destination, the lower-case bech32 a retry may not send.
func TestARetrySpellingTheDestinationAsFirstSentReplaysThePayout(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	upper := referencedPayout(fixture.AssetID, "order-upper")
	upper.DestinationAddress = strings.ToUpper(externalBitcoinSignetP2WPKH)
	first, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()), upper)
	if err != nil || !strings.Contains(string(first.Body), externalBitcoinSignetP2WPKH) {
		t.Fatalf("an upper-case bech32 payout = %s, %v; want it queued to the lower-case address", first.Body, err)
	}
	for name, destination := range map[string]string{
		"as first sent": upper.DestinationAddress, "canonical": externalBitcoinSignetP2WPKH,
	} {
		retry := referencedPayout(fixture.AssetID, "order-upper")
		retry.DestinationAddress = destination
		replay, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()), retry)
		if err != nil || !replay.Replayed || replay.ResourceID != first.ResourceID || !bytes.Equal(replay.Body, first.Body) {
			t.Fatalf("a retry spelling the destination %s = %+v, %v; want the first response", name, replay, err)
		}
	}
	// Another payable address, spelled as validly: a P2TR one.
	other := referencedPayout(fixture.AssetID, "order-upper")
	other.DestinationAddress = strings.ToUpper("tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c")
	if _, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()), other); !errors.Is(err,
		repositories.ErrWithdrawalExternalIDConflict) {
		t.Fatalf("the reference with another destination in upper case = %v, want ErrWithdrawalExternalIDConflict", err)
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want the first alone", payouts)
	}
}

// round 22b REF-2: 255 characters of any width, as the spec's maxLength and the length CHECKs count them.
func TestAReferenceOf255CharactersIsKept(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	ctx := context.Background()
	for _, reference := range []string{strings.Repeat("é", 255), strings.Repeat("\U0001F4B8", 255)} {
		created, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()),
			referencedPayout(fixture.AssetID, reference))
		if err != nil {
			t.Fatalf("a payout reference of 255 characters (%d bytes): %v", len(reference), err)
		}
		if record, err := store.GetWithdrawal(ctx, created.ResourceID); err != nil || record.ExternalID == nil ||
			*record.ExternalID != reference {
			t.Fatalf("the reference read back as %v, %v", record.ExternalID, err)
		}
		wallet, err := store.CreateDepositWallet(ctx, repositoriestest.ExternalClaim("wallet-"+uuid.NewString()),
			repositories.CreateDepositWalletParams{NetworkID: fixture.NetworkID, ExternalID: reference,
				AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "reference-test"})
		if err != nil || wallet.StatusCode != 201 {
			t.Fatalf("a customer reference of 255 characters (%d bytes) = %+v, %v", len(reference), wallet, err)
		}
	}
	_, err := store.CreateDepositWallet(ctx, repositoriestest.ExternalClaim("wallet-"+uuid.NewString()),
		repositories.CreateDepositWalletParams{NetworkID: fixture.NetworkID, ExternalID: strings.Repeat("é", 256),
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "reference-test"})
	if !errors.Is(err, repositories.ErrExternalAPIInvalid) {
		t.Fatalf("a customer reference of 256 characters = %v, want ErrExternalAPIInvalid", err)
	}
}

// The store keeps the API's rule for a reference whoever calls it: nothing blank, padded or longer than 255.
func TestTheStoreRefusesAMalformedPayoutReference(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	for _, reference := range []string{"", " order-1", "order-1\t", strings.Repeat("r", 256), strings.Repeat("é", 256)} {
		_, err := store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("payout-"+uuid.NewString()),
			referencedPayout(fixture.AssetID, reference))
		if !errors.Is(err, repositories.ErrExternalAPIInvalid) {
			t.Errorf("reference %q = %v, want ErrExternalAPIInvalid", reference, err)
		}
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 0 {
		t.Fatalf("%d payouts were queued with a malformed reference", payouts)
	}
}

// Two creates of one reference with different keys: the one holding the row wins, the other answers with it.
func TestTwoCreatesOfOneReferenceQueueOnePayout(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	ctx := context.Background()

	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	first, err := repositoriestest.NewExternalStore(t, holder, fixture.NetworkID).CreateQueuedWithdrawal(ctx,
		repositoriestest.ExternalClaim("payout-"+uuid.NewString()), referencedPayout(fixture.AssetID, "order-88"))
	if err != nil {
		t.Fatalf("the held create: %v", err)
	}

	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	type answer struct {
		response repositories.StoredCommandResponse
		err      error
	}
	same, other := make(chan answer, 1), make(chan answer, 1)
	go func() {
		response, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()),
			referencedPayout(fixture.AssetID, "order-88"))
		same <- answer{response, err}
	}()
	go func() {
		params := referencedPayout(fixture.AssetID, "order-88")
		params.FeePolicy = "fast"
		response, err := store.CreateQueuedWithdrawal(ctx, repositoriestest.ExternalClaim("payout-"+uuid.NewString()), params)
		other <- answer{response, err}
	}()
	waitForTwoBlockedSessions(t, db)
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}

	if got := <-same; got.err != nil || !got.response.Replayed || got.response.ResourceID != first.ResourceID ||
		!bytes.Equal(got.response.Body, first.Body) {
		t.Fatalf("the losing create of the same payout = %+v, %v; want the winner's first response", got.response,
			got.err)
	}
	if got := <-other; !errors.Is(got.err, repositories.ErrWithdrawalExternalIDConflict) {
		t.Fatalf("the losing create of another payout = %v, want ErrWithdrawalExternalIDConflict", got.err)
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want one", payouts)
	}
}

// The same race with no key at all, as a payout may be sent: the reference alone keeps it to one payout.
func TestTwoCreatesOfOneReferenceWithoutAKeyQueueOnePayout(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	ctx := context.Background()

	holder := db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	first, err := repositoriestest.NewExternalStore(t, holder, fixture.NetworkID).CreateQueuedWithdrawal(ctx,
		repositories.IdempotencyClaim{}, referencedPayout(fixture.AssetID, "order-89"))
	if err != nil {
		t.Fatalf("the held create: %v", err)
	}

	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	type answer struct {
		response repositories.StoredCommandResponse
		err      error
	}
	answers := make(chan answer, 2)
	for range 2 {
		go func() {
			response, err := store.CreateQueuedWithdrawal(ctx, repositories.IdempotencyClaim{},
				referencedPayout(fixture.AssetID, "order-89"))
			answers <- answer{response, err}
		}()
	}
	waitForTwoBlockedSessions(t, db)
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := <-answers; got.err != nil || !got.response.Replayed || got.response.ResourceID != first.ResourceID ||
			!bytes.Equal(got.response.Body, first.Body) {
			t.Fatalf("a losing create = %+v, %v; want the winner's first response", got.response, got.err)
		}
	}
	if payouts := countRows(t, db, `SELECT count(*) FROM withdrawals`); payouts != 1 {
		t.Fatalf("%d payouts, want one", payouts)
	}
	if keys := countRows(t, db, `SELECT count(*) FROM idempotency_keys`); keys != 0 {
		t.Fatalf("%d idempotency keys stored for creates that sent none", keys)
	}

	// Neither a key nor a reference: nothing would replay a retry, so the store refuses it.
	params := referencedPayout(fixture.AssetID, "")
	params.ExternalID = nil
	if _, err := store.CreateQueuedWithdrawal(ctx, repositories.IdempotencyClaim{}, params); !errors.Is(err,
		repositories.ErrExternalAPIInvalid) {
		t.Fatalf("a payout with neither a key nor a reference = %v, want ErrExternalAPIInvalid", err)
	}
}

func waitForTwoBlockedSessions(t *testing.T, db *gorm.DB) {
	t.Helper()
	for range 1000 {
		if countRows(t, db, `SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session
		                      ON session.pid = lock.pid
		                     WHERE NOT lock.granted AND session.datname = current_database()`) >= 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the creates never waited behind the held reference")
}

// The column holds what the API takes, unique and fixed once written, for the role that writes it.
func TestAPayoutReferenceIsUniqueAndFixed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	created, err := store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("payout-"+uuid.NewString()),
		referencedPayout(fixture.AssetID, "order-99"))
	if err != nil {
		t.Fatal(err)
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for name, write := range map[string]struct{ statement, refusal string }{
			"a second payout of the reference": {`
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
				    destination_type, destination_address, fee_policy, status, next_attempt_at,
				    requested_by, external_id)
				SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount,
				       destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by,
				       'order-99'
				  FROM withdrawals WHERE id = '` + created.ResourceID.String() + `'`, "uq_withdrawals_external_id"},
			"a changed reference": {`UPDATE withdrawals SET external_id = 'order-100'
			                         WHERE id = '` + created.ResourceID.String() + `'`,
				"withdrawal command identity is immutable"},
			"a dropped reference": {`UPDATE withdrawals SET external_id = NULL
			                         WHERE id = '` + created.ResourceID.String() + `'`,
				"withdrawal command identity is immutable"},
			"a blank reference": {`
				INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
				    destination_type, destination_address, fee_policy, status, next_attempt_at,
				    requested_by, external_id)
				SELECT gen_random_uuid(), blockchain_id, chain_asset_id, amount,
				       destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by, ' '
				  FROM withdrawals WHERE id = '` + created.ResourceID.String() + `'`, "ck_withdrawals_external_id_not_blank"},
		} {
			err := runtime.Exec(write.statement).Error
			if err == nil || !strings.Contains(err.Error(), write.refusal) {
				t.Errorf("%s = %v, want %s", name, err, write.refusal)
			}
		}
		// A write that leaves the reference as it is stays free.
		if err := runtime.Exec(`UPDATE withdrawals SET external_id = 'order-99' WHERE id = ?`,
			created.ResourceID).Error; err != nil {
			t.Fatalf("an unchanged reference: %v", err)
		}
	})
}
