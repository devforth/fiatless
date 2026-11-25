package webhooks_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"
)

// A pending delivery of a new event to the first active endpoint, created at.
func pendingDelivery(t *testing.T, db *gorm.DB, eventType, created string) uuid.UUID {
	t.Helper()
	event, delivery := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id, schema_version,
		                           payload, occurred_at, available_at, created_at, published_at)
		VALUES (?, ?, ?, 'chain_transaction', ?, 1, '{"fixture": true}', now(), now(), now(), now())`,
		event, "test:"+event.String(), eventType, event.String())
	testutil.MustExec(t, db, `
		INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
		                                next_attempt_at, replay_generation, created_at, updated_at)
		SELECT ?, ?, id, 'pending', 0, clock_timestamp(), 0, clock_timestamp() - ?::interval, clock_timestamp()
		  FROM webhook_endpoints WHERE status = 'active' ORDER BY id LIMIT 1`, delivery, event, created)
	return delivery
}

// Ends the matching pending deliveries as the lane would, stamped ended ago.
func endDeliveries(t *testing.T, db *gorm.DB, status, ended, where string, args ...any) {
	t.Helper()
	if status != "superseded" {
		testutil.MustExec(t, db, `
			UPDATE webhook_deliveries
			   SET status = 'delivering', attempt_count = attempt_count + 1, lease_fencing_token = lease_fencing_token + 1,
			       lease_owner = 'test', lease_acquired_at = clock_timestamp(),
			       lease_expires_at = clock_timestamp() + interval '1 minute', last_attempt_at = clock_timestamp(),
			       next_attempt_at = NULL, updated_at = clock_timestamp()
			 WHERE status = 'pending' AND `+where, args...)
	}
	from := "delivering"
	if status == "superseded" {
		from = "pending"
	}
	testutil.MustExec(t, db, `
		UPDATE webhook_deliveries
		   SET status = ?, terminal_at = clock_timestamp() - ?::interval,
		       delivered_at = CASE WHEN ? = 'delivered' THEN clock_timestamp() - ?::interval END,
		       last_status_code = CASE WHEN ? = 'delivered' THEN 200 END, next_attempt_at = NULL,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE status = ? AND `+where, append([]any{status, ended, status, ended, status, from}, args...)...)
}

func endedTotals(t *testing.T, db *gorm.DB) map[string]int64 {
	t.Helper()
	var rows []struct {
		Status string
		Total  int64
	}
	if err := db.Raw(`SELECT status, sum(total)::bigint AS total FROM webhook_delivery_totals GROUP BY status`).
		Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	totals := map[string]int64{}
	for _, row := range rows {
		totals[row.Status] = row.Total
	}
	return totals
}

func expire(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var expired int64
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := webhooks.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if expired, err = store.Expire(context.Background()); err != nil {
			t.Fatalf("expire as the api's role: %v", err)
		}
	})
	return expired
}

// Two replicas end deliveries together: each that failed or was superseded is counted once, under that status.
func TestEndedDeliveriesAreCountedOnceAsTheyEnd(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/gone" {
			writer.WriteHeader(http.StatusGone)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	m := &merchant{Server: server}
	registerEndpoints(t, db, m, "/a", "/b", "/c", "/gone")
	first, _ := newLane(t, db, m)
	second, _ := newLane(t, db, m)
	emitEvents(t, db, 100)
	for range 20 {
		payment := uuid.New()
		emitPaymentEvent(t, db, payment, webhooks.DetectedEvent)
		emitPaymentEvent(t, db, payment, "transaction.confirmed")
	}
	for range 10 {
		var group sync.WaitGroup
		for _, lane := range []*webhooks.Worker{first, second} {
			group.Go(func() {
				if err := lane.ProcessNext(context.Background()); err != nil {
					t.Errorf("a run: %v", err)
				}
			})
		}
		group.Wait()
		if scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE status IN ('pending', 'delivering')`) == 0 {
			break
		}
	}
	var ended []struct {
		Status string
		Total  int64
	}
	if err := db.Raw(`SELECT status, count(*) AS total FROM webhook_deliveries GROUP BY status`).
		Scan(&ended).Error; err != nil {
		t.Fatal(err)
	}
	counted := map[string]int64{}
	for _, row := range ended {
		counted[row.Status] = row.Total
	}
	if want := map[string]int64{"delivered": 3 * 120, "failed": 120, "superseded": 4 * 20}; !reflect.DeepEqual(
		counted, want) {
		t.Fatalf("deliveries ended %v, want %v", counted, want)
	}
	// Delivered is not counted: a write for every delivery.
	delete(counted, "delivered")
	if totals := endedTotals(t, db); !reflect.DeepEqual(totals, counted) {
		t.Fatalf("the running totals say %v, the deliveries %v", totals, counted)
	}
	// A statement that rewrites ended deliveries unchanged ends none of them.
	testutil.MustExec(t, db, `UPDATE webhook_deliveries SET status = status, updated_at = updated_at`)
	if totals := endedTotals(t, db); !reflect.DeepEqual(totals, counted) {
		t.Fatalf("rewriting ended deliveries unchanged moved the totals to %v, want %v", totals, counted)
	}
}

// Each run of the lane takes what ended past the replay window.
func TestTheLaneExpiresWhatEndedPastTheReplayWindow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	m := newRecordingMerchant(t)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		m.URL+"/a")
	old := pendingDelivery(t, db, "transaction.confirmed", "31 days")
	endDeliveries(t, db, "delivered", fmt.Sprintf("%d seconds", int64(webhooks.ReplayWindow.Seconds())+60), "id = ?", old)
	worker, _ := newLane(t, db, &merchant{Server: m.Server})
	runLane(t, worker)
	if left := scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE id = ?`, old); left != 0 {
		t.Fatal("a run of the lane left a delivery that ended past the replay window")
	}
}

// What ended before the replay window goes, and nothing else: not a delivery that ended inside it, not a live one
// however old, and not a dead letter whose replay still names it. Their counts stay.
func TestAnEndedDeliveryExpiresOnlyPastTheReplayWindow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by) VALUES (gen_random_uuid(), ?, 'test')`,
		"https://merchant.example.com/a")
	past := fmt.Sprintf("%d seconds", int64(webhooks.ReplayWindow.Seconds())+60)
	inside := fmt.Sprintf("%d seconds", int64(webhooks.ReplayWindow.Seconds())-60)

	delivered := pendingDelivery(t, db, "transaction.confirmed", "31 days")
	failed := pendingDelivery(t, db, "transaction.confirmed", "31 days")
	superseded := pendingDelivery(t, db, webhooks.DetectedEvent, "31 days")
	young := pendingDelivery(t, db, "transaction.confirmed", "31 days")
	live := pendingDelivery(t, db, "transaction.confirmed", "400 days")
	replayed := pendingDelivery(t, db, "transaction.confirmed", "31 days")
	endDeliveries(t, db, "delivered", past, "id = ?", delivered)
	endDeliveries(t, db, "failed", past, "id IN (?, ?)", failed, replayed)
	endDeliveries(t, db, "superseded", past, "id = ?", superseded)
	endDeliveries(t, db, "delivered", inside, "id = ?", young)
	store, err := repositories.NewSQLExternalAPIStore(db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	replay, _, err := store.ReplayWebhookDelivery(t.Context(), replayed, "test")
	if err != nil {
		t.Fatalf("replay the dead letter: %v", err)
	}
	counted := endedTotals(t, db)
	if want := map[string]int64{"failed": 2, "superseded": 1}; !reflect.DeepEqual(counted, want) {
		t.Fatalf("ended deliveries counted %v, want %v", counted, want)
	}

	if expired := expire(t, db); expired != 3 {
		t.Fatalf("expired %d, want the three that ended past the window and no replay names", expired)
	}
	var kept []uuid.UUID
	if err := db.Raw(`SELECT id FROM webhook_deliveries ORDER BY created_at, id`).Scan(&kept).Error; err != nil {
		t.Fatal(err)
	}
	if want := []uuid.UUID{live, young, replayed, replay.ID}; !sameIDs(kept, want) {
		t.Fatalf("kept %v, want the young, the live, the replayed one and its replay %v", kept, want)
	}
	if after := endedTotals(t, db); !reflect.DeepEqual(after, counted) {
		t.Fatalf("expiry moved the totals from %v to %v", counted, after)
	}

	// The schema refuses what the window keeps, whoever asks.
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for name, id := range map[string]uuid.UUID{"ended inside the window": young, "live": live} {
			var refused *pgconn.PgError
			if err := runtime.Exec(`DELETE FROM webhook_deliveries WHERE id = ?`, id).Error; !errors.As(err, &refused) ||
				refused.Code != "55000" ||
				refused.Message != "a webhook delivery can be deleted only once it ended more than 30 days ago" {
				t.Errorf("deleting the delivery %s = %v, want the schema's refusal", name, err)
			}
		}
	})

	// Once its replay ends and expires, the dead letter goes too.
	endDeliveries(t, db, "delivered", past, "id = ?", replay.ID)
	if expired := expire(t, db); expired != 1 {
		t.Fatalf("expired %d, want the replay alone while it named the dead letter", expired)
	}
	if expired := expire(t, db); expired != 1 {
		t.Fatalf("expired %d, want the dead letter once no replay names it", expired)
	}
	if left := scalar(t, db, `SELECT count(*) FROM webhook_deliveries WHERE id IN (?, ?)`, replayed,
		replay.ID); left != 0 {
		t.Fatalf("%d of the dead letter and its replay are left", left)
	}
}

// Behind 100,000 live deliveries made long ago and 100,000 that ended inside the window, on absent, stale and fresh
// statistics: an expiry reads a handful of rows and takes only the ten that ended past the window.
func TestExpiryReadsAHandfulOfRowsBehindLiveAndYoungDeliveries(t *testing.T) {
	testutil.Budget(t)
	const crowd = 100_000
	past := fmt.Sprintf("%d seconds", int64(webhooks.ReplayWindow.Seconds())+60)
	for _, statistics := range []string{"absent", "stale", "fresh"} {
		t.Run(statistics, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			for _, table := range []string{"outbox_events", "webhook_deliveries"} {
				testutil.MustExec(t, db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
			}
			testutil.MustExec(t, db, `INSERT INTO webhook_endpoints (id, url, created_by)
				VALUES (gen_random_uuid(), 'https://merchant.example.com/a', 'scale-test')`)
			testutil.MustExec(t, db, `
				INSERT INTO outbox_events (id, deduplication_key, event_type, aggregate_type, aggregate_id,
				                           schema_version, payload, occurred_at, available_at, created_at, published_at)
				SELECT gen_random_uuid(), 'test:' || n, 'transaction.confirmed', 'chain_transaction', n::text, 1, '{}',
				       now(), now(), now(), now()
				  FROM generate_series(1, ?) AS n`, 2*crowd+10)
			testutil.MustExec(t, db, `
				INSERT INTO webhook_deliveries (id, outbox_event_id, webhook_endpoint_id, status, attempt_count,
				                                next_attempt_at, replay_generation, created_at, updated_at)
				SELECT gen_random_uuid(), event.id, endpoint.id, 'pending', 0, clock_timestamp(), 0,
				       clock_timestamp() - interval '400 days', clock_timestamp()
				  FROM outbox_events AS event CROSS JOIN webhook_endpoints AS endpoint`)
			if statistics == "stale" {
				testutil.MustExec(t, db, `ANALYZE`)
			}
			events := "outbox_event_id IN (SELECT id FROM outbox_events WHERE aggregate_id::int BETWEEN ? AND ?)"
			endDeliveries(t, db, "failed", past, events, 1, 10)
			endDeliveries(t, db, "delivered", "1 day", events, 11, crowd+10)
			if statistics == "fresh" {
				testutil.MustExec(t, db, `ANALYZE`)
			}

			for _, plans := range []string{"auto", "force_generic_plan"} {
				testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					tx := runtime.Begin()
					defer tx.Rollback()
					testutil.MustExec(t, tx, `SET LOCAL plan_cache_mode = `+plans)
					read := func() (n int64) {
						if err := tx.Raw(`
							SELECT COALESCE(sum(seq_tup_read + COALESCE(idx_tup_fetch, 0)), 0) + (
							       SELECT COALESCE(sum(pg_stat_get_xact_tuples_returned(indexrelid)), 0)
							         FROM pg_index WHERE indrelid = 'webhook_deliveries'::regclass)
							  FROM pg_stat_xact_user_tables WHERE relname = 'webhook_deliveries'`).Scan(&n).Error; err != nil {
							t.Fatal(err)
						}
						return n
					}
					before := read()
					store, err := webhooks.NewStore(tx)
					if err != nil {
						t.Fatal(err)
					}
					expired, err := store.Expire(context.Background())
					if err != nil {
						t.Fatalf("%s plans: expire: %v", plans, err)
					}
					reads := read() - before
					t.Logf("%s plans: expired %d reading %d rows and entries", plans, expired, reads)
					if expired != 10 || reads > 1000 {
						t.Errorf("%s plans: expired %d reading %d rows and entries behind %d live and %d young "+
							"deliveries, want the 10 past the window and a handful of reads", plans, expired, reads,
							crowd, crowd)
					}
				})
			}
		})
	}
}

// The API reference and the runbook state the window and the batch the code keeps.
func TestTheDocsStateTheReplayWindow(t *testing.T) {
	days := int(webhooks.ReplayWindow / (24 * time.Hour))
	for path, claims := range map[string][]string{
		"../../api/fiatless-v1.yaml": {
			fmt.Sprintf("A delivery is removed %d days after it ends", days),
			fmt.Sprintf("A delivery that ended more than %d days ago is removed", days),
		},
		"../../../../docs/runbooks/lane-backlog-alerts.md": {
			fmt.Sprintf("removes up to %d deliveries that ended more than %d days ago", webhooks.ExpireBatch, days),
		},
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Join(strings.Fields(string(raw)), " ")
		for _, claim := range claims {
			if !strings.Contains(text, claim) {
				t.Errorf("%s no longer says %q", path, claim)
			}
		}
	}
}

func sameIDs(got, want []uuid.UUID) bool {
	seen := map[uuid.UUID]int{}
	for _, id := range got {
		seen[id]++
	}
	for _, id := range want {
		seen[id]--
	}
	for _, n := range seen {
		if n != 0 {
			return false
		}
	}
	return len(got) == len(want)
}
